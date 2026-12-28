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

package dockerwrap

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/linux/sifimage"
)

var (
	own      = "ghcr.io/x/htc-ep@sha256:" + strings.Repeat("a", 64)
	settings = map[string]string{"JOB_NETWORK": "nat", "IMAGE": own, "DEFAULT_IMAGE": "", "ALLOW_NETS": ""}
	sandbox  = htcep.Execute + "/dir_12"
	starter  = []string{"--cpu-shares=100", "--memory=200m", "--cap-drop=all", "--cap-add=SYS_PTRACE", "--security-opt",
		"no-new-privileges", "--init", "--name", "HTCJob4_0_slot1_1_PID12", "--label=org.htcondorproject=True",
		"--log-driver", "none", "-e", "A=--privileged", "-e", "NVIDIA_VISIBLE_DEVICES=all", "--volume",
		sandbox + ":" + sandbox, "--volume", sandbox + "/scratch:" + sandbox + "/scratch", "--device", "/dev/nvidiactl",
		"--workdir", sandbox + "/scratch", "--user", "1900000001:1900000001", "--group-add", "1900000001",
		"--network=chtc-jobs", "--hostname", "u-4.0-spark"}
	cgroupOnly = map[string]string{htcep.Local + "/cgroup-parent": "htc-jobs.slice\n"}
)

func reading(files map[string]string) func(string) (string, bool) {
	return func(path string) (string, bool) {
		text, ok := files[path]
		return text, ok
	}
}

// adReading reads a job's ad from files, as .job.ad in the job's directory.
func adReading(files map[string]string) func(context.Context, job) (string, bool) {
	return func(_ context.Context, j job) (string, bool) {
		text, ok := files[j.workdir+"/.job.ad"]
		return text, ok
	}
}

func testWrapper(setting map[string]string, files map[string]string) wrapper {
	if files == nil {
		files = cgroupOnly
	}
	return wrapper{setting: setting, read: reading(files), jobAd: adReading(files), exists: func(string) bool { return false },
		gpuShared: func() bool { return false }, cacheSocket: htcep.CacheSocket}
}

func with(args ...[]string) []string { return slices.Concat(args...) }

func create(t *testing.T, args []string, files map[string]string) []string {
	t.Helper()
	out, _, err := testWrapper(settings, files).createCommand(t.Context(), args)
	if err != nil {
		t.Fatalf("refused %q: %v", args, err)
	}
	return out
}

func refused(t *testing.T, args []string) string {
	t.Helper()
	out, _, err := testWrapper(settings, nil).createCommand(t.Context(), args)
	if err == nil {
		t.Fatalf("not refused %q: %q", args, out)
	}
	return err.Error()
}

func TestAJob(t *testing.T) {
	out := create(t, with(starter, []string{"alpine:3.22", "./run", "--network=host"}), nil)
	image := slices.Index(out, "chtc-job/alpine:3.22")
	if image < 0 || !slices.Equal(out[image+1:], []string{"./run", "--network=host"}) {
		t.Fatalf("command: %q", out)
	}
	options := out[:image]
	var some []string
	for _, o := range options {
		if strings.Contains(o, "network") || strings.Contains(o, "volume") || strings.Contains(o, "cap") || strings.Contains(o, "device") {
			some = append(some, o)
		}
	}
	if want := []string{"--cap-drop=ALL", "--network=chtc-jobs", "--volume=" + sandbox + ":" + sandbox}; !slices.Equal(some, want) {
		t.Errorf("options %q, not %q", some, want)
	}
	if !slices.Contains(options, "--cgroup-parent=htc-jobs.slice") || !slices.Contains(options, "--env=A=--privileged") {
		t.Errorf("options: %q", options)
	}
	for _, o := range options {
		if strings.Contains(o, "NVIDIA") || strings.Contains(o, "seccomp") {
			t.Errorf("option %q", o)
		}
	}
	for _, o := range options[2:] {
		if !strings.HasPrefix(o, "-") && o != "no-new-privileges" {
			t.Errorf("option %q", o)
		}
	}
}

func TestTheCacheIfThereIsOne(t *testing.T) {
	for _, o := range create(t, with(starter, []string{"alpine"}), nil) {
		if strings.Contains(strings.ToLower(o), "cache") {
			t.Errorf("option %q without a cache", o)
		}
	}
	d := t.TempDir()
	if err := os.WriteFile(d+"/pelican.sock", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w := testWrapper(settings, nil)
	w.cacheSocket, w.exists = d+"/pelican.sock", exists
	options, _, err := w.createCommand(t.Context(), with(starter, []string{"-e", "HTC_EP_PELICAN_CACHE=x", "alpine"}))
	if err != nil {
		t.Fatal(err)
	}
	var alone []string
	for _, o := range starter {
		alone = append(alone, strings.ReplaceAll(o, "--network=chtc-jobs", "--network=none"))
	}
	w.setting = map[string]string{"JOB_NETWORK": "none", "IMAGE": own}
	without, _, err := w.createCommand(t.Context(), append(alone, "alpine"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(options, "--mount=type=bind,source="+d+",target="+d+",readonly") {
		t.Errorf("no mount: %q", options)
	}
	var pelican []string
	for _, o := range options {
		if strings.Contains(o, "PELICAN") {
			pelican = append(pelican, o)
		}
	}
	if last := pelican[len(pelican)-1]; last != "--env=HTC_EP_PELICAN_CACHE=unix://"+d+"/pelican.sock,+" {
		t.Errorf("last: %q", last)
	}
	if !slices.Contains(without, "--network=none") {
		t.Errorf("network: %q", without)
	}
	for _, o := range without {
		if strings.Contains(strings.ToLower(o), "cache") || strings.Contains(o, "PELICAN") {
			t.Errorf("a job with no network has %q", o)
		}
	}
}

// TestEveryJobIsHeldAlike: the release's own image and a converted .sif
// image get the options every job gets: no profile of their own, no FUSE.
func TestEveryJobIsHeldAlike(t *testing.T) {
	files := map[string]string{htcep.Local + "/cgroup-parent": "x", "/proc/self/attr/apparmor/current": "htc-ep (enforce)\n"}
	sif, _ := sifimage.FileName("a.sif", strings.Repeat("c", 64))
	want := slices.DeleteFunc(create(t, with(starter, []string{"alpine"}), files), func(o string) bool { return !strings.HasPrefix(o, "-") })
	for _, image := range []string{own, sif} {
		got := slices.DeleteFunc(create(t, with(starter, []string{image, "x"}), files), func(o string) bool {
			return !strings.HasPrefix(o, "-") || strings.HasPrefix(o, "--env=HOME=") ||
				strings.HasPrefix(o, "--env=APPTAINER_") || strings.HasPrefix(o, "--env=SINGULARITY_")
		})
		if !slices.Equal(got, want) {
			t.Errorf("%s: %q, not %q", image, got, want)
		}
		for _, o := range got {
			if strings.Contains(o, "seccomp") || strings.Contains(o, "apparmor") || strings.Contains(o, "fuse") {
				t.Errorf("%s: %q", image, o)
			}
		}
	}
}

// TestSIFImages: a converted image is named on this machine as the job
// names it, gets the job's directory as HOME as Apptainer gave it, and is
// never downloaded.
func TestSIFImages(t *testing.T) {
	sum := strings.Repeat("c", 64)
	file, _ := sifimage.FileName("a.sif", sum)
	object, _ := sifimage.URLName("/ospool/a.sif", "md5-"+strings.Repeat("01020304", 4))
	w := testWrapper(settings, nil)
	for image, want := range map[string]string{
		file:                          "chtc-job/" + file,
		object:                        "chtc-job/" + object,
		sifimage.LocalName(sum):       "chtc-job/" + sifimage.LocalName(sum),
		"htcondor.org/u_at_x/" + file: "htcondor.org/u_at_x/" + file,
	} {
		if got, err := w.local(image); err != nil || got != want {
			t.Errorf("%s: %q %v", image, got, err)
		}
	}
	for _, bad := range []string{sifimage.Host + "/sif:latest", sifimage.Host + "/file/x:sha256-" + sum[:10], "HTC-EP.INVALID/sif"} {
		if got, err := w.local(bad); err == nil {
			t.Errorf("%s: %q", bad, got)
		}
	}
	out, j, err := w.createCommand(t.Context(), with(starter, []string{file, "./run"}))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(out, "--env=HOME="+sandbox+"/scratch") || !slices.Contains(out, "chtc-job/"+file) {
		t.Errorf("%q", out)
	}
	if j.image != file || j.sandbox != sandbox || j.workdir != sandbox+"/scratch" || j.uid != "1900000001" {
		t.Errorf("%+v", j)
	}
	out = create(t, with(starter, []string{"-e", "HOME=/elsewhere", file, "./run"}), nil)
	if slices.Contains(out, "--env=HOME="+sandbox+"/scratch") {
		t.Errorf("the job's own HOME was replaced: %q", out)
	}
	if slices.ContainsFunc(create(t, with(starter, []string{"alpine"}), nil), func(o string) bool { return strings.HasPrefix(o, "--env=HOME") }) {
		t.Error("a registry image's job got a HOME")
	}
	if code := w.pull(t.Context(), file); code != 0 {
		t.Errorf("pull: %d", code)
	}
}

// TestSIFEnvironment: Apptainer's variables name the image's file in the
// job's directory, for a file or an object; a registry image gets none.
func TestSIFEnvironment(t *testing.T) {
	file, _ := sifimage.FileName("a.sif", strings.Repeat("c", 64))
	object, _ := sifimage.URLName("/ospool/u/py.sif", "md5-"+strings.Repeat("01020304", 4))
	for image, name := range map[string]string{file: "a.sif", object: "py.sif"} {
		out := create(t, with(starter, []string{image, "./run"}), nil)
		for _, want := range []string{"--env=APPTAINER_CONTAINER=" + sandbox + "/scratch/" + name, "--env=APPTAINER_NAME=" + name,
			"--env=SINGULARITY_CONTAINER=" + sandbox + "/scratch/" + name, "--env=SINGULARITY_NAME=" + name} {
			if !slices.Contains(out, want) {
				t.Errorf("%s: no %s in %q", image, want, out)
			}
		}
	}
	if slices.ContainsFunc(create(t, with(starter, []string{"alpine"}), nil), func(o string) bool { return strings.Contains(o, "APPTAINER") }) {
		t.Error("a registry image's job got Apptainer's variables")
	}
}

// TestSIFEntrypointOverride: with docker_override_entrypoint, a converted
// image keeps its entrypoint, which runs Apptainer's action, and the
// executable comes first in the command, as with "apptainer exec"; a
// registry image's entrypoint is replaced.
func TestSIFEntrypointOverride(t *testing.T) {
	file, _ := sifimage.FileName("a.sif", strings.Repeat("c", 64))
	out := create(t, with(starter, []string{"--entrypoint", "/usr/bin/python3", file, "-c", "print(1)"}), nil)
	at := slices.Index(out, "chtc-job/"+file)
	if at < 0 || !slices.Equal(out[at+1:], []string{"/usr/bin/python3", "-c", "print(1)"}) ||
		slices.ContainsFunc(out, func(o string) bool { return strings.HasPrefix(o, "--entrypoint") }) {
		t.Errorf("%q", out)
	}
	out = create(t, with(starter, []string{"--entrypoint", "/usr/bin/python3", "alpine", "-c", "print(1)"}), nil)
	if !slices.Contains(out, "--entrypoint=/usr/bin/python3") || !slices.Equal(out[len(out)-3:], []string{"chtc-job/alpine:latest", "-c", "print(1)"}) {
		t.Errorf("%q", out)
	}
	// With container_target_dir, the executable is named there.
	files := map[string]string{htcep.Local + "/cgroup-parent": "x", sandbox + "/scratch/.job.ad": "ContainerTargetDir = \"/srv\"\n"}
	out = create(t, with(starter, []string{"--entrypoint", sandbox + "/scratch/run.sh", file, "a"}), files)
	if !slices.Equal(out[len(out)-2:], []string{"/srv/scratch/run.sh", "a"}) {
		t.Errorf("%q", out[len(out)-3:])
	}
}

func TestTheVPNIsTheOnlyNetworkAndResolver(t *testing.T) {
	var args []string
	for _, a := range starter {
		if strings.HasPrefix(a, "--network") {
			a = "--network=chtc-vpn"
		}
		args = append(args, a)
	}
	vpn := map[string]string{"JOB_NETWORK": "vpn", "IMAGE": own}
	for _, image := range []string{"alpine", own} {
		out, _, err := testWrapper(vpn, nil).createCommand(t.Context(), append(slices.Clone(args), image))
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, o := range out {
			if strings.HasPrefix(o, "--network") || strings.HasPrefix(o, "--dns") {
				got = append(got, o)
			}
		}
		if want := []string{"--network=chtc-vpn", "--dns=10.77.0.1"}; !slices.Equal(got, want) {
			t.Errorf("%s: %q", image, got)
		}
	}
}

func TestOptionsTheStarterDoesNotUseAreRefused(t *testing.T) {
	for _, extra := range [][]string{{"--privileged"}, {"-p", "80"}, {"--mount", "type=bind,source=/,target=/x"},
		{"--pid=host"}, {"--volumes-from=x"}, {"--init=false"}, {"-v", "/:/x"}} {
		if why := refused(t, with(starter, extra, []string{"alpine"})); !strings.Contains(why, "not allowed") {
			t.Errorf("%q: %s", extra, why)
		}
	}
}

func TestMountsOutsideTheSandboxAreRefused(t *testing.T) {
	for _, volume := range []string{"/:/host", sandbox + "/../../../../etc:/etc", sandbox + "/tmp:/tmp", sandbox + ":" + sandbox + ":z",
		htcep.Execute + "/dir_13:" + htcep.Execute + "/dir_13", htcep.Execute + ":" + htcep.Execute} {
		refused(t, with(starter, []string{"--volume", volume, "alpine"}))
	}
}

func TestOtherValuesAreRefused(t *testing.T) {
	for _, c := range [][2]string{{"--network=chtc-jobs", "--network=host"}, {"--network=chtc-jobs", "--init"},
		{"1900000001:1900000001", "0:0"}, {"1900000001:1900000001", "1000:1000"},
		{"HTCJob4_0_slot1_1_PID12", "spark-ep"}, {sandbox + "/scratch", "/etc"},
		{"--memory=200m", "--memory=0"}, {"--memory=200m", "--init"}} {
		var args []string
		for _, a := range starter {
			if a == c[0] {
				a = c[1]
			}
			args = append(args, a)
		}
		refused(t, append(args, "alpine"))
	}
}

func TestAnImageCannotBeAnOption(t *testing.T) {
	for _, image := range []string{"--privileged", "--volume=/:/x:rw", "a b", "ALPINE"} {
		refused(t, with(starter, []string{image, "x"}))
	}
}

func TestNamesOfImagesOnThisMachine(t *testing.T) {
	digest := strings.Repeat("b", 64)
	w := testWrapper(settings, nil)
	for _, c := range [][2]string{{"ubuntu", "chtc-job/ubuntu:latest"},
		{"Example.org:5000/a/b:1", "chtc-job/registry_4578616d706c652e6f72673a35303030.hex/a/b:1"},
		{"a/b:1@sha256:" + digest, "chtc-job/by_digest.sha256/a/b:sha256-" + digest}, {own, own},
		{"a/b:sha256-" + digest, "chtc-job/a/b:sha256-" + digest},
		{"htcondor.org/u_at_x/a/b@sha256:" + digest, "htcondor.org/u_at_x/by_digest.sha256/a/b:sha256-" + digest}} {
		if got, err := w.local(c[0]); err != nil || got != c[1] {
			t.Errorf("%s: %q, %v", c[0], got, err)
		}
	}
}

func TestTheStarterOnlyGivesAnImageTheUsersNameForIt(t *testing.T) {
	w := testWrapper(settings, nil)
	digest := strings.Repeat("b", 64)
	out, err := w.translate([]string{"tag", "a/b@sha256:" + digest, "htcondor.org/u_at_x/a/b@sha256:" + digest})
	if want := []string{"tag", "chtc-job/by_digest.sha256/a/b:sha256-" + digest,
		"htcondor.org/u_at_x/by_digest.sha256/a/b:sha256-" + digest}; err != nil || !slices.Equal(out, want) {
		t.Errorf("%q, %v", out, err)
	}
	for _, pair := range [][2]string{{"a/b:sha256-" + digest, "a/b@sha256:" + digest}, {"a:1", "b:1"}, {"a:1", "htcondor.org/u_at_x/b:1"},
		{"a:1", "htcondor.org/a:1"}, {"a:1", "htcondor.org//a:1"}, {"htcondor.org/u_at_x/a:1", "a:1"}} {
		if out, err := w.translate([]string{"tag", pair[0], pair[1]}); err == nil {
			t.Errorf("%q: %q", pair, out)
		}
	}
}

func TestAJobCannotNameAUsersNameForAnImage(t *testing.T) {
	digest := strings.Repeat("b", 64)
	for _, image := range []string{"htcondor.org/a_at_x/python:3.12", "htcondor.org/a_at_x/a/b@sha256:" + digest,
		"HTCondor.org/a_at_x/python:3.12"} {
		if why := refused(t, with(starter, []string{image})); !strings.Contains(why, "may not name") {
			t.Errorf("%s: %s", image, why)
		}
		if code := testWrapper(settings, nil).pull(context.Background(), image); code == 0 {
			t.Errorf("pulled %s", image)
		}
	}
	// The starter still looks the user's name up, tags and removes it.
	w := testWrapper(settings, nil)
	if out, err := w.translate([]string{"images", "-q", "htcondor.org/a_at_x/python:3.12"}); err != nil || out[2] != "htcondor.org/a_at_x/python:3.12" {
		t.Errorf("%q, %v", out, err)
	}
}

// TestAUsersTagOfAConvertedImageIsNotAJobsImage: the name HTCondor gives a
// converted image for a user is not one a job may run from.
func TestAUsersTagOfAConvertedImageIsNotAJobsImage(t *testing.T) {
	file, _ := sifimage.FileName("a.sif", strings.Repeat("c", 64))
	image := "htcondor.org/a_at_x/" + file
	if why := refused(t, with(starter, []string{image, "./run"})); !strings.Contains(why, "may not name") {
		t.Errorf("%s: %s", image, why)
	}
}

func TestRefusalsSayWhatWasAsked(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--privileged", "alpine"}, "docker create --privileged is not allowed"},
		{[]string{"--name"}, "docker create --name has no value"},
		{[]string{"--init"}, "docker create names no image"},
		{[]string{"alpine"}, "a job asked for network []"},
		{[]string{"--network=a", "--network", "b'c", "alpine"}, `a job asked for network ["a" "b'c"]`},
		{with(starter, []string{"--memory=1g", "alpine"}), `docker create --memory ["200m" "1g"] is not allowed`},
		{with(starter, []string{"--user", "1900000001:12", "alpine"}), `docker create --user ["1900000001:1900000001" "1900000001:12"] is not allowed`},
		{with(starter, []string{"--hostname", "a\nb", "alpine"}), `docker create --hostname ["u-4.0-spark" "a\nb"] is not allowed`},
		{with(starter, []string{"a b\xff"}), `"a b\xff" is not the name of an image`},
	} {
		if got := refused(t, c.args); got != c.want {
			t.Errorf("%q: %s, not %s", c.args, got, c.want)
		}
	}
}

func TestSlotUsers(t *testing.T) {
	for n, want := range map[string]bool{"1900000000": true, "0001900000000": true, "1899999999": false, "0": false,
		"99999999999999999999999": true, "999999999": false} {
		if slotUser(n) != want {
			t.Errorf("%s", n)
		}
	}
}

func gpuOptions(device bool) []string {
	w := testWrapper(settings, nil)
	w.exists = func(p string) bool { return device && p == "/dev/nvidiactl" }
	w.read = func(string) (string, bool) {
		return "--gpus all\n--env NVIDIA_DRIVER_CAPABILITIES=compute,utility\n", true
	}
	return w.confinement(false)
}

func TestAJobGetsTheGPUOfItsExecutionPoint(t *testing.T) {
	if !slices.Contains(gpuOptions(true), "--gpus") {
		t.Error("no GPU")
	}
}

func TestWithoutAGPUAJobAsksForNone(t *testing.T) {
	if slices.Contains(gpuOptions(false), "--gpus") {
		t.Error("a GPU")
	}
}

// wslCreate is the docker command for a job in WSL, where /dev/dxg is if dxg,
// and HTC_EP_SHARE_GPU is shared.
func wslCreate(t *testing.T, args []string, dxg, shared bool) []string {
	t.Helper()
	w := testWrapper(settings, map[string]string{htcep.Local + "/cgroup-parent": "htc-jobs.slice\n",
		htcep.Lib + "/gpu-args": "--gpus all\n--env NVIDIA_DRIVER_CAPABILITIES=compute,utility\n"})
	w.exists = func(p string) bool { return dxg && p == "/dev/dxg" }
	w.gpuShared = func() bool { return shared }
	out, _, err := w.createCommand(t.Context(), args)
	if err != nil {
		t.Fatalf("refused %q: %v", args, err)
	}
	return out
}

// In WSL, the GPU that Windows lends goes only to a job that HTCondor
// assigned it to, and only where the owner shares it.
func TestInWSLOnlyAJobWithTheGPUGetsIt(t *testing.T) {
	var without []string
	for i := 0; i < len(starter); i++ {
		if starter[i] == "--device" {
			i++
			continue
		}
		without = append(without, starter[i])
	}
	for _, c := range []struct {
		args        []string
		dxg, shared bool
		want        bool
	}{
		{starter, true, true, true},
		{without, true, true, false},
		{starter, true, false, false},
		{starter, false, true, false},
	} {
		got := wslCreate(t, with(c.args, []string{"alpine", "x"}), c.dxg, c.shared)
		if slices.Contains(got, "--gpus") != c.want {
			t.Errorf("dxg %v, shared %v, assigned %v: %q", c.dxg, c.shared, len(c.args) == len(starter), got)
		}
	}
}

// In WSL a converted .sif image's job gets the GPU as any other job does,
// where run-sif gave Apptainer --nv. The wrapper sets no LD_LIBRARY_PATH: the
// image's own, from its /.singularity.d/env, comes before the libraries that
// NVIDIA's hook adds from /usr/lib/wsl/lib, and a job's own stays. The
// conversion never gets the GPU.
func TestInWSLASIFJobWithTheGPUGetsIt(t *testing.T) {
	file, _ := sifimage.FileName("a.sif", strings.Repeat("c", 64))
	var without []string
	for i := 0; i < len(starter); i++ {
		if starter[i] == "--device" {
			i++
			continue
		}
		without = append(without, starter[i])
	}
	jobs := []string{"-e", "LD_LIBRARY_PATH=/opt/lib"}
	for _, c := range []struct {
		args []string
		want bool
	}{{starter, true}, {without, false}} {
		got := wslCreate(t, with(c.args, jobs, []string{file, "./run"}), true, true)
		if slices.Contains(got, "--gpus") != c.want || !slices.Contains(got, "chtc-job/"+file) {
			t.Errorf("assigned %v: %q", c.want, got)
		}
		var paths []string
		for _, o := range got {
			if strings.Contains(o, "LD_LIBRARY_PATH") {
				paths = append(paths, o)
			}
		}
		if !slices.Equal(paths, []string{"--env=LD_LIBRARY_PATH=/opt/lib"}) {
			t.Errorf("assigned %v: library paths %q", c.want, paths)
		}
	}
	w := testWrapper(settings, map[string]string{htcep.Local + "/cgroup-parent": "htc-jobs.slice\n",
		htcep.Lib + "/gpu-args": "--gpus all\n--env NVIDIA_DRIVER_CAPABILITIES=compute,utility\n"})
	w.gpuShared = func() bool { return true }
	for _, device := range []string{"/dev/dxg", "/dev/nvidiactl"} {
		w.exists = func(p string) bool { return p == device }
		if got := w.confinementWithoutGPU(); slices.Contains(got, "--gpus") {
			t.Errorf("%s: the conversion has the GPU: %q", device, got)
		}
	}
}

func TestHowAContainerEnded(t *testing.T) {
	s := state{StartedAt: "2026-12-16T17:53:31.5Z", FinishedAt: "2026-12-16T17:54:33.1Z", ExitCode: 3}
	oom, running, stopped := s, s, s
	oom.OOMKilled, running.Running = true, true
	stopped.StartedAt, stopped.Error = "0001-01-01T00:00:00Z", "no such file"
	for _, c := range []struct {
		s    state
		want string
	}{
		{s, "exit code 3 after 62 s"},
		{oom, "exit code 3 after 62 s, out of memory"},
		{running, "killed"},
		{stopped, "did not start: no such file"},
	} {
		if got, ok := result(c.s); !ok || got != c.want {
			t.Errorf("%v: %q", c.s, got)
		}
	}
	line, ok := describe("HTCJob27_0_slot1_1_PID244", `[{"Running": false, "StartedAt": "2026-12-16T17:53:31.5Z",
		"FinishedAt": "2026-12-16T17:54:33.1Z", "ExitCode": 3, "OOMKilled": false, "Error": ""}, "chtc-job/alpine:latest"]`)
	if want := "job 27.0 slot1_1: exit code 3 after 62 s; image chtc-job/alpine:latest"; !ok || line != want {
		t.Errorf("%q", line)
	}
}

// TestContainerTargetDir: a .sif job's container_target_dir, from the ad in
// its directory, puts the directory there as well, and the job starts there,
// with HOME, its command and its environment pointing there, as HTCondor's
// Singularity support gives it.
func TestContainerTargetDir(t *testing.T) {
	sum := strings.Repeat("c", 64)
	file, _ := sifimage.FileName("a.sif", sum)
	files := map[string]string{htcep.Local + "/cgroup-parent": "htc-jobs.slice\n",
		sandbox + "/scratch/.job.ad": "Cmd = \"run\"\ncontainertargetdir = \"/srv/job\"\nOwner = \"u\"\n"}
	env := []string{"-e", "_CONDOR_SCRATCH_DIR=" + sandbox + "/scratch", "-e", "PATH_LIST=/bin:" + sandbox + "/scratch/bin",
		"-e", "OTHER=" + sandbox + "2/x"}
	out := create(t, with(starter, env, []string{file, sandbox + "/scratch/run", sandbox + "/scratch/arg"}), files)
	for _, want := range []string{"--volume=" + sandbox + ":" + sandbox, "--volume=" + sandbox + ":/srv/job", "--workdir=/srv/job/scratch",
		"--env=HOME=/srv/job/scratch", "--env=_CONDOR_SCRATCH_DIR=/srv/job/scratch",
		"--env=_CONDOR_SCRATCH_DIR_OUTSIDE_CONTAINER=" + sandbox + "/scratch", "--env=PATH_LIST=/bin:/srv/job/scratch/bin",
		"--env=OTHER=" + sandbox + "2/x"} {
		if !slices.Contains(out, want) {
			t.Errorf("no %s in %q", want, out)
		}
	}
	if got := out[len(out)-2:]; !slices.Equal(got, []string{"/srv/job/scratch/run", sandbox + "/scratch/arg"}) {
		t.Errorf("command %q", got)
	}

	// A registry image's job, or a .sif job without one, keeps its directory where it is.
	registry := create(t, with(starter, []string{"alpine", "./run"}), files)
	plain := create(t, with(starter, []string{file, "./run"}), nil)
	for _, o := range append(registry, plain...) {
		if strings.Contains(o, "/srv/job") {
			t.Errorf("option %q", o)
		}
	}
	for _, value := range []string{`undefined`, `UNDEFINED`} {
		files[sandbox+"/scratch/.job.ad"] = "ContainerTargetDir = " + value + "\n"
		create(t, with(starter, []string{file, "./run"}), files)
	}

	for _, value := range []string{`"relative"`, `"/"`, `"/a/../etc"`, `"/a/./b"`, `"/proc"`, `"/sys/fs"`, `"/dev/shm"`,
		`"/a b"`, `"/a:b"`, `"/a,b"`, `strcat("/a", "b")`, `"` + sandbox + `"`, `"` + sandbox + `/scratch"`,
		`"` + htcep.Execute + `"`, `"/var"`, `"` + filepath.Dir(htcep.CacheSocket) + `"`, `"/` + strings.Repeat("a", 300) + `"`} {
		files[sandbox+"/scratch/.job.ad"] = "ContainerTargetDir = " + value + "\n"
		w := testWrapper(settings, files)
		if out, _, err := w.createCommand(t.Context(), with(starter, []string{file, "./run"})); err == nil {
			t.Errorf("%s: not refused: %q", value, out)
		}
	}
}

// TestReadJobAd: the job's ad, which only the job's user can read, is read
// by sif-image as that user, in a small container that has the job's
// directory alone, read-only; an ad that is not a regular file of at most maxJobAd bytes is not read.
func TestReadJobAd(t *testing.T) {
	f := newFake(t)
	j := f.j
	j.workdir = filepath.Join(j.sandbox, "scratch")
	if err := os.Mkdir(j.workdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(j.workdir+"/.job.ad", []byte("A = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	w := conversionWrapper("")
	if text, ok := w.readJobAd(t.Context(), j); !ok || text != "A = 1\n" {
		t.Errorf("%q %v", text, ok)
	}
	runs := f.runs()
	if len(runs) != 1 {
		t.Fatalf("runs %q", runs)
	}
	for _, want := range []string{"--network=none ", "--user=1900000001:1900000001 ", fmt.Sprintf("--memory=%d ", inspectMemory),
		"--volume=" + j.workdir + ":" + j.workdir + ":ro ", "--workdir=" + j.workdir + " ", "--read -- .job.ad "} {
		if !strings.Contains(runs[0]+" ", want) {
			t.Errorf("no %q in %q", want, runs[0])
		}
	}
	if strings.Contains(runs[0], "--volume="+j.sandbox+":") {
		t.Errorf("the container has the sandbox: %q", runs[0])
	}
	for name, mk := range map[string]func(string) error{
		"link": func(p string) error { return os.Symlink("elsewhere", p) },
		"dir":  func(p string) error { return os.Mkdir(p, 0o700) },
		"fifo": func(p string) error { return syscall.Mkfifo(p, 0o600) },
		"big":  func(p string) error { return os.WriteFile(p, make([]byte, maxJobAd+1), 0o600) },
		"gone": func(string) error { return nil },
	} {
		_ = os.RemoveAll(j.workdir + "/.job.ad")
		if err := mk(j.workdir + "/.job.ad"); err != nil {
			t.Fatal(err)
		}
		if _, ok := w.readJobAd(t.Context(), j); ok {
			t.Errorf("%s was read", name)
		}
	}
}
