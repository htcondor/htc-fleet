package store

import (
	"context"
	"crypto/mldsa"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/release"
)

// distressSchema holds the keys that the Windows side of hosts signs its
// reports with, and the last of those reports. claimed_at is the time that the
// newest report accepted with a key gives.
const distressSchema = `
CREATE TABLE IF NOT EXISTS reporting_keys (
	host_id    TEXT PRIMARY KEY REFERENCES hosts(id) ON DELETE CASCADE,
	thumbprint TEXT NOT NULL,
	public_key TEXT NOT NULL,
	bound_at   INTEGER NOT NULL,
	claimed_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS reporting_keys_thumbprint ON reporting_keys(thumbprint);
CREATE TABLE IF NOT EXISTS distress (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	host_id    TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
	at         INTEGER NOT NULL,
	claimed_at INTEGER NOT NULL,
	problem    TEXT NOT NULL,
	log        TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS distress_host ON distress(host_id, id);
`

// Bounds on distress reports. A PC sends one every six hours.
const (
	maxDistress   = 10 // kept for each host
	distressEvery = time.Hour
	// How far the time that a report gives may be from the present.
	distressAhead = time.Hour
	distressOld   = 24 * time.Hour
)

// Why SaveDistress does not take a report.
var (
	ErrNotNewer = errors.New("a later report was taken already, or this one's time is off")
	ErrTooSoon  = errors.New("a report was taken not long ago")
)

// ErrKeyShared is why HostByReportingKey finds no host for a key that more
// than one machine has.
var ErrKeyShared = errors.New("more than one machine has this reporting key")

// Distress is a report of a host's Windows side, when its distribution did
// not run.
type Distress struct {
	At      time.Time // when it came
	Claimed time.Time // when it was made, by the PC's clock
	Problem string
	Log     []string
}

// apart takes the reporting key out of what a machine says of itself. The key
// is kept in reporting_keys alone.
func apart(m api.Machine) (api.Machine, string) {
	key := m.ReportingKey
	m.ReportingKey = ""
	return m, key
}

// keyElsewhere is what a host's events say when the reporting key that it
// gave is another machine's.
const keyElsewhere = "Windows problems of this PC are not reported: the reporting key that it gave is another machine's. " +
	"When that machine is revoked, the key is this one's."

// bindKey keeps the reporting key that a host gave, if it gave one. One that
// it gave before stays, unless replace is true: an enrollment replaces it.
//
// A key belongs to one machine that is not revoked. One that another such
// machine has is not bound: the host's events say so, once, and it is not an
// error. A PC that enrolls again after its machine was revoked takes its key
// along.
func (s *Store) bindKey(ctx context.Context, t *sql.Tx, host, key string, replace bool) error {
	if key == "" {
		return nil
	}
	pub, err := release.ParsePublicKey(key)
	if err != nil {
		return nil //nolint:nilerr // as if it gave none
	}
	thumbprint := api.KeyThumbprint(pub)
	if !replace {
		var n int
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM reporting_keys WHERE host_id = ?`, host).Scan(&n); err != nil || n > 0 {
			return err
		}
	}
	var other string
	err = t.QueryRowContext(ctx, `SELECT k.host_id FROM reporting_keys k JOIN hosts h ON h.id = k.host_id
		WHERE k.thumbprint = ? AND k.host_id != ? AND h.state != 'revoked' LIMIT 1`, thumbprint, host).Scan(&other)
	switch {
	case err == nil:
		return s.keyRefused(ctx, t, host, other, thumbprint)
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	// A PC that enrolls again as another host goes on from the last report.
	query := `INSERT INTO reporting_keys (host_id, thumbprint, public_key, bound_at, claimed_at)
		VALUES (?1, ?2, ?3, ?4, COALESCE((SELECT MAX(claimed_at) FROM reporting_keys WHERE thumbprint = ?2), 0)) ON CONFLICT (host_id) DO `
	if replace {
		query += `UPDATE SET thumbprint = excluded.thumbprint, public_key = excluded.public_key, bound_at = excluded.bound_at,
			claimed_at = excluded.claimed_at WHERE thumbprint != excluded.thumbprint`
	} else {
		query += `NOTHING`
	}
	_, err = t.ExecContext(ctx, query, host, thumbprint, release.FormatPublicKey(pub), millis(s.now()))
	return err
}

// keyRefused notes, once, that a host gave the reporting key of another.
func (s *Store) keyRefused(ctx context.Context, t *sql.Tx, host, other, thumbprint string) error {
	var n int
	if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM host_events WHERE host_id = ? AND text = ?`, host, keyElsewhere).Scan(&n); err != nil || n > 0 {
		return err
	}
	s.logger().Warn("a machine gave a reporting key that another machine has; it is not bound",
		"host", host, "bound_to", other, "key", thumbprint)
	return s.addEvents(ctx, t, host, s.now(), []string{keyElsewhere})
}

// HostByReportingKey finds the active host that a reporting key belongs to.
// It returns ErrKeyShared if more than one machine that is not revoked has
// the key, which bindKey no longer allows but a database of an earlier
// version may hold.
func (s *Store) HostByReportingKey(ctx context.Context, pub *mldsa.PublicKey) (*Host, error) {
	thumbprint := api.KeyThumbprint(pub)
	var ids []string
	err := each(ctx, s.conn(ctx), func(scan func(...any) error) error {
		var id string
		if err := scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	}, `SELECT k.host_id FROM reporting_keys k JOIN hosts h ON h.id = k.host_id
		WHERE k.thumbprint = ? AND h.state != 'revoked' ORDER BY k.host_id`, thumbprint)
	switch {
	case err != nil:
		return nil, err
	case len(ids) == 0:
		return nil, ErrNotFound
	case len(ids) > 1:
		s.logger().Warn("a reporting key is bound to more than one machine; its reports are refused until all but one are revoked",
			"hosts", ids, "key", thumbprint)
		return nil, ErrKeyShared
	}
	return hostBy(ctx, s.conn(ctx), `state = 'active' AND id = ?`, ids[0])
}

// SaveDistress takes a report of a host that pub signed, and drops the oldest
// beyond maxDistress. Each report must give a later time than the last.
func (s *Store) SaveDistress(ctx context.Context, host string, pub *mldsa.PublicKey, d *Distress) error {
	now := s.now()
	return s.tx(ctx, func(t *sql.Tx) error {
		if err := mustBeActive(ctx, t, host); err != nil {
			return err
		}
		var claimed, last int64
		err := t.QueryRowContext(ctx, `SELECT claimed_at, COALESCE((SELECT MAX(at) FROM distress WHERE host_id = ?1), 0)
			FROM reporting_keys WHERE host_id = ?1 AND thumbprint = ?2`, host, api.KeyThumbprint(pub)).Scan(&claimed, &last)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		switch {
		case millis(d.Claimed) <= claimed, d.Claimed.After(now.Add(distressAhead)), d.Claimed.Before(now.Add(-distressOld)):
			return ErrNotNewer
		case last != 0 && now.Sub(fromMillis(last)) < distressEvery:
			return ErrTooSoon
		}
		if _, err := t.ExecContext(ctx, `UPDATE reporting_keys SET claimed_at = ? WHERE thumbprint = ?`, millis(d.Claimed), api.KeyThumbprint(pub)); err != nil {
			return err
		}
		lines := d.Log
		if lines == nil {
			lines = []string{}
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO distress (host_id, at, claimed_at, problem, log) VALUES (?,?,?,?,?)`,
			host, millis(now), millis(d.Claimed), d.Problem, toJSON(lines)); err != nil {
			return err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM distress WHERE host_id = ?1 AND id NOT IN
			(SELECT id FROM distress WHERE host_id = ?1 ORDER BY id DESC LIMIT ?2)`, host, maxDistress); err != nil {
			return err
		}
		return s.addEvents(ctx, t, host, now, []string{"Windows reported a problem: " + d.Problem})
	})
}

// Distresses returns the reports of a host's Windows side, newest first.
func (s *Store) Distresses(ctx context.Context, host string) ([]Distress, error) {
	var out []Distress
	err := each(ctx, s.conn(ctx), func(scan func(...any) error) error {
		var d Distress
		var at, claimed int64
		var lines string
		if err := scan(&at, &claimed, &d.Problem, &lines); err != nil {
			return err
		}
		d.At, d.Claimed = fromMillis(at), fromMillis(claimed)
		out = append(out, d)
		return json.Unmarshal([]byte(lines), &out[len(out)-1].Log)
	}, `SELECT at, claimed_at, problem, log FROM distress WHERE host_id = ? ORDER BY id DESC`, host)
	return out, err
}
