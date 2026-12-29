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

package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDriver(t *testing.T) {
	var log bytes.Buffer
	s := httptest.NewServer(Driver(&log))
	defer s.Close()
	for path, want := range map[string]string{
		"/Plugin.Activate":              `{"Implements": ["NetworkDriver"]}`,
		"/NetworkDriver.CreateNetwork":  `{}`,
		"/NetworkDriver.CreateEndpoint": `{"Err": "the test's VPN is broken"}`,
	} {
		resp, err := http.Post(s.URL+path, "application/json", strings.NewReader("{}")) //nolint:noctx // a test's own server
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || string(body) != want ||
			resp.Header.Get("Content-Type") != "application/vnd.docker.plugins.v1.1+json" {
			t.Errorf("%s: %d %s %v", path, resp.StatusCode, body, err)
		}
	}
	if !strings.Contains(log.String(), "/Plugin.Activate\n") {
		t.Errorf("%q", log.String())
	}
}

// TestBroker: the socket is there, and nothing answers it.
func TestBroker(t *testing.T) {
	dir, err := os.MkdirTemp("", "ccb") // short, for a socket's path
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "vpn.sock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := broker(path); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Type() != os.ModeSocket {
		t.Fatalf("%v %v", info, err)
	}
	if c, err := (&net.Dialer{}).DialContext(t.Context(), "unix", path); err == nil {
		_ = c.Close()
		t.Error("the socket answers")
	}
}
