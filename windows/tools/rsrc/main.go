// Command rsrc writes a Windows application manifest into a COFF object that
// go build links into a program for windows/amd64:
//
//	rsrc -manifest FILE -o rsrc_windows_amd64.syso
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/htcondor/htc-fleet/windows/rsrc"
)

func main() {
	manifest := flag.String("manifest", "", "the manifest")
	out := flag.String("o", "", "the object to write")
	flag.Parse()
	if *manifest == "" || *out == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: rsrc -manifest FILE -o FILE.syso")
		os.Exit(2)
	}
	data, err := os.ReadFile(*manifest)
	if err == nil {
		err = os.WriteFile(*out, rsrc.Manifest(data), 0o644) //nolint:gosec // a source file
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "rsrc:", err)
		os.Exit(1)
	}
}
