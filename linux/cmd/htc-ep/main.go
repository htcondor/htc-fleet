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

// Command htc-ep is every program of the execution point's container: the
// components that a release starts, and the programs that HTCondor runs.
//
//	htc-ep PROGRAM [ARGS...]
//
// The image links each program's name in /usr/local/lib/htc-ep to htc-ep, so
// that /usr/local/lib/htc-ep/guard is "htc-ep guard", whatever argv[0] is.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/htcondor/htc-fleet/linux/cache"
	"github.com/htcondor/htc-fleet/linux/dockerwrap"
	"github.com/htcondor/htc-fleet/linux/ep"
	"github.com/htcondor/htc-fleet/linux/evict"
	"github.com/htcondor/htc-fleet/linux/firewall"
	"github.com/htcondor/htc-fleet/linux/guard"
	"github.com/htcondor/htc-fleet/linux/logs"
	"github.com/htcondor/htc-fleet/linux/ownerprobe"
	"github.com/htcondor/htc-fleet/linux/pelicanplugin"
	"github.com/htcondor/htc-fleet/linux/preparejob"
	"github.com/htcondor/htc-fleet/linux/report"
	"github.com/htcondor/htc-fleet/linux/selftest"
	"github.com/htcondor/htc-fleet/linux/sifimage"
	"github.com/htcondor/htc-fleet/linux/vpncheck"
	"github.com/htcondor/htc-fleet/linux/watch"
)

// programs are the programs, by the names they are run as. Each takes its
// arguments without its name and returns the exit status.
var programs = map[string]func(args []string) int{
	"cache":          cache.Main,
	"cache-reserve":  cache.ReserveMain,
	"docker":         dockerwrap.Main,
	"ep":             ep.Main,
	"evict":          evict.Main,
	"firewall":       firewall.Main,
	"guard":          guard.Main,
	"logs":           logs.Main,
	"owner-probe":    ownerprobe.Main,
	"pelican_plugin": pelicanplugin.Main,
	"prepare-job":    preparejob.Main,
	"report":         report.Main,
	"self-test":      selftest.Main,
	"sif-image":      sifimage.Main,
	"vpn-check":      vpncheck.Main,
	"watch":          watch.Main,
}

func main() {
	comm, _ := os.ReadFile("/proc/self/comm")
	name, args := programName(os.Args[0], strings.TrimSuffix(string(comm), "\n")), os.Args[1:]
	if name == "htc-ep" {
		if len(args) == 0 {
			usage()
			os.Exit(2)
		}
		name, args = args[0], args[1:]
	}
	run, ok := programs[name]
	if !ok {
		fmt.Fprintf(os.Stderr, "htc-ep: no program %q\n", name)
		usage()
		os.Exit(2)
	}
	os.Exit(run(args))
}

// programName is the name of the program that was run. It is the last part
// of argv[0], or, where that names no program, the name of the file that was
// run, which the kernel gives the process. HTCondor runs a STARTD_CRON job
// with the job's name as argv[0].
func programName(argv0, comm string) string {
	name := filepath.Base(argv0)
	if _, ok := programs[name]; ok || name == "htc-ep" {
		return name
	}
	if _, ok := programs[comm]; ok {
		return comm
	}
	return name
}

func usage() {
	names := make([]string, 0, len(programs))
	for n := range programs {
		names = append(names, n)
	}
	slices.Sort(names)
	fmt.Fprintf(os.Stderr, "usage: htc-ep PROGRAM [ARGS...]\nprograms: %s\n", strings.Join(names, ", "))
}
