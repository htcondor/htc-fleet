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

package releases

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PelicanPlatform/classad/classad"
)

var testImages = []string{
	"ghcr.io/x/htc-ep@sha256:" + strings.Repeat("a", 64),
	"ghcr.io/x/htc-ep@sha256:" + strings.Repeat("b", 64),
}

type m = map[string]any

// variants are the four releases of Linux from an image, before chtc-wsl-nogpu.
var variants = []string{"chtc-spark", "chtc-spark-vpn", "chtc-wsl", "chtc-wsl-vpn"}

// vpn is whether variant is one of the VPN's.
func vpn(variant string) bool { return strings.HasSuffix(variant, "-vpn") }

// options are the options of a variant, for the release's own sources.
func options(image, variant string) Options {
	return Options{Image: image, Version: "1.2", Epoch: 3, Variant: variant, Source: "../release", Files: "../files"}
}

// write writes the release of a variant and reads its release.json.
func write(t *testing.T, image, variant string) (string, m) {
	t.Helper()
	r, err := Build(options(image, variant))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Validate(); err != nil {
		t.Fatalf("%v: %v", variant, err)
	}
	out := filepath.Join(t.TempDir(), "r")
	if err := r.Write(out); err != nil {
		t.Fatal(err)
	}
	var rel m
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(out, "release.json"))), &rel); err != nil {
		t.Fatal(err)
	}
	return out, rel
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path) //nolint:gosec // the test's own files
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func list(v any) []any { l, _ := v.([]any); return l }          //nolint:errcheck // not a list is empty
func obj(v any) m      { o, _ := v.(map[string]any); return o } //nolint:errcheck // not an object is nil

func components(rel m) []m {
	var out []m
	for _, c := range list(rel["components"]) {
		out = append(out, obj(c))
	}
	return out
}

func component(rel m, name string) m {
	for _, c := range components(rel) {
		if c["name"] == name {
			return c
		}
	}
	return nil
}

// having are the names of the components, in order, for which f holds.
func having(rel m, f func(c m) bool) []string {
	out := []string{}
	for _, c := range components(rel) {
		if f(c) {
			out = append(out, c["name"].(string)) //nolint:forcetypeassert // names are strings
		}
	}
	return out
}

func strs(v any) []string {
	out := []string{}
	for _, x := range list(v) {
		out = append(out, fmt.Sprint(x))
	}
	return out
}

func truth(v any) bool {
	switch v := v.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case float64:
		return v != 0
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	}
	return true
}

func eq(t *testing.T, got, want any, what ...any) {
	t.Helper()
	g, _ := json.Marshal(got)  //nolint:errcheck // test values
	w, _ := json.Marshal(want) //nolint:errcheck // test values
	if string(g) != string(w) {
		t.Errorf("%v: got %s, want %s", fmt.Sprint(what...), g, w)
	}
}

func TestNothingIsLeftToFillIn(t *testing.T) {
	for _, variant := range variants {
		out, rel := write(t, testImages[0], variant)
		eq(t, []any{rel["version"], rel["epoch"]}, []any{"1.2", 3}, variant)
		// The ep has the host layer.
		eq(t, rel["min_zygote"], "v0.1.1-rc.18", variant)
		images := map[any]bool{}
		for _, c := range components(rel) {
			images[c["image"]] = true
		}
		eq(t, slices.Collect(maps.Keys(images)), []string{testImages[0]}, variant)
		entries, err := os.ReadDir(out)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			text := readFile(t, filepath.Join(out, e.Name()))
			if regexp.MustCompile(`@[A-Z]+@`).MatchString(text) {
				t.Errorf("%v %s: a placeholder is left", variant, e.Name())
			}
			for _, name := range regexp.MustCompile(`\{\{(\w+)\}\}`).FindAllStringSubmatch(text, -1) {
				if _, ok := obj(rel["variables"])[name[1]]; !ok {
					t.Errorf("%v %s: {{%s}} is not a variable", variant, e.Name(), name[1])
				}
			}
		}
	}
}

func TestWhatEachComponentMayDo(t *testing.T) {
	for _, variant := range variants[:2] {
		_, rel := write(t, testImages[0], variant)
		eq(t, having(rel, func(c m) bool { return truth(c["docker_socket"]) }), []string{}, variant)
		eq(t, having(rel, func(c m) bool { return truth(c["docker_jobs"]) }), []string{"ep"}, variant)
		eq(t, having(rel, func(c m) bool { return truth(c["token_file"]) }), []string{"ep"}, variant)
		eq(t, having(rel, func(c m) bool { return truth(c["host_pid"]) }), []string{"watch"}, variant)
		netAdmin := []string{"guard"}
		if vpn(variant) {
			netAdmin = []string{"guard", "vpn"}
		}
		eq(t, having(rel, func(c m) bool { return slices.Contains(strs(c["cap_add"]), "NET_ADMIN") }), netAdmin, variant)
		ep := component(rel, "ep")
		if !slices.Contains(strs(ep["after"]), "guard") {
			t.Errorf("%v: ep does not wait for the guard", variant)
		}
		eq(t, having(rel, func(c m) bool { return truth(c["report"]) }), []string{"ep"}, variant)
		eq(t, ep["report"], []string{"/usr/local/lib/htc-ep/ep", "report"}, variant)
	}
}

func TestTheVPNReleaseHasNoOtherNetworkForJobs(t *testing.T) {
	_, rel := write(t, testImages[0], "chtc-spark-vpn")
	vars := obj(rel["variables"])
	eq(t, obj(vars["HTC_EP_JOB_NETWORK"])["enum"], []string{"vpn", "none"})
	if _, ok := obj(vars["CCB_OUTBOUND_NEXT_HOP"])["default"]; ok {
		t.Error("CCB_OUTBOUND_NEXT_HOP has a default")
	}
	var networks []any
	for _, n := range list(rel["networks"]) {
		networks = append(networks, obj(n)["name"])
	}
	eq(t, networks, []string{"htc-ep", "chtc-vpn"})
	jobs := obj(component(rel, "ep")["docker_jobs"])
	eq(t, []any{jobs["networks"], jobs["dns"]}, []any{[]string{"none", "chtc-vpn"}, []string{"10.77.0.1"}})
}

// wrapperHas reports whether the docker wrapper's source has text.
func wrapperHas(t *testing.T, text string) bool {
	t.Helper()
	sources, _ := filepath.Glob("../dockerwrap/*.go") //nolint:errcheck // a fixed pattern
	for _, s := range sources {
		if strings.HasSuffix(s, "_test.go") {
			continue
		}
		if data, err := os.ReadFile(s); err == nil && strings.Contains(string(data), text) { //nolint:gosec // the repository's own files
			return true
		}
	}
	return false
}

// TestWhatJobsContainersMayHave: what the docker wrapper asks for, and no more.
func TestWhatJobsContainersMayHave(t *testing.T) {
	gpuArgs := strings.Fields(readFile(t, "../files/gpu-args"))
	for _, variant := range variants {
		_, rel := write(t, testImages[0], variant)
		ep := component(rel, "ep")
		jobs := obj(ep["docker_jobs"])
		for _, text := range []string{`"` + ep["job_label"].(string) + `"`, strconv.Itoa(int(jobs["min_uid"].(float64))), `"chtc-job/"`, `"htcondor.org/"`} { //nolint:forcetypeassert // as the release has them
			if !wrapperHas(t, text) {
				t.Errorf("%v: the docker wrapper does not have %s", variant, text)
			}
		}
		eq(t, jobs["images"], []string{"chtc-job/", "htcondor.org/"}, variant)
		sources := map[string]bool{}
		for _, mount := range list(ep["mounts"]) {
			if mo := obj(mount); mo["type"] == "bind" {
				sources[mo["source"].(string)] = truth(mo["read_only"]) //nolint:forcetypeassert // sources are strings
			}
		}
		binds := map[string]bool{}
		for _, b := range list(jobs["binds"]) {
			binds[obj(b)["path"].(string)] = truth(obj(b)["writable"]) //nolint:forcetypeassert // paths are strings
		}
		eq(t, binds, map[string]bool{"/var/lib/htc-ep/execute": true, "/run/htc-ep-cache": false}, variant)
		if sources["/var/lib/htc-ep/execute"] {
			t.Errorf("%v: the jobs' directory is read-only", variant)
		}
		if _, ok := sources["/run/htc-ep"]; !ok {
			t.Errorf("%v: ep has no /run/htc-ep", variant)
		}
		if !sources["/run/htc-ep-cache"] {
			t.Errorf("%v: the cache's directory is writable", variant)
		}
		for _, k := range []string{"devices", "apparmor", "seccomp"} {
			if _, ok := jobs[k]; ok {
				t.Errorf("%v: jobs have %s", variant, k)
			}
		}
		if !truth(jobs["gpus"]) || !truth(ep["gpus"]) {
			t.Errorf("%v: no GPUs", variant)
		}
		eq(t, jobs["env"], []string{gpuArgs[slices.Index(gpuArgs, "--env")+1]}, variant)
	}
}

func TestOnlyTheVPNReleasesGuardReachesABroker(t *testing.T) {
	for _, c := range []struct {
		variant  string
		template string
	}{{"chtc-spark", "@guard.network"}, {"chtc-spark-vpn", "@guard.vpn.network"}} {
		out, rel := write(t, testImages[0], c.variant)
		var templates []any
		for _, f := range list(component(rel, "guard")["files"]) {
			templates = append(templates, obj(f)["template"])
		}
		eq(t, templates, []string{c.template}, c.variant)
		lines := strings.Split(strings.TrimSuffix(readFile(t, filepath.Join(out, c.template[1:])), "\n"), "\n")
		for _, line := range strings.Split(strings.TrimSuffix(readFile(t, "../release/guard.network"), "\n"), "\n") {
			if !slices.Contains(lines, line) {
				t.Errorf("%v: the VPN's has what the other has: %s", c.variant, line)
			}
		}
		if slices.Contains(lines, "BROKER={{CCB_OUTBOUND_NEXT_HOP}}") != vpn(c.variant) {
			t.Errorf("%v: BROKER", c.variant)
		}
	}
}

func TestTheWSLReleases(t *testing.T) {
	for _, name := range []string{"chtc-wsl", "chtc-wsl-vpn"} {
		_, rel := write(t, testImages[0], name)
		eq(t, rel["name"], name)
		eq(t, having(rel, func(c m) bool { return truth(c["gpus"]) }), []string{"ep"}, name)
		share := obj(obj(rel["variables"])["HTC_EP_SHARE_GPU"])
		if share["type"] != "bool" || share["default"] != "false" || share["reload"] != nil {
			t.Errorf("%v: HTC_EP_SHARE_GPU %v: the startd counts GPUs only as it starts", name, share)
		}
		for _, part := range []string{"guard", "watch"} {
			var windows []any
			for _, mount := range list(component(rel, part)["mounts"]) {
				if obj(mount)["source"] == "/run/htc-wsl" {
					windows = append(windows, mount)
				}
			}
			eq(t, windows, []m{{"type": "bind", "source": "/run/htc-wsl", "target": "/run/htc-wsl", "read_only": true}}, part)
		}
		var network any
		for _, f := range list(component(rel, "guard")["files"]) {
			if obj(f)["path"] == "network" {
				network = obj(f)["template"]
				break
			}
		}
		want := "@guard.network"
		if vpn(name) {
			want = "@guard.vpn.network"
		}
		eq(t, network, want, name)
		eq(t, rel["host"], "wsl")
		var paths []string
		for _, f := range list(component(rel, "ep")["files"]) {
			paths = append(paths, obj(f)["path"].(string)) //nolint:forcetypeassert // paths are strings
		}
		last := []string{"condor.d/51-machine.conf", "condor.d/60-memory.conf", "condor.d/80-wsl.conf"}
		if vpn(name) {
			last = append(last, "condor.d/85-outbound.conf")
		}
		last = append(last, "condor.d/90-release.conf", "condor.d/91-users.conf")
		eq(t, paths[len(paths)-len(last):], last, name)
	}
	_, spark := write(t, testImages[0], "chtc-spark")
	if spark["host"] != nil {
		t.Error("chtc-spark has a host")
	}
	if _, ok := obj(spark["variables"])["HTC_EP_SHARE_GPU"]; ok {
		t.Error("chtc-spark has HTC_EP_SHARE_GPU")
	}
}

// The Spark's policy is untouched; a PC runs jobs without the GPU too, and
// jobs with it only as owner-probe allows.
func TestTheWSLReleasesGPU(t *testing.T) {
	out, _ := write(t, testImages[0], "chtc-wsl")
	text := readFile(t, filepath.Join(out, "ep.wsl.conf"))
	for _, want := range []string{
		"if ! $(HTC_EP_SHARE_GPU)\n    STARTD_DETECT_GPUS = false\nelif $(HTC_EP_GPU_BROKEN:false)\n    STARTD_DETECT_GPUS = false\nendif\n",
		"\nWantsThisMachine = (TARGET.is_resumable ?: False)\n",
		"\nSTART = ($(START)) && ((TARGET.RequestGPUs ?: 0) == 0 || GpuJobsMayStart =?= True)\n",
		"\nPREEMPT = ($(PREEMPT)) || ((MY.GPUs ?: 0) > 0 && GpuJobsMustLeave =!= False)\n",
		// A drain does not keep a job with the GPU beside the owner.
		"\nMaxJobRetirementTime = ifThenElse((MY.GPUs ?: 0) > 0 && GpuJobsMustLeave =!= False, 0, $(MaxJobRetirementTime))\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("ep.wsl.conf has no %q", want)
		}
	}
	if !strings.Contains(readFile(t, "../release/ep.policy.conf"), "((TARGET.RequestGPUs ?: 0) > 0 || (MY.TotalGPUs ?: 0) == 0))") {
		t.Error("the Spark's policy changed")
	}
}

// TestTheWSLReleasesMemory: the settings as HTCondor works them out, in
// machines of several sizes.
func TestTheWSLReleasesMemory(t *testing.T) {
	out, rel := write(t, testImages[0], "chtc-wsl")
	_, spark := write(t, testImages[0], "chtc-spark")
	names := []string{"RESERVED_MEMORY", "StartFreeMemory", "EvictFreeMemory", "HurryFreeMemory", "KillFreeMemory"}
	number := func(v any) int {
		n, err := strconv.Atoi(fmt.Sprint(v))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, name := range append(slices.Clone(names), "RESERVED_DISK") {
		ours, theirs := obj(obj(rel["variables"])[name]), obj(obj(spark["variables"])[name])
		if number(ours["default"]) >= number(theirs["default"]) {
			t.Errorf("%s: %v is not less than %v", name, ours["default"], theirs["default"])
		}
		if number(ours["default"]) < number(ours["min"]) {
			t.Errorf("%s: %v is less than its least, %v", name, ours["default"], ours["min"])
		}
	}
	lines := map[string]string{}
	memoryPart, _, _ := strings.Cut(readFile(t, filepath.Join(out, "ep.wsl.conf")), "\n\n")
	for _, line := range strings.Split(memoryPart, "\n") {
		if line[0] != '#' {
			name, value, _ := strings.Cut(line, " = ")
			lines[name] = value
		}
	}
	eq(t, slices.Sorted(maps.Keys(lines)), slices.Sorted(slices.Values(names)))
	allMillion := map[string]int{}
	for _, n := range names {
		allMillion[n] = 1_000_000
	}
	for _, c := range []struct {
		memory int
		values map[string]int
		want   []int64
	}{
		{4096, nil, []int64{1536, 1024, 256, 170, 128}},
		{8192, nil, []int64{1536, 2048, 512, 341, 256}},
		{16384, nil, []int64{2048, 4096, 1024, 682, 512}},
		{65536, nil, []int64{4096, 8192, 1024, 768, 512}},
		{65536, allMillion, []int64{8192, 16384, 4096, 2730, 2048}},
		{8192, map[string]int{"RESERVED_MEMORY": 1024, "EvictFreeMemory": 512}, []int64{1024, 2048, 512, 341, 256}},
	} {
		var got []int64
		for _, name := range names {
			value, ok := c.values[name]
			if !ok {
				value = number(obj(obj(rel["variables"])[name])["default"])
			}
			text := strings.NewReplacer("$("+name+")", strconv.Itoa(value), "$(DETECTED_MEMORY)", strconv.Itoa(c.memory)).Replace(lines[name])
			if !regexp.MustCompile(`^[0-9a-z(){}, /]+$`).MatchString(text) {
				t.Fatalf("%s: %s", name, text)
			}
			expr, err := classad.ParseExpr(text)
			if err != nil {
				t.Fatalf("%s: %v", text, err)
			}
			n, err := expr.Eval(nil).IntValue()
			if err != nil {
				t.Fatalf("%s: %v", text, err)
			}
			got = append(got, n)
		}
		eq(t, got, c.want, c.memory)
		if !slices.IsSortedFunc(got[2:], func(a, b int64) int { return int(b - a) }) {
			t.Errorf("%d: %v is not in descending order", c.memory, got[2:])
		}
		if got[2] >= got[0] {
			t.Errorf("%d: %v", c.memory, got)
		}
	}
}

// TestTheMemoryCaps: a machine with less memory than the defaults assume gets
// settings that its memory allows; a DGX Spark keeps the defaults. ep.wsl.conf,
// later, bounds them more.
func TestTheMemoryCaps(t *testing.T) {
	out, rel := write(t, testImages[0], "chtc-spark")
	names := []string{"RESERVED_MEMORY", "StartFreeMemory", "EvictFreeMemory", "HurryFreeMemory", "KillFreeMemory"}
	var paths []string
	for _, f := range list(component(rel, "ep")["files"]) {
		paths = append(paths, obj(f)["path"].(string)) //nolint:forcetypeassert // paths are strings
	}
	if i := slices.Index(paths, "condor.d/60-memory.conf"); i < 0 || paths[i-1] != "condor.d/51-machine.conf" {
		t.Fatalf("the caps do not follow the machine's settings: %v", paths)
	}
	lines := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(readFile(t, filepath.Join(out, "ep.memory.conf"))), "\n") {
		if line[0] != '#' {
			name, value, _ := strings.Cut(line, " = ")
			lines[name] = value
		}
	}
	eq(t, slices.Sorted(maps.Keys(lines)), slices.Sorted(slices.Values(names)))
	defaults := map[string]int{}
	for _, name := range names {
		n, err := strconv.Atoi(fmt.Sprint(obj(obj(rel["variables"])[name])["default"]))
		if err != nil {
			t.Fatal(err)
		}
		defaults[name] = n
	}
	for _, c := range []struct {
		memory int
		values map[string]int
		want   []int64
	}{
		{124480, nil, []int64{24576, 32768, 16384, 10240, 6144}},
		{122476, nil, []int64{24576, 32768, 16384, 10240, 6144}},
		{65536, nil, []int64{16384, 21845, 10922, 8192, 5461}},
		{15852, nil, []int64{3963, 5284, 2642, 1981, 1321}},
		{4096, nil, []int64{1536, 1365, 682, 512, 341}},
		{15852, map[string]int{"RESERVED_MEMORY": 2048, "KillFreeMemory": 512}, []int64{2048, 5284, 2642, 1981, 512}},
	} {
		var got []int64
		for _, name := range names {
			value, ok := c.values[name]
			if !ok {
				value = defaults[name]
			}
			text := strings.NewReplacer("$("+name+")", strconv.Itoa(value), "$(DETECTED_MEMORY)", strconv.Itoa(c.memory)).Replace(lines[name])
			expr, err := classad.ParseExpr(text)
			if err != nil {
				t.Fatalf("%s: %v", text, err)
			}
			n, err := expr.Eval(nil).IntValue()
			if err != nil {
				t.Fatalf("%s: %v", text, err)
			}
			got = append(got, n)
		}
		eq(t, got, c.want, c.memory)
		if got[0] >= int64(c.memory) {
			t.Errorf("%d: the startd would have no memory to offer: %v", c.memory, got)
		}
		if !slices.IsSortedFunc(got[1:], func(a, b int64) int { return int(b - a) }) {
			t.Errorf("%d: %v is not in descending order", c.memory, got[1:])
		}
	}
}

func TestTheCache(t *testing.T) {
	for _, variant := range variants {
		out, rel := write(t, testImages[0], variant)
		cache := component(rel, "cache")
		if vpn(variant) {
			// Through the exit, as the jobs: the network that the vpn component drives,
			// whose gateway answers its names.
			var network m
			for _, n := range list(rel["networks"]) {
				if obj(n)["name"] == cache["network"] {
					network = obj(n)
				}
			}
			eq(t, []any{network["driver"], network["after"]}, []any{"htc-ccb-vpn", "vpn"}, variant)
			eq(t, []any{cache["dns"], cache["after"]}, []any{[]any{network["gateway"]}, []string{"guard", "vpn"}}, variant)
			names := having(rel, func(m) bool { return true })
			eq(t, names[len(names)-2:], []string{"ep", "cache"}, "listed after ep, whose broker its network needs")
		} else {
			eq(t, []any{cache["network"], cache["after"]}, []any{"htc-ep", []string{"guard"}}, variant)
			if _, ok := cache["dns"]; ok {
				t.Errorf("%v: the cache has dns", variant)
			}
		}
		withDNS := []string{}
		if vpn(variant) {
			withDNS = []string{"cache"}
		}
		eq(t, having(rel, func(c m) bool { _, ok := c["dns"]; return ok }), withDNS, variant)
		for _, k := range []string{"cap_add", "devices", "host_pid", "gpus", "docker_socket", "docker_jobs", "token_file"} {
			if _, ok := cache[k]; ok {
				t.Errorf("%v: the cache has %s", variant, k)
			}
		}
		var writable, readOnly []any
		for _, mount := range list(cache["mounts"]) {
			mo := obj(mount)
			if mo["type"] == "bind" && !truth(mo["read_only"]) {
				writable = append(writable, mo["source"])
			}
			if truth(mo["read_only"]) {
				readOnly = append(readOnly, mo["source"])
			}
		}
		eq(t, writable, []string{"/run/htc-ep-cache"}, variant)
		eq(t, readOnly, []string{"/run/htc-ep/firewall"}, "only the guard's report")
		for _, part := range components(rel) {
			var targets []string
			for _, mount := range list(part["mounts"]) {
				targets = append(targets, obj(mount)["target"].(string)) //nolint:forcetypeassert // targets are strings
			}
			for _, mount := range list(part["mounts"]) {
				mo := obj(mount)
				for _, target := range targets {
					if truth(mo["read_only"]) && strings.HasPrefix(target, mo["target"].(string)+"/") { //nolint:forcetypeassert // targets are strings
						t.Errorf("%s: Docker cannot make %s in %s, which is read-only", part["name"], target, mo["target"])
					}
				}
			}
		}
		eq(t, having(rel, func(c m) bool { return slices.Contains(strs(c["after"]), "cache") }), []string{}, "nothing waits for it")
		eq(t, having(rel, func(c m) bool {
			return slices.ContainsFunc(list(c["mounts"]), func(mount any) bool { return obj(mount)["type"] == "volume" })
		}), []string{"cache"}, variant)
		size := obj(obj(rel["variables"])["HTC_EP_PELICAN_CACHE_SIZE"])
		eq(t, []any{size["type"], size["default"], size["min"]}, []any{"int", "0", 0}, variant)
		eq(t, readFile(t, filepath.Join(out, "cache.conf")), "SIZE={{HTC_EP_PELICAN_CACHE_SIZE}}\nRESERVED_DISK={{RESERVED_DISK}}\n", variant)
	}
}

func TestHTCondorsConnectionsUseTheTunnelOnlyWhenTold(t *testing.T) {
	if _, rel := write(t, testImages[0], "chtc-spark"); obj(rel["variables"])["USE_OUTBOUND_CCB"] != nil {
		t.Error("chtc-spark has USE_OUTBOUND_CCB")
	}
	out, rel := write(t, testImages[0], "chtc-spark-vpn")
	variable := obj(obj(rel["variables"])["USE_OUTBOUND_CCB"])
	_, reload := variable["reload"]
	eq(t, []any{variable["type"], variable["default"], reload}, []any{"bool", "false", false})
	if !slices.Contains(strings.Split(readFile(t, filepath.Join(out, "guard.vpn.network")), "\n"), "OUTBOUND_CCB={{USE_OUTBOUND_CCB}}") {
		t.Error("the guard does not hear of USE_OUTBOUND_CCB")
	}
}

func TestADrainEndsBeforeTheEPIsStopped(t *testing.T) {
	_, rel := write(t, testImages[0], "chtc-spark")
	limit := int(component(rel, "ep")["drain_limit_seconds"].(float64)) //nolint:forcetypeassert // a number
	retirement := obj(obj(rel["variables"])["DrainRetirement"])
	eq(t, []any{retirement["default"], retirement["max"], retirement["reload"]}, []any{strconv.Itoa(limit - 120), limit - 120, true})
	policy := readFile(t, "../release/ep.policy.conf")
	if regexp.MustCompile(`(?m)^DrainRetirement\s*=`).MatchString(policy) {
		t.Error("the policy sets DrainRetirement")
	}
	if !strings.Contains(policy, "$(DrainRetirement)") {
		t.Error("the policy does not use DrainRetirement")
	}
}

// policyExprs are the settings of ep.policy.conf, with the macros it sets
// and DrainRetirement put in, as the startd reads them.
func policyExprs(t *testing.T) func(name string) *classad.Expr {
	t.Helper()
	text := regexp.MustCompile(`\\\n\s*`).ReplaceAllString(readFile(t, "../release/ep.policy.conf"), " ")
	settings := map[string]string{"DrainRetirement": "3600"}
	for _, line := range strings.Split(text, "\n") {
		if name, value, ok := strings.Cut(line, " = "); ok && !strings.HasPrefix(line, "#") {
			settings[name] = value
		}
	}
	macro := regexp.MustCompile(`\$\(([A-Za-z_]+)\)`)
	var expand func(name string, depth int) string
	expand = func(name string, depth int) string {
		value, ok := settings[name]
		if !ok || depth > 10 {
			t.Fatalf("the policy sets no %s", name)
		}
		return macro.ReplaceAllStringFunc(value, func(m string) string {
			return "(" + expand(macro.FindStringSubmatch(m)[1], depth+1) + ")"
		})
	}
	return func(name string) *classad.Expr {
		text := expand(name, 0)
		expr, err := classad.ParseExpr(text)
		if err != nil {
			t.Fatalf("%s: %v", text, err)
		}
		return expr
	}
}

func parseAd(t *testing.T, text string) *classad.ClassAd {
	t.Helper()
	a, err := classad.Parse(text)
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return a
}

func TestSIFJobsAndAFullDisk(t *testing.T) {
	room := policyExprs(t)("SIFRoom")
	if !strings.Contains(readFile(t, "../release/ep.release.conf"), "$(SIFRoom)") {
		t.Error("START leaves out the disk")
	}
	sif, other := "[WantSIF = true]", "[]"
	for _, c := range []struct {
		machine, job string
		room         bool
	}{
		{"[]", sif, true},
		{"[SIFDiskFull = false]", sif, true},
		{"[SIFDiskFull = true]", sif, false},
		{"[SIFDiskFull = true]", other, true},
		{"[SIFDiskFull = true]", "[WantSIF = false]", true},
	} {
		b, err := parseAd(t, c.machine).EvaluateExprWithTarget(room, parseAd(t, c.job)).BoolValue()
		if err != nil {
			t.Fatal(err)
		}
		eq(t, b, c.room, c.machine, c.job)
	}
}

// TestLeavingJobsAreKilledAtOnce: a job whose GlobalJobId is in LeavingJobs
// is evicted and killed at once, with no time to retire or vacate, whether
// or not the machine has a fault; a running job evicted over a fault may
// vacate, and retire while the machine drains. Only the whole GlobalJobId
// matches.
func TestLeavingJobsAreKilledAtOnce(t *testing.T) {
	policy := policyExprs(t)
	exprs := map[string]*classad.Expr{}
	for _, name := range []string{"PREEMPT", "WANT_VACATE", "KILL", "MaxJobRetirementTime"} {
		exprs[name] = policy(name)
	}
	const id = "ap1.example.org#4.0#1766340000"
	now := time.Now().Unix()
	job := parseAd(t, `[GlobalJobId = "`+id+`"; JobUniverse = 5]`)
	type want struct {
		preempt, vacate, kill bool
		retire                bool
	}
	for _, c := range []struct {
		name    string
		machine string
		want    want
	}{
		{"running", ``, want{false, true, false, false}},
		{"running, with a fault", `JobsMustLeave = true`, want{true, true, false, false}},
		{"running, draining", `Draining = true`, want{false, true, false, true}},
		{"running, the owner back", `JobsMustLeave = true; JobsMustDie = true`, want{true, false, true, false}},
		{"leaving", `LeavingJobs = "ap2#1.0#1 ` + id + `"`, want{true, false, true, false}},
		{"leaving, with a fault", `JobsMustLeave = true; LeavingJobs = "` + id + `"`, want{true, false, true, false}},
		{"leaving, draining", `Draining = true; LeavingJobs = "` + id + `"`, want{true, false, true, false}},
		{"others leaving", `LeavingJobs = "ap1.example.org#4.0#17663400001 xap1.example.org#4.0#1766340000 ap1.example.org#4.0#176634000 ` +
			`ap1.example.org#4.0#1766340000x ap1.example.org#4.00#1766340000"`, want{false, true, false, false}},
		{"nobody leaving", `LeavingJobs = ""`, want{false, true, false, false}},
	} {
		machine := fmt.Sprintf(`[GlobalJobId = "%s"; JobsMustLeave = false; JobsMustDie = false; JobsDecidedAt = %d; `+
			`LastDrainStartTime = %d; JobStart = %d; %s]`, id, now, now-60, now-30, c.machine)
		ad := parseAd(t, strings.Replace(machine, "; ]", "]", 1))
		boolOf := func(name string) bool {
			b, err := ad.EvaluateExprWithTarget(exprs[name], job).BoolValue()
			if err != nil {
				t.Fatalf("%s: %s: %v", c.name, name, err)
			}
			return b
		}
		retirement, err := ad.EvaluateExprWithTarget(exprs["MaxJobRetirementTime"], job).IntValue()
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := (want{boolOf("PREEMPT"), boolOf("WANT_VACATE"), boolOf("KILL"), retirement > 0}); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
	// A slot without a job is not leaving.
	ad := parseAd(t, fmt.Sprintf(`[JobsMustLeave = false; JobsMustDie = false; JobsDecidedAt = %d; LeavingJobs = "%s"]`, now, id))
	if b, err := ad.EvaluateExprWithTarget(exprs["KILL"], job).BoolValue(); err != nil || b {
		t.Errorf("KILL is %v, %v", b, err)
	}
}

func TestTheSettingsAreHTCondorConfiguration(t *testing.T) {
	for _, variant := range variants[:2] {
		out, rel := write(t, testImages[0], variant)
		eq(t, rel["format"], 2)
		vars := obj(rel["variables"])
		eq(t, vars["StartIdleTime"], m{
			"type": "int", "description": "Time without the owner before a job may start",
			"min": 60, "max": 86400, "reload": true, "default": "900"}, variant)
		eq(t, obj(vars["START"])["type"], "expr")
		eq(t, obj(vars["HTC_EP_DEFAULT_IMAGE"])["default"], "docker://"+testImages[0])
		if _, ok := vars["DEFAULT_CONTAINER_IMAGE"]; ok {
			t.Error("DEFAULT_CONTAINER_IMAGE is a variable")
		}
		ep := component(rel, "ep")
		var paths, outbound []string
		var files []m
		for _, f := range list(ep["files"]) {
			p := obj(f)["path"].(string) //nolint:forcetypeassert // paths are strings
			paths = append(paths, p)
			if strings.Contains(p, "outbound") {
				outbound = append(outbound, p)
			} else {
				files = append(files, obj(f))
			}
		}
		// After the last layer come the memory caps, then the VPN's file in its release,
		// then the release's own, then the allowed users, which every platform reads last.
		wantOutbound := []string(nil)
		beforeRelease := "condor.d/60-memory.conf"
		if vpn(variant) {
			wantOutbound = []string{"condor.d/85-outbound.conf"}
			beforeRelease = "condor.d/85-outbound.conf"
		}
		eq(t, outbound, wantOutbound, variant)
		eq(t, paths[len(paths)-3:], []string{beforeRelease, "condor.d/90-release.conf", "condor.d/91-users.conf"}, variant)
		// The machine's identifier comes after the common file, which makes it STARTD_NAME, and
		// a new one replaces the container.
		eq(t, paths[:3], []string{"condor.d/05-common.conf", "condor.d/10-machine.conf", "condor.d/15-host.conf"}, variant)
		eq(t, []any{files[2]["layer"], truth(files[2]["reload"])}, []any{"host", false}, variant)
		if !regexp.MustCompile(`(?m)^STARTD_NAME = \$\(FLEET_HOST_ID\)$`).MatchString(readFile(t, filepath.Join(out, "ep.common.conf"))) {
			t.Errorf("%v: ep.common.conf does not name the startd after the machine's identifier", variant)
		}
		var lastPaths []any
		var lastLayers []any
		for _, f := range files[len(files)-8:] {
			lastPaths = append(lastPaths, f["path"])
			lastLayers = append(lastLayers, []any{f["layer"], truth(f["reload"])})
		}
		eq(t, lastPaths, []string{"condor.d/30-defaults.conf", "condor.d/40-profile.conf", "condor.d/41-profile.conf",
			"condor.d/50-machine.conf", "condor.d/51-machine.conf", "condor.d/60-memory.conf", "condor.d/90-release.conf", "condor.d/91-users.conf"}, variant)
		eq(t, lastLayers, []any{[]any{"defaults", false}, []any{"profile", false}, []any{"profile", true},
			[]any{"machine", false}, []any{"machine", true}, []any{nil, false}, []any{nil, false}, []any{nil, false}}, variant)
		// What reloaded in place before reloads still; the rest replaces the container.
		var reloading []string
		for name, v := range vars {
			if truth(obj(v)["reload"]) {
				reloading = append(reloading, name)
			}
		}
		slices.Sort(reloading)
		eq(t, reloading, []string{"DrainRetirement", "EvictFreeMemory", "HTC_EP_ALLOWED_NETWORKS", "HTC_EP_ALLOWED_USERS", "HTC_EP_BLOCKED_NETWORKS",
			"HTC_EP_LENDING_HOURS", "HurryFreeMemory", "KillFreeMemory", "START", "StartFreeMemory", "StartIdleTime"}, variant)
		// The lending hours reach owner-probe as one value, every hour by default.
		hours := obj(vars["HTC_EP_LENDING_HOURS"])
		eq(t, []any{hours["type"], hours["default"]}, []any{"string", ""})
		if !regexp.MustCompile(`(?m)^STARTD_CRON_OWNER_ENV = ".* LENDING_HOURS='\$\(HTC_EP_LENDING_HOURS\)'"$`).MatchString(readFile(t, filepath.Join(out, "ep.machine.conf"))) {
			t.Error("owner-probe does not hear of the lending hours")
		}
		// Only the guard's and the cache's files, which are not HTCondor's, have values filled in.
		entries, err := os.ReadDir(out)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if !slices.Contains([]string{"guard.network", "guard.vpn.network", "cache.conf"}, e.Name()) &&
				strings.Contains(readFile(t, filepath.Join(out, e.Name())), "{{") {
				t.Errorf("%v: %s has {{", variant, e.Name())
			}
		}
	}
}

func TestTheMacRelease(t *testing.T) {
	out, rel := write(t, "", "chtc-mac")
	eq(t, []any{rel["name"], rel["platform"], rel["format"]}, []any{"chtc-mac", "darwin/arm64", 2})
	eq(t, []any{rel["version"], rel["epoch"]}, []any{"1.2", 3})
	eq(t, rel["min_zygote"], "v0.1.1-rc.18")
	if _, ok := rel["networks"]; ok {
		t.Error("chtc-mac has networks")
	}
	eq(t, having(rel, func(m) bool { return true }), []string{"guard", "condor"})
	eq(t, having(rel, func(c m) bool { return c["kind"] != "process" }), []string{})
	eq(t, having(rel, func(c m) bool { _, ok := c["image"]; return ok }), []string{})
	eq(t, component(rel, "condor")["after"], []string{"guard"})
	eq(t, component(rel, "condor")["token_file"], "/private/var/htc-mac/tokens.d/pool")
	// The machine's identifier, which 00-common.conf makes STARTD_NAME, is written beside
	// pool.conf; a new one restarts HTCondor.
	var hostFiles []any
	for _, f := range component(rel, "condor")["files"].([]any) { //nolint:forcetypeassert // a list
		if f := obj(f); f["layer"] == "host" {
			hostFiles = append(hostFiles, []any{f["path"], truth(f["reload"])})
		}
	}
	eq(t, hostFiles, []any{[]any{"host.conf", false}})
	vars := obj(rel["variables"])
	eq(t, slices.Sorted(maps.Keys(vars)), []string{"AllowedJobs", "CCB_OUTBOUND_NEXT_HOP", "CONDOR_HOST", "HTC_EP_ALLOWED_USERS", "USE_OUTBOUND_CCB"})
	eq(t, obj(vars["AllowedJobs"])["type"], "expr")
	for name, v := range vars {
		if !truth(obj(v)["reload"]) {
			t.Errorf("%s does not reload", name)
		}
	}
	eq(t, []any{obj(vars["USE_OUTBOUND_CCB"])["type"], obj(vars["USE_OUTBOUND_CCB"])["default"]}, []any{"bool", "false"})
	hop := obj(vars["CCB_OUTBOUND_NEXT_HOP"])
	eq(t, []any{hop["type"], hop["default"]}, []any{"string", ""})
	pattern := regexp.MustCompile(`^(?:` + hop["pattern"].(string) + `)$`) //nolint:forcetypeassert // a string
	for value, ok := range map[string]bool{"": true, "wss://ccb.example.org/ccb/tunnel": true, "ws://ccb.example.org/ccb/tunnel": false, "wss://": false} {
		if pattern.MatchString(value) != ok {
			t.Errorf("%q: %t", value, !ok)
		}
	}
	users := obj(vars["HTC_EP_ALLOWED_USERS"])
	eq(t, []any{users["type"], users["default"]}, []any{"string", ""})
	usersPattern := regexp.MustCompile(`^(?:` + users["pattern"].(string) + `)$`) //nolint:forcetypeassert // a string
	for value, ok := range map[string]bool{"": true, "alice@example.edu": true, "alice@example.edu, bob@example.edu": true, "a@x b@y": true,
		"alice": false, "*": false, "alice@example.edu,": false, `a@x") || (true`: false, "$(LAB)@x": false} {
		if usersPattern.MatchString(value) != ok {
			t.Errorf("HTC_EP_ALLOWED_USERS %q: %t", value, !ok)
		}
	}
	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	eq(t, names, []string{"mac.pool.conf", "release.json"})
	eq(t, readFile(t, filepath.Join(out, "mac.pool.conf")), "COLLECTOR_HOST = {{CONDOR_HOST}}\nAllowedJobs = {{AllowedJobs}}\n"+
		"HTC_EP_ALLOWED_USERS = {{HTC_EP_ALLOWED_USERS}}\nUSE_OUTBOUND_CCB = {{USE_OUTBOUND_CCB}}\nCCB_OUTBOUND_NEXT_HOP = {{CCB_OUTBOUND_NEXT_HOP}}\n")
	diff := showDiff(t, "none", out)
	if !strings.Contains(diff, "| Image | none | none |") {
		t.Errorf("the difference:\n%s", diff)
	}
}

func TestIntSettings(t *testing.T) {
	for text, want := range map[string]int64{"15": 15, "15 * $(MINUTE)": 900, "2 * $(hour) + 1": 7201, "(1 + 2) * 3": 9, "-4": -4, "1 - 2 - 3": -4} {
		got, err := Integer(text)
		if err != nil || got != want {
			t.Errorf("%q: %v, %v", text, got, err)
		}
	}
	for _, text := range []string{"1.5", "x", "2 ** 8", "1 / 2", "(1 + 2", "1 2", "1_000", "0x10", "",
		"4294967296 * 4294967296", "9223372036854775807 + 1", "-9223372036854775807 - 2", "-(-9223372036854775807 - 1)", "9223372036854775808"} {
		if got, err := Integer(text); err == nil {
			t.Errorf("%q: %v", text, got)
		}
	}
}

func TestBadArguments(t *testing.T) {
	for _, c := range []struct{ image, version string }{{"ghcr.io/x/y:1", "1"}, {testImages[0] + " ", "1"}, {testImages[0], `a"b`}, {"", "1"}} {
		o := options(c.image, "chtc-spark")
		o.Version, o.Epoch = c.version, 1
		if _, err := Build(o); err == nil {
			t.Errorf("%+v", c)
		}
	}
}

// showDiff is the difference between the releases at two paths.
func showDiff(t *testing.T, oldPath, newPath string) string {
	t.Helper()
	old, err := Load(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	newer, err := Load(newPath)
	if err != nil {
		t.Fatal(err)
	}
	text, err := Diff(old, newer)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

func TestTheDifference(t *testing.T) {
	old, rel := write(t, testImages[0], "chtc-spark")
	newDir, _ := write(t, testImages[1], "chtc-spark")
	f, err := os.OpenFile(filepath.Join(newDir, "ep.policy.conf"), os.O_APPEND|os.O_WRONLY, 0) //nolint:gosec // the test's own file
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("EXTRA = 1\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	for _, c := range components(rel) {
		holders := []struct {
			holder m
			key    string
		}{{c, "apparmor"}, {obj(c["docker_jobs"]), "seccomp"}}
		for _, file := range list(c["files"]) {
			holders = append(holders, struct {
				holder m
				key    string
			}{obj(file), "template"})
		}
		for _, h := range holders {
			if name, ok := strings.CutPrefix(fmt.Sprint(h.holder[h.key]), "@"); ok && h.holder != nil {
				h.holder[h.key] = readFile(t, filepath.Join(old, name))
			}
		}
	}
	// The oldest htc-zygote that runs it is signed beside it.
	requirements, err := json.Marshal(m{"format": 1, "release": "sha256:" + strings.Repeat("0", 64), "min_zygote": rel["min_zygote"]})
	if err != nil {
		t.Fatal(err)
	}
	delete(rel, "min_zygote")
	payload, err := json.Marshal(rel)
	if err != nil {
		t.Fatal(err)
	}
	signed := filepath.Join(t.TempDir(), "signed")
	envelope, err := json.Marshal(m{"key_id": "k", "payload": base64.StdEncoding.EncodeToString(payload),
		"requirements": m{"key_id": "k", "payload": base64.StdEncoding.EncodeToString(requirements)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(signed, envelope, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, was := range []string{old, signed} {
		text := showDiff(t, was, newDir)
		for _, want := range []string{
			fmt.Sprintf("| Image | %s | %s |", testImages[0], testImages[1]),
			"\n1 lines differ",
			"+components[ep].files[condor.d/20-policy.conf].template: EXTRA = 1\n",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("%s: no %q in\n%s", was, want, text)
			}
		}
		if strings.Contains(text, "min_zygote") {
			t.Errorf("%s: min_zygote differs:\n%s", was, text)
		}
	}
	if text := showDiff(t, "none", newDir); !strings.Contains(text, "| Image | none |") {
		t.Errorf("the first:\n%s", text)
	}
}

// TestTheDifferenceOfAnEpoch: the epoch that a host refuses is said, and an
// epoch of 0 is shown as none.
func TestTheDifferenceOfAnEpoch(t *testing.T) {
	a, b := m{"name": "r", "version": "1", "epoch": json.Number("0")}, m{"name": "r", "version": "1", "epoch": json.Number("0")}
	text, err := Diff(a, b)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "| Epoch | none | 0 (unchanged) |") || !strings.Contains(text, "| Version | 1 | 1 (unchanged) |") {
		t.Error(text)
	}
	a["epoch"] = json.Number("2")
	if text, _ := Diff(a, b); !strings.Contains(text, "its epoch is lower") { //nolint:errcheck // checked above
		t.Error(text)
	}
	b["name"] = "s"
	if _, err := Diff(a, b); err == nil || err.Error() != "these are different releases: r and s" {
		t.Error(err)
	}
}

func TestVariables(t *testing.T) {
	vars, err := Variables("# comment\n[A]\ntype = string\nvalues=x,y\ndefault=x\n\n[B]\ntype=int\nrange=1,\ndefault=2 * $(MINUTE)\nreload=true\n")
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(vars)
	var got m
	if err == nil {
		err = json.Unmarshal(data, &got)
	}
	if err != nil {
		t.Fatal(err)
	}
	eq(t, got, m{"A": m{"type": "enum", "enum": []string{"x", "y"}, "default": "x"},
		"B": m{"type": "int", "min": 1, "default": "120", "reload": true}})
	for _, text := range []string{"type=int\n", "[A]\ntype=int\n[A]\ntype=int\n", "[A]\ntype=int\ntype=int\n", "[A]\ntype=int\nsize=1\n",
		"[A]\ndefault=1\n", "[A]\ntype=int\nvalues=1,2\n", "[A]\ntype=int\nrange=x,\n", "[A]\ntype=int\nreload=yes\n", "[A]\ntype\n"} {
		if _, err := Variables(text); err == nil {
			t.Errorf("%q", text)
		}
	}
}

func TestChangedLines(t *testing.T) {
	got := changed([]string{"a", "b", "c", "d", "e"}, []string{"a", "x", "c", "e", "f"})
	eq(t, got, []string{"-b", "+x", "-d", "+f"})
}

func TestALineBreakAtTheEndIsAChange(t *testing.T) {
	for _, c := range [][2]string{{"x", "x\n"}, {"a\nb\n", "a\nb"}, {"a\n", "a\n\n"}} {
		old := m{"name": "r", "version": "1", "epoch": json.Number("1"), "template": c[0]}
		newer := m{"name": "r", "version": "1", "epoch": json.Number("1"), "template": c[1]}
		text, err := Diff(old, newer)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text, "\n1 lines differ") {
			t.Errorf("%q to %q:\n%s", c[0], c[1], text)
		}
	}
}

// The minimum version goes into each release, which must be at or above it,
// and the difference shows it.
func TestMinimumVersion(t *testing.T) {
	o, rest, err := ParseFlags([]string{"--version", "v1.2.3", "--epoch", "3", "--minimum-version", "v1.2.0", "--variant", "chtc-spark",
		"--image", testImages[0], "--source", "../release", "--files", "../files", "out"})
	if err != nil || o.MinimumVersion != "v1.2.0" || len(rest) != 1 {
		t.Fatalf("%v %+v %q", err, o, rest)
	}
	r, err := Build(o)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
	if r.Release.MinimumVersion != "v1.2.0" || r.Release.ZygoteMinimumVersion != "v1.2.0" {
		t.Errorf("%q %q", r.Release.MinimumVersion, r.Release.ZygoteMinimumVersion)
	}
	o.MinimumVersion = "v1.3.0"
	if r, err := Build(o); err != nil {
		t.Fatal(err)
	} else if err := r.Validate(); err == nil || !strings.Contains(err.Error(), "below the minimum version v1.3.0") {
		t.Errorf("a release below its minimum: %v", err)
	}
	o.MinimumVersion = "1.2"
	var ue *UsageError
	if _, err := Build(o); !errors.As(err, &ue) {
		t.Errorf("a bad minimum: %v", err)
	}
	a := m{"name": "r", "version": "v1.2.3", "epoch": json.Number("0")}
	b := m{"name": "r", "version": "v1.2.4", "epoch": json.Number("0"), "minimum_version": "v1.2.4", "zygote_minimum_version": "v1.2.4"}
	text, err := Diff(a, b)
	if err != nil || !strings.Contains(text, "| Minimum version | none | v1.2.4 |") || !strings.Contains(text, "| Minimum htc-zygote version | none | v1.2.4 |") || !strings.Contains(text, "\n0 lines differ") {
		t.Errorf("%v\n%s", err, text)
	}
	if text, _ := Diff(a, a); strings.Contains(text, "Minimum") { //nolint:errcheck // as above
		t.Errorf("no minimum:\n%s", text)
	}
}
