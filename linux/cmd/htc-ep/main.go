// Command htc-ep is every program of the execution point's container: the
// components that a release starts, and the programs that HTCondor runs.
//
//	htc-ep PROGRAM [ARGS...]
//
// The image links each program's name in /usr/local/lib/htc-ep to htc-ep, so
// that /usr/local/lib/htc-ep/guard is "htc-ep guard".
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
	"github.com/htcondor/htc-fleet/linux/runsif"
	"github.com/htcondor/htc-fleet/linux/selftest"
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
	"run-sif":        runsif.Main,
	"self-test":      selftest.Main,
	"vpn-check":      vpncheck.Main,
	"watch":          watch.Main,
}

func main() {
	name, args := filepath.Base(os.Args[0]), os.Args[1:]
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

func usage() {
	names := make([]string, 0, len(programs))
	for n := range programs {
		names = append(names, n)
	}
	slices.Sort(names)
	fmt.Fprintf(os.Stderr, "usage: htc-ep PROGRAM [ARGS...]\nprograms: %s\n", strings.Join(names, ", "))
}
