//go:build windows

package wsl

import (
	"slices"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

// TestUpgradeLinkArgsCommandLine checks that the arguments come back whole
// from the command line that os/exec gives wsl.exe, as Windows splits it.
func TestUpgradeLinkArgsCommandLine(t *testing.T) {
	args := append([]string{`C:\Windows\System32\wsl.exe`}, UpgradeLinkArgs(strings.Repeat("0", 64))...)
	quoted := make([]string, len(args))
	for i, a := range args {
		quoted[i] = syscall.EscapeArg(a)
	}
	got, err := windows.DecomposeCommandLine(strings.Join(quoted, " "))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, args) {
		t.Errorf("split as\n%q\nnot\n%q", got, args)
	}
}
