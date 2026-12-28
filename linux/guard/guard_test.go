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

package guard

import (
	"encoding/binary"
	"errors"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/linux/firewall"
)

func message(kind uint16, payload []byte) []byte {
	b := binary.NativeEndian.AppendUint32(nil, uint32(16+len(payload)))
	b = binary.NativeEndian.AppendUint16(b, kind)
	b = append(b, make([]byte, 10)...)
	b = append(b, payload...)
	return append(b, make([]byte, (4-len(payload)%4)%4)...)
}

func attribute(kind uint16, value []byte) []byte {
	b := binary.NativeEndian.AppendUint16(nil, uint16(4+len(value)))
	b = binary.NativeEndian.AppendUint16(b, kind)
	b = append(b, value...)
	return append(b, make([]byte, (4-len(value)%4)%4)...)
}

func nft(kind uint16, table string, family byte, comment string) []byte {
	attrs := attribute(1, []byte(table+"\x00"))
	if comment != "" {
		attrs = append(attrs, attribute(nftaTableUserdata, append([]byte{0, byte(len(comment) + 1)}, comment+"\x00"...))...)
	}
	return message(nfnlSubsysNftables<<8|kind, append([]byte{family, 0, 0, 0}, attrs...))
}

var newgen = message(nfnlSubsysNftables<<8|nftMsgNewGen, append([]byte{0, 0, 0, 0}, attribute(1, []byte{0, 0, 0, 1})...))

const (
	delTable   = 2
	newChain   = 3
	delRule    = 8
	newSetElem = 12
)

func ours() *Transactions {
	t := &Transactions{}
	t.Add("htc-ep guard 0011")
	return t
}

func cat(parts ...[]byte) []byte { return slices.Concat(parts...) }

func TestOurOwnLoadIsOurs(t *testing.T) {
	data := cat(nft(delTable, "htc_ep", nfprotoInet, "htc-ep guard ffee"), nft(0, "htc_ep", nfprotoInet, "htc-ep guard 0011"))
	if ours().Read(cat(data, nft(newChain, "htc_ep", nfprotoInet, ""), newgen)) {
		t.Error("our own load")
	}
}

func TestAFlushIsNot(t *testing.T) {
	if !ours().Read(cat(nft(delTable, "other", nfprotoInet, ""), nft(delTable, "htc_ep", nfprotoInet, "htc-ep guard 0011"), newgen)) {
		t.Error("a flush")
	}
}

func TestNorAChangeToARuleOrASet(t *testing.T) {
	for _, k := range []uint16{delRule, newSetElem} {
		if !ours().Read(cat(nft(k, "htc_ep", nfprotoInet, ""), newgen)) {
			t.Error(k)
		}
	}
}

func TestNorATableLoadedByAnother(t *testing.T) {
	if !ours().Read(cat(nft(delTable, "htc_ep", nfprotoInet, ""), nft(0, "htc_ep", nfprotoInet, "htc-ep guard 2222"), newgen)) {
		t.Error("another's table")
	}
}

func TestOtherTablesAndFamiliesDoNotCount(t *testing.T) {
	if ours().Read(cat(nft(delTable, "docker", nfprotoInet, ""), nft(delTable, "htc_ep", 2, ""), newgen)) {
		t.Error("another table or family")
	}
}

func TestATransactionMayComeInSeveralReads(t *testing.T) {
	tr := ours()
	if tr.Read(nft(delRule, "htc_ep", nfprotoInet, "")) || !tr.Read(newgen) || tr.Read(newgen) {
		t.Error("a transaction in several reads")
	}
}

func TestOnlyTheLast64LoadsAreKept(t *testing.T) {
	tr := ours()
	for range 64 {
		tr.Add("htc-ep guard 9999")
	}
	if !tr.Read(cat(nft(0, "htc_ep", nfprotoInet, "htc-ep guard 0011"), newgen)) {
		t.Error("a load 65 loads ago is still ours")
	}
}

// shared puts the report in a directory of the test's own.
func shared(t *testing.T) {
	t.Helper()
	before := report
	report = filepath.Join(t.TempDir(), "guard")
	t.Cleanup(func() { report = before })
	if err := os.WriteFile(report, []byte("Time = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func copyOf(report string) string { return filepath.Join(filepath.Dir(report), "firewall", "guard") }

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func reported(path string) bool {
	b, err := os.ReadFile(path) //nolint:gosec // below the test's directory
	return err == nil && strings.Contains(string(b), "BlockedNets")
}

// passes is Guard.apply, with the kernel left out.
type passes struct {
	*Guard
	loads   int
	loaded  []*firewall.State
	listing string
	listed  bool
	loadErr error
	current func() (*firewall.State, error)
}

func newPasses(t *testing.T) *passes {
	t.Helper()
	shared(t)
	a := &firewall.State{}
	p := &passes{listing: "as loaded", listed: true}
	p.current = func() (*firewall.State, error) { return &firewall.State{}, nil }
	listing := "as loaded"
	news := "old news"
	p.Guard = &Guard{said: map[string]time.Time{}, state: a, listing: &listing, news: &news, now: time.Now, say: func(string) {},
		current: func([]netip.Addr, firewall.Broker) (*firewall.State, error) { return p.current() },
		listed:  func() (string, bool) { return p.listing, p.listed },
		load: func(s *firewall.State, _ string) (string, error) {
			p.loads++
			p.loaded = append(p.loaded, s)
			if p.loadErr != nil {
				return "", p.loadErr
			}
			return "loaded again", nil
		}}
	return p
}

func TestTheReportIsRefreshedWhenTheKernelListsWhatWasLoaded(t *testing.T) {
	p := newPasses(t)
	if !p.apply() || p.loads != 0 || !reported(report) {
		t.Error(p.loads)
	}
	one, _ := os.ReadFile(report) //nolint:gosec // below the test's directory
	other, _ := os.ReadFile(copyOf(report))
	if string(one) != string(other) {
		t.Error("the cache's copy")
	}
}

func TestRulesThatChangedAreLoadedAgainBeforeTheReport(t *testing.T) {
	p := newPasses(t)
	p.listing = "changed by something else"
	if !p.apply() || p.loads != 1 || *p.Guard.listing != "loaded again" || !reported(report) {
		t.Error(p.loads)
	}
}

func TestRulesThatCannotBeLoadedAgainWithdrawTheReport(t *testing.T) {
	p := newPasses(t)
	p.listed = false
	p.loadErr = errors.New("the rules were loaded but are not listed")
	if p.apply() || exists(report) {
		t.Error("the report is still there")
	}
}

func TestRulesThatCannotBeWorkedOutAreReplacedByRulesThatLetNothingOut(t *testing.T) {
	p := newPasses(t)
	p.pool = []netip.Addr{a80}
	p.current = func() (*firewall.State, error) { return nil, errors.New("the settings cannot be read") }
	if p.apply() || exists(report) || p.loads != 1 || !p.loaded[0].Equal(firewall.Closed([]netip.Addr{a80})) {
		t.Error(p.loads, p.loaded)
	}
	text := firewall.Rules(p.loaded[0], firewall.Comment)
	if strings.Contains(text, "elements = { \"") || !strings.Contains(text, "ip daddr { 192.0.2.80 } tcp dport 9618 accept") {
		t.Error(text)
	}
	// The next pass that succeeds loads the rules again.
	p.current = func() (*firewall.State, error) { return &firewall.State{}, nil }
	if !p.apply() || p.loads != 2 || !reported(report) {
		t.Error(p.loads)
	}
	// The closed rules' load is the guard's own.
	if p.transactions.Read(cat(nft(0, "htc_ep", nfprotoInet, p.transactions.ours[0]), newgen)) {
		t.Error("the closed rules' load is foreign")
	}
}

func TestAPanicWhileClosingIsSurvived(t *testing.T) {
	p := newPasses(t)
	var said []string
	p.say = func(s string) { said = append(said, s) }
	p.current = func() (*firewall.State, error) { return nil, errors.New("unexpected") }
	p.load = func(*firewall.State, string) (string, error) { panic("nft") }
	if p.apply() || len(said) != 2 || said[1] != "nor could rules that let nothing out be loaded: nft" {
		t.Error(said)
	}
}

func TestAnUnexpectedErrorWithdrawsTheReportAndIsSurvived(t *testing.T) {
	for _, failure := range []func() (*firewall.State, error){
		func() (*firewall.State, error) { return nil, errors.New("unexpected") },
		func() (*firewall.State, error) { panic("unexpected") },
	} {
		p := newPasses(t)
		if err := os.MkdirAll(filepath.Dir(copyOf(report)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(copyOf(report), []byte("Time = 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		p.current = failure
		if p.apply() || exists(report) || exists(copyOf(report)) || p.state != nil {
			t.Error("the report, or the cache's copy, is still there")
		}
	}
}

func TestTheReport(t *testing.T) {
	shared(t)
	s := &firewall.State{}
	s.Gateways = []netip.Addr{netip.MustParseAddr("203.0.113.253"), netip.MustParseAddr("203.0.113.254")}
	s.Local = []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}
	if err := writeReport(s); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(report) //nolint:gosec // below the test's directory
	_, rest, _ := strings.Cut(string(b), "\n")
	if !strings.HasPrefix(string(b), "Time = ") || rest != `BlockedNets = "0.0.0.0/8,10.0.0.0/8,100.64.0.0/10,127.0.0.0/8,168.63.129.16/32,169.254.0.0/16,`+
		`172.16.0.0/12,192.0.0.0/24,192.168.0.0/16,198.18.0.0/15,203.0.113.0/24,224.0.0.0/4,240.0.0.0/4"`+"\n"+
		`Gateways = "203.0.113.253,203.0.113.254"`+"\n"+`NameServers = ""`+"\n" {
		t.Error(string(b))
	}
}

func TestWhatIsSaid(t *testing.T) {
	p := newPasses(t)
	var said []string
	p.say = func(s string) { said = append(said, s) }
	p.state, p.news = nil, nil
	s := &firewall.State{}
	s.Gateways, s.Tunnels, s.BareDefault = []netip.Addr{netip.MustParseAddr("203.0.113.254")}, []string{"tun0", "wg0"}, true
	p.current = func() (*firewall.State, error) { return s, nil }
	p.apply()
	p.listing = "loaded again"
	p.apply()
	if !slices.Equal(said, []string{"rules loaded; blocking " + s.Blocked() + "; gateways 203.0.113.254; tunnels tun0, wg0; name servers none",
		"a default route has no gateway, or goes through a tunnel or an unknown interface; jobs cannot use it"}) {
		t.Error(said)
	}
}

func TestAComplaintIsNotRepeatedTooSoon(t *testing.T) {
	now := time.Unix(1000, 0)
	var said []string
	g := &Guard{said: map[string]time.Time{}, now: func() time.Time { return now }, say: func(s string) { said = append(said, s) }}
	g.complain("x", "one", quiet)
	now = now.Add(quiet - time.Second)
	g.complain("x", "two", quiet)
	g.complain("y", "three", quiet)
	now = now.Add(time.Second)
	g.complain("x", "four", quiet)
	if !slices.Equal(said, []string{"one", "three", "four"}) {
		t.Error(said)
	}
}

func TestOtherRulesAreReportedOnceAMinute(t *testing.T) {
	now := time.Unix(1000, 0)
	var said []string
	g := &Guard{said: map[string]time.Time{}, now: func() time.Time { return now }, say: func(s string) { said = append(said, s) }}
	g.foreign()
	now = now.Add(59 * time.Second)
	g.foreign()
	now = now.Add(time.Second)
	g.foreign()
	if len(said) != 2 || said[0] != "something else changed the rules; loading them again" {
		t.Error(said)
	}
}

// What a guard that fails leaves behind.

type devnull struct{}

func (devnull) Close() error { return nil }

func taken() (io.Closer, error) { return devnull{}, nil }

func TestAGuardThatFailsWithdrawsTheReport(t *testing.T) {
	shared(t)
	if mainWith(taken, func() error { return errors.New("unexpected") }) != 1 || exists(report) {
		t.Error("the report is still there")
	}
	shared(t)
	func() {
		defer func() { _ = recover() }()
		mainWith(taken, func() error { panic("unexpected") })
	}()
	if exists(report) {
		t.Error("the report is still there after a panic")
	}
}

func TestAGuardThatIsStoppedLeavesItToGoStale(t *testing.T) {
	shared(t)
	if mainWith(taken, func() error { return nil }) != 0 || !exists(report) {
		t.Error("the report is gone")
	}
}

func TestAGuardThatWaitsForTheLockLeavesTheReportAlone(t *testing.T) {
	shared(t)
	waiting := func() (io.Closer, error) { return nil, errors.New("stopped") }
	if mainWith(waiting, func() error { t.Error("ran"); return nil }) != 1 || !exists(report) {
		t.Error("the report is gone")
	}
}

var a80, a81 = netip.MustParseAddr("192.0.2.80"), netip.MustParseAddr("192.0.2.81")

func TestALookupThatFailsIsSurvived(t *testing.T) {
	var said, poked []string
	calls := 0
	g := &Guard{said: map[string]time.Time{}, now: time.Now, say: func(s string) { said = append(said, s) },
		poke: func(b byte) { poked = append(poked, string(b)) },
		lookup: func() ([]netip.Addr, firewall.Broker) {
			calls++
			if calls == 1 {
				panic("unexpected")
			}
			return []netip.Addr{a80}, firewall.Broker{Port: 9618, Addresses: []netip.Addr{a81}}
		}}
	g.lookupOnce()
	g.lookupOnce()
	g.lookupOnce()
	if !slices.Equal(g.pool, []netip.Addr{a80}) || !g.broker.Equal(firewall.Broker{Port: 9618, Addresses: []netip.Addr{a81}}) {
		t.Error(g.pool, g.broker)
	}
	if !slices.Equal(poked, []string{"p"}) {
		t.Error(poked)
	}
	if !slices.Equal(said, []string{"the pool and the broker could not be looked up: unexpected"}) {
		t.Error(said)
	}
}

func TestAHangupLooksUpAndChecksAtOnce(t *testing.T) {
	var poked []byte
	g := &Guard{look: make(chan struct{}, 1), poke: func(b byte) { poked = append(poked, b) }}
	g.hangup()
	g.hangup()
	select {
	case <-g.look:
	default:
		t.Error("no lookup")
	}
	if string(poked) != "hh" {
		t.Error(string(poked))
	}
}
