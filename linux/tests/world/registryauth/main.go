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

// Command registryauth is a registry that tells its client to fetch a token
// from a host on the owner's network:
//
//	registryauth HOST
//
// It listens on port 5001, and answers every GET with 401 and a realm of
// http://HOST/token. It logs each request on standard error.
package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"time"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: registryauth HOST")
		os.Exit(2)
	}
	server := &http.Server{Addr: ":5001", Handler: Handler(os.Args[1]), ReadHeaderTimeout: time.Minute}
	log.Fatal(server.ListenAndServe())
}

// Handler answers as the registry whose tokens come from host.
func Handler(host string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status := http.StatusUnauthorized
		if r.Method == http.MethodGet {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="http://%s/token",service="x"`, host))
			w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
			w.Header().Set("Content-Length", "0")
		} else {
			status = http.StatusNotImplemented
		}
		w.WriteHeader(status)
		log.Printf("%s %q %d", r.RemoteAddr, r.Method+" "+r.RequestURI+" "+r.Proto, status) //nolint:gosec // quoted
	})
}
