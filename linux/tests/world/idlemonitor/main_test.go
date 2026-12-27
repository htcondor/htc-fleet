package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGetIdletime(t *testing.T) {
	file := filepath.Join(t.TempDir(), "idle")
	if err := os.WriteFile(file, []byte("5000000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := (Monitor{File: file}).GetIdletime(); err != nil || n != 5000000 {
		t.Errorf("%d %v", n, err)
	}
	if err := os.WriteFile(file, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (Monitor{File: file}).GetIdletime(); err == nil {
		t.Error("x is read")
	}
}
