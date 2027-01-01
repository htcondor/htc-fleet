package setup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/htcondor/htc-fleet/api"
	"github.com/htcondor/htc-fleet/keys"
	"github.com/htcondor/htc-fleet/release"
)

const (
	dnfRepoFile = "/etc/yum.repos.d/htc-fleet.repo"
	// serviceKeyName begins the user ID of a service's repository key.
	serviceKeyName = "htc-fleet repository ("
	// The files of keys that the service serves.
	serviceKeyFile = "htc-fleet-repository.asc"
	releaseKeyFile = "htc-fleet-packages.asc"
	maxKeyFile     = 1 << 20
)

// rpmPubkeys returns the keys in the RPM database.
var rpmPubkeys = func(ctx context.Context) ([]rpmKey, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "rpm", "--query", "gpg-pubkey", "--queryformat", "%{NAME}-%{VERSION}-%{RELEASE}\\t%{SUMMARY}\\n").Output()
	if err != nil && len(out) == 0 {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, nil // there is none
		}
		return nil, err
	}
	var keys []rpmKey
	for line := range strings.Lines(string(out)) {
		name, summary, _ := strings.Cut(strings.TrimRight(line, "\n"), "\t")
		keys = append(keys, rpmKey{name, summary})
	}
	return keys, nil
}

// repositoryTrust says which keys apt or dnf trusts for the service's
// repository on this machine, whose htc-zygote is a package of the format,
// release.Deb or release.RPM.
func (h *host) repositoryTrust(ctx context.Context, format string) *api.RepositoryTrust {
	switch format {
	case release.Deb:
		return h.aptTrust()
	case release.RPM:
		return h.dnfTrust(ctx)
	}
	return nil
}

// trust sorts keys into the release package keys, the service's and others.
type trust struct {
	release, service, other []string
}

func (t *trust) add(list openpgp.EntityList) {
	released := map[string]bool{}
	for _, k := range keys.PackageKeys() {
		ring, _ := openpgp.ReadArmoredKeyRing(bytes.NewReader(k.Armored)) // compiled in and tested
		for _, e := range ring {
			released[fingerprint(e)] = true
		}
	}
	for _, e := range list {
		fp := fingerprint(e)
		switch {
		case released[fp]:
			t.release = append(t.release, fp)
		case isServiceKey(e):
			t.service = append(t.service, fp)
		default:
			t.other = append(t.other, fp)
		}
	}
}

func (t *trust) result(where string) *api.RepositoryTrust {
	switch {
	case len(t.service) > 0:
		return &api.RepositoryTrust{State: api.TrustService, Reason: where + " trusts the service's repository key " + strings.Join(t.service, ", ")}
	case len(t.other) > 0:
		return &api.RepositoryTrust{State: api.TrustUnknown, Reason: where + " trusts " + strings.Join(t.other, ", ") + ", which is neither a release package key nor a service's repository key"}
	case len(t.release) == 0:
		return &api.RepositoryTrust{State: api.TrustUnknown, Reason: where + " names no key"}
	}
	return &api.RepositoryTrust{State: api.TrustRelease}
}

func fingerprint(e *openpgp.Entity) string { return fmt.Sprintf("%X", e.PrimaryKey.Fingerprint) }

func isServiceKey(e *openpgp.Entity) bool {
	for name := range e.Identities {
		if strings.HasPrefix(name, serviceKeyName) {
			return true
		}
	}
	return false
}

// readKeys reads armored or binary OpenPGP public keys.
func readKeys(data []byte) (openpgp.EntityList, error) {
	if bytes.Contains(data, []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----")) {
		var out openpgp.EntityList
		rest := data
		for {
			i := bytes.Index(rest, []byte("-----BEGIN PGP PUBLIC KEY BLOCK-----"))
			if i < 0 {
				break
			}
			rest = rest[i:]
			end := bytes.Index(rest, []byte("-----END PGP PUBLIC KEY BLOCK-----"))
			if end < 0 {
				return nil, errors.New("a block of keys does not end")
			}
			end += len("-----END PGP PUBLIC KEY BLOCK-----")
			list, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(rest[:end]))
			if err != nil {
				return nil, err
			}
			out = append(out, list...)
			rest = rest[end:]
		}
		return out, nil
	}
	return openpgp.ReadKeyRing(bytes.NewReader(data))
}

// readSmall reads a file of at most maxKeyFile bytes.
func (h *host) readSmall(name string) ([]byte, error) {
	f, err := os.Open(h.path(name)) //nolint:gosec // fixed paths and those the repository file names
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxKeyFile+1))
	if err == nil && len(data) > maxKeyFile {
		err = fmt.Errorf("%s is larger than %d bytes", name, maxKeyFile)
	}
	return data, err
}

// aptTrust reads the keys in, or named by, Signed-By in the service's apt
// repository file.
func (h *host) aptTrust() *api.RepositoryTrust {
	data, err := h.readSmall(aptSources)
	if errors.Is(err, fs.ErrNotExist) {
		return &api.RepositoryTrust{State: api.TrustNone}
	}
	if err != nil {
		return &api.RepositoryTrust{State: api.TrustUnknown, Reason: err.Error()}
	}
	value, ok := signedBy(data)
	if !ok {
		return &api.RepositoryTrust{State: api.TrustUnknown, Reason: aptSources + " has no Signed-By; apt trusts the keys in /etc/apt/trusted.gpg.d"}
	}
	var t trust
	if strings.Contains(value, "-----BEGIN PGP PUBLIC KEY BLOCK-----") {
		list, err := readKeys([]byte(value))
		if err != nil {
			return &api.RepositoryTrust{State: api.TrustUnknown, Reason: "the keys in " + aptSources + ": " + err.Error()}
		}
		t.add(list)
		return t.result(aptSources)
	}
	for _, name := range strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
		if !path.IsAbs(name) {
			// A fingerprint, of a key in apt's trusted keys.
			return &api.RepositoryTrust{State: api.TrustUnknown, Reason: aptSources + " names a key by fingerprint, " + name}
		}
		data, err := h.readSmall(name)
		if err == nil {
			var list openpgp.EntityList
			if list, err = readKeys(data); err == nil {
				t.add(list)
				continue
			}
		}
		return &api.RepositoryTrust{State: api.TrustUnknown, Reason: "the keys in " + name + ", which " + aptSources + " names: " + err.Error()}
	}
	return t.result(aptSources)
}

// signedBy returns the value of the Signed-By field of a deb822 file of one
// stanza, with the lines that continue it, each " ." taken as an empty line.
func signedBy(data []byte) (string, bool) {
	var value []string
	in, found := false, false
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t"):
			if in {
				v := strings.TrimSpace(line)
				if v == "." {
					v = ""
				}
				value = append(value, v)
			}
		case strings.HasPrefix(strings.ToLower(line), "signed-by:"):
			in, found = true, true
			if v := strings.TrimSpace(line[len("signed-by:"):]); v != "" {
				value = append(value, v)
			}
		default:
			in = false
		}
	}
	return strings.Join(value, "\n"), found
}

// dnfTrust reads the keys that gpgkey names in the service's dnf repository
// file, and those of services in the RPM database.
func (h *host) dnfTrust(ctx context.Context) *api.RepositoryTrust {
	data, err := h.readSmall(dnfRepoFile)
	if errors.Is(err, fs.ErrNotExist) {
		return &api.RepositoryTrust{State: api.TrustNone}
	}
	if err != nil {
		return &api.RepositoryTrust{State: api.TrustUnknown, Reason: err.Error()}
	}
	var t trust
	if all, err := rpmPubkeys(ctx); err != nil {
		return &api.RepositoryTrust{State: api.TrustUnknown, Reason: "the keys in the RPM database: " + err.Error()}
	} else if i := slices.IndexFunc(all, func(k rpmKey) bool { return strings.Contains(k.summary, serviceKeyName) }); i >= 0 {
		return &api.RepositoryTrust{State: api.TrustService, Reason: "the RPM database holds " + all[i].summary}
	}
	for _, check := range []string{"gpgcheck", "repo_gpgcheck"} {
		if v := strings.ToLower(iniValue(data, fleetRepo, check)); v != "1" && v != "yes" && v != "true" && v != "on" {
			return &api.RepositoryTrust{State: api.TrustService, Reason: dnfRepoFile + " does not have " + check + "=1, so dnf takes what the service sends unchecked"}
		}
	}
	gpgkey := iniValue(data, fleetRepo, "gpgkey")
	for _, u := range strings.FieldsFunc(gpgkey, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
		parsed, err := url.Parse(u)
		if err != nil {
			return &api.RepositoryTrust{State: api.TrustUnknown, Reason: dnfRepoFile + " names " + u}
		}
		if parsed.Scheme != "file" {
			// dnf takes whatever keys are at the address.
			if b := path.Base(parsed.Path); b == serviceKeyFile || b == releaseKeyFile {
				return &api.RepositoryTrust{State: api.TrustService, Reason: dnfRepoFile + " takes keys from " + u + ", which the service serves"}
			}
			return &api.RepositoryTrust{State: api.TrustUnknown, Reason: dnfRepoFile + " takes keys from " + u}
		}
		data, err := h.readSmall(parsed.Path)
		if err == nil {
			var list openpgp.EntityList
			if list, err = readKeys(data); err == nil {
				t.add(list)
				continue
			}
		}
		return &api.RepositoryTrust{State: api.TrustUnknown, Reason: "the keys in " + parsed.Path + ", which " + dnfRepoFile + " names: " + err.Error()}
	}
	return t.result(dnfRepoFile)
}

// iniValue returns the value of a key in a section of an INI file, with the
// lines that continue it.
func iniValue(data []byte, section, key string) string {
	var value []string
	in, cont := false, false
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(trimmed, "["):
			in, cont = trimmed == "["+section+"]", false
		case !in || trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";"):
			cont = cont && trimmed != ""
		case cont && (line[0] == ' ' || line[0] == '\t'):
			value = append(value, trimmed)
		default:
			k, v, ok := strings.Cut(trimmed, "=")
			cont = ok && strings.TrimSpace(k) == key
			if cont {
				value = append(value, strings.TrimSpace(v))
			}
		}
	}
	return strings.Join(value, " ")
}
