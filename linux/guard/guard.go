// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package guard keeps the firewall loaded and its list of gateways current.
// The rules stay when it stops. The report says that they are in place;
// without a recent one no job starts and a running one leaves.
//
// The rules refuse what is not sent to a gateway on their own, so a network
// that this machine joins is out of reach before the guard hears of it. What
// it follows:
//
//   - the kernel's routes, through a netlink socket that it opens before it
//     first lists them, so that no change between the two goes unseen. A
//     change is read at once, with any that came with it, and the gateways
//     are worked out again.
//   - nftables' own notifications, so that rules that something else removes
//     or changes are loaded again at once. The guard's own loads are told
//     apart by the comment on the table, which is new each time.
//   - in WSL, Windows' report of its networks, through inotify on its
//     directory, so that a new report is read at once.
//   - every few seconds, the pool's and the broker's addresses, the name
//     servers and, in WSL, whether Windows' report has gone stale, which can
//     change without a notification.
//
// Each time, it compares the table as the kernel lists it with what it
// loaded, and loads the rules again if they differ; the report is written
// only when they match. One guard works at a time: another waits for its
// lock.
//
// A guard that is stopped leaves its report to go stale, which takes 15
// seconds; one that fails withdraws it at once. A pass that fails also
// withdraws it, and loads rules that let the jobs and the execution point
// start nothing but connections to the pool, until a pass succeeds.
package guard

import (
	"bytes"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/htcondor/htc-fleet/linux/firewall"
	"github.com/htcondor/htc-fleet/linux/htcep"
)

const (
	check       = 5 * time.Second   // between checks of the table, the settings and the name servers
	lookupEvery = 10 * time.Second  // between lookups of the pool's and the broker's addresses
	quiet       = 300 * time.Second // between repeats of the same complaint
)

// From linux/netfilter/nfnetlink.h and nf_tables.h
const (
	nfnlSubsysNftables = 10
	nfprotoInet        = 1
	nftMsgNewTable     = 0
	nftMsgNewGen       = 15
	nftMsgTrace        = 17
	// Every object's message names its table first.
	nftaTableName     = 1
	nftaTableUserdata = 6
)

// report is where the report goes, for ep.
var report = filepath.Join(sharedDir(), "guard")

func sharedDir() string {
	if v, ok := os.LookupEnv("HTC_EP_SHARED"); ok {
		return v
	}
	return htcep.Shared
}

// reports are where the report goes: for ep, and in a directory of its own
// for the cache.
func reports() []string {
	return []string{report, filepath.Join(filepath.Dir(report), "firewall", "guard")}
}

// withdraw removes the report: no job may run.
func withdraw() {
	for _, p := range reports() {
		_ = os.Remove(p)
	}
}

func say(text string) { fmt.Printf("guard: %s\n", text) }

// Transactions follows nftables' notifications a transaction at a time, to
// tell whether one that was not this guard's changed the table.
type Transactions struct {
	ours          []string // the comments of this guard's loads, the last 64
	touched, mine bool
}

// Add notes the comment of one of this guard's loads.
func (t *Transactions) Add(comment string) {
	t.ours = append(t.ours, comment)
	if len(t.ours) > 64 {
		t.ours = slices.Delete(t.ours, 0, len(t.ours)-64)
	}
}

// Lost forgets the transaction under way, whose notifications were lost.
func (t *Transactions) Lost() { t.touched, t.mine = false, false }

// Read is whether what was read ends a transaction that changed the table
// and was not this guard's.
func (t *Transactions) Read(data []byte) bool {
	foreign := false
	for _, m := range firewall.Messages(data) {
		if m.Type>>8 != nfnlSubsysNftables {
			continue
		}
		message := m.Type & 0xff
		if message == nftMsgNewGen {
			foreign = foreign || t.touched && !t.mine
			t.touched, t.mine = false, false
			continue
		}
		if message == nftMsgTrace || len(m.Payload) < 4 || m.Payload[0] != nfprotoInet {
			continue
		}
		found := map[uint16][]byte{}
		for _, a := range firewall.Attributes(m.Payload[4:]) {
			found[a.Type] = a.Value
		}
		if string(bytes.TrimRight(found[nftaTableName], "\x00")) != firewall.Table {
			continue
		}
		t.touched = true
		comment := found[nftaTableUserdata]
		if message == nftMsgNewTable && slices.ContainsFunc(t.ours, func(c string) bool { return bytes.Contains(comment, []byte(c)) }) {
			t.mine = true
		}
	}
	return foreign
}

// Guard keeps the rules loaded.
type Guard struct {
	mu     sync.Mutex // over pool, broker and said
	pool   []netip.Addr
	broker firewall.Broker
	said   map[string]time.Time

	transactions Transactions
	state        *firewall.State
	listing      *string // the table as the kernel listed it once the rules were loaded
	news         *string
	bareDefault  bool

	look chan struct{} // asks for the pool and the broker to be looked up at once
	poke func(byte)    // wakes the loop: 'h' to check, 'p' for new addresses

	// What the guard asks of the machine
	current func(pool []netip.Addr, broker firewall.Broker) (*firewall.State, error)
	listed  func() (string, bool)
	load    func(s *firewall.State, nonce string) (string, error)
	lookup  func() ([]netip.Addr, firewall.Broker)
	say     func(string)
	now     func() time.Time
}

// newGuard is a guard that asks the machine, with its first lookup of the
// pool and the broker done.
func newGuard(poke func(byte)) *Guard {
	g := &Guard{
		said: map[string]time.Time{}, look: make(chan struct{}, 1), poke: poke,
		current: firewall.Current, listed: firewall.Listed, load: firewall.Load,
		lookup: func() ([]netip.Addr, firewall.Broker) {
			return firewall.Lookup(firewall.PoolName()), firewall.BrokerState()
		},
		say: say, now: time.Now,
	}
	g.pool, g.broker = g.lookup()
	return g
}

// kernel is what tells a guard that the routes or the rules have changed.
type kernel interface {
	// poke wakes the guard: 'h' to check the table at once, anything else
	// to work the rules out again.
	poke(what byte)
	// run keeps the rules loaded until it fails.
	run(g *Guard) error
}

// serve runs a guard on what the kernel tells it.
func serve(listen func() (kernel, error)) error {
	k, err := listen()
	if err != nil {
		return err
	}
	g := newGuard(k.poke)
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	go func() {
		for range hup {
			g.hangup()
		}
	}()
	go g.lookups()
	return k.run(g)
}

// foreign says, at most once a minute, that something else changed the
// rules.
func (g *Guard) foreign() {
	g.complain("foreign", "something else changed the rules; loading them again", time.Minute)
}

func (g *Guard) complain(key, text string, every time.Duration) {
	g.mu.Lock()
	now := g.now()
	last, ok := g.said[key]
	if ok && now.Sub(last) < every {
		g.mu.Unlock()
		return
	}
	g.said[key] = now
	g.mu.Unlock()
	g.say(text)
}

// lookups looks the pool and the broker up every so often, and at once when
// asked to.
func (g *Guard) lookups() {
	for {
		select {
		case <-g.look:
		case <-time.After(lookupEvery):
		}
		g.lookupOnce()
	}
}

func (g *Guard) lookupOnce() {
	defer func() {
		if r := recover(); r != nil {
			g.complain("lookup", fmt.Sprintf("the pool and the broker could not be looked up: %v", r), quiet)
		}
	}()
	pool, broker := g.lookup()
	g.mu.Lock()
	changed := !slices.Equal(pool, g.pool) || !broker.Equal(g.broker)
	g.pool, g.broker = pool, broker
	g.mu.Unlock()
	if changed {
		g.poke('p')
	}
}

// hangup looks the pool and the broker up, and checks the table, at once.
func (g *Guard) hangup() {
	select {
	case g.look <- struct{}{}:
	default:
	}
	g.poke('h')
}

// apply works out the rules, and loads them if they changed or if the kernel
// does not list them as loaded. It is whether they are in place.
func (g *Guard) apply() (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			g.fail(fmt.Errorf("%v", r))
			ok = false
		}
	}()
	g.mu.Lock()
	pool, broker := slices.Clone(g.pool), g.broker
	g.mu.Unlock()
	state, err := g.current(pool, broker)
	if err != nil {
		g.fail(err)
		return false
	}
	changed := !state.Equal(g.state)
	if !changed {
		now, listed := g.listed()
		changed = !listed || g.listing == nil || now != *g.listing
	}
	loaded := ""
	if changed {
		nonce := firewall.Nonce()
		g.transactions.Add(firewall.Comment + " " + nonce)
		listing, err := g.load(state, nonce)
		if err != nil {
			g.fail(err)
			return false
		}
		g.listing, g.state, loaded = &listing, state, "rules loaded; "
	}
	if err := writeReport(state); err != nil {
		g.fail(err)
		return false
	}
	news := fmt.Sprintf("blocking %s; gateways %s; tunnels %s; name servers %s", state.Blocked(),
		or(firewall.Elements(state.Gateways), "none"), or(strings.Join(state.Tunnels, ", "), "none"),
		or(firewall.Elements(state.NameServers()), "none"))
	if g.news == nil || news != *g.news {
		g.say(loaded + news)
	}
	if state.BareDefault && !g.bareDefault {
		g.say("a default route has no gateway, or goes through a tunnel or an unknown interface; jobs cannot use it")
	}
	g.news, g.bareDefault = &news, state.BareDefault
	g.mu.Lock()
	delete(g.said, "failed")
	g.mu.Unlock()
	return true
}

func or(s, otherwise string) string {
	if s == "" {
		return otherwise
	}
	return s
}

// fail withdraws the report, and loads rules that let nothing out but
// connections to the pool: until a pass succeeds, no job may run, and the
// rules loaded before, which may no longer fit this machine's networks, do
// not stay.
func (g *Guard) fail(err error) {
	g.state, g.listing, g.news = nil, nil, nil
	withdraw()
	g.complain("failed", "the rules could not be loaded; no job may run: "+err.Error(), quiet)
	if err := g.close(); err != nil {
		g.complain("closed", "nor could rules that let nothing out be loaded: "+err.Error(), quiet)
	}
}

// close loads rules that let nothing out but connections to the pool.
func (g *Guard) close() (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	g.mu.Lock()
	pool := slices.Clone(g.pool)
	g.mu.Unlock()
	nonce := firewall.Nonce()
	g.transactions.Add(firewall.Comment + " " + nonce)
	_, err = g.load(firewall.Closed(pool), nonce)
	return err
}

// writeReport writes the report, the cache's copy first.
func writeReport(state *firewall.State) error {
	gateways := make([]string, len(state.Gateways))
	for i, g := range state.Gateways {
		gateways[i] = g.String()
	}
	servers := make([]string, 0, len(state.Resolvers))
	for _, a := range state.NameServers() {
		servers = append(servers, a.String())
	}
	text := fmt.Sprintf("Time = %s\nBlockedNets = \"%s\"\nGateways = \"%s\"\nNameServers = \"%s\"\n", htcep.FormatFloat(htcep.Uptime()),
		state.Blocked(), strings.Join(gateways, ","), strings.Join(servers, ","))
	paths := reports()
	for i := len(paths) - 1; i >= 0; i-- {
		path := paths[i]
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil { // #nosec G301 -- as the umask allows
			return err
		}
		if err := os.WriteFile(path+".new", []byte(text), 0o666); err != nil { // #nosec G306 -- read by the other containers
			return err
		}
		if err := os.Rename(path+".new", path); err != nil {
			return err
		}
	}
	return nil
}

// Main keeps the rules loaded until it is stopped.
func Main([]string) int { return guard() }

// mainWith takes the lock, and runs the guard until it stops. A guard that
// fails withdraws the report at once; one that is stopped, or that cannot
// take the lock, leaves it to go stale.
func mainWith(takeOver func() (io.Closer, error), run func() error) int {
	lock, err := takeOver()
	if err != nil {
		fmt.Fprintf(os.Stderr, "guard: %v\n", err)
		return 1
	}
	defer func() { _ = lock.Close() }()
	defer func() {
		if r := recover(); r != nil {
			withdraw()
			panic(r)
		}
	}()
	if err := run(); err != nil {
		withdraw()
		fmt.Fprintf(os.Stderr, "guard: %v\n", err)
		return 1
	}
	return 0
}
