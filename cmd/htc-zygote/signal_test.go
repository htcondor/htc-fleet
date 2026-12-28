package main

import (
	"os"
	"syscall"
	"testing"
	"time"
)

// SIGUSR1 asks for the goroutines, and the program goes on.
func TestDumpOnUSR1(t *testing.T) {
	asked := make(chan string, 1)
	stop := dumpOnUSR1(func(why string) { asked <- why })
	defer stop()
	if err := syscall.Kill(os.Getpid(), syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	select {
	case why := <-asked:
		if why != "SIGUSR1" {
			t.Errorf("why %q", why)
		}
	case <-time.After(time.Minute):
		t.Fatal("not asked")
	}
}
