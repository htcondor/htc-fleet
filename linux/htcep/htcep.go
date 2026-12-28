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

// Package htcep is what the programs in the execution point's container
// share: where they keep their files, how they read HTCondor's configuration
// and each other's reports, and how they name images.
package htcep

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/htcondor/htc-fleet/internal/nets"
)

// Where the programs keep and find their files.
const (
	Lib     = "/usr/local/lib/htc-ep"   // the image's data files, and a link to htc-ep for each program
	Shared  = "/run/htc-ep"             // written by guard and watch, read-only elsewhere
	Local   = "/run/htc-ep-local"       // written when the ep container starts
	Execute = "/var/lib/htc-ep/execute" // the jobs' sandboxes
	Logs    = "/var/log/condor"         // HTCondor's logs, and those that logs forwards
	Guard   = Shared + "/guard"         // the guard's report
	Limits  = Local + "/limits"         // what evict takes from the settings
	// GPUBroken is, in WSL, why the self-test dropped the GPU.
	GPUBroken = Local + "/gpu-broken"
	// CacheSocket is where clients reach the Pelican cache, if there is one.
	// No other component may change what is above it, as Docker mounts it in
	// jobs' containers.
	CacheSocket = "/run/htc-ep-cache/pelican.sock"
)

// Federation is the federation whose objects the cache keeps.
func Federation() string {
	if f, ok := os.LookupEnv("HTC_EP_FEDERATION"); ok {
		return f
	}
	return "osg-htc.org"
}

// Network is the Docker network of a setting of HTC_EP_JOB_NETWORK.
type Network struct {
	Name, Driver, Bridge string
}

// Networks are the Docker networks for each setting of HTC_EP_JOB_NETWORK.
var Networks = map[string]Network{
	"none": {"none", "null", ""},
	"nat":  {"chtc-jobs", "bridge", "chtc-jobs0"},
	"vpn":  {"chtc-vpn", "htc-ccb-vpn", ""},
}

// Reason is a category of JobsBlockedBy and the text that explains it.
type Reason struct {
	Category, Text string
}

// blockedRank is how the categories of JobsBlockedBy rank when htc-zygote
// decides the machine's state: a problem first, then draining, then the
// lending hours, then the owner (owner, memory, disk and load).
var blockedRank = map[string]int{
	"fault": 0, "unseen": 0, "vpn": 0, "selftest": 0,
	"starting": 1, "draining": 1,
	"schedule": 2,
}

func rank(category string) int {
	if r, ok := blockedRank[category]; ok {
		return r
	}
	return 3
}

// FirstBlocked are the reasons of the rank that decides the machine's state.
func FirstBlocked(reasons []Reason) []Reason {
	if len(reasons) == 0 {
		return nil
	}
	top := rank(reasons[0].Category)
	for _, r := range reasons[1:] {
		top = min(top, rank(r.Category))
	}
	var out []Reason
	for _, r := range reasons {
		if rank(r.Category) == top {
			out = append(out, r)
		}
	}
	return out
}

// An image reference as Docker defines it, with no room for options or quoting.
const (
	imagePart = `[a-z0-9]+(?:(?:\.|__?|-+)[a-z0-9]+)*`
	imageHost = `[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)*`
)

// imageRef matches the whole of an image reference, with the groups host, path,
// tag and digest.
var imageRef = regexp.MustCompile(`^(?:(?P<host>` + imageHost + `(?::[0-9]{1,5})?)/)?(?P<path>` + imagePart + `(?:/` + imagePart + `)*)` +
	`(?::(?P<tag>[A-Za-z0-9_][A-Za-z0-9._-]{0,127}))?(?:@sha256:(?P<digest>[0-9a-f]{64}))?$`)

// ImageRef is an image reference, split.
type ImageRef struct {
	Host, Path, Tag, Digest string
}

// ParseImage splits an image reference, or reports that it is not one. As
// Docker reads a name, its first part is the registry if there is more than
// one part and the first has a dot or a colon, has upper case, or is
// localhost; such a part that is not a host's name is not a name of an image.
func ParseImage(image string) (ImageRef, bool) {
	m := imageRef.FindStringSubmatch(image)
	if m == nil {
		return ImageRef{}, false
	}
	g := func(name string) string { return m[imageRef.SubexpIndex(name)] }
	ref := ImageRef{Host: g("host"), Path: g("path"), Tag: g("tag"), Digest: g("digest")}
	if ref.Host != "" && !hostLike(ref.Host) {
		ref.Host, ref.Path = "", ref.Host+"/"+ref.Path
	}
	if first, _, more := strings.Cut(ref.Path, "/"); more && hostLike(first) {
		return ImageRef{}, false
	}
	return ref, true
}

// hostLike is whether Docker reads the first part of a name as a registry.
func hostLike(part string) bool {
	return strings.ContainsAny(part, ".:") || part == "localhost" || part != strings.ToLower(part)
}

// Registry is the host and port that an image comes from.
func Registry(image string) (string, int) {
	ref, _ := ParseImage(image)
	if ref.Host == "" {
		return "registry-1.docker.io", 443
	}
	name, port, _ := strings.Cut(ref.Host, ":")
	n := 443
	if port != "" {
		n, _ = strconv.Atoi(port)
	}
	return name, n
}

// Parts of the names of jobs' images on this machine that no image's own
// name has: a first part with both a dot and an underscore is neither a
// registry nor a part of a name on Docker Hub.
const (
	// byDigest comes before the name of an image named by its digest.
	byDigest = "by_digest.sha256"
	// hexHost holds, in hexadecimal, a registry that a name cannot keep as it
	// is: one with a port, or with upper case.
	hexHost = "registry_%x.hex"
)

var hexHostPattern = regexp.MustCompile(`^registry_((?:[0-9a-f]{2})+)\.hex$`)

// LocalName is the tag that a job's image has on this machine. Jobs' images
// are kept apart from the owner's, so that a job's "ubuntu:24.04" neither
// replaces nor removes the one the owner has. Different images have different
// names here, and ImageOf reads the image back from its name. An image named
// by its digest has a name that no tag gives.
func LocalName(image string) (string, error) {
	ref, ok := ParseImage(image)
	if !ok {
		return "", fmt.Errorf("%.200q is not the name of an image", image)
	}
	path := ref.Path
	if host := ref.Host; host != "" {
		if strings.Contains(host, ":") || host != strings.ToLower(host) {
			host = fmt.Sprintf(hexHost, host)
		}
		path = host + "/" + path
	}
	switch {
	case ref.Digest != "":
		return byDigest + "/" + path + ":sha256-" + ref.Digest, nil
	case ref.Tag == "":
		return path + ":latest", nil
	}
	return path + ":" + ref.Tag, nil
}

// ImageOf is the image whose LocalName is local, with its tag, and false if
// LocalName gives no image that name. An image named by a tag and a digest
// comes back without the tag.
func ImageOf(local string) (string, bool) {
	i := strings.LastIndex(local, ":")
	if i < 0 {
		return "", false
	}
	name, tag := local[:i], local[i+1:]
	digest, byDigestName := "", false
	if rest, ok := strings.CutPrefix(name, byDigest+"/"); ok {
		if digest, ok = strings.CutPrefix(tag, "sha256-"); !ok {
			return "", false
		}
		name, byDigestName = rest, true
	}
	if first, rest, ok := strings.Cut(name, "/"); ok {
		if m := hexHostPattern.FindStringSubmatch(first); m != nil {
			host, err := hex.DecodeString(m[1])
			if err != nil {
				return "", false
			}
			name = string(host) + "/" + rest
		}
	}
	image := name + ":" + tag
	if byDigestName {
		image = name + "@sha256:" + digest
	}
	if back, err := LocalName(image); err != nil || back != local {
		return "", false
	}
	return image, true
}

// Read is the text of a file, and false if it cannot be read.
func Read(path string) (string, bool) {
	b, err := os.ReadFile(path) //nolint:gosec // the programs read the files they name
	return string(b), err == nil
}

// GPUArgs are the options that give a job's container the GPU, if this
// container has one. Every job gets the NVIDIA driver's GPU. In WSL a job
// gets the GPU that Windows lends only if HTC_EP_SHARE_GPU shares it and
// HTCondor assigned it to the job, as other jobs share the machine.
func GPUArgs(assigned bool) []string {
	lent := assigned && WSLGPU() && GPUShared()
	if !exists("/dev/nvidiactl") && !lent {
		return nil
	}
	text, _ := Read(filepath.Join(Lib, "gpu-args"))
	return strings.Fields(text)
}

// WSLGPU is whether this container has the GPU that Windows lends to WSL.
// Docker adds /dev/dxg, and NVIDIA's libraries from /usr/lib/wsl, only for
// that GPU; htc-zygote asks for it only where Windows' NVIDIA driver is.
func WSLGPU() bool { return exists("/dev/dxg") }

// GPUShared is whether HTC_EP_SHARE_GPU was true when this container
// started; a change replaces the container.
func GPUShared() bool { return sharesGPU(SavedLimits()) }

func sharesGPU(limits map[string]string) bool { return strings.EqualFold(limits["SHARE_GPU"], "true") }

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// mostLog is the size at which a log that "logs" forwards is moved to
// NAME.old, as HTCondor's own logs are, and a new one begun.
const mostLog = 1 << 20

// Log adds a line to one of the logs that "logs" forwards. What cannot be
// written is dropped.
func Log(name, text string) { logTo(filepath.Join(Logs, name), text, mostLog) }

func logTo(path, text string, most int64) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644) //nolint:gosec // a log, which "logs" forwards
	if err != nil {
		return
	}
	if fi, err := f.Stat(); err == nil && fi.Size() >= most {
		f = rotate(path, f, fi)
	}
	_, _ = fmt.Fprintf(f, "%s %s\n", time.Now().Format("01/02/06 15:04:05"), strings.Join(strings.Fields(text), " "))
	_ = f.Close()
}

// rotate moves a log, open as f, to path.old, and begins a new one with the
// same owner and mode. It is the file to write to then: the new one, or f if
// the log could not be moved. Each process locks the log before it moves it,
// and one that finds that another has moved it by then writes to the new
// one. Closing f lets go of the lock.
func rotate(path string, f *os.File, was os.FileInfo) *os.File {
	lockFile(f)
	now, err := os.Stat(path)
	if err != nil {
		return f
	}
	if !os.SameFile(now, was) {
		g, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // a log, which "logs" forwards
		if err != nil {
			return f
		}
		_ = f.Close()
		return g
	}
	if os.Rename(path, path+".old") != nil {
		return f
	}
	g, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a log, which "logs" forwards
	if err != nil {
		return f
	}
	ownLike(g, was)
	_ = g.Chmod(was.Mode().Perm())
	_ = f.Close()
	return g
}

// Tail is the end of a file, at most most bytes of it; "" if it cannot be
// read.
func Tail(path string, most int64) string {
	f, err := os.Open(path) //nolint:gosec // the programs read the files they name
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return ""
	}
	start := max(0, fi.Size()-most)
	b := make([]byte, fi.Size()-start)
	n, _ := f.ReadAt(b, start)
	return string(b[:n])
}

var configLine = regexp.MustCompile(`(?m)^([A-Za-z_][A-Za-z0-9_.]*) = (.*)$`)

// Output runs a command and gives its standard output. The container's
// first process, which reaps every process left to it, replaces it with one
// that its reaper knows of, so that it does not reap the command first.
var Output = func(cmd *exec.Cmd) ([]byte, error) { return cmd.Output() }

// Config is HTCondor's configuration here, with names in upper case. The
// error says that it cannot be read, which is not the same as a knob that is
// not set: a knob that is not set is missing.
func Config() (map[string]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := Output(exec.CommandContext(ctx, "condor_config_val", "-dump", "-expanded"))
	if err != nil {
		return nil, fmt.Errorf("HTCondor's configuration cannot be read: condor_config_val: %w", err)
	}
	return parseConfig(string(out)), nil
}

func parseConfig(text string) map[string]string {
	found := map[string]string{}
	for _, m := range configLine.FindAllStringSubmatch(text, -1) {
		found[strings.ToUpper(m[1])] = strings.TrimSpace(m[2])
	}
	return found
}

// settingKnobs are the knobs the programs read, by the names they use.
var settingKnobs = [][2]string{
	{"JOB_NETWORK", "HTC_EP_JOB_NETWORK"},
	{"IMAGE", "HTC_EP_IMAGE"},
	{"DEFAULT_IMAGE", "DEFAULT_CONTAINER_IMAGE"},
	{"ALLOW_NETS", "HTC_EP_ALLOWED_NETWORKS"},
	{"OUTBOUND_CCB", "USE_OUTBOUND_CCB"},
	{"KILL_FREE_MB", "HTC_EP_KILL_FREE_MEMORY"},
	{"SHARE_GPU", "HTC_EP_SHARE_GPU"},
}

// Settings is what the programs take from the release's settings, by the
// names they use. What is not set is missing, and so is everything if the
// configuration cannot be read; LoadSettings tells the two apart.
func Settings() map[string]string {
	found, _ := LoadSettings()
	return found
}

// LoadSettings is Settings, and the error if the configuration cannot be
// read; the map is then empty.
func LoadSettings() (map[string]string, error) {
	found, err := Config()
	return settingsOf(found), err
}

func settingsOf(found map[string]string) map[string]string {
	out := map[string]string{}
	for _, k := range settingKnobs {
		if v, ok := found[k[1]]; ok {
			out[k[0]] = v
		}
	}
	if v, ok := out["DEFAULT_IMAGE"]; ok {
		out["DEFAULT_IMAGE"] = strings.TrimPrefix(strings.Trim(v, `"`), "docker://")
	}
	return out
}

// SaveLimits keeps in Limits what evict, which looks every second, and the
// docker wrapper take from the settings. If the settings cannot be read, what
// was kept before stays, and the error says why.
func SaveLimits() error {
	found, err := LoadSettings()
	if err != nil {
		return err
	}
	if _, ok := found["KILL_FREE_MB"]; !ok {
		fmt.Fprintln(os.Stderr, "ep: HTCondor's configuration gave no HTC_EP_KILL_FREE_MEMORY")
	}
	return saveLimits(Limits, found)
}

func saveLimits(path string, found map[string]string) error {
	var b strings.Builder
	for _, name := range []string{"KILL_FREE_MB", "SHARE_GPU"} {
		if v, ok := found[name]; ok {
			fmt.Fprintf(&b, "%s = %s\n", name, v)
		}
	}
	if err := os.WriteFile(path+".new", []byte(b.String()), 0o644); err != nil { //nolint:gosec // evict reads it
		return err
	}
	return os.Rename(path+".new", path)
}

var limitLine = regexp.MustCompile(`(?m)^([A-Z_]+) = (.*)$`)

// SavedLimits is what SaveLimits kept, by name; empty if nothing was kept.
func SavedLimits() map[string]string { return savedLimits(Limits) }

func savedLimits(path string) map[string]string {
	text, _ := Read(path)
	out := map[string]string{}
	for _, m := range limitLine.FindAllStringSubmatch(text, -1) {
		out[m[1]] = m[2]
	}
	return out
}

// Uptime is the seconds since the machine started: the clock that is the
// same in every container.
func Uptime() float64 {
	text, _ := Read("/proc/uptime")
	f := strings.Fields(text)
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return v
}

var timeLine = regexp.MustCompile(`(?m)^Time = ([0-9.]+)$`)

// Fresh is whether a report with a Time line is less than limit seconds old.
// The clock is the uptime.
func Fresh(text string, limit float64) bool { return freshAt(text, limit, Uptime()) }

func freshAt(text string, limit, now float64) bool {
	m := timeLine.FindStringSubmatch(text)
	if m == nil {
		return false
	}
	t, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return false
	}
	return 0 <= now-t && now-t < limit
}

var blockedLine = regexp.MustCompile(`(?m)^BlockedNets = "([0-9./,]+)"$`)

// BlockedNetworks are the networks the guard keeps jobs out of, and false if
// the guard is not at work. The guard checks its rules every 5 seconds, and
// at once when they or the routes change.
func BlockedNetworks() ([]netip.Prefix, bool) {
	report, _ := Read(Guard)
	return blockedIn(report, Uptime())
}

func blockedIn(report string, now float64) ([]netip.Prefix, bool) {
	if !freshAt(report, 15, now) {
		return nil, false
	}
	m := blockedLine.FindStringSubmatch(report)
	if m == nil {
		return nil, false
	}
	n, err := nets.Parse(m[1])
	if err != nil {
		return nil, false
	}
	return n, true
}

var gatewaysLine = regexp.MustCompile(`(?m)^Gateways = "([0-9.,]*)"$`)

// WayOut is whether jobs on the network nat may reach the internet, as the
// guard's report says: it names a gateway, and the networks it blocks leave
// some IPv4 addresses out. It is false if the guard is not at work, and while
// the machine has no way out, as when a VPN takes all its traffic, whether by
// its default route or by routes such as 0.0.0.0/1 and 128.0.0.0/1.
func WayOut() bool {
	report, _ := Read(Guard)
	return wayOutIn(report, Uptime())
}

func wayOutIn(report string, now float64) bool {
	blocked, ok := blockedIn(report, now)
	if !ok {
		return false
	}
	m := gatewaysLine.FindStringSubmatch(report)
	return m != nil && m[1] != "" && !coverIPv4(blocked)
}

var nameServersLine = regexp.MustCompile(`(?m)^NameServers = "([0-9.,]*)"$`)

// NameServer is whether jobs and the execution point may reach a name
// server, as the guard's report says: it names one. It is false if the guard
// is not at work.
func NameServer() bool {
	report, _ := Read(Guard)
	return nameServerIn(report, Uptime())
}

func nameServerIn(report string, now float64) bool {
	if _, ok := blockedIn(report, now); !ok {
		return false
	}
	m := nameServersLine.FindStringSubmatch(report)
	return m != nil && m[1] != ""
}

// coverIPv4 is whether networks cover every IPv4 address.
func coverIPv4(networks []netip.Prefix) bool {
	type span struct{ first, last uint64 }
	var spans []span
	for _, n := range networks {
		if !n.Addr().Is4() {
			continue
		}
		b := n.Masked().Addr().As4()
		first := uint64(b[0])<<24 | uint64(b[1])<<16 | uint64(b[2])<<8 | uint64(b[3])
		spans = append(spans, span{first, first + 1<<(32-n.Bits()) - 1})
	}
	slices.SortFunc(spans, func(a, b span) int { return cmp.Compare(a.first, b.first) })
	next := uint64(0) // the first address not yet covered
	for _, s := range spans {
		if s.first > next {
			return false
		}
		next = max(next, s.last+1)
	}
	return next > math.MaxUint32
}

// CacheRoom is the MB that the Pelican cache may use: its size, or half of
// what is free above what is reserved if that is less. What it has already
// counts as free, and it may keep it.
func CacheRoom(size, reserved, free, used int64) int64 {
	return max(0, min(size, max(used, (free+used-reserved)>>1)))
}

var (
	connectedLine = regexp.MustCompile(`(?m)^Connected = True$`)
	reachableLine = regexp.MustCompile(`(?m)^Reachable = True$`)
)

// VPNWaiting is what the VPN still waits for, or "" if it is ready or
// nothing here uses it. While the configuration cannot be read, it waits for
// that.
func VPNWaiting() string {
	setting, err := LoadSettings()
	if err != nil {
		return "the configuration cannot be read"
	}
	report, _ := Read(filepath.Join(Local, "vpn"))
	return vpnWaiting(setting, report, Uptime())
}

func vpnWaiting(setting map[string]string, report string, now float64) string {
	outbound := strings.EqualFold(setting["OUTBOUND_CCB"], "true")
	if setting["JOB_NETWORK"] != "vpn" && !outbound {
		return ""
	}
	if !freshAt(report, 15, now) {
		return "the VPN's broker or its Docker driver is not running"
	}
	if !connectedLine.MatchString(report) {
		return "the VPN's broker is not registered with the one at the other end"
	}
	// A daemon that started sooner would give an address at which nobody
	// reaches it.
	if outbound && !reachableLine.MatchString(report) {
		return "this machine is not registered with the pool's CCB"
	}
	return ""
}

// BlockedNetworksAt is BlockedNetworks with the guard's report at another
// path, as in a container that has a copy of it.
func BlockedNetworksAt(report string) ([]netip.Prefix, bool) {
	text, _ := Read(report)
	return blockedIn(text, Uptime())
}

// SplitLines are the lines of a text, without their ends.
func SplitLines(s string) []string {
	var out []string
	for line := range strings.Lines(s) {
		out = append(out, strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r"))
	}
	return out
}

// ParseInt reads a whole number in decimal, with white space around it.
func ParseInt(s string) (int64, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n, err == nil
}

// ParseFloat reads a number, with white space around it. A number too large
// is infinite.
func ParseFloat(s string) (float64, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f, err == nil || errors.Is(err, strconv.ErrRange)
}

// FormatFloat writes a number in the fewest digits that read as it again,
// with a point: in full from 0.0001 to below 1e16, else with an exponent;
// inf, -inf and nan as such.
func FormatFloat(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	if a := math.Abs(f); f == 0 || a >= 1e-4 && a < 1e16 {
		s := strconv.FormatFloat(f, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		return s
	}
	return strconv.FormatFloat(f, 'e', -1, 64)
}
