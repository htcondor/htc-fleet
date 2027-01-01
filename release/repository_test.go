package release

import (
	"crypto/mldsa"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestRepositorySignature(t *testing.T) {
	pub, key := newKey(t)
	other, otherKey := newKey(t)
	f, err := SignUpdateFile(update(), packageSums(), key)
	if err != nil {
		t.Fatal(err)
	}
	if x, err := OpenRepository(f, []*mldsa.PublicKey{pub}); x != nil || err != nil {
		t.Errorf("without one: %+v, %v", x, err)
	}
	name, sum := RepositoryFile("v1.2.0"), strings.Repeat("f", 64)
	if err := f.SignRepository(name, sum, key); err != nil {
		t.Fatal(err)
	}
	// Through update.json and back, as the service reads it.
	data, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	var back UpdateFile
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	x, err := OpenRepository(&back, []*mldsa.PublicKey{other, pub})
	if err != nil || x.Name != "htc-zygote-repository-v1.2.0.tar" || x.SHA256 != sum {
		t.Fatalf("got %+v, %v", x, err)
	}
	// The update and the package list are what they were.
	if _, err := OpenUpdate(&back.Envelope, []*mldsa.PublicKey{pub}); err != nil {
		t.Error(err)
	}
	if l, err := OpenPackages(&back, []*mldsa.PublicKey{pub}); err != nil || len(l.Packages) != 3 {
		t.Errorf("%+v, %v", l, err)
	}
	if _, err := OpenRepository(f, []*mldsa.PublicKey{other}); !errors.Is(err, ErrUntrusted) {
		t.Errorf("other key: %v", err)
	}
	// Neither the list nor the update opens as a repository index.
	for _, e := range []*Envelope{f.Packages, &f.Envelope} {
		if _, err := OpenRepository(&UpdateFile{Envelope: f.Envelope, Repository: e}, []*mldsa.PublicKey{pub}); !errors.Is(err, ErrUntrusted) {
			t.Errorf("opened as a repository index: %v", err)
		}
	}
	// Beside another update, it is refused.
	u2 := update()
	u2.Epoch = 4
	f2, err := SignUpdateFile(u2, packageSums(), key)
	if err != nil {
		t.Fatal(err)
	}
	f2.Repository = f.Repository
	if _, err := OpenRepository(f2, []*mldsa.PublicKey{pub}); err == nil || !strings.Contains(err.Error(), "another update") {
		t.Errorf("mixed: %v", err)
	}
	// Bad names and sums are refused when signing, and when opening.
	for _, bad := range [][2]string{{"../x.tar", sum}, {"htc-zygote-repository-v1.tar.gz", sum}, {name, "abc"}, {name, strings.Repeat("F", 64)}} {
		if err := f.SignRepository(bad[0], bad[1], key); err == nil {
			t.Errorf("%q signed", bad)
		}
	}
	e, err := sign(repositoryContext, &RepositoryIndex{Format: Format, Update: f.Digest(), Name: "x.rpm", SHA256: sum}, otherKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenRepository(&UpdateFile{Envelope: f.Envelope, Repository: e}, []*mldsa.PublicKey{other}); err == nil {
		t.Error("a bad name opened")
	}
}
