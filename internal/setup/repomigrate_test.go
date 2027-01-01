package setup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/pkgrepo"
	"github.com/htcondor/htc-fleet/keys"
	"github.com/htcondor/htc-fleet/release"
)

// fakeRPM stands in for the RPM database.
type fakeRPM struct {
	keys   []rpmKey
	erased []string
	fail   error
}

func (r *fakeRPM) install(t *testing.T) {
	t.Helper()
	wasQuery, wasErase := rpmPubkeys, rpmErase
	rpmPubkeys = func(context.Context) ([]rpmKey, error) { return slices.Clone(r.keys), nil }
	rpmErase = func(_ context.Context, names []string) error {
		if r.fail != nil {
			return r.fail
		}
		r.erased = append(r.erased, names...)
		r.keys = slices.DeleteFunc(r.keys, func(k rpmKey) bool { return slices.Contains(names, k.name) })
		return nil
	}
	t.Cleanup(func() { rpmPubkeys, rpmErase = wasQuery, wasErase })
}

func writeFiles(t *testing.T, h *host, files map[string]string) {
	t.Helper()
	for name, data := range files {
		p := h.path(name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func readFile(t *testing.T, h *host, name string) string {
	t.Helper()
	data, err := os.ReadFile(h.path(name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestCheckRepositoryApt(t *testing.T) {
	service, err := pkgrepo.NewKey("htc-fleet repository", "fleet.example.org", 2048)
	if err != nil {
		t.Fatal(err)
	}
	written := string(pkgrepo.AptSources("https://fleet.example.org", "fleet.example.org", service.Public()))
	h := &host{root: t.TempDir()}
	writeFiles(t, h, map[string]string{aptSources: written})
	if got := h.checkRepository(t.Context(), release.Deb); got.State != api.TrustRelease {
		t.Fatalf("%+v", got)
	}
	migrated := readFile(t, h, aptSources)
	if want := strings.Split(written, "Signed-By:")[0] + "Signed-By: " + aptKeyFile + "\n"; migrated != want {
		t.Errorf("the file:\n%s", migrated)
	}
	if got := readFile(t, h, aptKeyFile); got != string(releaseKeys()) {
		t.Errorf("the keys: %q", got)
	}
	// Again, and with the keys stale.
	h.checkRepository(t.Context(), release.Deb)
	if readFile(t, h, aptSources) != migrated {
		t.Error("changed again")
	}
	writeFiles(t, h, map[string]string{aptKeyFile: string(service.Public())})
	if got := h.checkRepository(t.Context(), release.Deb); got.State != api.TrustRelease || readFile(t, h, aptKeyFile) != string(releaseKeys()) {
		t.Errorf("stale keys: %+v", got)
	}

	// A file that htc-fleetd did not write.
	other := "Types: deb\nURIs: https://fleet.example.org/repo/deb/\nSuites: ./\nSigned-By:\n" + strings.SplitN(written, "Signed-By:\n", 2)[1]
	h = &host{root: t.TempDir()}
	writeFiles(t, h, map[string]string{aptSources: other})
	if got := h.checkRepository(t.Context(), release.Deb); got.State != api.TrustService {
		t.Errorf("%+v", got)
	}
	if readFile(t, h, aptSources) != other || h.exists(aptKeyFile) {
		t.Error("another file changed")
	}
}

func TestCheckRepositoryDNF(t *testing.T) {
	old := "[htc-fleet]\nname=htc-zygote from fleet.example.org\nbaseurl=https://fleet.example.org/repo/rpm/\nenabled=1\nrepo_gpgcheck=1\ngpgcheck=0\n" +
		"gpgkey=https://fleet.example.org/repo/htc-fleet-repository.asc\n"
	want := "[htc-fleet]\nname=htc-zygote from fleet.example.org\nbaseurl=https://fleet.example.org/repo/rpm/\nenabled=1\nrepo_gpgcheck=1\ngpgcheck=1\n" +
		"gpgkey=file://" + dnfKeyFile + "\nskip_if_unavailable=1\n"
	if fresh := string(pkgrepo.DNFRepo("https://fleet.example.org", "fleet.example.org")); fresh != want {
		t.Errorf("not as the service writes it:\n%s", fresh)
	}
	serviceKey := rpmKey{"gpg-pubkey-0badc0de-65a1b2c3", "htc-fleet repository (fleet.example.org) public key"}
	rocky := rpmKey{"gpg-pubkey-350d275d-6279464b", "Rocky Enterprise Software Foundation - Release key 2022 <releng@rockylinux.org> public key"}

	h := &host{root: t.TempDir()}
	writeFiles(t, h, map[string]string{dnfRepoFile: old, "/var/cache/dnf/htc-fleet-0123abcd/pubring/pubring.kbx": "x"})
	db := &fakeRPM{keys: []rpmKey{rocky, serviceKey}}
	db.install(t)
	if got := h.checkRepository(t.Context(), release.RPM); got.State != api.TrustRelease {
		t.Fatalf("%+v", got)
	}
	if got := readFile(t, h, dnfRepoFile); got != want {
		t.Errorf("the file:\n%s", got)
	}
	if got := readFile(t, h, dnfKeyFile); got != string(releaseKeys()) {
		t.Errorf("the keys: %q", got)
	}
	if !slices.Equal(db.erased, []string{serviceKey.name}) {
		t.Errorf("erased %v", db.erased)
	}
	if h.exists("/var/cache/dnf/htc-fleet-0123abcd/pubring") {
		t.Error("dnf's copy of the keys is left")
	}
	// Again: nothing changes.
	h.checkRepository(t.Context(), release.RPM)
	if got := readFile(t, h, dnfRepoFile); got != want {
		t.Errorf("the file:\n%s", got)
	}

	// The same keys, in another order, are left as they are.
	if len(keys.PackageKeys()) == 1 {
		again := string(keys.PackageKeys()[0].Armored) + "\n"
		writeFiles(t, h, map[string]string{dnfKeyFile: again})
		h.checkRepository(t.Context(), release.RPM)
		if readFile(t, h, dnfKeyFile) != again {
			t.Error("the keys were written again")
		}
	}

	// rpm cannot remove the key.
	h = &host{root: t.TempDir()}
	writeFiles(t, h, map[string]string{dnfRepoFile: old})
	db = &fakeRPM{keys: []rpmKey{serviceKey}, fail: errors.New("can't create transaction lock")}
	db.install(t)
	got := h.checkRepository(t.Context(), release.RPM)
	if got.State != api.TrustService || !strings.Contains(got.Reason, "removing "+serviceKey.name+" from the RPM database: can't create transaction lock") {
		t.Errorf("%+v", got)
	}
	if readFile(t, h, dnfRepoFile) != want {
		t.Error("the file was left")
	}

	// Files that htc-fleetd did not write.
	for _, other := range []string{
		"[htc-fleet]\nbaseurl=https://example.org/rpm/\ngpgkey=https://example.org/key.asc\n",
		old + "[another]\nbaseurl=https://example.org/\n",
		strings.Replace(old, "gpgkey=", "gpgkey=file:///etc/pki/rpm-gpg/RPM-GPG-KEY-other ", 1),
	} {
		h = &host{root: t.TempDir()}
		writeFiles(t, h, map[string]string{dnfRepoFile: other})
		(&fakeRPM{}).install(t)
		h.checkRepository(t.Context(), release.RPM)
		if readFile(t, h, dnfRepoFile) != other || h.exists(dnfKeyFile) {
			t.Errorf("changed:\n%s", other)
		}
	}
}

func TestCheckRepositoryUnknownPackage(t *testing.T) {
	if got := CheckRepository(t.Context(), ""); got == nil || got.State != api.TrustUnknown || got.Reason == "" {
		t.Errorf("%+v", got)
	}
}
