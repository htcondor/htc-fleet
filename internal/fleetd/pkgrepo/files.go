package pkgrepo

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"

	"github.com/htcondor/htc-fleet/keys"
)

// Where the service serves the repository, below its address.
const (
	Path = "/repo/"
	// RepoFile is the dnf repository file, and SourcesFile the apt one.
	RepoFile    = "htc-fleet.repo"
	SourcesFile = "htc-fleet.sources"
	// KeyFile is the service's repository key, and ReleaseKeyFile every key
	// that signs the RPMs and the indexes of releases.
	KeyFile        = "htc-fleet-repository.asc"
	ReleaseKeyFile = "htc-fleet-packages.asc"
	// ID names the repository on a machine.
	ID = "htc-fleet"
	// DNFKeyPath is where a machine keeps the release keys for dnf, and
	// AptKeyPath for apt: files that no package owns.
	DNFKeyPath = "/etc/pki/rpm-gpg/RPM-GPG-KEY-htc-fleet"
	AptKeyPath = "/etc/apt/keyrings/htc-fleet.asc"
)

// DNFRepo is the file for /etc/yum.repos.d of a service at a URL, without a
// trailing slash. dnf checks the signature of the metadata and of each RPM
// with the release keys in DNFKeyPath, and skips the repository when it
// fails.
func DNFRepo(service, host string) []byte {
	return fmt.Appendf(nil, "[%s]\nname=htc-zygote from %s\nbaseurl=%s%s%s/\nenabled=1\nrepo_gpgcheck=1\ngpgcheck=1\ngpgkey=file://%s\nskip_if_unavailable=1\n",
		ID, host, service, Path, RPMDir, DNFKeyPath)
}

// AptSources is the file for /etc/apt/sources.list.d of a service at a URL,
// without a trailing slash: a flat repository, signed by one of the keys in
// keyring, an armored block of public keys.
func AptSources(service, host string, keyring []byte) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "# htc-zygote from %s\nTypes: deb\nURIs: %s%s%s/\nSuites: ./\nSigned-By:\n", host, service, Path, DebDir)
	for line := range strings.Lines(strings.TrimSpace(string(keyring))) {
		line = strings.TrimRight(line, "\r\n")
		if strings.TrimSpace(line) == "" {
			line = "."
		}
		b.WriteString(" " + line + "\n")
	}
	return b.Bytes()
}

// ReleaseKeyring reads the keys that sign packages and indexes of releases.
func ReleaseKeyring(ks []keys.PackageKey) (openpgp.EntityList, error) {
	var out openpgp.EntityList
	for _, k := range ks {
		list, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(k.Armored))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k.Name, err)
		}
		out = append(out, list...)
	}
	if len(out) == 0 {
		return nil, errors.New("there is no key that signs packages of releases")
	}
	return out, nil
}

// Keyring puts armored public keys, each an armored block, in one armored
// block.
func Keyring(keys ...[]byte) ([]byte, error) {
	var body bytes.Buffer
	for _, k := range keys {
		b, err := armor.Decode(bytes.NewReader(k))
		if err != nil {
			return nil, err
		}
		if b.Type != "PGP PUBLIC KEY BLOCK" {
			return nil, fmt.Errorf("a block of %s, not a public key", b.Type)
		}
		if _, err := io.Copy(&body, b.Body); err != nil {
			return nil, err
		}
	}
	var out bytes.Buffer
	w, err := armor.Encode(&out, "PGP PUBLIC KEY BLOCK", nil)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(body.Bytes()); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}
