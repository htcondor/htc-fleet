package firewall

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
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/htcondor/htc-fleet/linux/htcep"

	"golang.org/x/text/unicode/norm"
)

// Fresh is how long Windows' report stays good.
const Fresh = 15 * time.Second

var (
	// Conf is the rendered network file, of NAME=value lines.
	Conf = envOr("HTC_EP_CONF", "/etc/htc-ep/network")
	// Windows is where Windows' report is; it is there only in WSL.
	Windows = envOr("HTC_EP_WINDOWS", "/run/htc-wsl")
	// ResolvConfs are where the name servers are: the first if it can be
	// read, else the second.
	ResolvConfs = [2]string{"/run/systemd/resolve/resolv.conf", "/etc/resolv.conf"}
)

func envOr(name, otherwise string) string {
	if v, ok := os.LookupEnv(name); ok {
		return v
	}
	return otherwise
}

// readText is the text of a file, and false if it cannot be read or is not
// UTF-8.
func readText(path string) (string, bool) {
	b, err := os.ReadFile(path) // #nosec G304 -- the program's own files
	if err != nil || !utf8.Valid(b) {
		return "", false
	}
	return string(b), true
}

// Setting is a NAME=value setting of the rendered network file, split at
// commas and spaces.
func Setting(name string) []string {
	text, _ := readText(Conf)
	for _, line := range lines(text) {
		if v, ok := strings.CutPrefix(line, name+"="); ok {
			return fields(strings.ReplaceAll(v, ",", " "))
		}
	}
	return nil
}

// Networks are the networks named, of one IP version. A name that is not a
// network is an error, so that the rules are not loaded without it.
func Networks(texts []string, version int) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, t := range texts {
		n, err := htcep.ParseNetwork(t)
		if err != nil {
			return nil, err
		}
		if n.Addr().Is4() == (version == 4) {
			out = append(out, n)
		}
	}
	return out, nil
}

// Lookup gives the IPv4 addresses of a name, or none if it cannot be looked
// up in 5 seconds.
func Lookup(name string) []string {
	if name == "" {
		return []string{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	found, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", name)
	if err != nil {
		return []string{}
	}
	for i, a := range found {
		found[i] = a.Unmap()
	}
	slices.SortFunc(found, netip.Addr.Compare)
	out := []string{}
	for _, a := range slices.Compact(found) {
		out = append(out, a.String())
	}
	return out
}

// PoolName is the pool that the execution point reaches directly, or "" if
// it goes through the broker.
func PoolName() string {
	if slices.Equal(Setting("OUTBOUND_CCB"), []string{"true"}) {
		return ""
	}
	if found := Setting("POOL"); len(found) > 0 {
		return found[0]
	}
	return ""
}

// ports are the default ports of the broker's URL schemes.
var ports = map[string]int{"wss": 443, "https": 443, "ws": 80, "http": 80}

// BrokerHost is the broker's host and port, from its URL, or "" and 0 if
// there is none. A URL whose port cannot be told is an error.
func BrokerHost() (string, int, error) {
	found := Setting("BROKER")
	if len(found) == 0 {
		return "", 0, nil
	}
	u, err := splitURL(found[0])
	if err != nil {
		return "", 0, err
	}
	port, err := u.port()
	if err != nil {
		return "", 0, err
	}
	if port == 0 {
		port = ports[u.scheme]
	}
	host := u.hostname()
	if host == "" || port == 0 {
		return "", 0, fmt.Errorf("the broker %s has no host or port", found[0])
	}
	return host, port, nil
}

// Broker is the broker's port and addresses, read together, and why they
// cannot be told, if they cannot.
type Broker struct {
	Port      int
	Addresses []string
	Error     string
}

// Equal is whether two are the same.
func (b Broker) Equal(o Broker) bool {
	return b.Port == o.Port && b.Error == o.Error && slices.Equal(b.Addresses, o.Addresses)
}

// BrokerState reads the broker's URL and looks up its host.
func BrokerState() Broker {
	host, port, err := BrokerHost()
	if err != nil {
		return Broker{Addresses: []string{}, Error: err.Error()}
	}
	return Broker{Port: port, Addresses: Lookup(host)}
}

// url is what the broker's URL is split into.
type url struct {
	scheme, netloc string
}

const schemeChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789+-."

var ipvFuture = regexp.MustCompile(`\Av[a-fA-F0-9]+\.[^\n]+\z`)

// splitURL splits a URL as Python's urllib.parse.urlsplit does.
func splitURL(s string) (url, error) {
	s = strings.TrimLeft(s, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\t\n\x0b\x0c\r\x0e\x0f"+
		"\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f ")
	s = strings.NewReplacer("\t", "", "\r", "", "\n", "").Replace(s)
	var u url
	if i := strings.IndexByte(s, ':'); i > 0 && strings.Trim(s[:i], schemeChars) == "" {
		u.scheme, s = strings.ToLower(s[:i]), s[i+1:]
	}
	if strings.HasPrefix(s, "//") {
		end := len(s)
		for _, c := range "/?#" {
			if i := strings.IndexRune(s[2:], c); i >= 0 {
				end = min(end, 2+i)
			}
		}
		u.netloc = s[2:end]
		open, shut := strings.Contains(u.netloc, "["), strings.Contains(u.netloc, "]")
		if open != shut {
			return url{}, failure("Invalid IPv6 URL")
		}
		if open {
			if err := checkBracketed(u.netloc); err != nil {
				return url{}, err
			}
		}
	}
	if err := checkNetloc(u.netloc); err != nil {
		return url{}, err
	}
	return u, nil
}

// failure is an error whose text is a sentence, as urllib words it.
type failure string

func (f failure) Error() string { return string(f) }

func checkBracketed(netloc string) error {
	hostport := netloc[strings.LastIndex(netloc, "@")+1:]
	var host string
	if before, bracketed, ok := strings.Cut(hostport, "["); ok {
		if before != "" {
			return failure("Invalid IPv6 URL")
		}
		var port string
		host, port, _ = strings.Cut(bracketed, "]")
		if port != "" && !strings.HasPrefix(port, ":") {
			return failure("Invalid IPv6 URL")
		}
	} else {
		host, _, _ = strings.Cut(hostport, ":")
	}
	if strings.HasPrefix(host, "v") {
		if !ipvFuture.MatchString(host) {
			return failure("IPvFuture address is invalid")
		}
		return nil
	}
	a, err := htcep.ParseAddr(host)
	if err != nil {
		return err
	}
	if a.Is4() {
		return failure("An IPv4 address cannot be in brackets")
	}
	return nil
}

func checkNetloc(netloc string) error {
	ascii := true
	for i := range len(netloc) {
		ascii = ascii && netloc[i] < 0x80
	}
	if ascii {
		return nil
	}
	n := strings.NewReplacer("@", "", ":", "", "#", "", "?", "").Replace(netloc)
	normal := norm.NFKC.String(n)
	if n == normal {
		return nil
	}
	if strings.ContainsAny(normal, "/?#@:") {
		return fmt.Errorf("netloc '%s' contains invalid characters under NFKC normalization", netloc)
	}
	return nil
}

// hostinfo is the host and the port of a URL's netloc.
func (u url) hostinfo() (string, string) {
	info := u.netloc[strings.LastIndex(u.netloc, "@")+1:]
	if _, bracketed, ok := strings.Cut(info, "["); ok {
		host, rest, _ := strings.Cut(bracketed, "]")
		_, port, _ := strings.Cut(rest, ":")
		return host, port
	}
	host, port, _ := strings.Cut(info, ":")
	return host, port
}

// hostname is the URL's host in lower case, its zone as it is.
func (u url) hostname() string {
	host, _ := u.hostinfo()
	if host == "" {
		return ""
	}
	name, zone, scoped := strings.Cut(host, "%")
	if scoped {
		return strings.ToLower(name) + "%" + zone
	}
	return strings.ToLower(name)
}

// port is the URL's port, or 0 if it has none.
func (u url) port() (int, error) {
	_, text := u.hostinfo()
	if text == "" {
		return 0, nil
	}
	n, ok := parseInt(text)
	if !ok {
		return 0, failure("Port could not be cast to integer value as " + quote(text))
	}
	if n < 0 || n > 65535 {
		return 0, failure("Port out of range 0-65535")
	}
	return int(n), nil
}

// uptime is the seconds since the machine started.
func uptime() (float64, error) {
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, errors.New(Describe(err))
	}
	f := fields(string(b))
	if len(f) == 0 {
		return 0, errors.New("/proc/uptime is empty")
	}
	v, ok := parseFloat(f[0])
	if !ok {
		return 0, fmt.Errorf("could not convert string to float: %s", quote(f[0]))
	}
	return v, nil
}

// WindowsReport is what Windows says of its networks: the networks to
// refuse, and whether its default route may be used.
type WindowsReport struct {
	Refused []netip.Prefix
	Usable  bool
}

var reportLine = regexp.MustCompile(`(?m)^([\p{L}\p{N}_]+) = ([^\n]*)$`)

// WindowsHost is what Windows says of its networks, or nil when this is not
// WSL. A report that is missing or old leaves the default route unusable.
func WindowsHost() (*WindowsReport, error) {
	return windowsHost(nil)
}

// windowsHost reads Windows' report as of now, in seconds since the machine
// started; nil is the uptime.
func windowsHost(now *float64) (*WindowsReport, error) {
	if fi, err := os.Stat(Windows); err != nil || !fi.IsDir() {
		return nil, nil
	}
	text, ok := readText(filepath.Join(Windows, "host"))
	if !ok {
		return &WindowsReport{}, nil
	}
	text = universalNewlines(text)
	values := map[string]string{}
	for _, m := range reportLine.FindAllStringSubmatch(text, -1) {
		values[m[1]] = m[2]
	}
	words := strings.FieldsFunc(values["HostNets"]+","+values["HostAddresses"], func(r rune) bool { return r == ',' || isSpace(r) })
	nets, err := Networks(words, 4)
	if err != nil {
		return nil, err
	}
	report := &WindowsReport{Refused: nets}
	t, ok := parseFloat(values["Time"])
	if !ok {
		return report, nil
	}
	if now == nil {
		up, err := uptime()
		if err != nil {
			return nil, err
		}
		now = &up
	}
	age := *now - t
	report.Usable = 0 <= age && age < Fresh.Seconds() && values["DefaultRouteOK"] == "True" && values["NetworkingMode"] == "nat"
	return report, nil
}

// Resolvers are this machine's own IPv4 name servers, to which Docker sends
// the containers' lookups.
func Resolvers() []netip.Addr {
	path := ResolvConfs[0]
	if syscall.Access(path, 4) != nil { // R_OK
		path = ResolvConfs[1]
	}
	text, _ := readText(path)
	found := map[netip.Addr]bool{}
	for _, line := range strings.Split(universalNewlines(text), "\n") {
		words := fields(line)
		if len(words) < 2 || words[0] != "nameserver" {
			continue
		}
		if a, err := htcep.ParseAddr(words[1]); err == nil && a.Is4() && a.As4()[0] != 127 {
			found[a] = true
		}
	}
	return sortedAddrs(found)
}
