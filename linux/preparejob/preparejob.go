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

// Package preparejob decides how a job runs. The starter calls it as the slot
// user, with the job's ad on standard input, and merges what it prints into
// the ad. A job cannot turn it off.
//
// Everything printed is a constant, except the name of the image, which must
// first match the pattern for one. Whatever the job says about networks,
// ports or mounts is replaced.
//
// A .sif image becomes a Docker image that the docker wrapper makes from it:
// the hook names it by the SHA-256 of the file in the job's directory, or,
// for an osdf:// or pelican:// image that HTCondor's plugin left to the
// wrapper, by the object's path and the checksum that Pelican's cache
// reports for it. A job whose image the disk is too full to convert is sent
// back.
package preparejob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/internal/nets"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/linux/sifimage"
	"github.com/htcondor/htc-fleet/sif2oci"
)

// How the starter reads HookStatusCode
const (
	hold    = 1
	requeue = 300
)

// mostTries is how many times a job may be sent to a machine without
// starting before a registry that cannot be looked up holds it.
const mostTries = 5

// A refusal is why a job may not run here, and what becomes of it.
type refusal struct {
	code int
	why  string
}

func (r refusal) Error() string { return r.why }

// attribute is one line of what is printed.
type attribute struct{ name, value string }

// hook is how the hook sees this machine.
type hook struct {
	settings func() map[string]string
	blocked  func() ([]netip.Prefix, bool)
	wayOut   func() bool
	lookup   func(host string, port int) ([]netip.Addr, error)
	// iwd is the job's directory, as the starter gives it, which must match
	// sandbox.
	iwd     func() string
	sandbox *regexp.Regexp
	// object is what Pelican's cache says of an object.
	object func(path string) (sifimage.Object, bool)
	// free is the space free on the file system of a directory; false if it
	// cannot be asked.
	free func(dir string) (int64, bool)
}

// Main reads a job's ad and prints what changes in it.
func Main([]string) int {
	h := hook{settings: htcep.Settings, blocked: htcep.BlockedNetworks, wayOut: htcep.WayOut, lookup: lookup,
		iwd: func() string { return os.Getenv("_CONDOR_JOB_IWD") }, sandbox: sandboxes,
		object: func(path string) (sifimage.Object, bool) {
			return sifimage.Lookup(context.Background(), htcep.CacheSocket, path)
		}, free: sif2oci.Free}
	text, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "prepare-job: %v\n", err)
		return 1
	}
	out, err := h.decide(parse(string(text)))
	if r, ok := errors.AsType[refusal](err); ok {
		out = []attribute{{"HookStatusCode", strconv.Itoa(r.code)}, {"HookStatusMessage", `"` + r.why + `"`}}
	} else if err != nil {
		fmt.Fprintf(os.Stderr, "prepare-job: %v\n", err)
		return 1
	}
	var b strings.Builder
	for _, a := range out {
		b.WriteString(a.name + " = " + a.value + "\n")
	}
	if _, err := os.Stdout.WriteString(b.String()); err != nil {
		return 1
	}
	return 0
}

var attributeName = regexp.MustCompile(`^[\p{L}\p{N}_]+$`)

// parse reads the ad's attributes, names in lower case, values as they are
// written.
func parse(text string) map[string]string {
	ad := map[string]string{}
	for line := range strings.Lines(text) {
		name, value, ok := strings.Cut(strings.TrimRight(line, "\r\n"), " = ")
		if ok && attributeName.MatchString(name) {
			ad[strings.ToLower(name)] = value
		}
	}
	return ad
}

func flag(ad map[string]string, name string) (bool, error) {
	value, ok := ad[strings.ToLower(name)]
	if !ok {
		value = "false"
	}
	switch strings.ToLower(value) {
	case "true":
		return true, nil
	case "false", "undefined":
		return false, nil
	}
	return false, refusal{hold, name + " must be true or false"}
}

// anyFlag is whether any of the flags is true, looking no further than the
// first that is.
func anyFlag(ad map[string]string, names ...string) (bool, error) {
	for _, name := range names {
		if on, err := flag(ad, name); err != nil || on {
			return on, err
		}
	}
	return false, nil
}

var quotedImage = regexp.MustCompile(`^"(?:docker://)?([^"\\]*)"$`)

// imageOf is the image a Docker job names.
func imageOf(ad map[string]string) (string, error) {
	for _, name := range []string{"dockerimage", "containerimage"} {
		value, ok := ad[name]
		if !ok {
			value = "undefined"
		}
		if !strings.EqualFold(value, "undefined") {
			m := quotedImage.FindStringSubmatch(value)
			if m == nil {
				return "", refusal{hold, "the container image is not the name of an image in a registry"}
			}
			if _, ok := htcep.ParseImage(m[1]); !ok || sifimage.IsConverted(m[1]) {
				return "", refusal{hold, "the container image is not the name of an image in a registry"}
			}
			// HTCondor's name for an image that a user's job ran in here
			if strings.HasPrefix(strings.ToLower(m[1]), "htcondor.org/") {
				return "", refusal{hold, "the container image is not the name of an image in a registry"}
			}
			return m[1], nil
		}
	}
	return "", refusal{hold, "the job names no container image"}
}

// lookup are the addresses of a host. An IPv4 address in any form that the
// C library reads, such as 127.1 or 0x7f000001, is that address, as skopeo,
// which downloads the image, would read it.
func lookup(host string, _ int) ([]netip.Addr, error) {
	if a, ok := inetAton(host); ok {
		return []netip.Addr{a}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	found, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	var out []netip.Addr
	for _, a := range found {
		ip := a.IP
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		if addr, ok := netip.AddrFromSlice(ip); ok {
			out = append(out, addr)
		}
	}
	return out, nil
}

// inetAton reads an IPv4 address as inet_aton(3) does: one to four numbers,
// each decimal, octal after 0 or hexadecimal after 0x, the last filling the
// bytes that the others leave.
func inetAton(s string) (netip.Addr, bool) {
	parts := strings.Split(s, ".")
	if len(parts) > 4 {
		return netip.Addr{}, false
	}
	var n [4]uint64
	for i, p := range parts {
		base := 10
		switch {
		case len(p) > 1 && (p[:2] == "0x" || p[:2] == "0X"):
			base, p = 16, p[2:]
		case len(p) > 1 && p[0] == '0':
			base, p = 8, p[1:]
		}
		v, err := strconv.ParseUint(p, base, 32)
		if p == "" || err != nil || strings.ContainsAny(p, "+-_") {
			return netip.Addr{}, false
		}
		n[i] = v
	}
	last := len(parts) - 1
	for i := range last {
		if n[i] > 0xff {
			return netip.Addr{}, false
		}
	}
	if n[last] >= 1<<(8*(4-last)) {
		return netip.Addr{}, false
	}
	v := n[last]
	for i := range last {
		v |= n[i] << (8 * (3 - i))
	}
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}), true //nolint:gosec // the bytes of 32 bits
}

// checkRegistry refuses a registry on this machine or near it, or one whose
// addresses cannot be found. One on a private or local network is the job's
// to change; one at a public address that this machine's firewall blocks,
// such as on its own networks or behind its VPN, may be reached from another
// machine, and the job is sent back. A name that does not exist holds the
// job, as the download would, and any other failure of the lookup sends it
// back to run, here or elsewhere, until the job has been sent to machines
// mostTries times without starting; then it is held.
func (h hook) checkRegistry(image string, blocked, allowed []netip.Prefix, tries int) error {
	host, port := htcep.Registry(image)
	found, err := h.lookup(host, port)
	if dns, ok := errors.AsType[*net.DNSError](err); ok && dns.IsNotFound {
		return refusal{hold, "the container image's registry has no address"}
	}
	if (err != nil || len(found) == 0) && tries >= mostTries {
		return refusal{hold, "the container image's registry could not be looked up, here or on " +
			strconv.Itoa(tries-1) + " earlier tries"}
	}
	if err != nil || len(found) == 0 {
		return refusal{requeue, "the container image's registry could not be looked up"}
	}
	for _, address := range found {
		address = address.WithZone("")
		if allowedAt(allowed, address) {
			continue
		}
		if !global(address) {
			return refusal{hold, "the container image is in a registry on a private or local network"}
		}
		if blockedAt(blocked, address) {
			return refusal{requeue, "this machine's firewall blocks the container image's registry"}
		}
	}
	return nil
}

// allowedAt is whether an address is in nets, or, for an address that
// leads to IPv4, whether every IPv4 address it may lead to is.
func allowedAt(nets []netip.Prefix, a netip.Addr) bool {
	if contains(nets, a) {
		return true
	}
	v4 := toIPv4(a)
	return len(v4) > 0 && !slices.ContainsFunc(v4, func(v netip.Addr) bool { return !contains(nets, v) })
}

// blockedAt is whether an address, or any IPv4 address it may lead to, is in
// nets.
func blockedAt(nets []netip.Prefix, a netip.Addr) bool {
	return contains(nets, a) || slices.ContainsFunc(toIPv4(a), func(v netip.Addr) bool { return contains(nets, v) })
}

func contains(nets []netip.Prefix, a netip.Addr) bool {
	for _, n := range nets {
		if n.Addr().Is4() == a.Is4() && n.Contains(a) {
			return true
		}
	}
	return false
}

// tries is how many times the job has been sent to a machine without
// starting there, this time included.
func tries(ad map[string]string) int {
	shadows, _ := strconv.Atoi(ad["numshadowstarts"])
	starts, _ := strconv.Atoi(ad["numjobstarts"])
	return shadows - starts
}

func (h hook) decide(ad map[string]string) ([]attribute, error) {
	if ad["jobuniverse"] != "5" {
		return nil, refusal{hold, "only vanilla, docker and container jobs run here"}
	}
	setting := h.settings()
	network, ok := htcep.Networks[setting["JOB_NETWORK"]]
	if !ok || setting["IMAGE"] == "" {
		return nil, refusal{requeue, "this machine is not configured"}
	}
	blocked, ok := h.blocked()
	if !ok {
		return nil, refusal{requeue, "this machine's firewall is not in place"}
	}
	if setting["JOB_NETWORK"] == "nat" && !h.wayOut() {
		return nil, refusal{requeue, "this machine has no way to the internet at the moment"}
	}
	out := []attribute{
		{"JobUniverse", "5"},
		{"WantDocker", "True"},
		{"WantDockerImage", "True"},
		{"WantContainer", "False"},
		{"WantSIF", "False"},
		{"WantSandboxImage", "False"},
		{"DockerNetworkType", `"` + network.Name + `"`},
		{"DockerSendCredentials", "False"},
		{"DockerPullPolicy", `""`},
		{"DockerOverrideEntrypoint", "False"},
		{"ContainerServiceNames", `""`},
		{"MountUnderScratch", `""`},
		// These would run in the execution point's own container.
		{"PreCmd", "undefined"},
		{"PostCmd", "undefined"},
		{"ToolDaemonCmd", "undefined"},
	}
	var image string
	sif, err := anyFlag(ad, "WantSIF", "WantSandboxImage")
	if err != nil {
		return nil, err
	}
	docker := false
	if !sif {
		if docker, err = anyFlag(ad, "WantDocker", "WantDockerImage", "WantContainer"); err != nil {
			return nil, err
		}
	}
	switch {
	case sif:
		if image, err = h.sifImage(ad); err != nil {
			return nil, err
		}
	case docker:
		if image, err = imageOf(ad); err != nil {
			return nil, err
		}
		allowed, err := nets.Parse(setting["ALLOW_NETS"])
		if err != nil {
			return nil, err
		}
		if err := h.checkRegistry(image, blocked, allowed, tries(ad)); err != nil {
			return nil, err
		}
		entrypoint, err := flag(ad, "DockerOverrideEntrypoint")
		if err != nil {
			return nil, err
		}
		out[9].value = "False"
		if entrypoint {
			out[9].value = "True"
		}
	default:
		image = setting["DEFAULT_IMAGE"]
		if image == "" {
			image = setting["IMAGE"]
		}
	}
	return append(out, attribute{"DockerImage", `"` + image + `"`}), nil
}

var (
	escaped   = regexp.MustCompile(`\\(.)`)
	quoted    = regexp.MustCompile(`^"((?:[^"\\]|\\.)*)"$`)
	sandboxes = regexp.MustCompile(`^` + regexp.QuoteMeta(htcep.Execute) + `/dir_[0-9]+(/scratch)?$`)
)

// sifImage names the Docker image of a job's .sif image.
func (h hook) sifImage(ad map[string]string) (string, error) {
	m := quoted.FindStringSubmatch(ad["containerimage"])
	if m == nil {
		return "", refusal{hold, "the job names no .sif image"}
	}
	container := escaped.ReplaceAllString(m[1], "$1")
	file := imageFile(container)
	iwd := h.iwd()
	if !h.sandbox.MatchString(iwd) {
		return "", errors.New("_CONDOR_JOB_IWD is not a job's directory")
	}
	f, err := os.OpenFile(iwd+"/"+file, os.O_RDONLY|syscall.O_NOFOLLOW, 0) //nolint:gosec // in the job's own directory, as its user
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// condor_submit keeps a URL here and the file's name in ContainerImage.
		if m := quoted.FindStringSubmatch(ad["containerimagefullpath"]); m != nil {
			container = escaped.ReplaceAllString(m[1], "$1")
		}
		return h.objectImage(container, iwd)
	case err != nil:
		return "", refusal{hold, "the .sif image cannot be read"}
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return "", refusal{hold, "the .sif image is not a file; images that are directories do not work here"}
	}
	sums, err := sifimage.Hash(f)
	if err != nil {
		return "", err
	}
	name, ok := sifimage.FileName(file, sums.SHA256)
	if !ok {
		return "", refusal{hold, "the .sif image's file name is longer than 96 characters, or has characters other than letters, digits and ._~+-"}
	}
	// Its layer holds at least its data, decompressed. A file that cannot be
	// read as an image is held when it is converted.
	if info, err := sif2oci.Inspect(f, sums.Size); err == nil {
		if err := h.room(iwd, 0, info.DataEnd); err != nil {
			return "", err
		}
	}
	return name, nil
}

// objectImage names the image of an object that HTCondor's plugin did not
// download into iwd, because the cache gave its checksum.
func (h hook) objectImage(container, iwd string) (string, error) {
	path, ok := sifimage.ObjectPath(container, htcep.Federation())
	if !ok {
		return "", refusal{hold, "the .sif image is not in the job's directory"}
	}
	o, ok := h.object(path)
	if !ok {
		return "", refusal{requeue, "the .sif image was not downloaded, and the cache no longer gives its checksum"}
	}
	name, ok := sifimage.URLName(path, o.Checksum)
	if !ok {
		return "", refusal{hold, "the .sif image's path cannot be named"}
	}
	// The object is downloaded into the job's directory and converted there;
	// its layer, which holds its files uncompressed, is taken to be as large.
	if err := h.room(iwd, o.Size, o.Size); err != nil {
		return "", err
	}
	return name, nil
}

// room sends a job back if the file system of its directory, which also
// holds Docker's, has less free than downloading so many bytes and converting
// a layer of at least so many needs, as sif-image would find. A file system
// that cannot be asked is not taken to be full.
// The hook cannot ask Docker whether it has the image already, so it checks anyway.
func (h hook) room(dir string, download, layer int64) error {
	free, ok := h.free(dir)
	if ok && free < download+sif2oci.Need(layer) {
		return refusal{requeue, "this machine's disk is too full to convert the .sif image"}
	}
	return nil
}
