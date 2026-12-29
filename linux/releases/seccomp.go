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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// apptainerCalls allows the system calls that Apptainer makes to set up a job
// unprivileged.
var apptainerCalls = struct {
	Names  []string `json:"names"`
	Action string   `json:"action"`
}{[]string{"clone", "clone3", "mount", "pivot_root", "setns", "umount2", "unshare"}, "SCMP_ACT_ALLOW"}

// Seccomp is Docker's default seccomp profile, given as JSON, plus the calls
// Apptainer makes to set up a job unprivileged, as one line of JSON. Docker's
// rule that refuses clone3 is left out. The profile's keys keep their order.
func Seccomp(docker []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(docker))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("the profile is not an object")
	}
	var out bytes.Buffer
	out.WriteByte('{')
	found := false
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		if key == "syscalls" {
			found = true
			if value, err = addApptainer(value); err != nil {
				return nil, err
			}
		}
		name, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		if out.Len() > 1 {
			out.WriteByte(',')
		}
		out.Write(name)
		out.WriteByte(':')
		if err := json.Compact(&out, value); err != nil {
			return nil, err
		}
	}
	if !found {
		return nil, errors.New("the profile has no list of syscalls")
	}
	out.WriteString("}\n")
	return out.Bytes(), nil
}

// addApptainer is Docker's list of syscall rules, without its rule that
// refuses clone3 and with apptainerCalls last.
func addApptainer(list json.RawMessage) (json.RawMessage, error) {
	var calls []json.RawMessage
	if err := json.Unmarshal(list, &calls); err != nil {
		return nil, fmt.Errorf("the profile's syscalls: %w", err)
	}
	calls = slices.DeleteFunc(calls, func(raw json.RawMessage) bool {
		var rule struct {
			Names  []string `json:"names"`
			Action string   `json:"action"`
		}
		return json.Unmarshal(raw, &rule) == nil && slices.Equal(rule.Names, []string{"clone3"}) && rule.Action == "SCMP_ACT_ERRNO"
	})
	allow, err := json.Marshal(apptainerCalls)
	if err != nil {
		return nil, err
	}
	return json.Marshal(append(calls, allow))
}
