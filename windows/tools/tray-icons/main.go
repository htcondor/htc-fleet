// Command tray-icons writes the icons of htc-fleet-tray as .ico files into a
// directory, for the rsrc tool:
//
//	tray-icons -o DIR
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/htcondor/htc-fleet/windows/tray"
)

func main() {
	dir := flag.String("o", "", "the directory")
	flag.Parse()
	if *dir == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "usage: tray-icons -o DIR")
		os.Exit(2)
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil { //nolint:gosec // a source directory
		fmt.Fprintln(os.Stderr, "tray-icons:", err)
		os.Exit(1)
	}
	for _, f := range tray.IconFiles() {
		if err := os.WriteFile(filepath.Join(*dir, f.Name), f.Data, 0o644); err != nil { //nolint:gosec // a source file
			fmt.Fprintln(os.Stderr, "tray-icons:", err)
			os.Exit(1)
		}
	}
}
