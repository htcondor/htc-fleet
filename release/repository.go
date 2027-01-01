package release

import (
	"crypto/mldsa"
	"errors"
	"fmt"
)

// RepositoryIndex names the file of an update that holds the indexes of the
// apt and dnf repositories of the update's packages, signed with the key
// that signs the RPMs, with the file's SHA-256. It is signed beside the
// update and its package list, in UpdateFile.Repository, so that the update
// and the list stay what hosts of earlier versions read.
type RepositoryIndex struct {
	Format int `json:"format"`
	// Update is the Digest of the update's envelope.
	Update string `json:"update"`
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
}

const repositoryContext = "htc-zygote-repository-v1"

// RepositoryFile is the file name of the repository indexes of a version: a
// tar file that holds rpm/repodata/ and deb/Packages, Release, Release.gpg
// and InRelease, as the service serves them below /repo/.
func RepositoryFile(version string) string { return "htc-zygote-repository-" + version + ".tar" }

// Validate reports whether x is well formed.
func (x *RepositoryIndex) Validate() error {
	if x.Format != Format {
		return fmt.Errorf("repository index format %d, want %d", x.Format, Format)
	}
	if !envelopeDigest.MatchString(x.Update) {
		return fmt.Errorf("bad update digest %q", x.Update)
	}
	if !repositoryFile.MatchString(x.Name) {
		return fmt.Errorf("bad repository index name %q", x.Name)
	}
	if !updateSum.MatchString(x.SHA256) {
		return fmt.Errorf("bad SHA-256 for %s", x.Name)
	}
	return nil
}

// SignRepository signs, beside f's update, the repository indexes in the
// file of that name and SHA-256.
func (f *UpdateFile) SignRepository(name, sum string, key *mldsa.PrivateKey) error {
	x := &RepositoryIndex{Format: Format, Update: f.Digest(), Name: name, SHA256: sum}
	if err := x.Validate(); err != nil {
		return err
	}
	e, err := sign(repositoryContext, x, key)
	if err != nil {
		return err
	}
	f.Repository = e
	return nil
}

// OpenRepository verifies the repository index of f against the trusted
// keys, and that it belongs to f's update. It returns nil if f has none.
func OpenRepository(f *UpdateFile, trusted []*mldsa.PublicKey) (*RepositoryIndex, error) {
	if f.Repository == nil {
		return nil, nil
	}
	var x RepositoryIndex
	if err := open(repositoryContext, f.Repository, trusted, &x); err != nil {
		return nil, fmt.Errorf("repository index: %w", err)
	}
	if err := x.Validate(); err != nil {
		return nil, err
	}
	if x.Update != f.Digest() {
		return nil, errors.New("the repository index belongs to another update")
	}
	return &x, nil
}
