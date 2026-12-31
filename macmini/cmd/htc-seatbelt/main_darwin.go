// Command htc-seatbelt is HTCondor's USER_JOB_WRAPPER for macOS: it runs
// each job in a Seatbelt sandbox, as its parent, and ends what the job left
// when it exits.
//
// Run as htc-seatbelt, it is always the wrapper, and its arguments are the
// job's command, whatever they are. Run as htc-seatbelt-admin, a symbolic
// link to it, it takes a command:
//
//	htc-seatbelt-admin profile  print the sandbox that the configuration gives jobs
//	htc-seatbelt-admin check    check the configuration and this Mac
package main

import (
	"os"
	"path/filepath"
)

// adminName is the name under which htc-seatbelt takes admin commands.
const adminName = "htc-seatbelt-admin"

func main() {
	if len(os.Args) >= 2 && os.Args[0] == childName && os.Args[1] == childFlag {
		runChild(os.Args[2:])
		os.Exit(1)
	}
	if filepath.Base(os.Args[0]) == adminName {
		os.Exit(runAdmin(os.Args[1:]))
	}
	os.Exit(runWrapper(os.Args[1:]))
}
