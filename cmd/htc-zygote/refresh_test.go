package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"testing"
)

func TestRefresh(t *testing.T) {
	const stale = "a unit is from another version"
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for name, c := range map[string]struct {
		outside error
		after   string
		want    string
	}{
		"rewritten":       {nil, "", ""},
		"still stale":     {nil, "the slice is from another version", "the slice is from another version"},
		"systemd refused": {errors.New("access denied"), stale, stale + " (could not rewrite them: access denied)"},
	} {
		t.Run(name, func(t *testing.T) {
			ran := false
			got := refresh(t.Context(), log, stale, func(context.Context) error { ran = true; return c.outside },
				func() string { return c.after })
			if !ran || got != c.want {
				t.Errorf("ran %v, notice %q", ran, got)
			}
		})
	}
}

// Once this version works, the files of the installation are rewritten, and
// the agent starts again only if systemd, under which it runs, now starts it
// from elsewhere.
func TestSettle(t *testing.T) {
	const (
		stale   = "/usr/local/lib/htc-zygote is from an earlier version"
		problem = "SELinux is enforcing and htc-zygote runs as init_t"
	)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for name, c := range map[string]struct {
		systemd, selfUpdate bool
		stale               string
		refreshErr          error
		moved               bool
		movedErr            error
		problem             string
		refreshed, asked    bool
		again               bool
		notices             []string
	}{
		"moved":                 {systemd: true, selfUpdate: true, stale: stale, moved: true, refreshed: true, asked: true, again: true, notices: []string{""}},
		"refresh failed":        {systemd: true, selfUpdate: true, stale: stale, refreshErr: errors.New("no"), refreshed: true, asked: true, notices: []string{stale + " (could not rewrite them: no)"}},
		"systemd has old units": {systemd: true, selfUpdate: true, stale: stale, refreshed: true, asked: true, notices: []string{""}},
		"systemd cannot say":    {systemd: true, selfUpdate: true, stale: stale, moved: true, movedErr: errors.New("no D-Bus"), refreshed: true, asked: true, notices: []string{""}},
		"not under systemd":     {selfUpdate: true, stale: stale, moved: true, refreshed: true, notices: []string{""}},
		"no self-update":        {systemd: true, stale: stale, asked: true},
		"installer over legacy": {systemd: true, selfUpdate: true, moved: true, asked: true, again: true},
		"selinux":               {systemd: true, selfUpdate: true, problem: problem, asked: true, notices: []string{problem}},
		"selinux and stale":     {systemd: true, stale: stale, problem: problem, asked: true, notices: []string{stale + "; " + problem}},
	} {
		t.Run(name, func(t *testing.T) {
			var refreshed, asked bool
			var notices []string
			again := installation{
				underSystemd: c.systemd,
				stale: func() string {
					if refreshed && c.refreshErr == nil {
						return ""
					}
					return c.stale
				},
				selfUpdate:     func(context.Context) bool { return c.selfUpdate },
				refreshOutside: func(context.Context) error { refreshed = true; return c.refreshErr },
				moved: func(context.Context) (bool, error) {
					asked = true
					if c.movedErr != nil {
						return false, c.movedErr
					}
					return c.moved, nil
				},
				selinuxProblem: func() string { return c.problem },
			}.settle(t.Context(), log, func(n string) { notices = append(notices, n) })
			if again != c.again || refreshed != c.refreshed || asked != c.asked || !slices.Equal(notices, c.notices) {
				t.Errorf("again %v, refreshed %v, asked systemd %v, notices %q", again, refreshed, asked, notices)
			}
		})
	}
}
