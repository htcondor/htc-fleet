// Command rsrc writes a Windows application manifest, and icons, into a COFF
// object that go build links into a program for windows/amd64:
//
//	rsrc -manifest FILE [-icon ID=FILE.ico]... -o rsrc_windows_amd64.syso
//
// Each icon is an RT_GROUP_ICON with that ID; its images are RT_ICONs
// numbered from 1 in the order given.
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/htcondor/htc-fleet/windows/rsrc"
)

// icons are the -icon flags.
type icons []string

func (i *icons) String() string     { return strings.Join(*i, " ") }
func (i *icons) Set(s string) error { *i = append(*i, s); return nil }

func main() {
	manifest := flag.String("manifest", "", "the manifest")
	out := flag.String("o", "", "the object to write")
	var ics icons
	flag.Var(&ics, "icon", "ID=FILE.ico, an icon")
	flag.Parse()
	if *manifest == "" || *out == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: rsrc -manifest FILE [-icon ID=FILE.ico]... -o FILE.syso")
		os.Exit(2)
	}
	data, err := os.ReadFile(*manifest)
	var obj []byte
	if err == nil {
		obj, err = rsrc.Build(data, ics, os.ReadFile)
	}
	if err == nil {
		err = os.WriteFile(*out, obj, 0o644) //nolint:gosec // a source file
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "rsrc:", err)
		os.Exit(1)
	}
}
