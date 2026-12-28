package main

import (
	"bytes"
	"os"
	"testing"

	"github.com/htcondor/htc-fleet/windows/rsrc"
)

// TestManifestObject checks that rsrc_windows_amd64.syso holds
// htc-wsl.manifest: after a change to the manifest, run go generate.
func TestManifestObject(t *testing.T) {
	manifest, err := os.ReadFile("htc-wsl.manifest")
	if err != nil {
		t.Fatal(err)
	}
	obj, err := os.ReadFile("rsrc_windows_amd64.syso")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(obj, rsrc.Manifest(manifest)) {
		t.Error("rsrc_windows_amd64.syso does not hold htc-wsl.manifest: go generate ./windows/cmd/htc-wsl")
	}
}
