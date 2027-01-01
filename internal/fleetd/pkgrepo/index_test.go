package pkgrepo

import (
	"bytes"
	"maps"
	"strings"
	"sync"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
	"github.com/ProtonMail/go-crypto/openpgp/packet"

	"github.com/htcondor/htc-fleet/internal/fleetd/builds"
	"github.com/htcondor/htc-fleet/internal/fleetd/pkgrepo/pkgrepotest"
)

var (
	releaseKeyOnce sync.Once
	releaseKey     *Key
	releaseKeyErr  error
)

// newReleaseKey stands for the key that signs releases.
func newReleaseKey(t *testing.T) *Key {
	t.Helper()
	releaseKeyOnce.Do(func() { releaseKey, releaseKeyErr = NewKey("htc-fleet packages", "test", 2048) })
	if releaseKeyErr != nil {
		t.Fatal(releaseKeyErr)
	}
	return releaseKey
}

var testPackages = map[string][]byte{
	"htc-zygote-1.2.3-1.x86_64.rpm":  []byte("rpm x86_64"),
	"htc-zygote-1.2.3-1.aarch64.rpm": []byte("rpm aarch64"),
	"htc-zygote_1.2.3-1_amd64.deb":   []byte("deb amd64"),
	"htc-zygote_1.2.3-1_arm64.deb":   []byte("deb arm64"),
}

func testFiles(t *testing.T, key *Key) map[string][]byte {
	t.Helper()
	files, err := pkgrepotest.Files(testPackages, key.Entity())
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func ring(keys ...*Key) openpgp.EntityList {
	var out openpgp.EntityList
	for _, k := range keys {
		out = append(out, k.Entity())
	}
	return out
}

func TestReadIndex(t *testing.T) {
	rk := newReleaseKey(t)
	x, err := ReadIndex(bytes.NewReader(pkgrepotest.Tar(testFiles(t, rk))), ring(rk))
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range testPackages {
		format := builds.ParsePackageName(name).Format
		if !x.Has(format) || x.Lists(format, name) != pkgrepotest.Sum(data) {
			t.Errorf("%s: %q", name, x.Lists(format, name))
		}
	}
	if len(x.Listed(builds.RPM)) != 2 || x.Lists(builds.Deb, "htc-zygote-1.2.3-1.x86_64.rpm") != "" {
		t.Errorf("listed %v", x.Listed(builds.RPM))
	}
	if x.File("rpm/repodata/repomd.xml") == nil || x.File("deb/InRelease") == nil || x.File("deb/Packages.gz") == nil || x.File("other") != nil {
		t.Error("files")
	}
	x.Drop(builds.Deb)
	if x.Has(builds.Deb) || x.File("deb/Packages") != nil || !x.Has(builds.RPM) {
		t.Error("Drop")
	}
}

// Indexes signed by a key that is not a release key are refused, and each
// format's index stands alone.
func TestReadIndexRefuses(t *testing.T) {
	rk, other := newReleaseKey(t), newTestKey(t)
	if x, err := ReadIndex(bytes.NewReader(pkgrepotest.Tar(testFiles(t, other))), ring(rk)); x != nil || err == nil ||
		!strings.Contains(err.Error(), "the rpm index: repomd.xml.asc") || !strings.Contains(err.Error(), "the deb index: Release.gpg") {
		t.Errorf("another key: %v %v", x != nil, err)
	}
	change := func(f func(map[string][]byte)) map[string][]byte {
		files := testFiles(t, rk)
		f(files)
		return files
	}
	primary := func(files map[string][]byte) string {
		for name := range files {
			if strings.HasSuffix(name, "-primary.xml.gz") {
				return name
			}
		}
		t.Fatal("no primary")
		return ""
	}
	for what, c := range map[string]struct {
		files       map[string][]byte
		left, fails string
	}{
		"repomd.xml changed": {change(func(f map[string][]byte) { f["rpm/repodata/repomd.xml"] = append(f["rpm/repodata/repomd.xml"], ' ') }),
			builds.Deb, "repomd.xml.asc"},
		"no repomd.xml.asc": {change(func(f map[string][]byte) { delete(f, "rpm/repodata/repomd.xml.asc") }), builds.Deb, "no repomd.xml.asc"},
		"primary changed":   {change(func(f map[string][]byte) { f[primary(f)] = []byte("x") }), builds.Deb, "its SHA-256 is"},
		"primary gone":      {change(func(f map[string][]byte) { delete(f, primary(f)) }), builds.Deb, "which is not there"},
		"Packages changed": {change(func(f map[string][]byte) { f["deb/Packages"] = append(f["deb/Packages"], '\n') }),
			builds.RPM, "Release gives Packages"},
		"Release changed": {change(func(f map[string][]byte) { f["deb/Release"] = append(f["deb/Release"], 'x') }),
			builds.RPM, "Release.gpg"},
		"InRelease of another Release": {change(func(f map[string][]byte) {
			g := testFiles(t, rk)
			g2, _ := pkgrepotest.Files(map[string][]byte{"htc-zygote_1.2.4-1_amd64.deb": []byte("x")}, rk.Entity())
			_ = g
			f["deb/InRelease"] = g2["deb/InRelease"]
		}), builds.RPM, "InRelease does not hold Release"},
		"InRelease gone": {change(func(f map[string][]byte) { delete(f, "deb/InRelease") }), builds.RPM, "no Release, Release.gpg, InRelease"},
	} {
		x, err := ReadIndex(bytes.NewReader(pkgrepotest.Tar(c.files)), ring(rk))
		if x == nil || err == nil || !strings.Contains(err.Error(), c.fails) || !x.Has(c.left) || len(x.packages) != 1 {
			t.Errorf("%s: %v %v", what, x != nil, err)
		}
	}
	// What no tar file of indexes holds is refused whole.
	for what, files := range map[string]map[string][]byte{
		"outside":        change(func(f map[string][]byte) { f["../etc/passwd"] = []byte("x") }),
		"another file":   change(func(f map[string][]byte) { f["deb/htc-zygote_1.2.3-1_amd64.deb"] = []byte("x") }),
		"deep":           change(func(f map[string][]byte) { f["rpm/repodata/x/y"] = []byte("x") }),
		"top":            change(func(f map[string][]byte) { f["Release"] = []byte("x") }),
		"slash in files": change(func(f map[string][]byte) { f["rpm//repodata/x"] = []byte("x") }),
	} {
		if x, err := ReadIndex(bytes.NewReader(pkgrepotest.Tar(files)), ring(rk)); x != nil || err == nil || !strings.Contains(err.Error(), "which it may not") {
			t.Errorf("%s: %v %v", what, x != nil, err)
		}
	}
	if x, err := ReadIndex(strings.NewReader("not a tar file"), ring(rk)); x != nil || err == nil {
		t.Errorf("not a tar: %v %v", x != nil, err)
	}
	// Packages that are not packages of htc-zygote.
	for name := range map[string]bool{"other_1.0_amd64.deb": true, "sub/htc-zygote_1.2.3-1_amd64.deb": true} {
		files, err := pkgrepotest.Files(map[string][]byte{name: []byte("x"), "htc-zygote-1.2.3-1.x86_64.rpm": []byte("y")}, rk.Entity())
		if err != nil {
			t.Fatal(err)
		}
		if x, err := ReadIndex(bytes.NewReader(pkgrepotest.Tar(files)), ring(rk)); x == nil || x.Has(builds.Deb) || err == nil ||
			!strings.Contains(err.Error(), "not a deb of htc-zygote") {
			t.Errorf("%s: %v %v", name, x != nil, err)
		}
	}
}

// signers returns the key IDs of the signatures in an armored block.
func signers(t *testing.T, block []byte) []uint64 {
	t.Helper()
	b, err := armor.Decode(bytes.NewReader(block))
	if err != nil {
		t.Fatal(err)
	}
	var out []uint64
	r := packet.NewReader(b.Body)
	for {
		p, err := r.Next()
		if err != nil {
			break
		}
		if sig, ok := p.(*packet.Signature); ok && sig.IssuerKeyId != nil {
			out = append(out, *sig.IssuerKeyId)
		}
	}
	return out
}

func TestSignToo(t *testing.T) {
	rk, sk := newReleaseKey(t), newTestKey(t)
	files := testFiles(t, rk)
	x, err := ReadIndex(bytes.NewReader(pkgrepotest.Tar(files)), ring(rk))
	if err != nil {
		t.Fatal(err)
	}
	if err := x.SignToo(sk); err != nil {
		t.Fatal(err)
	}
	// What is signed is unchanged.
	for _, name := range []string{"rpm/repodata/repomd.xml", "deb/Release", "deb/Packages"} {
		if !bytes.Equal(x.File(name), files[name]) {
			t.Errorf("%s changed", name)
		}
	}
	rid, sid := rk.Entity().PrimaryKey.KeyId, sk.Entity().PrimaryKey.KeyId
	// repomd.xml.asc: the release's block first, as it was, then the service's.
	asc := x.File("rpm/repodata/repomd.xml.asc")
	blocks := armoredBlocks(asc)
	if len(blocks) != 2 || !bytes.HasPrefix(asc, files["rpm/repodata/repomd.xml.asc"]) ||
		!equal(signers(t, blocks[0]), rid) || !equal(signers(t, blocks[1]), sid) {
		t.Errorf("repomd.xml.asc: %d blocks\n%s", len(blocks), asc)
	}
	// Release.gpg: one block with both.
	if gpg := x.File("deb/Release.gpg"); len(armoredBlocks(gpg)) != 1 || !equal(signers(t, gpg), rid, sid) {
		t.Errorf("Release.gpg: %v", signers(t, gpg))
	}
	// InRelease: the text as it was, one block with both, each checked alone.
	inline := x.File("deb/InRelease")
	orig := files["deb/InRelease"]
	text := func(b []byte) string {
		b = b[:bytes.Index(b, []byte("\n-----BEGIN PGP SIGNATURE-----"))]
		return string(b[bytes.Index(b, []byte("\n\n")):])
	}
	// The test's key signs with SHA-256, the service's with SHA-512.
	if text(inline) != text(orig) || !bytes.Contains(inline, []byte("\nHash: SHA256,SHA512\n\n")) {
		t.Errorf("InRelease's text changed:\n%s", inline)
	}
	b, _ := clearsign.Decode(inline)
	if b == nil || !equal(signers(t, inline[bytes.Index(inline, []byte("-----BEGIN PGP SIGNATURE-----")):]), rid, sid) {
		t.Fatalf("InRelease:\n%s", inline)
	}
	for _, k := range []*Key{rk, sk} {
		if _, err := b.VerifySignature(ring(k), nil); err != nil {
			t.Errorf("InRelease, key %s: %v", k.UserID(), err)
		}
	}
	// The result reads as an index of the release key.
	again := maps.Clone(files)
	for _, name := range []string{"rpm/repodata/repomd.xml.asc", "deb/Release.gpg", "deb/InRelease"} {
		again[name] = x.File(name)
	}
	if y, err := ReadIndex(bytes.NewReader(pkgrepotest.Tar(again)), ring(rk)); err != nil || !y.Has(builds.RPM) || !y.Has(builds.Deb) {
		t.Errorf("read again: %v", err)
	}
}

func equal(got []uint64, want ...uint64) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestWithHash(t *testing.T) {
	for in, want := range map[string]string{
		"-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\n":        "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\n",
		"-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA256\n\n":        "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA256,SHA512\n\n",
		"-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA256,sha512\n\n": "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA256,sha512\n\n",
		"-----BEGIN PGP SIGNED MESSAGE-----\n\nHash: SHA256\n":        "-----BEGIN PGP SIGNED MESSAGE-----\n\nHash: SHA256\n",
	} {
		if got := string(withHash([]byte(in), "SHA512")); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}
