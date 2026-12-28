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

package selftest

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/linux/htcep"
	"github.com/htcondor/htc-fleet/linux/sifimage"
)

var works = map[string]string{"GPU": "yes"}

// outcome is a trial's: what works, or why it failed.
type outcome struct {
	found map[string]string
	err   error
}

// ran is what a run of the test did: its output, why the GPU was dropped,
// its error, and whether each trial was with the GPU.
type ran struct {
	out, why string
	err      error
	calls    []bool
}

// conversion is how the test's conversion of a .sif image ends.
var conversion error

// runWith runs the test with each trial giving the next of outcomes.
func runWith(t *testing.T, outcomes []outcome, gpu, wsl bool) ran {
	t.Helper()
	wasTrial, wasConvert, wasArgs, wasWSL, wasBroken := trial, convert, gpuArgs, wslGPU, gpuBroken
	defer func() {
		trial, convert, gpuArgs, wslGPU, gpuBroken = wasTrial, wasConvert, wasArgs, wasWSL, wasBroken
	}()
	convert = func() error { return conversion }
	gpuBroken = filepath.Join(t.TempDir(), "gpu-broken")
	if err := os.WriteFile(gpuBroken, []byte("from an earlier run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls []bool
	trial = func(_ map[string]string, withGPU bool) (map[string]string, error) {
		calls = append(calls, withGPU)
		o := outcomes[len(calls)-1]
		return o.found, o.err
	}
	gpuArgs = func() []string {
		if gpu {
			return []string{"--gpus", "all"}
		}
		return nil
	}
	wslGPU = func() bool { return wsl }
	var b strings.Builder
	err := run(nil, &b)
	text, _ := htcep.Read(gpuBroken)
	return ran{b.String(), text, err, calls}
}

func TestAGPUThatWorks(t *testing.T) {
	r := runWith(t, []outcome{{works, nil}}, true, true)
	if r.out != "HasSIF = True\nSifMethod = \"oci\"\n" || r.why != "" || r.err != nil || !slices.Equal(r.calls, []bool{true}) {
		t.Errorf("%q %q %v %v", r.out, r.why, r.err, r.calls)
	}
}

func TestWSLDropsAGPUTheJobDoesNotSee(t *testing.T) {
	r := runWith(t, []outcome{{map[string]string{"GPU": "no"}, nil}}, true, true)
	if r.err != nil || !slices.Equal(r.calls, []bool{true}) || !strings.HasSuffix(r.out, "\nHTC_EP_GPU_BROKEN = true\n") ||
		r.why != "a job's container does not see the GPU\n" {
		t.Errorf("%q %q %v %v", r.out, r.why, r.err, r.calls)
	}
}

func TestWSLDropsAGPUThatBreaksTheJob(t *testing.T) {
	r := runWith(t, []outcome{{nil, errors.New("a job's container did not run")}, {works, nil}}, true, true)
	if r.err != nil || !slices.Equal(r.calls, []bool{true, false}) || !strings.Contains(r.out, "HasSIF = True\n") ||
		!strings.Contains(r.out, "HTC_EP_GPU_BROKEN = true\n") ||
		r.why != "a job's container with the GPU failed: a job's container did not run\n" {
		t.Errorf("%q %q %v %v", r.out, r.why, r.err, r.calls)
	}
}

func TestWhatIsNotTheGPUStillFails(t *testing.T) {
	failed := errors.New("jobs are not under x")
	r := runWith(t, []outcome{{nil, failed}, {nil, failed}}, true, true)
	if r.err == nil || r.err.Error() != "jobs are not under x" || !slices.Equal(r.calls, []bool{true, false}) {
		t.Errorf("%v %v", r.err, r.calls)
	}
}

func TestASparkFails(t *testing.T) {
	for _, o := range []outcome{{map[string]string{"GPU": "no"}, nil}, {nil, errors.New("a job's container did not run")}} {
		r := runWith(t, []outcome{o}, true, false)
		if r.err == nil || !strings.HasPrefix(r.err.Error(), "a job's container") || r.out != "" || r.why != "" ||
			!slices.Equal(r.calls, []bool{true}) {
			t.Errorf("%v: %q %q %v %v", o, r.out, r.why, r.err, r.calls)
		}
	}
}

func TestWithoutAGPU(t *testing.T) {
	defer func() { conversion = nil }()
	conversion = errors.New("no room")
	for _, wsl := range []bool{true, false} {
		r := runWith(t, []outcome{{map[string]string{"GPU": "no"}, nil}}, false, wsl)
		if r.out != "HasSIF = False\n" || r.why != "" || r.err != nil || !slices.Equal(r.calls, []bool{false}) {
			t.Errorf("wsl %v: %q %q %v %v", wsl, r.out, r.why, r.err, r.calls)
		}
	}
}

// In WSL nvidia-smi may be only where Windows put it.
func TestTheJobFindsWSLsNvidiaSMI(t *testing.T) {
	was := wslNvidiaSMI
	defer func() { wslNvidiaSMI = was }()
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	wslNvidiaSMI = filepath.Join(dir, "none")
	if gpu, err := seesGPU(); gpu || err != nil {
		t.Errorf("without nvidia-smi: %v %v", gpu, err)
	}
	wslNvidiaSMI = filepath.Join(dir, "wsl-nvidia-smi")
	if err := os.WriteFile(wslNvidiaSMI, []byte("#!/bin/sh\necho 'GPU 0: NVIDIA RTX A2000 (UUID: GPU-1)'\n"), 0o700); err != nil { //nolint:gosec // a test's script
		t.Fatal(err)
	}
	if gpu, err := seesGPU(); !gpu || err != nil {
		t.Errorf("with WSL's: %v %v", gpu, err)
	}
}

// TestSIFConfig: HasSIF is advertised only if the conversion worked.
func TestSIFConfig(t *testing.T) {
	if got := sifConfig(nil); got != "HasSIF = True\nSifMethod = \"oci\"\n" {
		t.Errorf("%q", got)
	}
	if got := sifConfig(errors.New("no")); got != "HasSIF = False\n" {
		t.Errorf("%q", got)
	}
}

// TestImage: the embedded image is one that converts, with Apptainer's
// action.
func TestImage(t *testing.T) {
	info, err := sifimage.Inspect(bytes.NewReader(image), int64(len(image)))
	if err != nil || info.Inodes == 0 {
		t.Fatalf("%+v %v", info, err)
	}
	var out bytes.Buffer
	if _, err := sifimage.Write(&out, bytes.NewReader(image), int64(len(image)), sifimage.Image{Tags: []string{"x/y:z"}}, sifimage.Options{}); err != nil {
		t.Fatal(err)
	}
}
