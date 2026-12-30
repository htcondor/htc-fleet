// Command htc-wsl is the Windows side of htc-fleet: a service that runs the
// htc-fleet WSL distribution while nobody uses the PC, and the commands that
// owners and installers run.
package main

// The manifest goes into htc-wsl.exe through rsrc_windows_amd64.syso.
//go:generate go run ../../tools/rsrc -manifest htc-wsl.manifest -o rsrc_windows_amd64.syso

import (
	"fmt"
	"os"

	"github.com/htcondor/htc-fleet/windows/wsl"
)

const usage = `usage: htc-wsl COMMAND

  status            what the PC is doing, and its settings
  glance            how the PC stands for you, as JSON (the tray icon asks it)
  pause, resume     stop and start lending the PC
  enroll, key       as htc-zygote's
  logs              the end of htc-wsl's log
  connect [-window] wait for the distribution, then connect the PC to its fleet;
                    with -window, in a window rather than text (the setup program runs it)

  restart [-vm] [-force]
                    stop the distribution and start it again, which restarts htc-zygote
                    and stops its containers; -vm also restarts WSL's virtual machine;
                    -force even while jobs run or may (administrators)

  prepare [-service URL] [-log FILE] [-ui LEVEL]
                    check Windows and install WSL (the setup program runs it)

  service           run as the Windows service
  session           run as a session's helper (the service starts it)
  setup [FLEETD_URL=URL] [FLEET_RELEASE_KEYS=KEYS]
                    make htc-fleet and htc-wsl's directories (the installer runs it)
  unregister        have the service remove the distribution (the installer runs it)
  remove            remove the distribution, htc-fleet and htc-wsl's data
  wsl-conf          print the wsl.conf that htc-wsl writes
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "wsl-conf":
		fmt.Print(wsl.DistroConf())
		return
	case "help", "-h", "--help":
		fmt.Print(usage)
		return
	}
	os.Exit(run(os.Args[1], os.Args[2:]))
}
