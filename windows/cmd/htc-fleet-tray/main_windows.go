//go:build windows

package main

import "github.com/htcondor/htc-fleet/windows/tray"

func run(args []string) int { return tray.Run(args) }
