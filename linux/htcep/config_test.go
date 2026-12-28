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

package htcep

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeConfig makes condor_config_val print text, or fail.
func fakeConfig(t *testing.T, text string, fail bool) {
	t.Helper()
	was := Output
	Output = func(*exec.Cmd) ([]byte, error) {
		if fail {
			return nil, errors.New("exit status 1")
		}
		return []byte(text), nil
	}
	t.Cleanup(func() { Output = was })
}

func TestAConfigurationThatCannotBeReadIsAnError(t *testing.T) {
	fakeConfig(t, "# Configuration from machine: x\nHTC_EP_KILL_FREE_MEMORY = 700\nCCB_VPN_SOCKET = \n", false)
	found, err := Config()
	if err != nil || found["HTC_EP_KILL_FREE_MEMORY"] != "700" || found["CCB_VPN_SOCKET"] != "" {
		t.Errorf("%v, %v", found, err)
	}
	if _, ok := found["CCB_VPN_SOCKET"]; !ok {
		t.Error("a knob set to nothing is missing")
	}
	fakeConfig(t, "", true)
	if _, err := Config(); err == nil {
		t.Error("no error")
	}
	if _, err := LoadSettings(); err == nil {
		t.Error("no error from the settings")
	}
	if got := Settings(); len(got) != 0 {
		t.Errorf("settings %v", got)
	}
}

func TestLimitsStayWhenTheConfigurationCannotBeRead(t *testing.T) {
	fakeConfig(t, "", true)
	if err := SaveLimits(); err == nil || !strings.Contains(err.Error(), "cannot be read") {
		t.Errorf("SaveLimits: %v", err)
	}
	path := filepath.Join(t.TempDir(), "limits")
	if err := saveLimits(path, map[string]string{"KILL_FREE_MB": "700", "IMAGE": "x"}); err != nil {
		t.Fatal(err)
	}
	if text, _ := Read(path); text != "KILL_FREE_MB = 700\n" {
		t.Errorf("%q", text)
	}
	if _, err := os.Stat(path + ".new"); !os.IsNotExist(err) {
		t.Errorf("left %s.new: %v", path, err)
	}
}

func TestAConfigurationThatCannotBeReadIsNotReady(t *testing.T) {
	fakeConfig(t, "", true)
	if why := VPNWaiting(); why == "" {
		t.Error("ready without a configuration")
	}
	fakeConfig(t, "HTC_EP_JOB_NETWORK = nat\nUSE_OUTBOUND_CCB = False\n", false)
	if why := VPNWaiting(); why != "" {
		t.Errorf("waiting without a VPN: %q", why)
	}
}

func TestWhetherTheGPUIsSharedIsKept(t *testing.T) {
	// The docker wrapper and owner-probe read HTC_EP_SHARE_GPU as the
	// container started.
	for _, c := range []struct {
		found map[string]string
		want  bool
	}{{map[string]string{}, false}, {map[string]string{"SHARE_GPU": "false"}, false}, {map[string]string{"SHARE_GPU": "true"}, true}} {
		path := filepath.Join(t.TempDir(), "limits")
		if err := saveLimits(path, c.found); err != nil {
			t.Fatal(err)
		}
		if got := sharesGPU(savedLimits(path)); got != c.want {
			t.Errorf("%v: %v", c.found, got)
		}
	}
}

func TestMissingLimitsAreTold(t *testing.T) {
	fakeConfig(t, "HTC_EP_JOB_NETWORK = nat\n", false)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	was := os.Stderr
	os.Stderr = w
	_ = SaveLimits() // Limits is not writable here
	os.Stderr = was
	_ = w.Close()
	told, _ := io.ReadAll(r)
	if !strings.Contains(string(told), "HTC_EP_KILL_FREE_MEMORY") {
		t.Errorf("%q", told)
	}
}
