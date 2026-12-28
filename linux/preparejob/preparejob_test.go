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

package preparejob

import (
	"bytes"
	"encoding/binary"
	"errors"
	"maps"
	"net"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/internal/nets"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/linux/sifimage"
	"github.com/htcondor/htc-fleet/sif2oci"
)

var (
	own       = "ghcr.io/x/htc-ep@sha256:" + strings.Repeat("a", 64)
	settings  = map[string]string{"JOB_NETWORK": "nat", "IMAGE": own, "DEFAULT_IMAGE": "", "ALLOW_NETS": ""}
	dockerJob = []string{"JobUniverse = 5", "WantDocker = true", `DockerImage = "alpine:3.22"`}
	printed   = regexp.MustCompile(`^\w+ = ("[^"\\]*"|\w+)$`)
)

type run struct {
	address  string
	settings map[string]string
	blocked  string
	unready  bool
	failure  error // of the lookup
	noWayOut bool
	iwd      string
	objects  map[string]sifimage.Object
	free     func(dir string) (int64, bool) // nil: plenty
}

// hookOut is the hook's output for an ad, by name.
func hookOut(t *testing.T, lines []string, r run) map[string]string {
	t.Helper()
	if r.address == "" {
		r.address = "93.184.216.34"
	}
	if r.settings == nil {
		r.settings = settings
	}
	if r.blocked == "" {
		r.blocked = "26.7.8.0/24"
	}
	h := hook{
		settings: func() map[string]string { return r.settings },
		blocked: func() ([]netip.Prefix, bool) {
			if r.unready {
				return nil, false
			}
			n, err := nets.Parse(r.blocked)
			return n, err == nil
		},
		wayOut: func() bool { return !r.noWayOut },
		lookup: func(string, int) ([]netip.Addr, error) {
			if r.failure != nil || r.address == "none" {
				return nil, r.failure
			}
			return []netip.Addr{netip.MustParseAddr(r.address)}, nil
		},
		iwd: func() string { return r.iwd },
		object: func(path string) (sifimage.Object, bool) {
			o, ok := r.objects[path]
			return o, ok
		},
		free: r.free,
	}
	if h.free == nil {
		h.free = func(string) (int64, bool) { return 1 << 50, true }
	}
	if r.iwd == "" {
		h.iwd = func() string { return htcep.Execute + "/dir_1" }
		h.sandbox = sandboxes
	} else {
		h.sandbox = regexp.MustCompile("^" + regexp.QuoteMeta(r.iwd) + "$")
	}
	out, err := h.decide(parse(strings.Join(lines, "\n") + "\n"))
	if ref, ok := errors.AsType[refusal](err); ok {
		out = []attribute{{"HookStatusCode", strconv.Itoa(ref.code)}, {"HookStatusMessage", `"` + ref.why + `"`}}
	} else if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for _, a := range out {
		line := a.name + " = " + a.value
		if !printed.MatchString(line) {
			t.Errorf("printed %q", line)
		}
		found[a.name] = a.value
	}
	return found
}

func TestEveryJobGetsTheNetworkOfTheSetting(t *testing.T) {
	for setting, name := range map[string]string{"nat": "chtc-jobs", "none": "none", "vpn": "chtc-vpn"} {
		s := maps.Clone(settings)
		s["JOB_NETWORK"] = setting
		iwd := withSIF(t)
		for _, job := range [][]string{{"JobUniverse = 5"}, dockerJob, {"JobUniverse = 5", "WantSIF = true", `ContainerImage = "x.sif"`}} {
			out := hookOut(t, append(append([]string{}, job...), `DockerNetworkType = "host"`), run{settings: s, iwd: iwd})
			if out["DockerNetworkType"] != `"`+name+`"` || out["WantDocker"] != "True" {
				t.Errorf("%s %q: %q", setting, job, out)
			}
		}
	}
}

func TestWhatAJobCouldUseToReachOutIsCleared(t *testing.T) {
	out := hookOut(t, append(append([]string{}, dockerJob...), `MountUnderScratch = "/../../etc"`, `ContainerServiceNames = "web"`,
		`ToolDaemonCmd = "/bin/sh"`, `PreCmd = "/bin/sh"`, "DockerSendCredentials = true", `DockerPullPolicy = "always"`), run{})
	want := map[string]string{"MountUnderScratch": `""`, "ContainerServiceNames": `""`, "ToolDaemonCmd": "undefined", "PreCmd": "undefined",
		"PostCmd": "undefined", "DockerSendCredentials": "False", "DockerPullPolicy": `""`}
	for k, v := range want {
		if out[k] != v {
			t.Errorf("%s = %s", k, out[k])
		}
	}
}

func TestTheImage(t *testing.T) {
	for _, c := range []struct {
		lines []string
		want  string
	}{
		{[]string{"JobUniverse = 5"}, `"` + own + `"`},
		{dockerJob, `"alpine:3.22"`},
		{[]string{"JobUniverse = 5", "WantContainer = true", "WantDockerImage = true", `ContainerImage = "docker://quay.io/a/b:1"`}, `"quay.io/a/b:1"`},
	} {
		if got := hookOut(t, c.lines, run{})["DockerImage"]; got != c.want {
			t.Errorf("%q: %s", c.lines, got)
		}
	}
}

// withSIF is a job's directory with x.sif in it.
func withSIF(t *testing.T) string {
	t.Helper()
	iwd := t.TempDir()
	if err := os.WriteFile(iwd+"/x.sif", []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return iwd
}

// TestSIFImages: a .sif job becomes a Docker job whose image is named by
// the SHA-256 of its file, or by the object it names and the checksum the
// cache gives; its command stays its own.
func TestSIFImages(t *testing.T) {
	iwd := withSIF(t)
	hello := "5891b5b522d5df086d0ff0b110fbd9d21bb4fc7163af34d08286a2e846f6be03"
	job := []string{"JobUniverse = 5", "WantContainer = true", "WantSIF = true", `Cmd = "/bin/hostname"`, "TransferExecutable = false"}
	local, _ := sifimage.FileName("x.sif", hello)
	remote, _ := sifimage.URLName("/ospool/x.sif", "md5-"+strings.Repeat("0a1b2c3d", 4))
	objects := map[string]sifimage.Object{"/ospool/x.sif": {Path: "/ospool/x.sif", Size: 6, Checksum: "md5-" + strings.Repeat("0a1b2c3d", 4)}}
	for _, c := range []struct {
		image, want, code string
	}{
		{`"x.sif"`, local, ""},
		{`"osdf:///ospool/x.sif"`, local, ""},
		{`"osdf:///ospool/y/x.sif"`, local, ""},
		{`"osdf:///ospool/x.sif"`, remote, ""},
		{`"pelican://osg-htc.org/ospool/x.sif"`, remote, ""},
		{`"osdf:///ospool/gone.sif"`, "", "300"},
		{`"gone.sif"`, "", "1"},
		{`"pelican://elsewhere.org/ospool/x.sif"`, local, ""},
		{`"pelican://elsewhere.org/ospool/gone.sif"`, "", "1"},
		{`"link.sif"`, "", "1"},
		{`"dir.sif"`, "", "1"},
		{`strcat("x", ".sif")`, "", "1"},
	} {
		dir := iwd
		if c.want == remote {
			dir = t.TempDir()
		}
		_ = os.Symlink(iwd+"/x.sif", dir+"/link.sif")
		_ = os.Mkdir(dir+"/dir.sif", 0o700)
		out := hookOut(t, append(slices.Clone(job), "ContainerImage = "+c.image), run{iwd: dir, objects: objects})
		if out["HookStatusCode"] != c.code || c.want != "" && out["DockerImage"] != `"`+c.want+`"` {
			t.Errorf("%s: %q", c.image, out)
		}
		if c.code == "" && (out["WantSIF"] != "False" || out["Cmd"] != "" || out["TransferExecutable"] != "") {
			t.Errorf("%s: %q", c.image, out)
		}
	}
	// As condor_submit writes them: the file's name, and the URL apart.
	for _, c := range []struct {
		full, dir, want, code string
	}{
		{"osdf:///ospool/x.sif", iwd, local, ""},
		{"osdf:///ospool/x.sif", "", remote, ""},
		{"pelican://osg-htc.org/ospool/x.sif", "", remote, ""},
		{"osdf:///ospool/gone.sif", "", "", "300"},
		{"pelican://elsewhere.org/ospool/x.sif", "", "", "1"},
	} {
		dir := c.dir
		if dir == "" {
			dir = t.TempDir()
		}
		file := c.full[strings.LastIndexByte(c.full, '/')+1:]
		ad := append(slices.Clone(job), `ContainerImage = "`+file+`"`, `ContainerImageFullPath = "`+c.full+`"`, `ContainerImageSource = "osdf"`)
		out := hookOut(t, ad, run{iwd: dir, objects: objects})
		if out["HookStatusCode"] != c.code || c.want != "" && out["DockerImage"] != `"`+c.want+`"` {
			t.Errorf("%s: %q", c.full, out)
		}
	}
	name, _ := sifimage.FileName("x.sif", hello)
	if out := hookOut(t, []string{"JobUniverse = 5", "WantDocker = true", `DockerImage = "` + name + `"`}, run{}); out["HookStatusCode"] != "1" {
		t.Errorf("a registry image named as a converted one: %q", out)
	}
}

// sifFile is a .sif image as Apptainer lays one out, with the file system
// of sif2oci/squashfs/testdata/zstd.sqfs as its primary partition.
func sifFile(t *testing.T) []byte {
	t.Helper()
	fsys, err := os.ReadFile("../../sif2oci/squashfs/testdata/zstd.sqfs")
	if err != nil {
		t.Fatal(err)
	}
	const header, descriptor, at = 128, 585, 4096
	le := binary.LittleEndian
	b := make([]byte, at, at+len(fsys))
	copy(b[32:], "SIF_MAGIC\x00")
	le.PutUint64(b[88:], 1)      // descriptors
	le.PutUint64(b[96:], header) // where they are
	d := b[header : header+descriptor]
	le.PutUint32(d, 0x4004)  // a data partition
	d[4] = 1                 // in use
	le.PutUint64(d[17:], at) // where its data is
	le.PutUint64(d[25:], uint64(len(fsys)))
	le.PutUint32(d[201:], 1) // squashfs
	le.PutUint32(d[205:], 2) // the primary partition
	return append(b, fsys...)
}

// TestADiskTooFullToConvertSendsTheJobBack: a .sif job is sent back if the
// disk of its directory has less free than the conversion needs, at the
// least: for a file, twice its file system's data and a GiB; for an object
// that was not downloaded, its size more, with the object's size as the
// layer's. A disk that cannot be asked, or a file that is not an image, is
// left to the conversion.
func TestADiskTooFullToConvertSendsTheJobBack(t *testing.T) {
	data := sifFile(t)
	info, err := sif2oci.Inspect(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	fileNeed := sif2oci.Need(info.DataEnd)
	const size = 5 << 30
	objectNeed := size + sif2oci.Need(size)
	iwd := t.TempDir()
	if err := os.WriteFile(iwd+"/x.sif", data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(iwd+"/bad.sif", []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	objects := map[string]sifimage.Object{"/ospool/y.sif": {Path: "/ospool/y.sif", Size: size, Checksum: "md5-" + strings.Repeat("0a1b2c3d", 4)}}
	job := []string{"JobUniverse = 5", "WantSIF = true"}
	for _, c := range []struct {
		image string
		free  int64
		asked bool
		code  string
	}{
		{"x.sif", fileNeed - 1, true, "300"},
		{"x.sif", fileNeed, true, ""},
		{"x.sif", 0, false, ""},
		{"bad.sif", 0, true, ""},
		{"osdf:///ospool/y.sif", objectNeed - 1, true, "300"},
		{"osdf:///ospool/y.sif", objectNeed, true, ""},
		{"osdf:///ospool/y.sif", 0, false, ""},
	} {
		var dirs []string
		free := func(dir string) (int64, bool) {
			dirs = append(dirs, dir)
			return c.free, c.asked
		}
		out := hookOut(t, append(slices.Clone(job), `ContainerImage = "`+c.image+`"`), run{iwd: iwd, objects: objects, free: free})
		if out["HookStatusCode"] != c.code {
			t.Errorf("%s with %d free (%v): %q", c.image, c.free, c.asked, out)
		}
		if c.code != "" && out["HookStatusMessage"] != `"this machine's disk is too full to convert the .sif image"` {
			t.Errorf("%s: %q", c.image, out)
		}
		if c.code == "" && !strings.HasPrefix(out["DockerImage"], `"`+sifimage.Host+"/") {
			t.Errorf("%s: %q", c.image, out)
		}
		if c.image != "bad.sif" && !slices.Equal(dirs, []string{iwd}) {
			t.Errorf("%s: asked of %q", c.image, dirs)
		}
	}
}

func TestWhatIsNotTheNameOfAnImageIsRefused(t *testing.T) {
	for _, value := range []string{`"--privileged"`, `"-v/:/x"`, `"a b"`, `"a\"\nWantDocker = False"`, `"a\nb"`, `"a/B"`, `""`,
		`strcat("al","pine")`, "undefined", `"alpine" + "x"`, `"alpine:3.22" `, `"../x"`, `"a@sha256:12"`,
		`"htcondor.org/a_at_x/python:3.12"`, `"docker://HTCondor.org/a_at_x/a@sha256:` + strings.Repeat("b", 64) + `"`} {
		out := hookOut(t, []string{"JobUniverse = 5", "WantDocker = true", "DockerImage = " + value}, run{})
		if _, ok := out["DockerImage"]; out["HookStatusCode"] != "1" || ok {
			t.Errorf("%s: %q", value, out)
		}
	}
}

func TestFlagsThatAreExpressionsAreRefused(t *testing.T) {
	for _, flag := range []string{"WantDocker", "WantSIF", "WantContainer"} {
		if out := hookOut(t, []string{"JobUniverse = 5", flag + " = (1 == 1)"}, run{}); out["HookStatusCode"] != "1" {
			t.Errorf("%s: %q", flag, out)
		}
	}
}

func TestOnlyVanillaJobs(t *testing.T) {
	for _, universe := range []string{"JobUniverse = 10", "JobUniverse = 13", "JobUniverse = 4 + 1", "X = 1"} {
		if out := hookOut(t, []string{universe}, run{}); out["HookStatusCode"] != "1" {
			t.Errorf("%s: %q", universe, out)
		}
	}
}

func TestRegistriesNearTheOwnerAreRefused(t *testing.T) {
	for _, address := range []string{"192.168.1.5", "127.0.0.1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "::1",
		"fd00::1", "::ffff:10.0.0.1", "64:ff9b::c0a8:101", "64:ff9b::a00:1", "64:ff9b:1:c0a8:1:100::", "64:ff9b:1::5db8:d822",
		"::c0a8:101", "::5db8:d822", "64:ff9b:0:1::5db8:d822"} {
		if out := hookOut(t, dockerJob, run{address: address}); out["HookStatusCode"] != "1" ||
			!strings.Contains(out["HookStatusMessage"], "private or local") {
			t.Errorf("%s: %q", address, out)
		}
	}
	for _, address := range []string{"64:ff9b::5db8:d822", "64:ff9b:1:808:8:808:808:808", "2606:4700::1111"} {
		if out := hookOut(t, dockerJob, run{address: address}); out["HookStatusCode"] != "" {
			t.Errorf("%s: %q", address, out)
		}
	}
	allowed := maps.Clone(settings)
	allowed["ALLOW_NETS"] = "10.0.0.0/24"
	for _, address := range []string{"10.0.0.1", "64:ff9b::a00:1", "::ffff:10.0.0.1"} {
		if out := hookOut(t, dockerJob, run{address: address, settings: allowed}); out["HookStatusCode"] != "" {
			t.Errorf("allowed %s: %q", address, out)
		}
	}
}

func TestARegistryThatCannotBeLookedUpIsNotAllowed(t *testing.T) {
	for _, c := range []struct {
		r    run
		want string
	}{
		{run{failure: &net.DNSError{Err: "no such host", Name: "x", IsNotFound: true}}, "1"},
		{run{failure: &net.DNSError{Err: "i/o timeout", Name: "x", IsTimeout: true, IsTemporary: true}}, "300"},
		{run{failure: &net.DNSError{Err: "server misbehaving", Name: "x"}}, "300"},
		{run{failure: errors.New("no resolver")}, "300"},
		{run{address: "none"}, "300"},
	} {
		if out := hookOut(t, dockerJob, c.r); out["HookStatusCode"] != c.want {
			t.Errorf("%v: %q", c.r.failure, out)
		}
	}
}

func TestARegistryThatCannotBeLookedUpForLongHoldsTheJob(t *testing.T) {
	failing := run{failure: &net.DNSError{Err: "i/o timeout", Name: "x", IsTimeout: true, IsTemporary: true}}
	for _, c := range []struct {
		shadows, starts string
		want            string
	}{
		{"4", "0", "300"},
		{"5", "0", "1"},
		{"9", "3", "1"},
		{"7", "3", "300"}, // it has run, and been sent back only four times since
	} {
		lines := append(slices.Clone(dockerJob), "NumShadowStarts = "+c.shadows, "NumJobStarts = "+c.starts)
		out := hookOut(t, lines, failing)
		if out["HookStatusCode"] != c.want {
			t.Errorf("%s shadows, %s starts: %q", c.shadows, c.starts, out)
		}
	}
	lines := append(slices.Clone(dockerJob), "NumShadowStarts = 9")
	if out := hookOut(t, lines, run{address: "93.184.216.34"}); out["HookStatusCode"] != "" {
		t.Errorf("a registry that is found: %q", out)
	}
}

func TestARegistryThatTheFirewallBlocksSendsTheJobBack(t *testing.T) {
	// One in BLOCK_NETS, and one behind a VPN that takes all traffic
	// Each also through NAT64, and mapped into IPv6
	for _, r := range []run{{address: "26.7.8.9"}, {address: "93.184.216.34", blocked: "0.0.0.0/1,128.0.0.0/1"},
		{address: "64:ff9b::1a07:809"}, {address: "::ffff:26.7.8.9"},
		{address: "64:ff9b::5db8:d822", blocked: "0.0.0.0/1,128.0.0.0/1"}} {
		if out := hookOut(t, dockerJob, r); out["HookStatusCode"] != "300" ||
			out["HookStatusMessage"] != `"this machine's firewall blocks the container image's registry"` {
			t.Errorf("%s: %q", r.address, out)
		}
	}
}

func TestAMachineWithNoWayOutSendsTheJobBack(t *testing.T) {
	for _, job := range [][]string{dockerJob, {"JobUniverse = 5"}, {"JobUniverse = 5", "WantSIF = true"}} {
		if out := hookOut(t, job, run{noWayOut: true}); out["HookStatusCode"] != "300" {
			t.Errorf("%q: %q", job, out)
		}
	}
	// Jobs on another network do not leave through it.
	for _, network := range []string{"none", "vpn"} {
		s := maps.Clone(settings)
		s["JOB_NETWORK"] = network
		if out := hookOut(t, []string{"JobUniverse = 5"}, run{settings: s, noWayOut: true}); out["HookStatusCode"] != "" {
			t.Errorf("%s: %q", network, out)
		}
	}
}

func TestAMachineThatIsNotReadySendsTheJobBack(t *testing.T) {
	if out := hookOut(t, dockerJob, run{unready: true}); out["HookStatusCode"] != "300" {
		t.Errorf("%q", out)
	}
	if out := hookOut(t, dockerJob, run{settings: map[string]string{"ALLOW_NETS": ""}}); out["HookStatusCode"] != "300" {
		t.Errorf("%q", out)
	}
}

func TestWhereAnImageComesFrom(t *testing.T) {
	hub := "registry-1.docker.io:443"
	for image, want := range map[string]string{"alpine": hub, "a/b": hub, "nas/b": hub, "NAS/b": "NAS:443",
		"localhost/b": "localhost:443", "nas:80/b": "nas:80", "ghcr.io/b": "ghcr.io:443"} {
		host, port := htcep.Registry(image)
		if got := host + ":" + strconv.Itoa(port); got != want {
			t.Errorf("%s: %s", image, got)
		}
	}
}

func TestLinesEndAsTheStarterMayEndThem(t *testing.T) {
	ad := parse("JobUniverse = 5\r\nWantSIF = true\nWantDocker = x\n")
	if ad["jobuniverse"] != "5" || ad["wantsif"] != "true" || ad["wantdocker"] != "x" {
		t.Errorf("%q", ad)
	}
}

func TestInetAton(t *testing.T) {
	for in, want := range map[string]string{
		"127.1": "127.0.0.1", "10.1": "10.0.0.1", "0x7f000001": "127.0.0.1", "0177.0.0.1": "127.0.0.1",
		"10.0.0.1": "10.0.0.1", "1.2.3": "1.2.0.3", "4294967295": "255.255.255.255", "0x7f.1": "127.0.0.1",
		"registry.example.org": "", "256.1": "", "1.2.3.4.5": "", "4294967296": "", "08.1": "", "1..2": "", "": "",
		"1.2.65536": "", "0x": "",
	} {
		a, ok := inetAton(in)
		got := ""
		if ok {
			got = a.String()
		}
		if got != want {
			t.Errorf("inetAton(%q) = %q, want %q", in, got, want)
		}
	}
}
