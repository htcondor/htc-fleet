package dockerwrap

import "fmt"

import "os"

// Main is not yet ported from Python.
func Main([]string) int { fmt.Fprintln(os.Stderr, "dockerwrap: not yet ported"); return 1 }
