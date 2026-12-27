package selftest

import "fmt"

import "os"

// Main is not yet ported from Python.
func Main([]string) int { fmt.Fprintln(os.Stderr, "selftest: not yet ported"); return 1 }
