package pkgrepo

import (
	"bytes"
	"strings"
	"sync"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
)

var (
	testKeyOnce sync.Once
	testKey     *Key
	testKeyErr  error
)

// newTestKey returns one key for all tests: making one takes a while.
func newTestKey(t *testing.T) *Key {
	t.Helper()
	testKeyOnce.Do(func() { testKey, testKeyErr = NewKey("htc-fleet repository", "fleet.example.org", 2048) })
	if testKeyErr != nil {
		t.Fatal(testKeyErr)
	}
	return testKey
}

func TestKeyRoundTrip(t *testing.T) {
	k := newTestKey(t)
	if got := k.UserID(); got != "htc-fleet repository (fleet.example.org)" {
		t.Errorf("user ID %q", got)
	}
	priv, err := k.Private()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(priv, []byte("-----BEGIN PGP PRIVATE KEY BLOCK-----")) {
		t.Errorf("private: %.40s", priv)
	}
	back, err := ParseKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	if back.Fingerprint() != k.Fingerprint() || len(k.Fingerprint()) != 40 {
		t.Errorf("fingerprints %s, %s", back.Fingerprint(), k.Fingerprint())
	}
	// The public key has no private part, and nothing parses it as one.
	pub := k.Public()
	if !bytes.HasPrefix(pub, []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----")) || bytes.Contains(pub, []byte("PRIVATE")) {
		t.Errorf("public: %s", pub)
	}
	if _, err := ParseKey(pub); err == nil {
		t.Error("a public key is taken for a private one")
	}
	if _, err := ParseKey([]byte("junk")); err == nil {
		t.Error("junk is taken for a key")
	}
	list, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(pub))
	if err != nil || len(list) != 1 || list[0].PrivateKey != nil || len(list[0].Subkeys) != 0 {
		t.Fatalf("public key: %v, %v", list, err)
	}
	if _, ok := list[0].SigningKey(list[0].PrimaryKey.CreationTime); !ok {
		t.Error("the public key cannot sign")
	}
}

func TestSignatures(t *testing.T) {
	k := newTestKey(t)
	other, err := NewKey("other", "", 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyring := func(k *Key) openpgp.EntityList {
		list, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(k.Public()))
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	data := []byte("Origin: htc-fleet\nDate: Fri, 18 Dec 2026 00:00:00 UTC\n- a line with a dash\n")
	sig, err := k.SignDetached(data)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(sig, []byte("-----BEGIN PGP SIGNATURE-----")) {
		t.Errorf("detached: %s", sig)
	}
	if _, err := openpgp.CheckArmoredDetachedSignature(keyring(k), bytes.NewReader(data), bytes.NewReader(sig), nil); err != nil {
		t.Errorf("detached: %v", err)
	}
	if _, err := openpgp.CheckArmoredDetachedSignature(keyring(other), bytes.NewReader(data), bytes.NewReader(sig), nil); err == nil {
		t.Error("detached: another key's")
	}
	changed := append(bytes.Clone(data), ' ')
	if _, err := openpgp.CheckArmoredDetachedSignature(keyring(k), bytes.NewReader(changed), bytes.NewReader(sig), nil); err == nil {
		t.Error("detached: changed data")
	}

}

func TestRepositoryFiles(t *testing.T) {
	rk, k := newReleaseKey(t), newTestKey(t)
	repo := string(DNFRepo("https://fleet.example.org", "fleet.example.org"))
	if repo != "[htc-fleet]\nname=htc-zygote from fleet.example.org\nbaseurl=https://fleet.example.org/repo/rpm/\nenabled=1\n"+
		"repo_gpgcheck=1\ngpgcheck=1\ngpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-htc-fleet\nskip_if_unavailable=1\n" {
		t.Errorf("repo file:\n%s", repo)
	}
	keyring, err := Keyring(rk.Public(), k.Public())
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(keyring), "-----BEGIN PGP PUBLIC KEY BLOCK-----"); n != 1 {
		t.Errorf("%d blocks", n)
	}
	list, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(keyring))
	if err != nil || len(list) != 2 || list[0].PrimaryIdentity().Name != rk.UserID() || list[1].PrimaryIdentity().Name != k.UserID() {
		t.Errorf("keyring: %v %v", len(list), err)
	}
	if _, err := Keyring([]byte("junk")); err == nil {
		t.Error("junk taken for a key")
	}
	if _, err := Keyring([]byte(strings.ReplaceAll(string(rk.Public()), "PUBLIC KEY BLOCK", "SIGNATURE"))); err == nil {
		t.Error("a signature taken for a key")
	}
	sources := string(AptSources("https://fleet.example.org", "fleet.example.org", keyring))
	head := "# htc-zygote from fleet.example.org\nTypes: deb\nURIs: https://fleet.example.org/repo/deb/\nSuites: ./\nSigned-By:\n -----BEGIN PGP PUBLIC KEY BLOCK-----\n"
	if !strings.HasPrefix(sources, head) || !strings.HasSuffix(sources, " -----END PGP PUBLIC KEY BLOCK-----\n") {
		t.Errorf("sources:\n%s", sources)
	}
	// The key block, taken back out as apt does, is the keyring.
	var back strings.Builder
	for line := range strings.Lines(strings.TrimPrefix(sources, head[:strings.Index(head, " -----")])) {
		line = strings.TrimPrefix(line, " ")
		if line == ".\n" {
			line = "\n"
		}
		back.WriteString(line)
	}
	if back.String() != string(keyring) {
		t.Errorf("the inline keys:\n%s", back.String())
	}
}
