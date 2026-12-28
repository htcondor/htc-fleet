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

package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// Components get the name servers that Docker gives containers.
func TestResolvers(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "host"), 0o755); err != nil {
		t.Fatal(err)
	}
	etc, resolved := filepath.Join(dir, "resolv.conf"), filepath.Join(dir, "resolved.conf")
	r := &shared{run: dir, resolvConfs: [2]string{etc, resolved}}
	copied := filepath.Join(dir, "host", "resolv.conf")
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		etc, resolved, want string
	}{
		// A file of its own: its servers, without loopback ones
		{"# by NetworkManager\nsearch example.org\nnameserver 192.168.1.1\nnameserver 127.0.1.1\nnameserver ::1\n" +
			"nameserver fd00::53\noptions edns0\n", "nameserver 10.8.0.53\n", "nameserver 192.168.1.1\nnameserver fd00::53\n"},
		// systemd-resolved's stub: its list, which a VPN's server may be in
		{"nameserver 127.0.0.53\noptions edns0 trust-ad\n", "nameserver 10.8.0.53\nnameserver 192.168.1.1\n",
			"nameserver 10.8.0.53\nnameserver 192.168.1.1\n"},
		// A list that names the stub beside others is used as it is.
		{"nameserver 127.0.0.53\nnameserver 9.9.9.9\n", "nameserver 10.8.0.53\n", "nameserver 9.9.9.9\n"},
		{"nameserver 127.0.0.1\n", "nameserver 10.8.0.53\n", ""},
	} {
		write(etc, c.etc)
		write(resolved, c.resolved)
		if err := r.setResolvers(); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(copied); err != nil || string(got) != c.want { //nolint:gosec // below t.TempDir
			t.Errorf("%q: %q, %v", c.etc, got, err)
		}
	}
	// A list that cannot be read removes the copy.
	write(etc, "nameserver 127.0.0.53\n")
	if err := os.Remove(resolved); err != nil {
		t.Fatal(err)
	}
	if err := r.setResolvers(); err == nil {
		t.Error("no list")
	}
	if _, err := os.Stat(copied); !errors.Is(err, fs.ErrNotExist) {
		t.Error("the copy is still there", err)
	}
	// It is written again once there is one.
	write(resolved, "nameserver 192.168.1.1\n")
	if err := r.setResolvers(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(copied); string(got) != "nameserver 192.168.1.1\n" { //nolint:gosec // below t.TempDir
		t.Errorf("%q", got)
	}
}

// The isolation rules open the name servers that Docker gives containers:
// /etc/resolv.conf's, even when systemd-resolved lists others, unless it
// names systemd-resolved's stub alone.
func TestDockerResolvers(t *testing.T) {
	dir := t.TempDir()
	paths := [2]string{filepath.Join(dir, "resolv.conf"), filepath.Join(dir, "resolved.conf")}
	for _, c := range []struct{ etc, resolved, want string }{
		{"nameserver 192.168.1.1\n", "nameserver 10.8.0.53\n", "[192.168.1.1]"},
		{"nameserver 127.0.0.53\n", "nameserver 10.8.0.53\nnameserver 192.168.1.1\n", "[10.8.0.53 192.168.1.1]"},
		{"nameserver 10.255.255.254\nnameserver ::1\n", "", "[10.255.255.254]"},
	} {
		for i, text := range []string{c.etc, c.resolved} {
			if err := os.WriteFile(paths[i], []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := dockerResolvers(paths); err != nil || fmt.Sprint(got) != c.want {
			t.Errorf("%q, %q: %v, %v, want %s", c.etc, c.resolved, got, err, c.want)
		}
	}
	if err := os.Remove(paths[0]); err != nil {
		t.Fatal(err)
	}
	if got, err := dockerResolvers(paths); err == nil || got != nil {
		t.Errorf("without /etc/resolv.conf: %v, %v", got, err)
	}
}
