package main

import (
	"os"
	"os/signal"
	"syscall"
	"testing"
	"time"
)

// SIGUSR1 asks for the goroutines, and the program goes on.
func TestDumpOnUSR1(t *testing.T) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGUSR1)
	defer signal.Stop(c)
	asked := make(chan string, 1)
	go dumpOn(c, func(why string) { asked <- why })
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
