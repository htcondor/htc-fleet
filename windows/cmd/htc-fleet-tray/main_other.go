//go:build !windows

package main

import (
	"fmt"
	"os"
)

func run([]string) int {
	fmt.Fprintln(os.Stderr, "htc-fleet-tray runs on Windows only")
	return 2
}
