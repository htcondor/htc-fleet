package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Rollout is how far an update of htc-zygote has come.
type Rollout struct {
	Digest    string
	Version   string
	LastOffer time.Time // zero if no host has been offered it
	StoppedAt time.Time // zero unless it is stopped
	Reason    string    // why it is stopped
	Failed    []string  // the hosts that could not install it, when it stopped
	// Excused are hosts that could not install it when staff resumed it.
	// They are not offered it in turn again, and their failures do not
	// stop it.
	Excused []string
}

// Rollout returns the record of an update, which is made if there is none.
func (s *Store) Rollout(ctx context.Context, digest, version string) (*Rollout, error) {
	r := &Rollout{Digest: digest, Version: version}
	err := s.tx(ctx, func(t *sql.Tx) error {
		res, err := t.ExecContext(ctx, `INSERT INTO updates (digest, version) VALUES (?,?) ON CONFLICT DO NOTHING`, digest, version)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n > 0 {
			return errors.Join(err, s.audit(ctx, t, Service, UpdateFound, "", "Version "+version+".", Fields{"Version": version, "Digest": digest}))
		}
		var last, stopped int64
		var failed, excused string
		err = t.QueryRowContext(ctx, `SELECT last_offer, stopped_at, reason, failed, excused FROM updates WHERE digest = ?`, digest).
			Scan(&last, &stopped, &r.Reason, &failed, &excused)
		r.LastOffer, r.StoppedAt = fromMillis(last), fromMillis(stopped)
		r.Failed, r.Excused = strings.Fields(failed), strings.Fields(excused)
		return err
	})
	return r, err
}

// Offer records that hosts are offered an update. Unless last is zero, it is
// the time from which the next offer is counted.
func (s *Store) Offer(ctx context.Context, digest, version string, hosts []string, last time.Time) error {
	now := millis(s.now())
	return s.tx(ctx, func(t *sql.Tx) error {
		for _, id := range hosts {
			if _, err := t.ExecContext(ctx, `UPDATE hosts SET offered = ?, offered_at = ? WHERE id = ?`, digest, now, id); err != nil {
				return err
			}
			if err := s.audit(ctx, t, Service, UpdateOffered, id, "Version "+version+".", Fields{"Version": version, "Digest": digest}); err != nil {
				return err
			}
		}
		if last.IsZero() {
			return nil
		}
		_, err := t.ExecContext(ctx, `UPDATE updates SET last_offer = ? WHERE digest = ?`, millis(last), digest)
		return err
	})
}

// OfferNow offers an update to one active host that has yet to be offered
// it, as a person asked, without counting toward the turns of the others.
func (s *Store) OfferNow(ctx context.Context, a Actor, digest, version, id string) error {
	now := millis(s.now())
	f := Fields{"Version": version, "Digest": digest}
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := execOne(ctx, t, ErrState, `UPDATE hosts SET offered = ?, offered_at = ? WHERE id = ? AND state = 'active' AND offered != ?`,
			digest, now, id, digest); err != nil {
			return err
		}
		if err := s.audit(ctx, t, a, MachineUpdateNow, id, "Version "+version+".", f); err != nil {
			return err
		}
		return s.audit(ctx, t, Service, UpdateOffered, id, "Version "+version+".", f)
	})
}

// StopUpdate takes an update back from every host. failed are the hosts that
// could not install it.
func (s *Store) StopUpdate(ctx context.Context, r *Rollout, reason string, failed []string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := execOne(ctx, t, ErrState, `UPDATE updates SET stopped_at = ?, reason = ?, failed = ? WHERE digest = ? AND stopped_at = 0`,
			millis(s.now()), reason, strings.Join(failed, " "), r.Digest); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `UPDATE hosts SET offered = '', offered_at = 0 WHERE offered = ?`, r.Digest); err != nil {
			return err
		}
		return s.audit(ctx, t, Service, UpdateStopped, "", fmt.Sprintf("Version %s: %s", r.Version, reason),
			Fields{"Version": r.Version, "Digest": r.Digest, "Reason": reason})
	})
}

// ResumeUpdate lets an update be offered again, from the start: the next
// host is offered it at once. It goes to every host but those that could not
// install it when it stopped, and those excused before. They are excused:
// offered it again only if a person asks, and their failures do not stop it
// again.
func (s *Store) ResumeUpdate(ctx context.Context, a Actor, digest string) error {
	return s.tx(ctx, func(t *sql.Tx) error {
		var version, failed, excused string
		var stopped int64
		if err := t.QueryRowContext(ctx, `SELECT version, stopped_at, failed, excused FROM updates WHERE digest = ?`, digest).
			Scan(&version, &stopped, &failed, &excused); errors.Is(err, sql.ErrNoRows) {
			return ErrState
		} else if err != nil {
			return err
		}
		if stopped == 0 {
			return ErrState
		}
		all := slices.Concat(strings.Fields(excused), strings.Fields(failed))
		slices.Sort(all)
		all = slices.Compact(all)
		if _, err := t.ExecContext(ctx, `UPDATE updates SET stopped_at = 0, reason = '', failed = '', excused = ?, last_offer = 0 WHERE digest = ?`,
			strings.Join(all, " "), digest); err != nil {
			return err
		}
		f := Fields{"Version": version, "Digest": digest}
		if failed != "" {
			f["Excused"] = failed
		}
		return s.audit(ctx, t, a, UpdateResumed, "", "Version "+version+".", f)
	})
}
