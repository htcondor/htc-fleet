package main

import (
	"os"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/internal/agent"
	"github.com/htcondor/htc-fleet/internal/agent/dockerproxy"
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

// steps is what an ending did, in order.
type steps struct {
	mu   sync.Mutex
	done []string
}

func (s *steps) add(step string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.done = append(s.done, step)
}

func (s *steps) get() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.done)
}

// testEnding is an ending whose hand-over waits for handOff to be closed, if
// it is not nil, and whose limit comes when limit is closed.
func testEnding(s *steps, handOff, limit chan struct{}, exited chan int) *ending {
	return &ending{
		handOff: func() []dockerproxy.Handed {
			s.add("hand over")
			if handOff != nil {
				<-handOff
			}
			return nil
		},
		store: func([]dockerproxy.Handed) error { s.add("store"); return nil },
		ended: func() { s.add("ended") },
		exit:  func(code int) { exited <- code },
		after: func(d time.Duration) <-chan time.Time {
			if d != handOffLimit+exitMargin {
				panic("limit " + d.String())
			}
			c := make(chan time.Time)
			go func() {
				<-limit
				close(c)
			}()
			return c
		},
	}
}

// The end hands over, notes a clean end, and then exits.
func TestEndingHandsOverThenExits(t *testing.T) {
	var s steps
	exited := make(chan int, 1)
	limit := make(chan struct{})
	defer close(limit)
	e := testEnding(&s, nil, limit, exited)
	if !e.claim() {
		t.Fatal("not claimed")
	}
	e.now(agent.Exit{Code: agent.ExitStuck, Why: "stuck"})
	if code := <-exited; code != agent.ExitStuck {
		t.Errorf("status %d", code)
	}
	if got := s.get(); !slices.Equal(got, []string{"hand over", "store", "ended"}) {
		t.Errorf("steps %v", got)
	}
}

// A hand-over that never finishes, as when the stuck engine holds the lock
// of the Docker sockets, does not keep the program from exiting once the
// limit is over, and the end is not noted as clean.
func TestEndingExitsWhenTheHandOverHangs(t *testing.T) {
	var s steps
	exited := make(chan int, 1)
	hang, limit := make(chan struct{}), make(chan struct{})
	defer close(hang)
	e := testEnding(&s, hang, limit, exited)
	e.claim()
	go e.now(agent.Exit{Code: agent.ExitStuck, Why: "stuck"})
	select {
	case code := <-exited:
		t.Fatalf("exited with %d before the limit", code)
	default:
	}
	close(limit)
	if code := <-exited; code != agent.ExitStuck {
		t.Errorf("status %d", code)
	}
	if got := s.get(); slices.Contains(got, "ended") {
		t.Errorf("noted as clean: %v", got)
	}
}

// Of the agent's request to end and Run's return, only the first hands over.
func TestEndingIsClaimedOnce(t *testing.T) {
	var s steps
	exited := make(chan int, 2)
	limit := make(chan struct{})
	defer close(limit)
	e := testEnding(&s, nil, limit, exited)
	claimed := make(chan bool, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			won := e.claim()
			if won {
				e.now(agent.Exit{})
			}
			claimed <- won
		})
	}
	wg.Wait()
	if a, b := <-claimed, <-claimed; a == b {
		t.Errorf("claimed %t and %t", a, b)
	}
	if got := s.get(); !slices.Equal(got, []string{"hand over", "store", "ended"}) {
		t.Errorf("steps %v", got)
	}
	if len(exited) != 1 {
		t.Errorf("%d exits", len(exited))
	}
}
