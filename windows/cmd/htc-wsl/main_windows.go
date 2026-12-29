//go:build windows

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/htcondor/htc-fleet/windows/service"
	"github.com/htcondor/htc-fleet/windows/setup"
	"github.com/htcondor/htc-fleet/windows/winsvc"
)

func run(command string, args []string) int {
	stdio()
	var err error
	switch {
	case command == "service":
		err = winsvc.RunService()
	case command == "session":
		err = winsvc.Helper()
	case command == "setup":
		var props map[string]string
		if props, err = properties(args); err == nil {
			err = winsvc.Setup(props["FLEETD_URL"], props["FLEET_RELEASE_KEYS"])
		}
	case command == "unregister" && len(args) == 0:
		err = winsvc.Unregister(context.Background(), os.Stdout)
	case command == "remove" && len(args) == 0:
		err = winsvc.Remove(context.Background(), os.Stdout)
	case command == "prepare":
		return setup.Prepare(args)
	case command == "connect":
		return setup.Connect(args)
	case command == "wsl-flags":
		err = winsvc.WSLFlags()
	case command == service.Restart:
		r, rerr := service.RestartRequest(args, os.Stderr)
		if errors.Is(rerr, flag.ErrHelp) {
			return 0
		}
		if rerr != nil {
			return 2
		}
		code, cerr := winsvc.ControlReport(context.Background(), r, os.Stdout)
		if cerr != nil {
			fmt.Fprintf(os.Stderr, "htc-wsl restart: %v\n", cerr)
		}
		return code
	case slices.Contains(service.Controls, command) && len(args) == 0:
		code, cerr := winsvc.Control(command, os.Stdout)
		if cerr != nil {
			fmt.Fprintf(os.Stderr, "htc-wsl %s: %v\n", command, cerr)
		}
		return code
	default:
		fmt.Fprint(os.Stderr, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "htc-wsl %s: %v\n", command, err)
		return 1
	}
	return 0
}

// properties reads the installer's NAME=value arguments.
func properties(args []string) (map[string]string, error) {
	out := map[string]string{}
	for _, a := range args {
		name, value, ok := strings.Cut(a, "=")
		if !ok || name != "FLEETD_URL" && name != "FLEET_RELEASE_KEYS" {
			return nil, fmt.Errorf("%q: setup takes FLEETD_URL=URL and FLEET_RELEASE_KEYS=KEYS", a)
		}
		out[name] = value
	}
	return out, nil
}

// stdio gives NUL for each standard handle that the process lacks. Started
// without a console, as the manifest lets Windows do, it has none, and writes
// to them would fail.
func stdio() {
	for _, s := range []struct {
		id   uint32
		file **os.File
		flag int
	}{
		{windows.STD_INPUT_HANDLE, &os.Stdin, os.O_RDONLY},
		{windows.STD_OUTPUT_HANDLE, &os.Stdout, os.O_WRONLY},
		{windows.STD_ERROR_HANDLE, &os.Stderr, os.O_WRONLY},
	} {
		if h, err := windows.GetStdHandle(s.id); err == nil && h != 0 {
			continue
		}
		if f, err := os.OpenFile(os.DevNull, s.flag, 0); err == nil {
			*s.file = f
		}
	}
}
