// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package report

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/release"
)

const (
	resolveWait = 5 * time.Second // how long a lookup of the central manager may take
	shortest    = time.Second     // a lookup that cannot be given this long is not tried
	misses      = 2               // reports in a row before the machine has a problem
	mostMissed  = 1 << 20         // the counter stops here
	guardFresh  = 15              // seconds after which the guard's report is old
	mostPart    = 64              // bytes of a name, or of where Docker sends lookups, at most
	mostServers = 3               // name servers named at most, of each list
	mostOther   = 100             // bytes of another fault's reason kept before why names do not resolve
)

var (
	// missedPath keeps how many reports in a row the central manager's name
	// has not resolved in, and why it did not last.
	missedPath = filepath.Join(htcep.Local, "names-missed")
	resolvConf = "/etc/resolv.conf"
	// lookupHost looks up a name; it ends at ctx's end.
	lookupHost = either(net.DefaultResolver.LookupNetIP)
	// fresh is whether a report is less than so many seconds old.
	fresh = htcep.Fresh
)

// lookup is what the check of names reads, taken once so that a check that
// outlives the report reads nothing that changes.
type lookup struct {
	command  func(context.Context, string, ...string) (string, bool)
	readFile func(string) ([]byte, error)
	host     func(context.Context, string) ([]string, error)
	fresh    func(string, float64) bool
}

// hostName is the name of the host in a value of CONDOR_HOST, or "" if it
// names none: an address, or nothing.
func hostName(value string) string {
	words := strings.Fields(strings.ReplaceAll(value, ",", " "))
	if len(words) == 0 {
		return ""
	}
	host, _, _ := strings.Cut(strings.Trim(words[0], "<>"), "?")
	if strings.HasPrefix(host, "[") {
		return ""
	}
	if strings.Count(host, ":") == 1 {
		host = host[:strings.LastIndexByte(host, ':')]
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return ""
	}
	return host
}

// centralManager is the name of the central manager, CONDOR_HOST, or "" if
// it is an address or there is none, and false if it could not be read.
func (l lookup) centralManager(deadline time.Time) (string, bool) {
	ctx, cancel := timeout(deadline)
	defer cancel()
	out, ok := l.command(ctx, "condor_config_val", "CONDOR_HOST")
	if !ok {
		return "", false
	}
	return hostName(out), true
}

// either looks up a name's IPv4 and IPv6 addresses at once with look, and
// is those of whichever is found first. Go's own lookup of both waits for
// both, so a name server that drops one kind of question would look like
// none. When neither is found, the error is the IPv4 lookup's.
func either(look func(context.Context, string, string) ([]netip.Addr, error)) func(context.Context, string) ([]string, error) {
	return func(ctx context.Context, name string) ([]string, error) {
		return lookupEither(ctx, look, name)
	}
}

func lookupEither(ctx context.Context, look func(context.Context, string, string) ([]netip.Addr, error), name string) ([]string, error) {
	type found struct {
		addresses []netip.Addr
		err       error
	}
	ip4, ip6 := make(chan found, 1), make(chan found, 1)
	for network, to := range map[string]chan found{"ip4": ip4, "ip6": ip6} {
		go func() {
			a, err := look(ctx, network, name)
			to <- found{a, err}
		}()
	}
	var err4 error
	for ip4 != nil || ip6 != nil {
		var f found
		var ok4 bool
		select {
		case f = <-ip4:
			ip4, ok4 = nil, true
		case f = <-ip6:
			ip6 = nil
		}
		if f.err == nil && len(f.addresses) > 0 {
			addresses := make([]string, len(f.addresses))
			for i, a := range f.addresses {
				addresses[i] = a.String()
			}
			return addresses, nil
		}
		if ok4 {
			err4 = f.err
		}
	}
	return nil, err4
}

// seconds is a duration for people, to a tenth of a second.
func seconds(d time.Duration) string {
	return strconv.FormatFloat(d.Round(100*time.Millisecond).Seconds(), 'f', -1, 64) + " s"
}

// resolve is why a name did not resolve in wait, or "" if it did. It returns
// in wait even if the lookup does not.
func (l lookup) resolve(name string, wait time.Duration) string {
	type result struct {
		addresses []string
		err       error
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	found := make(chan result, 1)
	host := l.host
	go func() {
		a, err := host(ctx, name)
		found <- result{a, err}
	}()
	var r result
	select {
	case r = <-found:
	case <-ctx.Done():
		select { // an answer as the time ends still counts
		case r = <-found:
		default:
			return "no answer in " + seconds(wait)
		}
	}
	var dnsErr *net.DNSError
	switch {
	case r.err == nil && len(r.addresses) > 0:
		return ""
	case errors.Is(r.err, context.DeadlineExceeded) || errors.As(r.err, &dnsErr) && dnsErr.IsTimeout:
		return "no answer in " + seconds(wait)
	case dnsErr != nil && dnsErr.Err != "":
		return shorten(dnsErr.Err, mostPart)
	case r.err != nil:
		return shorten(r.err.Error(), mostPart)
	case len(r.addresses) == 0:
		return "no address"
	}
	return ""
}

// shorten is s cut to at most n bytes and an ellipsis.
func shorten(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "..."
}

// some is a list for people, of at most mostServers.
func some(list []string) string {
	if len(list) > mostServers {
		return strings.Join(list[:mostServers], ", ") + ", ..."
	}
	return strings.Join(list, ", ")
}

// containerNameServers are the name servers that this container asks, for
// people: as resolv.conf lists them, and where Docker's own name server
// sends lookups, if it says.
func containerNameServers(conf string) string {
	var servers []string
	sent := ""
	for _, line := range strings.Split(conf, "\n") {
		words := strings.Fields(line)
		if len(words) >= 2 && words[0] == "nameserver" {
			if a, err := netip.ParseAddr(words[1]); err == nil && !slices.Contains(servers, a.String()) {
				servers = append(servers, a.String())
			}
		} else if rest, ok := strings.CutPrefix(line, "# ExtServers:"); ok {
			sent = strings.Trim(strings.TrimSpace(rest), "[]")
		}
	}
	text := "this container asks " + or(some(servers), "no name server")
	if sent != "" {
		text += ", which sends to " + shorten(sent, mostPart)
	}
	return text
}

var (
	guardNameServersLine = regexp.MustCompile(`(?m)^NameServers = "([0-9.,]*)"$`)
	guardGatewaysLine    = regexp.MustCompile(`(?m)^Gateways = "([0-9.,]*)"$`)
)

// guardNameServers is what the guard's report says of the name servers that
// the containers may reach, for people, or "" if it does not say. The guard
// names only the machine's own IPv4 name servers that are not loopback, so
// that it names none does not mean that none may be reached: Docker may send
// lookups to others.
func guardNameServers(report string) string {
	m := guardNameServersLine.FindStringSubmatch(report)
	if m == nil {
		return ""
	}
	if m[1] != "" {
		return "the guard lets it reach " + some(strings.Split(m[1], ","))
	}
	if g := guardGatewaysLine.FindStringSubmatch(report); g != nil && g[1] == "" {
		return "the guard finds no way out"
	}
	return ""
}

func or(s, otherwise string) string {
	if s == "" {
		return otherwise
	}
	return s
}

// names is why names do not resolve here, or "" if the central manager's
// does or there is none, and false if that could not be checked: CONDOR_HOST
// could not be read, or too little of the time was left to look it up.
// Reading CONDOR_HOST counts against the deadline, and the lookup takes at
// most resolveWait.
func (l lookup) names(deadline time.Time) (string, bool) {
	name, ok := l.centralManager(deadline)
	if !ok {
		return "", false
	}
	if name == "" {
		return "", true
	}
	wait := min(resolveWait, time.Until(deadline))
	if wait < shortest {
		return "", false
	}
	why := l.resolve(name, wait)
	if why == "" {
		return "", true
	}
	parts := []string{fmt.Sprintf("the central manager's name %s does not resolve (%s)", shorten(name, mostPart), why)}
	conf, _ := l.readFile(resolvConf)
	parts = append(parts, containerNameServers(string(conf)))
	if guard, _ := l.readFile(htcep.Guard); l.fresh(string(guard), guardFresh) {
		if g := guardNameServers(string(guard)); g != "" {
			parts = append(parts, g)
		}
	}
	return strings.Join(parts, "; "), true
}

// tally keeps how many reports in a row names have not resolved in, and why
// they did not last, and is why the report says they do not, or "". A check
// that could not be made, or did not end in time, changes nothing: once
// names have failed twice in a row, the reason stays until a check finds
// that they resolve. A count that cannot be read is none.
func tally(why string, checked bool) string {
	count, last := 0, ""
	if b, err := readFile(missedPath); err == nil {
		line, rest, _ := strings.Cut(string(b), "\n")
		if n, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && n >= 0 && n <= mostMissed {
			count, last = n, strings.TrimSpace(shorten(rest, 2*release.MaxReason))
		}
	}
	if checked {
		now, nowWhy := 0, ""
		if why != "" {
			now, nowWhy = min(count+1, mostMissed), why
		}
		if now != count || nowWhy != last {
			temp := fmt.Sprintf("%s.%d", missedPath, os.Getpid())
			text := strconv.Itoa(now) + "\n" + nowWhy + "\n"
			if os.WriteFile(temp, []byte(text), 0o666) == nil { //nolint:gosec // as the umask allows
				if os.Rename(temp, missedPath) != nil {
					_ = os.Remove(temp)
				}
			}
		}
		count, last = now, nowWhy
	}
	if count >= misses {
		return last
	}
	return ""
}

// withNames is the values of the report with a fault for why names do not
// resolve. The categories that rank with a fault stay, and their reason comes
// first, as it is often the cause; any other gives way.
func withNames(out []field, why string) []field {
	blockedAt, reasonAt := -1, -1
	for i, f := range out {
		switch f.name {
		case "JobsBlockedBy":
			blockedAt = i
		case "JobsReason":
			reasonAt = i
		}
	}
	if blockedAt < 0 {
		out, blockedAt = append(out, field{"JobsBlockedBy", ""}), len(out)
	}
	if reasonAt < 0 {
		out, reasonAt = append(out, field{"JobsReason", ""}), len(out)
	}
	reasons := []htcep.Reason{{Category: "fault"}}
	blocked, _ := out[blockedAt].value.(string)
	for c := range strings.SplitSeq(blocked, ",") {
		if c = strings.TrimSpace(c); c != "" {
			reasons = append(reasons, htcep.Reason{Category: c})
		}
	}
	categories := []string{"fault"}
	first := htcep.FirstBlocked(reasons)
	for _, r := range first {
		if !slices.Contains(categories, r.Category) {
			categories = append(categories, r.Category)
		}
	}
	reason, _ := out[reasonAt].value.(string)
	if len(first) > 1 && reason != "" {
		why = shorten(reason, mostOther) + "; " + why
	}
	out[blockedAt].value = strings.Join(categories, ", ")
	out[reasonAt].value = why
	return out
}
