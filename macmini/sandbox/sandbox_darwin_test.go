package sandbox

import (
	"strings"
	"testing"
)

// Without the interface, Enter refuses, and this process goes on unconfined.
func TestEnterRefusesWithoutTheInterface(t *testing.T) {
	defer func(name string) { initName = name }(initName)
	if err := Available(); err != nil {
		t.Fatal(err)
	}
	initName = "htc_no_such_function"
	if err := Available(); err == nil {
		t.Error("a function that does not exist is available")
	}
	err := Options{Dir: t.TempDir()}.Enter()
	if err == nil || !strings.Contains(err.Error(), "has no htc_no_such_function") {
		t.Fatal("Enter without the interface:", err)
	}
}
