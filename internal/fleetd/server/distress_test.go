package server

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/internal/fleetd/testhost"
	"github.com/htcondor/htc-fleet/release"
	"github.com/htcondor/htc-fleet/windows/distress"
)

// A machine that staff registered by its key says what it is in its first
// report.
func TestWindowsRegistered(t *testing.T) {
	f := newFleet(t)
	f.withWindows()
	staff := f.staff()
	h := f.newHost("pc")
	var out struct {
		ID string `json:"machine_id"`
	}
	staff.expect(200, "POST", "/keys", map[string]any{"public_key": release.FormatPublicKey(h.Public()), "label": "pc", "profile": "default"}, &out)
	if err := h.Login(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, key := newKey(t)
	h.Machine.Host, h.Machine.ReportingKey = release.HostWSL, release.FormatPublicKey(key.PublicKey())
	if err := f.follows(h); err != nil {
		t.Fatal(err)
	}
	if m := staff.machine(out.ID); m.State.Key != "attention" || m.Machine.Host != release.HostWSL {
		t.Errorf("%+v", m.State)
	}
	if status, text := f.distress(key, time.Now(), "down"); status != http.StatusNoContent {
		t.Errorf("a report: %d %s", status, text)
	}
}

// distress sends a report as the Windows side does.
func (f *fleet) distress(key *mldsa.PrivateKey, at time.Time, problem string) (int, string) {
	f.t.Helper()
	body, err := distress.New(key, distress.Report{Time: at, Problem: problem})
	if err != nil {
		f.t.Fatal(err)
	}
	return f.postDistress(body)
}

func (f *fleet) postDistress(body []byte) (int, string) {
	f.t.Helper()
	req, err := http.NewRequestWithContext(context.WithoutCancel(f.t.Context()), http.MethodPost, f.url+api.DistressPath, bytes.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	resp, err := f.client().Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	return resp.StatusCode, string(text)
}

func TestDistress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFleet(t)
		f.withWindows()
		owner, staff := f.owner(), f.staff()
		pc, key := f.windowsPC()
		want := func(what string, status int, gotStatus int, text string) {
			t.Helper()
			if gotStatus != status {
				t.Errorf("%s: %d %s, want %d", what, gotStatus, text, status)
			}
		}
		code, text := f.distress(key, time.Now(), "down")
		want("before it is accepted", http.StatusForbidden, code, text)
		f.accept(owner, pc)
		id := pc.Token.HostID
		if err := f.follows(pc); err != nil {
			t.Fatal(err)
		}
		for _, page := range []string{owner.expect(200, "GET", "/machines/"+id, nil, nil), staff.expect(200, "GET", "/fleet", nil, nil)} {
			if strings.Contains(page, pc.Machine.ReportingKey) {
				t.Error("the key is shown")
			}
		}

		time.Sleep(15 * time.Minute)
		first, err := distress.New(key, distress.Report{Time: time.Now(), Problem: "the distribution has\u202e not run", Log: []string{"one", "two"}})
		if err != nil {
			t.Fatal(err)
		}
		code, text = f.postDistress(bytes.Replace(first, []byte("not run"), []byte("now run"), 1))
		want("a changed report", http.StatusForbidden, code, text)
		code, text = f.postDistress(first)
		want("the first", http.StatusNoContent, code, text)
		for _, who := range []*browser{owner, staff} {
			m := who.machine(id)
			if len(m.Distress) != 1 || m.Distress[0].Problem != "the distribution has not run" || !slices.Equal(m.Distress[0].Log, []string{"one", "two"}) {
				t.Errorf("the page has %+v", m.Distress)
			}
			if m.State.Key != "distress" || m.State.Tone != "bad" || !strings.Contains(m.State.Text, "has not run") {
				t.Errorf("state %+v", m.State)
			}
			if !slices.ContainsFunc(m.Events, func(e webEvent) bool { return strings.Contains(e.Text, "has not run") }) {
				t.Errorf("events %+v", m.Events)
			}
		}

		// No report counts twice, and there are few of them.
		code, text = f.postDistress(first)
		want("the first again", http.StatusConflict, code, text)
		code, text = f.distress(key, time.Now().Add(time.Minute), "down")
		want("one soon after", http.StatusTooManyRequests, code, text)
		time.Sleep(2 * time.Hour)
		code, text = f.postDistress(first)
		want("the first later", http.StatusConflict, code, text)
		code, text = f.distress(key, time.Now().Add(2*time.Hour), "down")
		want("one from the future", http.StatusConflict, code, text)
		for range 12 {
			code, text = f.distress(key, time.Now(), "still down")
			want("one later", http.StatusNoContent, code, text)
			time.Sleep(6 * time.Hour)
		}
		owner = f.owner() // the first session ended meanwhile
		if n := len(owner.machine(id).Distress); n != 10 {
			t.Errorf("%d reports are kept", n)
		}

		// The key opens nothing else, and only the key of this machine counts.
		_, other := newKey(t)
		code, text = f.distress(other, time.Now(), "down")
		want("another key", http.StatusForbidden, code, text)
		pc.Machine.ReportingKey = release.FormatPublicKey(other.PublicKey())
		if err := pc.Login(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := f.follows(pc); err != nil {
			t.Fatal(err)
		}
		if m := owner.machine(id); m.State.Key == "distress" {
			t.Error("the machine is back, and its state does not show it")
		}
		code, text = f.distress(other, time.Now(), "down")
		want("a key given later", http.StatusForbidden, code, text)
		code, text = f.distress(key, time.Now(), "down")
		want("the key from the enrollment", http.StatusNoContent, code, text)

		owner.post("/machines/"+id+"/revoke", map[string]any{})
		time.Sleep(6 * time.Hour)
		code, text = f.distress(key, time.Now(), "down")
		want("a revoked machine", http.StatusForbidden, code, text)

		code, text = f.postDistress([]byte("Kind = distress\n"))
		want("no report", http.StatusBadRequest, code, text)
		code, text = f.postDistress(bytes.Repeat([]byte("x"), distress.MaxBody+1))
		want("a large one", http.StatusRequestEntityTooLarge, code, text)
		for range 40 {
			code, text = f.postDistress(nil)
		}
		want("many", http.StatusTooManyRequests, code, text)
	})
}

// hostByKey is the machine that a reporting key's reports go to, or "".
func (f *fleet) hostByKey(key *mldsa.PrivateKey) string {
	f.t.Helper()
	h, err := f.srv.store.HostByReportingKey(f.t.Context(), key.PublicKey())
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			f.t.Fatal(err)
		}
		return ""
	}
	return h.ID
}

// An enrollment replaces the key. A PC that comes back as another machine
// takes its key along once the first machine is revoked.
func TestReportingKeyEnrolledAgain(t *testing.T) {
	f := newFleet(t)
	owner := f.owner()
	pc, key := f.windowsPC()
	f.accept(owner, pc)
	if f.hostByKey(key) != pc.Token.HostID {
		t.Error("the key is not bound")
	}
	_, next := newKey(t)
	pc.Machine.ReportingKey = release.FormatPublicKey(next.PublicKey())
	if err := pc.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.hostByKey(key) != "" || f.hostByKey(next) != pc.Token.HostID {
		t.Error("the key of the second enrollment is not the one bound")
	}
	again := f.newHost("pc")
	again.Machine = pc.Machine
	if err := again.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.accept(owner, again)
	if f.hostByKey(next) != pc.Token.HostID {
		t.Error("the key went to the second machine while the first has it")
	}
	if !slices.ContainsFunc(owner.machine(again.Token.HostID).Events, func(e webEvent) bool { return strings.Contains(e.Text, "another machine's") }) {
		t.Error("the second machine's events do not say that its key is another's")
	}
	owner.post("/machines/"+pc.Token.HostID+"/revoke", map[string]any{})
	if f.hostByKey(next) != "" {
		t.Error("the key is still a revoked machine's")
	}
	if err := f.follows(again); err != nil {
		t.Fatal(err)
	}
	if f.hostByKey(next) != again.Token.HostID {
		t.Error("the key is not the second machine's after the first was revoked")
	}
}

// A reporting key is bound to one machine: another that gives it does not
// get it, and the first goes on getting its reports.
func TestReportingKeyOneMachine(t *testing.T) {
	f := newFleet(t)
	f.withWindows()
	owner, other := f.owner(), f.signIn("oscar", "members")
	pc, key := f.windowsPC()
	f.accept(owner, pc)
	if err := f.follows(pc); err != nil {
		t.Fatal(err)
	}

	// One that gives the key in its reports, and one that enrolls with it.
	reports := f.joined(other, "reports")
	reports.Machine.Host, reports.Machine.ReportingKey = release.HostWSL, pc.Machine.ReportingKey
	if err := f.follows(reports); err != nil {
		t.Fatal(err)
	}
	enrolls := f.newHost("enrolls")
	enrolls.Machine = pc.Machine
	if err := enrolls.Enroll(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.accept(other, enrolls)
	if err := f.follows(enrolls); err != nil {
		t.Fatal(err)
	}
	if got := f.hostByKey(key); got != pc.Token.HostID {
		t.Errorf("the key's reports go to %q", got)
	}
	if status, text := f.distress(key, time.Now(), "down"); status != http.StatusNoContent {
		t.Fatalf("a report: %d %s", status, text)
	}
	if m := owner.machine(pc.Token.HostID); len(m.Distress) != 1 {
		t.Errorf("the first machine has %+v", m.Distress)
	}
	for name, h := range map[string]*testhost.Host{"reports": reports, "enrolls": enrolls} {
		m := other.machine(h.Token.HostID)
		if len(m.Distress) != 0 {
			t.Errorf("%s has %+v", name, m.Distress)
		}
		var n int
		for _, e := range m.Events {
			if strings.Contains(e.Text, "another machine's") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%s's events say %d times that its key is another's: %+v", name, n, m.Events)
		}
	}
}
