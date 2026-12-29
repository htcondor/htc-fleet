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

// Command fakeccb stands in for htc-ccb and htc-ccb-vpn in the test's image,
// by the name it is run as.
//
// As htc-ccb it is a broker that starts, and carries nothing: it leaves a
// socket at /run/htc-ccb/vpn.sock that nothing answers, and waits.
//
// As htc-ccb-vpn it is the VPN's Docker driver: it creates a network, then
// fails every container. It prints the path of each request.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const (
	brokerSocket = "/run/htc-ccb/vpn.sock"
	driverSocket = "/run/docker/plugins/htc-ccb-vpn.sock"
)

func main() {
	var err error
	switch name := filepath.Base(os.Args[0]); name {
	case "htc-ccb":
		err = broker(brokerSocket)
		for err == nil {
			time.Sleep(time.Hour)
		}
	case "htc-ccb-vpn":
		err = serveDriver(driverSocket)
	default:
		err = fmt.Errorf("run as htc-ccb or htc-ccb-vpn, not %s", name)
	}
	log.Fatal(err)
}

// broker leaves a socket at path that nothing listens on.
func broker(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	l.SetUnlinkOnClose(false)
	return l.Close()
}

// answers are the driver's answers, by path; any other is an error.
var answers = map[string]string{
	"/Plugin.Activate":               `{"Implements": ["NetworkDriver"]}`,
	"/NetworkDriver.GetCapabilities": `{"Scope": "local", "ConnectivityScope": "local"}`,
	"/NetworkDriver.CreateNetwork":   `{}`,
	"/NetworkDriver.DeleteNetwork":   `{}`,
}

func serveDriver(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	l, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", path)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: Driver(os.Stdout), ReadHeaderTimeout: time.Minute}
	return server.Serve(l)
}

// Driver answers Docker's requests to the VPN's driver, and writes the path of
// each to log.
func Driver(log io.Writer) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		_, _ = io.Copy(io.Discard, r.Body)
		body, ok := answers[r.URL.Path]
		if !ok {
			body = `{"Err": "the test's VPN is broken"}`
		}
		w.Header().Set("Content-Type", "application/vnd.docker.plugins.v1.1+json")
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
		_, _ = fmt.Fprintln(log, r.URL.Path)
	})
}
