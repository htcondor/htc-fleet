package setup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/internal/fleetd/pkgrepo"
	"github.com/htcondor/htc-fleet/keys"
	"github.com/htcondor/htc-fleet/release"
)

func TestRepositoryTrust(t *testing.T) {
	service, err := pkgrepo.NewKey("htc-fleet repository", "fleet.example.org", 2048)
	if err != nil {
		t.Fatal(err)
	}
	other, err := pkgrepo.NewKey("someone", "else", 2048)
	if err != nil {
		t.Fatal(err)
	}
	released := keys.PackageKeys()[0].Armored
	keyring, err := pkgrepo.Keyring(released)
	if err != nil {
		t.Fatal(err)
	}
	withService, err := pkgrepo.Keyring(service.Public(), released)
	if err != nil {
		t.Fatal(err)
	}
	sources := func(keyring []byte) string {
		return string(pkgrepo.AptSources("https://fleet.example.org", "fleet.example.org", keyring))
	}
	oldRepo := "[htc-fleet]\nname=htc-zygote from fleet.example.org\nbaseurl=https://fleet.example.org/repo/rpm/\nenabled=1\nrepo_gpgcheck=1\ngpgcheck=1\n" +
		"gpgkey=https://fleet.example.org/repo/htc-fleet-repository.asc https://fleet.example.org/repo/htc-fleet-packages.asc\n"
	for _, c := range []struct {
		name   string
		format string
		files  map[string]string
		rpm    []string
		want   string
	}{
		{"no apt file", release.Deb, nil, nil, api.TrustNone},
		{"apt, inline service key", release.Deb, map[string]string{aptSources: sources(service.Public())}, nil, api.TrustService},
		{"apt, inline release keys", release.Deb, map[string]string{aptSources: sources(keyring)}, nil, api.TrustRelease},
		{"apt, inline both", release.Deb, map[string]string{aptSources: sources(withService)}, nil, api.TrustService},
		{"apt, inline other", release.Deb, map[string]string{aptSources: sources(other.Public())}, nil, api.TrustUnknown},
		{"apt, a file of release keys", release.Deb, map[string]string{
			aptSources:                    "Types: deb\nURIs: https://fleet.example.org/repo/deb/\nSuites: ./\nSigned-By: /usr/share/htc-zygote/k.asc\n",
			"/usr/share/htc-zygote/k.asc": string(released) + string(released),
		}, nil, api.TrustRelease},
		{"apt, files", release.Deb, map[string]string{
			aptSources: "Types: deb\nURIs: https://fleet.example.org/repo/deb/\nSuites: ./\nSigned-By: /k/a.asc, /k/b.asc\n",
			"/k/a.asc": string(released), "/k/b.asc": string(service.Public()),
		}, nil, api.TrustService},
		{"apt, no Signed-By", release.Deb, map[string]string{aptSources: "Types: deb\nURIs: https://fleet.example.org/repo/deb/\nSuites: ./\n"}, nil, api.TrustUnknown},
		{"apt, a missing file", release.Deb, map[string]string{aptSources: "Types: deb\nSigned-By: /k/none.asc\n"}, nil, api.TrustUnknown},
		{"no dnf file", release.RPM, nil, nil, api.TrustNone},
		{"dnf, as earlier versions wrote it", release.RPM, map[string]string{dnfRepoFile: oldRepo}, nil, api.TrustService},
		{"dnf, as this version writes it", release.RPM, map[string]string{dnfRepoFile: string(pkgrepo.DNFRepo("https://fleet.example.org", "fleet.example.org"))}, nil, api.TrustRelease},
		{"dnf, migrated", release.RPM, map[string]string{
			dnfRepoFile: strings.Replace(oldRepo, "gpgkey=https", "gpgkey=file:///usr/share/htc-zygote/htc-fleet-packages.asc\nx=https", 1),
			"/usr/share/htc-zygote/htc-fleet-packages.asc": string(released),
		}, []string{"Rocky Enterprise Software Foundation - Release key 2022 <releng@rockylinux.org> public key"}, api.TrustRelease},
		{"dnf, the service key in the RPM database", release.RPM, map[string]string{
			dnfRepoFile: string(pkgrepo.DNFRepo("https://fleet.example.org", "fleet.example.org")),
		}, []string{"htc-fleet repository (fleet.example.org) public key"}, api.TrustService},
		{"dnf, another address", release.RPM, map[string]string{dnfRepoFile: "[htc-fleet]\ngpgkey=https://example.org/key.asc\n"}, nil, api.TrustUnknown},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := &host{root: t.TempDir()}
			for name, data := range c.files {
				p := h.path(name)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			was := rpmPubkeys
			rpmPubkeys = func(context.Context) ([]string, error) { return c.rpm, nil }
			t.Cleanup(func() { rpmPubkeys = was })
			got := h.repositoryTrust(t.Context(), c.format)
			if got == nil || got.State != c.want {
				t.Fatalf("%+v, want %s", got, c.want)
			}
			if (got.State == api.TrustService || got.State == api.TrustUnknown) && got.Reason == "" {
				t.Error("no reason")
			}
		})
	}
	if got := (&host{root: t.TempDir()}).repositoryTrust(t.Context(), ""); got != nil {
		t.Errorf("without a package: %+v", got)
	}
}
