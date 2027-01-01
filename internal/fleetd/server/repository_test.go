package server

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"

	"github.com/htcondor/htc-fleet/internal/fleetd/builds"
	"github.com/htcondor/htc-fleet/internal/fleetd/pkgrepo"
	"github.com/htcondor/htc-fleet/internal/fleetd/pkgrepo/pkgrepotest"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/keys"
	"github.com/htcondor/htc-fleet/release"
)

// releasePGPKey is the test's key that signs the packages and indexes of
// releases, and otherPGPKey one that does not.
var (
	releasePGPKey = sync.OnceValue(func() *pkgrepo.Key { return mustPGPKey("htc-fleet packages") })
	otherPGPKey   = sync.OnceValue(func() *pkgrepo.Key { return mustPGPKey("someone else") })
)

func mustPGPKey(name string) *pkgrepo.Key {
	k, err := pkgrepo.NewKey(name, "test", 2048)
	if err != nil {
		panic(err)
	}
	return k
}

// putRelease writes the builds of a version, its packages by file name, and
// an update.json that lists them, signed by f.key. If indexes is not nil, it
// is written as the release's file of indexes, and update.json names it with
// the SHA-256 sum, or the file's own if sum is "".
func (f *fleet) putRelease(version string, packages map[string][]byte, indexes []byte, sum string) {
	f.t.Helper()
	body := []byte("build " + version)
	b := sha256.Sum256(body)
	listed := map[string]string{}
	for name, data := range packages {
		listed[name] = pkgrepotest.Sum(data)
	}
	u, err := release.SignUpdateFile(&release.Update{Format: release.Format, Version: version, Epoch: 1,
		Builds: map[string]string{"linux/arm64": hex.EncodeToString(b[:])}}, listed, f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	dir := filepath.Join(f.cfg.ZygoteDir, builds.PackagesDir)
	if err := os.RemoveAll(dir); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o750); err != nil {
		f.t.Fatal(err)
	}
	files := map[string][]byte{"htc-zygote-linux-arm64": body}
	for name, data := range packages {
		files[filepath.Join(builds.PackagesDir, name)] = data
	}
	if indexes != nil {
		name := release.RepositoryFile(version)
		if err := u.SignRepository(name, cmp.Or(sum, pkgrepotest.Sum(indexes)), f.key); err != nil {
			f.t.Fatal(err)
		}
		files[filepath.Join(builds.PackagesDir, name)] = indexes
	}
	data, err := json.Marshal(u)
	if err != nil {
		f.t.Fatal(err)
	}
	files["update.json"] = data
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(f.cfg.ZygoteDir, name), data, 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
}

// testPackages are packages by file name, each holding "package " and its
// name.
func testPackages(names ...string) map[string][]byte {
	out := map[string][]byte{}
	for _, name := range names {
		out[name] = []byte("package " + name)
	}
	return out
}

// indexFiles are the indexes of packages, signed by key.
func indexFiles(t *testing.T, packages map[string][]byte, key *pkgrepo.Key) map[string][]byte {
	t.Helper()
	files, err := pkgrepotest.Files(packages, key.Entity())
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// withRepository gives packageFleet's release its indexes, signed by the
// test's release key, which the service trusts beside the key it was built
// with.
func withRepository(f *fleet) {
	f.opts.releasePackageKeys = append([]keys.PackageKey{{Name: "test.asc", Armored: releasePGPKey().Public()}}, keys.PackageKeys()...)
	pkgs := testPackages(packageNames...)
	f.putRelease("v1.2.3", pkgs, pkgrepotest.Tar(indexFiles(f.t, pkgs, releasePGPKey())), "")
}

// withServiceSignature has the service sign the indexes too.
func withServiceSignature(f *fleet) { f.cfg.SignPackageIndexes = true }

// repoKeyring is the repository key that the service serves, first in
// KeyFile, before the release keys.
func repoKeyring(t *testing.T, f *fleet) openpgp.EntityList {
	t.Helper()
	resp, body := fetch(t, f, "GET", "/repo/"+pkgrepo.KeyFile, "")
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/pgp-keys" {
		t.Fatalf("the key: %d %v", resp.StatusCode, resp.Header)
	}
	released := get200(t, f, "/repo/"+pkgrepo.ReleaseKeyFile)
	service, ok := strings.CutSuffix(body, released)
	if !ok {
		t.Fatalf("the key file does not end with the release keys:\n%s", body)
	}
	list, err := openpgp.ReadArmoredKeyRing(strings.NewReader(service))
	if err != nil || len(list) != 1 || list[0].PrivateKey != nil {
		t.Fatalf("the key: %v", err)
	}
	return list
}

func get200(t *testing.T, f *fleet, path string) string {
	t.Helper()
	resp, body := fetch(t, f, "GET", path, "")
	if resp.StatusCode != 200 {
		t.Fatalf("%s: %d %q", path, resp.StatusCode, body)
	}
	return body
}

func ring(k *pkgrepo.Key) openpgp.EntityList { return openpgp.EntityList{k.Entity()} }

// The service serves the indexes of the release as they are, and the
// packages that they list; the files that set up the repository trust the
// release keys.
func TestRepository(t *testing.T) {
	f, _, logs := packageFleet(t, withRepository)
	repo := get200(t, f, "/repo/htc-fleet.repo")
	if want := "[htc-fleet]\nname=htc-zygote from " + fleetAddr + "\nbaseurl=" + f.url + "/repo/rpm/\nenabled=1\nrepo_gpgcheck=1\ngpgcheck=1\n" +
		"gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-htc-fleet\nskip_if_unavailable=1\n"; repo != want {
		t.Errorf("the repo file:\n%s", repo)
	}
	sources := get200(t, f, "/repo/htc-fleet.sources")
	if !strings.Contains(sources, "URIs: "+f.url+"/repo/deb/\nSuites: ./\nSigned-By:\n -----BEGIN PGP PUBLIC KEY BLOCK-----\n") {
		t.Errorf("sources:\n%s", sources)
	}
	if got := get200(t, f, "/repo/"+pkgrepo.ReleaseKeyFile); got != string(releasePGPKey().Public())+string(keys.PackageKeys()[0].Armored) {
		t.Errorf("the release keys: %q", got)
	}
	// Without the service's signature, the file of its key, which earlier
	// repository files name, holds the release keys alone.
	if got := get200(t, f, "/repo/"+pkgrepo.KeyFile); got != string(releasePGPKey().Public())+string(keys.PackageKeys()[0].Armored) {
		t.Errorf("the service key file: %q", got)
	}
	if _, err := os.Stat(filepath.Join(f.cfg.DataDir, repoKeyFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a key was made: %v", err)
	}
	for name, data := range indexFiles(t, testPackages(packageNames...), releasePGPKey()) {
		if name == "deb/InRelease" || strings.HasSuffix(name, ".asc") || strings.HasSuffix(name, ".gpg") {
			continue // signed again, at another time
		}
		if got := get200(t, f, "/repo/"+name); got != string(data) {
			t.Errorf("%s is not the release's: %q", name, got)
		}
	}
	for _, name := range packageNames {
		dir := "deb"
		if strings.HasSuffix(name, ".rpm") {
			dir = "rpm"
		}
		resp, body := fetch(t, f, "GET", "/repo/"+dir+"/"+name, "")
		if resp.StatusCode != 200 || body != "package "+name {
			t.Errorf("%s: %d %q", name, resp.StatusCode, body)
		}
	}
	// Nothing else, and nothing outside.
	for _, p := range []string{"/repo/rpm/", "/repo/rpm/repodata", "/repo/rpm/repodata/", "/repo/rpm/../packages/" + packageNames[2], "/repo/rpm/%2e%2e/deb/Release",
		"/repo/rpm/..%2f..%2frepository.key", "/repo/deb/" + packageNames[2], "/repo/rpm/" + packageNames[0], "/repo/other",
		"/repo/deb/htc-zygote_1.2.2-1_amd64.deb", "/repo/packages/" + packageNames[0], "/repo/rpm//etc/passwd",
		"/repo/rpm/" + release.RepositoryFile("v1.2.3"), "/repo/deb/Release.gpg/x"} {
		if resp, body := fetch(t, f, "GET", p, ""); resp.StatusCode != 404 && resp.StatusCode != 301 && resp.StatusCode != 307 {
			t.Errorf("%s: %d %q", p, resp.StatusCode, body)
		}
	}
	if resp, _ := fetch(t, f, "POST", "/repo/htc-fleet.repo", ""); resp.StatusCode != 405 {
		t.Errorf("POST: %d", resp.StatusCode)
	}
	var s webSessionInfo
	f.owner().get("/session", &s)
	if s.Repository["deb"] != f.url+"/repo/htc-fleet.sources" || s.Repository["rpm"] != f.url+"/repo/htc-fleet.repo" || len(s.Packages) != 4 {
		t.Errorf("session: %+v", s)
	}
	if n := strings.Count(logs.String(), "machines are offered a repository of htc-zygote"); n != 1 {
		t.Errorf("logged %d times:\n%s", n, logs)
	}
}

// The indexes are served byte for byte as the release has them.
func TestRepositoryVerbatim(t *testing.T) {
	pkgs := testPackages(packageNames...)
	files := indexFiles(t, pkgs, releasePGPKey())
	f, _, _ := packageFleet(t, func(f *fleet) {
		withRepository(f)
		f.putRelease("v1.2.3", pkgs, pkgrepotest.Tar(files), "")
	})
	for name, data := range files {
		if got := get200(t, f, "/repo/"+name); got != string(data) {
			t.Errorf("%s is not the release's: %q", name, got)
		}
	}
}

// With FLEETD_SIGN_PACKAGE_INDEXES, the indexes carry the service's
// signature beside the release's: in the same block in Release.gpg and
// InRelease, and in a second block in repomd.xml.asc.
func TestRepositoryServiceSignature(t *testing.T) {
	pkgs := testPackages(packageNames...)
	files := indexFiles(t, pkgs, releasePGPKey())
	f, _, _ := packageFleet(t, withServiceSignature, func(f *fleet) {
		withRepository(f)
		f.putRelease("v1.2.3", pkgs, pkgrepotest.Tar(files), "")
	})
	service := repoKeyring(t, f)
	if uid := service[0].PrimaryIdentity().Name; uid != "htc-fleet repository ("+fleetAddr+")" {
		t.Errorf("user ID %q", uid)
	}
	released := ring(releasePGPKey())
	if repo := get200(t, f, "/repo/htc-fleet.repo"); !strings.Contains(repo, "\ngpgkey=file://"+pkgrepo.DNFKeyPath+"\n") {
		t.Errorf("the repo file trusts more than the release keys:\n%s", repo)
	}

	repomd := get200(t, f, "/repo/rpm/repodata/repomd.xml")
	sig := get200(t, f, "/repo/rpm/repodata/repomd.xml.asc")
	if !strings.HasPrefix(sig, string(files["rpm/repodata/repomd.xml.asc"])) {
		t.Error("repomd.xml.asc does not begin with the release's")
	}
	if n := strings.Count(sig, "-----BEGIN PGP SIGNATURE-----"); n != 2 {
		t.Fatalf("repomd.xml.asc has %d blocks", n)
	}
	second := sig[strings.LastIndex(sig, "-----BEGIN PGP SIGNATURE-----"):]
	for _, c := range []struct {
		what    string
		ring    openpgp.EntityList
		sig     string
		refused bool
	}{
		{"the release's signature, first", released, sig, false},
		{"the service's, second", service, second, false},
		{"the service's is not first", service, sig, true},
		{"the release's is not second", released, second, true},
	} {
		_, err := openpgp.CheckArmoredDetachedSignature(c.ring, strings.NewReader(repomd), strings.NewReader(c.sig), nil)
		if (err != nil) != c.refused {
			t.Errorf("repomd.xml.asc, %s: %v", c.what, err)
		}
	}

	rel := get200(t, f, "/repo/deb/Release")
	detached := get200(t, f, "/repo/deb/Release.gpg")
	b, _ := clearsign.Decode([]byte(get200(t, f, "/repo/deb/InRelease")))
	if b == nil {
		t.Fatal("InRelease")
	}
	if strings.Count(detached, "-----BEGIN PGP SIGNATURE-----") != 1 {
		t.Errorf("Release.gpg:\n%s", detached)
	}
	if strings.TrimSuffix(string(b.Plaintext), "\n") != strings.TrimSuffix(rel, "\n") {
		t.Errorf("InRelease holds %q", b.Plaintext)
	}
	for _, r := range []openpgp.EntityList{released, service} {
		if _, err := openpgp.CheckArmoredDetachedSignature(r, strings.NewReader(rel), strings.NewReader(detached), nil); err != nil {
			t.Errorf("Release.gpg, %s: %v", r[0].PrimaryIdentity().Name, err)
		}
		if _, err := b.VerifySignature(r, nil); err != nil {
			t.Errorf("InRelease, %s: %v", r[0].PrimaryIdentity().Name, err)
		}
	}
	if _, err := b.VerifySignature(ring(otherPGPKey()), nil); err == nil {
		t.Error("InRelease checks with any key")
	}
	for _, name := range []string{"deb/Packages", "deb/Release", "rpm/repodata/repomd.xml"} {
		if got := get200(t, f, "/repo/"+name); got != string(files[name]) {
			t.Errorf("%s changed", name)
		}
	}
}

// With a database key, the repository's key is kept in the database; one in
// a file is taken in, and the file removed. Turned off, the key is not used.
func TestRepositoryKeyInDatabase(t *testing.T) {
	f, _, _ := packageFleet(t, withRepository, withServiceSignature)
	before := repoKeyring(t, f)[0].PrimaryKey.Fingerprint
	keyFile := filepath.Join(f.cfg.DataDir, repoKeyFile)
	if fi, err := os.Stat(keyFile); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("without a database key, the key is in a file of its own: %v %v", fi, err)
	}
	f.stop()
	withPoolTokens(f)
	f.start()
	if after := repoKeyring(t, f)[0].PrimaryKey.Fingerprint; !bytes.Equal(after, before) {
		t.Error("the key changed")
	}
	if _, err := os.Stat(keyFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the file is left: %v", err)
	}
	db, err := sql.Open("sqlite", filepath.Join(f.cfg.DataDir, store.FileName))
	if err != nil {
		t.Fatal(err)
	}
	var data, dek []byte
	err = db.QueryRowContext(t.Context(), `SELECT data, data_dek FROM secrets WHERE name = ?`, repoKeyName).Scan(&data, &dek)
	if err := errors.Join(err, db.Close()); err != nil || len(dek) == 0 {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("PRIVATE KEY")) {
		t.Error("the key is in the clear")
	}
	f.stop()
	f.start()
	if after := repoKeyring(t, f)[0].PrimaryKey.Fingerprint; !bytes.Equal(after, before) {
		t.Error("the key changed")
	}

	f.stop()
	f.cfg.SignPackageIndexes = false
	f.start()
	if got, want := get200(t, f, "/repo/"+pkgrepo.KeyFile), get200(t, f, "/repo/"+pkgrepo.ReleaseKeyFile); got != want {
		t.Errorf("the service key file: %q", got)
	}
	b, _ := clearsign.Decode([]byte(get200(t, f, "/repo/deb/InRelease")))
	if b == nil {
		t.Fatal("InRelease")
	}
	if _, err := b.VerifySignature(ring(releasePGPKey()), nil); err != nil {
		t.Errorf("InRelease: %v", err)
	}
	if n := strings.Count(get200(t, f, "/repo/rpm/repodata/repomd.xml.asc"), "-----BEGIN PGP SIGNATURE-----"); n != 1 {
		t.Errorf("repomd.xml.asc has %d blocks", n)
	}
}

// The repository follows the release that the service offers, also back to
// an older one, while the service runs.
func TestRepositoryFollowsRelease(t *testing.T) {
	f, _, _ := packageFleet(t, withRepository)
	get200(t, f, "/repo/rpm/"+packageNames[2])

	next := testPackages("htc-zygote_1.2.4-1_amd64.deb", "htc-zygote-1.2.4-1.x86_64.rpm")
	nextFiles := indexFiles(t, next, releasePGPKey())
	f.putRelease("v1.2.4", next, pkgrepotest.Tar(nextFiles), "")
	if got := get200(t, f, "/repo/rpm/repodata/repomd.xml"); got != string(nextFiles["rpm/repodata/repomd.xml"]) {
		t.Error("repomd.xml is not the newer release's")
	}
	get200(t, f, "/repo/rpm/htc-zygote-1.2.4-1.x86_64.rpm")
	if resp, _ := fetch(t, f, "GET", "/repo/rpm/"+packageNames[2], ""); resp.StatusCode != 404 {
		t.Errorf("an RPM of the older release: %d", resp.StatusCode)
	}

	pkgs := testPackages(packageNames...)
	files := indexFiles(t, pkgs, releasePGPKey())
	f.putRelease("v1.2.3", pkgs, pkgrepotest.Tar(files), "")
	if got := get200(t, f, "/repo/rpm/repodata/repomd.xml"); got != string(files["rpm/repodata/repomd.xml"]) {
		t.Error("repomd.xml is not the older release's")
	}
	if got := get200(t, f, "/repo/rpm/"+packageNames[2]); got != "package "+packageNames[2] {
		t.Errorf("the older release's RPM: %q", got)
	}
}

// While the update names no indexes, the service serves those of the last
// release that did, as long as that release's packages are beside the
// builds, also after a restart.
func TestRepositoryKept(t *testing.T) {
	f, _, _ := packageFleet(t, withRepository)
	pkgs := testPackages(packageNames...)
	files := indexFiles(t, pkgs, releasePGPKey())
	get200(t, f, "/repo/rpm/repodata/repomd.xml")

	dev := testPackages("htc-zygote_1.2.4-1_amd64.deb", "htc-zygote-1.2.4-1.x86_64.rpm")
	both := maps.Clone(dev)
	maps.Copy(both, pkgs)
	f.putRelease("v1.2.4", both, nil, "")
	check := func(when string) {
		t.Helper()
		if got := get200(t, f, "/repo/rpm/repodata/repomd.xml"); got != string(files["rpm/repodata/repomd.xml"]) {
			t.Errorf("%s: repomd.xml is not the last release's", when)
		}
		if got := get200(t, f, "/repo/rpm/"+packageNames[2]); got != "package "+packageNames[2] {
			t.Errorf("%s: the RPM: %q", when, got)
		}
		get200(t, f, "/repo/"+pkgrepo.RepoFile)
		if offers := f.srv.repositoryOffers(f.srv.packages()); offers != nil {
			t.Errorf("%s: machines are offered the repository for packages that it does not hold: %v", when, offers)
		}
	}
	check("kept")
	f.stop()
	f.start()
	check("after a restart")

	// Without the last release's packages, nothing is served.
	f.putRelease("v1.2.5", testPackages("htc-zygote-1.2.5-1.x86_64.rpm"), nil, "")
	if resp, _ := fetch(t, f, "GET", "/repo/rpm/repodata/repomd.xml", ""); resp.StatusCode != 404 {
		t.Errorf("without the packages: %d", resp.StatusCode)
	}
}

// A file of indexes that does not check leaves no repository of that
// format, and the packages are offered for download.
func TestRepositoryRefused(t *testing.T) {
	pkgs := testPackages(packageNames...)
	signed := func(t *testing.T) map[string][]byte { return indexFiles(t, pkgs, releasePGPKey()) }
	for _, c := range []struct {
		name    string
		put     func(*fleet)
		formats []string // offered
		log     string
	}{
		{"none", func(f *fleet) { f.putRelease("v1.2.3", pkgs, nil, "") }, nil, ""},
		{"another SHA-256", func(f *fleet) {
			f.putRelease("v1.2.3", pkgs, pkgrepotest.Tar(signed(f.t)), pkgrepotest.Sum([]byte("other")))
		}, nil, "is not used: its SHA-256 is not the one that update.json gives"},
		{"another key", func(f *fleet) {
			f.putRelease("v1.2.3", pkgs, pkgrepotest.Tar(indexFiles(f.t, pkgs, otherPGPKey())), "")
		}, nil, "repomd.xml.asc"},
		{"an RPM that differs", func(f *fleet) {
			other := maps.Clone(pkgs)
			other[packageNames[2]] = []byte("another")
			f.putRelease("v1.2.3", pkgs, pkgrepotest.Tar(indexFiles(f.t, other, releasePGPKey())), "")
		}, []string{"deb"}, "the rpm index lists " + packageNames[2] + ", which is not beside the builds with that SHA-256"},
		{"a Release.gpg that does not check", func(f *fleet) {
			files := signed(f.t)
			files["deb/Release.gpg"] = indexFiles(f.t, pkgs, otherPGPKey())["deb/Release.gpg"]
			f.putRelease("v1.2.3", pkgs, pkgrepotest.Tar(files), "")
		}, []string{"rpm"}, "the deb index: deb/Release.gpg"},
		{"an extra file", func(f *fleet) {
			files := signed(f.t)
			files["deb/extra"] = []byte("x")
			f.putRelease("v1.2.3", pkgs, pkgrepotest.Tar(files), "")
		}, nil, "which it may not"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, _, logs := packageFleet(t, func(f *fleet) {
				f.opts.releasePackageKeys = []keys.PackageKey{{Name: "test.asc", Armored: releasePGPKey().Public()}}
				c.put(f)
			})
			var s webSessionInfo
			f.owner().get("/session", &s)
			if got := slices.Sorted(maps.Keys(s.Repository)); !slices.Equal(got, c.formats) || len(s.Packages) != 4 {
				t.Errorf("session: %+v", s)
			}
			if !strings.Contains(logs.String(), c.log) {
				t.Errorf("log has no %q:\n%s", c.log, logs)
			}
			if !slices.Contains(c.formats, "rpm") {
				for _, p := range []string{"/repo/htc-fleet.repo", "/repo/rpm/repodata/repomd.xml", "/repo/rpm/" + packageNames[2]} {
					if resp, _ := fetch(t, f, "GET", p, ""); resp.StatusCode != 404 {
						t.Errorf("%s: %d", p, resp.StatusCode)
					}
				}
			}
			if !slices.Contains(c.formats, "deb") {
				for _, p := range []string{"/repo/htc-fleet.sources", "/repo/deb/Release", "/repo/deb/" + packageNames[0]} {
					if resp, _ := fetch(t, f, "GET", p, ""); resp.StatusCode != 404 {
						t.Errorf("%s: %d", p, resp.StatusCode)
					}
				}
			}
			get200(t, f, packagesPath+packageNames[2])
		})
	}
}

func TestReleaseKeys(t *testing.T) {
	f, _, _ := packageFleet(t)
	resp, body := fetch(t, f, "GET", releaseKeysPath, "")
	if resp.StatusCode != 200 || body != strings.Join(f.cfg.ReleaseKeys, "\n")+"\n" || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Errorf("%d %q %v", resp.StatusCode, body, resp.Header)
	}
	// Also without builds.
	none := newFleet(t)
	if _, body := fetch(t, none, "GET", releaseKeysPath, ""); body != none.cfg.ReleaseKeys[0]+"\n" {
		t.Errorf("%q", body)
	}
}
