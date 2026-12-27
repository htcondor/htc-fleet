package guard

import "fmt"

import "os"

// Main is not yet ported from Python.
func Main([]string) int { fmt.Fprintln(os.Stderr, "guard: not yet ported"); return 1 }
