package setup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/keys"
	"github.com/htcondor/htc-fleet/release"
)

// Where the release keys are kept for apt and for dnf: files that no
// package owns. The package's install script writes them too.
const (
	aptKeyFile = "/etc/apt/keyrings/htc-fleet.asc"
	dnfKeyFile = "/etc/pki/rpm-gpg/RPM-GPG-KEY-htc-fleet"
)

var (
	aptURIs    = regexp.MustCompile(`(?m)^URIs: .*/repo/deb/$`)
	dnfBaseURL = regexp.MustCompile(`(?m)^baseurl=.*/repo/rpm/$`)
	// dnfGPGKey is gpgkey as htc-fleetd wrote it, or as this file has it.
	dnfGPGKey = regexp.MustCompile(`(?m)^gpgkey=(file://` + regexp.QuoteMeta(dnfKeyFile) +
		`|[^ ]+/repo/htc-fleet-(repository|packages)\.asc( [^ ]+/repo/htc-fleet-(repository|packages)\.asc)*)$`)
)

// rpmKey is a key in the RPM database: gpg-pubkey-VERSION-RELEASE.
type rpmKey struct{ name, summary string }

// rpmErase removes keys from the RPM database.
var rpmErase = func(ctx context.Context, names []string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, "rpm", append([]string{"--erase"}, names...)...).CombinedOutput() //nolint:gosec // names from rpm itself
	if err != nil {
		return fmt.Errorf("rpm --erase: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// CheckRepository moves the service's repository files that htc-fleetd
// wrote, on this machine whose htc-zygote is a package of the format, onto
// the release keys that this program carries, as the package's install
// script does, and says which keys apt or dnf trusts then. An empty format
// is a package of a kind that is not known.
func CheckRepository(ctx context.Context, format string) *api.RepositoryTrust {
	if format == "" {
		return &api.RepositoryTrust{State: api.TrustUnknown, Reason: "neither dpkg nor rpm says that it owns " + PackagedBinary}
	}
	return machine.checkRepository(ctx, format)
}

func (h *host) checkRepository(ctx context.Context, format string) *api.RepositoryTrust {
	err := h.migrateRepository(ctx, format)
	t := h.repositoryTrust(ctx, format)
	if err != nil && t != nil && t.State != api.TrustRelease {
		t.Reason = strings.TrimPrefix(t.Reason+"; ", "; ") + err.Error()
		if t.State == api.TrustNone {
			t.State = api.TrustUnknown
		}
	}
	return t
}

// releaseKeys are the release package keys, one after the other.
func releaseKeys() []byte {
	var out []byte
	for _, k := range keys.PackageKeys() {
		out = append(out, k.Armored...)
		if !bytes.HasSuffix(out, []byte("\n")) {
			out = append(out, '\n')
		}
	}
	return out
}

// migrateRepository points the repository file of the format, if htc-fleetd
// wrote it, at the release keys in a file of their own, and writes that
// file. For dnf it removes the keys of services from the RPM database.
func (h *host) migrateRepository(ctx context.Context, format string) error {
	switch format {
	case release.Deb:
		return h.migrateApt()
	case release.RPM:
		return errors.Join(h.migrateDNF(), h.forgetServiceKeys(ctx))
	}
	return nil
}

func (h *host) migrateApt() error {
	data, err := h.readSmall(aptSources)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !bytes.HasPrefix(data, []byte("# htc-zygote from ")) || !aptURIs.Match(data) {
		return nil
	}
	value, _ := signedBy(data)
	switch {
	case value == aptKeyFile:
		return h.putReleaseKeys(aptKeyFile)
	case !strings.Contains(value, "-----BEGIN PGP PUBLIC KEY BLOCK-----"):
		return nil // not as htc-fleetd wrote it
	}
	if err := h.putReleaseKeys(aptKeyFile); err != nil {
		return err
	}
	var out bytes.Buffer
	in := false
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "Signed-By:":
			out.WriteString("Signed-By: " + aptKeyFile + "\n")
			in = true
		case in && strings.HasPrefix(line, " "):
		default:
			in = false
			out.WriteString(line + "\n")
		}
	}
	return h.writeConfig(aptSources, out.Bytes())
}

func (h *host) migrateDNF() error {
	data, err := h.readSmall(dnfRepoFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !bytes.HasPrefix(data, []byte("[htc-fleet]\n")) || bytes.Count(data, []byte("\n[")) != 0 ||
		!dnfBaseURL.Match(data) || !dnfGPGKey.Match(data) {
		return nil
	}
	if err := h.putReleaseKeys(dnfKeyFile); err != nil {
		return err
	}
	var out bytes.Buffer
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "gpgkey="):
			line = "gpgkey=file://" + dnfKeyFile
		case strings.HasPrefix(line, "gpgcheck="):
			line = "gpgcheck=1"
		case strings.HasPrefix(line, "repo_gpgcheck="):
			line = "repo_gpgcheck=1"
		case strings.HasPrefix(line, "skip_if_unavailable="):
			continue
		}
		out.WriteString(line + "\n")
	}
	out.WriteString("skip_if_unavailable=1\n")
	if bytes.Equal(out.Bytes(), data) {
		return nil
	}
	if err := h.writeConfig(dnfRepoFile, out.Bytes()); err != nil {
		return err
	}
	// dnf's copies of the keys that the file named before.
	for _, pattern := range []string{"/var/cache/dnf/htc-fleet-*/pubring", "/var/cache/libdnf5/htc-fleet-*/pubring"} {
		dirs, _ := filepath.Glob(h.path(pattern)) // a valid pattern
		for _, d := range dirs {
			_ = os.RemoveAll(d) // dnf makes it again
		}
	}
	return nil
}

// forgetServiceKeys removes the keys of services from the RPM database.
func (h *host) forgetServiceKeys(ctx context.Context) error {
	all, err := rpmPubkeys(ctx)
	if err != nil {
		return err
	}
	var names []string
	for _, k := range all {
		if strings.Contains(k.summary, serviceKeyName) {
			names = append(names, k.name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	if err := rpmErase(ctx, names); err != nil {
		return fmt.Errorf("removing %s from the RPM database: %w", strings.Join(names, ", "), err)
	}
	return nil
}

// putReleaseKeys writes the release keys to a file, unless it holds the
// same keys already.
func (h *host) putReleaseKeys(name string) error {
	want := releaseKeys()
	if data, err := h.readSmall(name); err == nil {
		if have, err := readKeys(data); err == nil && sameKeys(have, want) {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(h.path(name)), 0o755); err != nil { //nolint:gosec // read by apt and dnf
		return err
	}
	return h.writeConfig(name, want)
}

// sameKeys reports whether a list of keys holds the release keys and no
// other.
func sameKeys(have openpgp.EntityList, want []byte) bool {
	wanted, err := readKeys(want)
	if err != nil || len(have) != len(wanted) {
		return false
	}
	var a, b []string
	for _, e := range have {
		a = append(a, fingerprint(e))
	}
	for _, e := range wanted {
		b = append(b, fingerprint(e))
	}
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// writeConfig replaces a file that everyone may read, at once.
func (h *host) writeConfig(name string, data []byte) error {
	p := h.path(name)
	tmp := p + ".htc-zygote"
	if err := os.WriteFile(tmp, data, 0o644); err != nil { //nolint:gosec // read by apt and dnf
		return err
	}
	if err := os.Chmod(tmp, 0o644); err != nil { //nolint:gosec // against the umask
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
