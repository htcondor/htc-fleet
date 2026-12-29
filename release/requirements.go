package release

import (
	"crypto/mldsa"
	"errors"
	"fmt"
)

// SignedFile is a signed release as the service reads it from its repository:
// the envelope, which hosts are sent as it is, and beside it the signed
// requirements of the release. The requirements are a signature of their
// own so that the release's payload stays one that hosts of earlier
// versions read: they refuse a field that they do not know.
type SignedFile struct {
	Envelope
	Requirements *Envelope `json:"requirements,omitempty"`
}

// Requirements are what a release needs of a host that the release itself
// does not say. The service reads them; hosts are not sent them.
type Requirements struct {
	Format int `json:"format"`
	// Release is the Digest of the release's envelope.
	Release string `json:"release"`
	// MinZygote is the oldest htc-zygote that runs the release, such as
	// v0.1.0-rc.19.
	MinZygote string `json:"min_zygote"`
}

const requirementsContext = "htc-release-requirements-v1"

// Validate reports whether q is well formed.
func (q *Requirements) Validate() error {
	if q.Format != Format {
		return fmt.Errorf("requirements format %d, want %d", q.Format, Format)
	}
	if !envelopeDigest.MatchString(q.Release) {
		return fmt.Errorf("bad release digest %q", q.Release)
	}
	if !ValidZygoteVersion(q.MinZygote) {
		return fmt.Errorf("min_zygote %q is not a version of htc-zygote, such as v1.2.3 or v1.2.3-rc.4", q.MinZygote)
	}
	return nil
}

// CheckMinZygote reports whether minZygote, the oldest htc-zygote that a
// release is said to need, is well formed and no older than what the
// release uses needs. Empty is allowed: the service then goes by what the
// release uses.
func CheckMinZygote(r *Release, minZygote string) error {
	if minZygote == "" {
		return nil
	}
	if !ValidZygoteVersion(minZygote) {
		return fmt.Errorf("min_zygote %q is not a version of htc-zygote, such as v1.2.3 or v1.2.3-rc.4", minZygote)
	}
	if need, why := r.ZygoteNeeded(); ZygoteOlder(minZygote, need) {
		return fmt.Errorf("min_zygote %s is older than %s, which %s needs", minZygote, need, why)
	}
	return nil
}

// SignFile validates r and signs it, and signs minZygote, the oldest
// htc-zygote that runs it, beside it if it is not empty.
func SignFile(r *Release, minZygote string, key *mldsa.PrivateKey) (*SignedFile, error) {
	if err := CheckMinZygote(r, minZygote); err != nil {
		return nil, err
	}
	e, err := Sign(r, key)
	if err != nil {
		return nil, err
	}
	f := &SignedFile{Envelope: *e}
	if minZygote == "" {
		return f, nil
	}
	q := &Requirements{Format: Format, Release: e.Digest(), MinZygote: minZygote}
	if err := q.Validate(); err != nil {
		return nil, err
	}
	if f.Requirements, err = sign(requirementsContext, q, key); err != nil {
		return nil, err
	}
	return f, nil
}

// OpenRequirements verifies the requirements of f with the key that signed
// its release, pub, and that they belong to that release. It returns nil if
// f has none. The requirements must be signed by the same key as the
// release, so that one who may sign only some releases cannot speak for
// others.
func OpenRequirements(f *SignedFile, pub *mldsa.PublicKey) (*Requirements, error) {
	if f.Requirements == nil {
		return nil, nil
	}
	if f.Requirements.KeyID != f.KeyID {
		return nil, errors.New("requirements: signed by another key than the release")
	}
	var q Requirements
	if err := open(requirementsContext, f.Requirements, []*mldsa.PublicKey{pub}, &q); err != nil {
		return nil, fmt.Errorf("requirements: %w", err)
	}
	if err := q.Validate(); err != nil {
		return nil, fmt.Errorf("requirements: %w", err)
	}
	if q.Release != f.Digest() {
		return nil, errors.New("requirements: they belong to another release")
	}
	return &q, nil
}

// Requirements verifies the requirements of f, whose release t trusts, with
// the key that signed the release. It returns nil if f has none.
func (t *Trust) Requirements(f *SignedFile) (*Requirements, error) {
	if f.Requirements == nil {
		return nil, nil
	}
	pub := t.key(f.KeyID)
	if pub == nil {
		return nil, fmt.Errorf("requirements: %w (key %s)", ErrUntrusted, f.KeyID)
	}
	return OpenRequirements(f, pub)
}
