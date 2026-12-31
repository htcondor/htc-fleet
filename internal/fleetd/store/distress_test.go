package store

import (
	"errors"
	"testing"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/release"
)

// A reporting key is bound to one machine that is not revoked.
func TestReportingKeyOneMachine(t *testing.T) {
	s := open(t)
	ctx := t.Context()
	a := Actor{Principal: "olive", Name: "Olive"}
	register := func(label string) *Host {
		t.Helper()
		key, err := release.GenerateKey()
		noErr(t, err)
		h, err := s.Register(ctx, a, key.PublicKey(), label, "p")
		noErr(t, err)
		return h
	}
	reporting, err := release.GenerateKey()
	noErr(t, err)
	pub := reporting.PublicKey()
	report := func(h *Host) {
		t.Helper()
		st := &api.Status{Machine: api.Machine{ReportingKey: release.FormatPublicKey(pub)}}
		noErr(t, s.SaveStatus(ctx, h.ID, st, func(*api.Status) []string { return nil }))
	}
	by := func() (string, error) {
		t.Helper()
		h, err := s.HostByReportingKey(ctx, pub)
		if err != nil {
			return "", err
		}
		return h.ID, nil
	}
	refusals := func(h *Host) int {
		t.Helper()
		events, err := s.Events(ctx, h.ID, maxEvents)
		noErr(t, err)
		n := 0
		for _, e := range events {
			if e.Text == keyElsewhere {
				n++
			}
		}
		return n
	}

	first, second := register("first"), register("second")
	report(first)
	report(second)
	report(second)
	if id, err := by(); err != nil || id != first.ID {
		t.Errorf("the key is %q's (%v), want the first's", id, err)
	}
	if n := refusals(second); n != 1 {
		t.Errorf("the second's events say %d times that the key is another's", n)
	}
	if n := refusals(first); n != 0 {
		t.Errorf("the first's events say %d times that the key is another's", n)
	}
	noErr(t, s.SaveDistress(ctx, first.ID, pub, &Distress{Claimed: time.Now(), Problem: "down"}))
	if err := s.SaveDistress(ctx, second.ID, pub, &Distress{Claimed: time.Now().Add(time.Minute), Problem: "down"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a report for the second: %v", err)
	}

	// A database of an earlier version may have bound it to both.
	_, err = s.db.ExecContext(ctx, `INSERT INTO reporting_keys (host_id, thumbprint, public_key, bound_at) VALUES (?,?,?,?)`,
		second.ID, api.KeyThumbprint(pub), release.FormatPublicKey(pub), millis(time.Now()))
	noErr(t, err)
	if id, err := by(); !errors.Is(err, ErrKeyShared) {
		t.Errorf("a key that two machines have is %q's (%v)", id, err)
	}
	noErr(t, s.Revoke(ctx, a, first.ID))
	if id, err := by(); err != nil || id != second.ID {
		t.Errorf("with the first revoked the key is %q's (%v)", id, err)
	}
	noErr(t, s.Revoke(ctx, a, second.ID))
	if _, err := by(); !errors.Is(err, ErrNotFound) {
		t.Errorf("with both revoked: %v", err)
	}

	// The PC enrolls again, as a new machine, and goes on from its last
	// report.
	h, err := s.Claim(ctx, a, &Enrollment{ClientID: client(t, s), reportingKey: release.FormatPublicKey(pub)}, "again", "p", BasisCode)
	noErr(t, err)
	if id, err := by(); err != nil || id != h.ID {
		t.Errorf("after enrolling again the key is %q's (%v)", id, err)
	}
	if n := refusals(h); n != 0 {
		t.Errorf("the new machine's events say %d times that the key is another's", n)
	}
	if err := s.SaveDistress(ctx, h.ID, pub, &Distress{Claimed: time.Now().Add(-time.Minute), Problem: "down"}); !errors.Is(err, ErrNotNewer) {
		t.Errorf("a report older than the last: %v", err)
	}
}

// A machine that waits for staff has the key that it enrolled with, and
// another that enrolls with it does not get it.
func TestReportingKeyAwaiting(t *testing.T) {
	s := open(t)
	ctx := t.Context()
	reporting, err := release.GenerateKey()
	noErr(t, err)
	pub := reporting.PublicKey()
	claim := func(who, basis string) *Host {
		t.Helper()
		h, err := s.Claim(ctx, Actor{Principal: who}, &Enrollment{ClientID: client(t, s), reportingKey: release.FormatPublicKey(pub)}, who, "p", basis)
		noErr(t, err)
		return h
	}
	waiting := claim("pat", "")
	if waiting.State != StateAwaiting {
		t.Fatalf("state %s", waiting.State)
	}
	if _, err := s.HostByReportingKey(ctx, pub); !errors.Is(err, ErrNotFound) {
		t.Errorf("a machine that waits: %v", err)
	}
	active := claim("olive", BasisCode)
	if _, err := s.HostByReportingKey(ctx, pub); !errors.Is(err, ErrNotFound) {
		t.Errorf("the key went to the second machine: %v", err)
	}
	var n int
	noErr(t, s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM reporting_keys WHERE host_id = ?`, active.ID).Scan(&n))
	if n != 0 {
		t.Error("the key is bound to the second machine")
	}
}
