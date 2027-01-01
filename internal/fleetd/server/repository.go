package server

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"

	"github.com/htcondor/htc-fleet/internal/fleetd/builds"
	"github.com/htcondor/htc-fleet/internal/fleetd/pkgrepo"
	"github.com/htcondor/htc-fleet/internal/fleetd/secfile"
	"github.com/htcondor/htc-fleet/internal/fleetd/store"
	"github.com/htcondor/htc-fleet/keys"
	"github.com/htcondor/htc-fleet/release"
)

// The service's repository key is kept in the database, encrypted, or
// without a database key in repoKeyFile.
const (
	repoKeyName = "repository_openpgp"
	repoKeyFile = "repository.key"
	maxKeyFile  = 64 << 10

	// lastIndexesFile keeps the file of indexes of the last release that
	// named one, in the data directory.
	lastIndexesFile = "repository-indexes.tar"

	// releaseKeysPath serves the release keys, one per line.
	releaseKeysPath = "/release-keys"

	// maxIndexes bounds the file of repository indexes.
	maxIndexes = 80 << 20
)

// repoState is what the repository is made from, and the repository that
// was made last.
type repoState struct {
	key         *pkgrepo.Key       // nil if the indexes are not signed by the service
	releaseRing openpgp.EntityList // the keys that sign releases
	releaseKeys []byte             // the same, armored, one after the other
	keyring     []byte             // the same, in one armored block

	mu      sync.Mutex
	current *repository // nil if there is none
	failed  string      // the SHA-256 of the file of indexes that failed last
	problem string      // logged last
	// kept is set while the update names no indexes, and the service serves
	// those of the last release that did, if it can; keptFor is the digest
	// of the update that it checked them for.
	kept    bool
	keptFor string
}

// repository is the apt and dnf repository that the service serves: the
// indexes of a release, as the release signed them.
type repository struct {
	sum      string // of the file of indexes
	data     []byte // the file of indexes
	version  string
	kept     bool // that of an earlier release, while the update names none
	index    *pkgrepo.Index
	repoFile []byte
	sources  []byte
}

// serviceHost is the host of the service's address.
func (s *Server) serviceHost() string {
	if u, err := url.Parse(s.cfg.PublicURL); err == nil && u.Host != "" {
		return u.Host
	}
	return s.cfg.PublicURL
}

// openRepository reads the keys that sign releases and, if the service signs
// the indexes too, its repository key. Only the repository key keeps the
// service from starting.
func (s *Server) openRepository(ctx context.Context) error {
	releaseKeys := keys.PackageKeys()
	if s.releasePackageKeys != nil {
		releaseKeys = s.releasePackageKeys
	}
	var armored [][]byte
	for _, k := range releaseKeys {
		list, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(k.Armored))
		if err != nil {
			s.log.Error("a key that signs packages of releases cannot be read", "key", k.Name, "err", err)
			continue
		}
		s.pkgRepo.releaseRing = append(s.pkgRepo.releaseRing, list...)
		armored = append(armored, k.Armored)
		s.pkgRepo.releaseKeys = append(s.pkgRepo.releaseKeys, k.Armored...)
		if !bytes.HasSuffix(s.pkgRepo.releaseKeys, []byte("\n")) {
			s.pkgRepo.releaseKeys = append(s.pkgRepo.releaseKeys, '\n')
		}
	}
	if len(armored) > 0 {
		var err error
		if s.pkgRepo.keyring, err = pkgrepo.Keyring(armored...); err != nil {
			s.log.Error("the keys that sign packages of releases cannot be read", "err", err)
			s.pkgRepo.releaseRing = nil
		}
	}
	if s.cfg.SignPackageIndexes {
		key, err := s.repositoryKey(ctx)
		if err != nil {
			return err
		}
		s.pkgRepo.key = key
	}
	if len(s.packages()) > 0 {
		s.repository()
	}
	return nil
}

// repository returns the repository of the release that the service offers,
// or nil if there is none. It reads the release's file of indexes again when
// the builds name another, and logs a problem when it is not the one it
// logged last.
func (s *Server) repository() *repository {
	p, err := s.builds.RepositoryIndex(s.cfg.Keys())
	st := &s.pkgRepo
	st.mu.Lock()
	defer st.mu.Unlock()
	switch {
	case p == nil && err == nil:
		digest := ""
		if u, _ := s.builds.Update(s.cfg.Keys()); u != nil {
			digest = u.Digest
		}
		if !st.kept || st.keptFor != digest {
			st.kept, st.keptFor = true, digest
			repo, err := s.lastRepository(st.current)
			st.current = repo
			s.repoProblem(err, repo)
		}
		return st.current
	case p == nil:
		st.current, st.kept = nil, false
		s.repoProblem(err, nil)
		return nil
	case st.current != nil && st.current.sum == p.SHA256 && !st.kept:
		return st.current
	case st.failed == p.SHA256 && !st.kept:
		return nil
	}
	st.kept = false
	data, err := readIndexes(p)
	var repo *repository
	if err == nil {
		repo, err = s.readRepository(data, p.SHA256, p.Version)
	}
	st.current = repo
	st.failed = ""
	if repo == nil {
		st.failed = p.SHA256
	} else if werr := writeKeyFile(filepath.Join(s.cfg.DataDir, lastIndexesFile), data); werr != nil {
		s.log.Warn("the repository indexes could not be kept for when an update names none", "err", werr)
	}
	s.repoProblem(err, repo)
	return repo
}

// lastRepository is the repository of the last release that named
// indexes, those in memory or else those kept in the data directory, checked
// again against the release keys and the packages beside the builds. It is
// nil if there is none.
func (s *Server) lastRepository(current *repository) (*repository, error) {
	var data []byte
	if current != nil {
		data = current.data
	} else {
		f, err := os.Open(filepath.Join(s.cfg.DataDir, lastIndexesFile)) //nolint:gosec // in the configured data directory
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		data, err = io.ReadAll(io.LimitReader(f, maxIndexes+1))
		_ = f.Close() // only read
		if err != nil {
			return nil, err
		}
		if len(data) > maxIndexes {
			return nil, fmt.Errorf("%s is larger than %d bytes", lastIndexesFile, maxIndexes)
		}
	}
	h := sha256.Sum256(data)
	repo, err := s.readRepository(data, hex.EncodeToString(h[:]), "")
	if repo != nil {
		repo.kept = true
	}
	return repo, err
}

// repoProblem logs what is wrong with the repository, once, or that it is
// offered. st.mu is held.
func (s *Server) repoProblem(err error, repo *repository) {
	st := &s.pkgRepo
	problem := ""
	if err != nil {
		problem = err.Error()
	}
	if repo != nil {
		problem += "\x00" + repo.sum
	}
	if problem == st.problem {
		return
	}
	before := st.problem
	st.problem = problem
	switch {
	case repo == nil && err != nil:
		s.log.Warn("there is no repository of htc-zygote; machines are offered the downloads", "err", err)
	case repo == nil:
		if before != "" {
			s.log.Info("there is no repository of htc-zygote; machines are offered the downloads")
		}
	default:
		if err != nil {
			s.log.Warn("part of the repository of htc-zygote is left out", "err", err)
		}
		args := []any{"version", repo.version, "apt", repo.index.Has(builds.Deb), "dnf", repo.index.Has(builds.RPM)}
		if repo.kept {
			args = append(args, "note", "the update names no repository indexes; these are those of the last release that did")
		}
		if st.key != nil {
			args = append(args, "service_key", st.key.Fingerprint())
		}
		s.log.Info("machines are offered a repository of htc-zygote", args...)
	}
}

// readIndexes reads the file of indexes that the builds name.
func readIndexes(p *builds.Package) ([]byte, error) {
	f, err := p.Open()
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxIndexes+1))
	_ = f.Close() // only read
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p.Name, err)
	}
	if h := sha256.Sum256(data); len(data) > maxIndexes || hex.EncodeToString(h[:]) != p.SHA256 {
		return nil, fmt.Errorf("%s changed while it was read", p.Name)
	}
	return data, nil
}

// readRepository reads a file of indexes and checks it: each index against
// the release keys, and each package that it lists against the package of
// that name beside the builds. It adds the service's signature if the service
// signs the indexes too. version is the release's, or "" to take it from the
// packages.
func (s *Server) readRepository(data []byte, sum, version string) (*repository, error) {
	st := &s.pkgRepo
	if len(st.releaseRing) == 0 {
		return nil, errors.New("there is no key that signs packages of releases")
	}
	x, err := pkgrepo.ReadIndex(bytes.NewReader(data), st.releaseRing)
	if x == nil {
		return nil, fmt.Errorf("the repository indexes: %w", err)
	}
	errs := []error{err}
	for _, format := range []string{builds.Deb, builds.RPM} {
		if !x.Has(format) {
			continue
		}
		for _, name := range x.Listed(format) {
			p, err := s.builds.RepositoryPackage(name)
			if err != nil || p == nil || p.SHA256 != x.Lists(format, name) {
				errs = append(errs, errors.Join(fmt.Errorf("the %s index lists %s, which is not beside the builds with that SHA-256", format, name), err))
				x.Drop(format)
				break
			}
			if version == "" {
				version = p.Version
			}
		}
	}
	if !x.Has(builds.Deb) && !x.Has(builds.RPM) {
		return nil, errors.Join(errs...)
	}
	if st.key != nil {
		if err := x.SignToo(st.key); err != nil {
			return nil, errors.Join(append(errs, fmt.Errorf("signing the indexes with the service's key: %w", err))...)
		}
	}
	host := s.serviceHost()
	return &repository{sum: sum, data: data, version: version, index: x, repoFile: pkgrepo.DNFRepo(s.cfg.PublicURL, host),
		sources: pkgrepo.AptSources(s.cfg.PublicURL, host, st.keyring)}, errors.Join(errs...)
}

// repositoryKey reads the repository's key, or makes it.
func (s *Server) repositoryKey(ctx context.Context) (*pkgrepo.Key, error) {
	file := filepath.Join(s.cfg.DataDir, repoKeyFile)
	for _, left := range []string{file + ".new", file + ".dead"} {
		if err := os.Remove(left); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	bits := cmp.Or(s.repoKeyBits, pkgrepo.KeyBits)
	newKey := func() ([]byte, error) {
		k, err := pkgrepo.NewKey("htc-fleet repository", s.serviceHost(), bits)
		if err != nil {
			return nil, err
		}
		s.log.Info("made the repository's key", "fingerprint", k.Fingerprint(), "user_id", k.UserID())
		return k.Private()
	}
	data, err := s.store.Blob(ctx, repoKeyName, func() ([]byte, error) {
		data, err := readKeyFile(file, "the repository key file")
		if data != nil {
			s.log.Info("the repository's key is moved into the database", "file", file)
		}
		return data, err
	}, newKey)
	if errors.Is(err, store.ErrNoKey) {
		s.log.Warn("the repository's key is kept unencrypted, in a file: there is neither a signing key nor "+s.cfg.Setting("database.kek_file"), "file", file)
		if data, err = readKeyFile(file, "the repository key file"); err == nil && data == nil {
			if data, err = newKey(); err == nil {
				err = writeKeyFile(file, data)
			}
		}
	} else if err == nil {
		err = removeKeyFile(file)
	}
	if err != nil {
		return nil, fmt.Errorf("the repository's key: %w", err)
	}
	return pkgrepo.ParseKey(data)
}

// readKeyFile returns what a file holds, or nil if there is none. The file
// must be a file, not a link, and the service's own, as secfile.CheckWritten
// checks.
func readKeyFile(name, what string) ([]byte, error) {
	li, err := os.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !li.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file; remove it", name)
	}
	f, err := os.Open(name) //nolint:gosec // in the configured data directory
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if fi, err := f.Stat(); err != nil || !os.SameFile(li, fi) {
		return nil, errors.Join(fmt.Errorf("%s changed while it was read", name), err)
	}
	if err := secfile.CheckWritten(f, what); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxKeyFile+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data) > maxKeyFile {
		return nil, fmt.Errorf("%s is damaged; remove it to have it made again", name)
	}
	return data, nil
}

// writeKeyFile writes a file that only the service may read, at once.
func writeKeyFile(name string, data []byte) error {
	tmp := name + ".new"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, name)
}

// releaseKeys serves the keys that the service trusts to sign releases, one
// per line, for htc-zygote install -release-keys -.
func (s *Server) releaseKeys(w http.ResponseWriter, r *http.Request, _ *request) {
	if !s.downloadAllowed(w, r) {
		return
	}
	var out bytes.Buffer
	for _, k := range s.cfg.Keys() {
		out.WriteString(release.FormatPublicKey(k) + "\n")
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(out.Bytes()))
}

const noRepository = "This service has no repository of htc-zygote."

// repoFile serves the files that set up the repository on a machine, and
// the keys.
func (s *Server) repoFile(w http.ResponseWriter, r *http.Request, _ *request) {
	if !s.downloadAllowed(w, r) {
		return
	}
	repo := s.repository()
	if repo == nil {
		http.Error(w, noRepository, http.StatusNotFound)
		return
	}
	var body []byte
	kind := "text/plain; charset=utf-8"
	switch r.PathValue("file") {
	case pkgrepo.RepoFile:
		if repo.index.Has(builds.RPM) {
			body = repo.repoFile
		}
	case pkgrepo.SourcesFile:
		if repo.index.Has(builds.Deb) {
			body = repo.sources
		}
	case pkgrepo.KeyFile:
		// Repository files of earlier versions name this file; dnf takes the
		// release keys from it too.
		body, kind = s.pkgRepo.releaseKeys, "application/pgp-keys"
		if s.pkgRepo.key != nil {
			body = append(s.pkgRepo.key.Public(), s.pkgRepo.releaseKeys...)
		}
	case pkgrepo.ReleaseKeyFile:
		body, kind = s.pkgRepo.releaseKeys, "application/pgp-keys"
	}
	if body == nil {
		http.Error(w, "There is no such file.", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", kind)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
}

// repoContent serves a file of the dnf or apt repository: an index, or a
// package that the index lists with the SHA-256 that the package has.
func (s *Server) repoContent(w http.ResponseWriter, r *http.Request, _ *request) {
	if !s.downloadAllowed(w, r) {
		return
	}
	repo := s.repository()
	if repo == nil {
		http.Error(w, noRepository, http.StatusNotFound)
		return
	}
	dir, file, format := pkgrepo.RPMDir, r.PathValue("rpm"), builds.RPM
	if !strings.HasPrefix(r.URL.Path, pkgrepo.Path+pkgrepo.RPMDir+"/") {
		dir, file, format = pkgrepo.DebDir, r.PathValue("deb"), builds.Deb
	}
	if !repo.index.Has(format) {
		http.Error(w, noRepository, http.StatusNotFound)
		return
	}
	name := dir + "/" + file
	if data := repo.index.File(name); data != nil {
		switch path.Ext(name) {
		case ".asc", ".gpg":
			w.Header().Set("Content-Type", "application/pgp-signature")
		case ".gz":
			w.Header().Set("Content-Type", "application/gzip")
		case ".xml":
			w.Header().Set("Content-Type", "application/xml")
		default:
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		}
		http.ServeContent(w, r, path.Base(name), time.Time{}, bytes.NewReader(data))
		return
	}
	sum := repo.index.Lists(format, file)
	if sum == "" {
		http.Error(w, "There is no such file.", http.StatusNotFound)
		return
	}
	if p, err := s.builds.RepositoryPackage(file); err == nil && p != nil && p.SHA256 == sum {
		f, err := p.Open()
		if err != nil {
			s.log.Error("serving a package of the repository", "file", file, "err", err)
			http.Error(w, "The file could not be read.", http.StatusInternalServerError)
			return
		}
		defer func() { _ = f.Close() }()
		w.Header().Set("Content-Type", p.ContentType())
		w.Header().Set("ETag", `"`+p.SHA256+`"`)
		http.ServeContent(w, r, "", time.Time{}, f)
		return
	}
	http.Error(w, "There is no such file.", http.StatusNotFound)
}

// repositoryOffers reports, for the session, which repositories hold the
// packages that the service offers now: by format, the address of the file
// that sets it up on a machine.
func (s *Server) repositoryOffers(pkgs []*builds.Package) map[string]string {
	repo := s.repository()
	if repo == nil {
		return nil
	}
	lists := map[string]bool{builds.Deb: repo.index.Has(builds.Deb), builds.RPM: repo.index.Has(builds.RPM)}
	for _, p := range pkgs {
		if lists[p.Format] && repo.index.Lists(p.Format, p.Name) != p.SHA256 {
			lists[p.Format] = false
		}
	}
	out := map[string]string{}
	if lists[builds.Deb] {
		out[builds.Deb] = s.cfg.PublicURL + pkgrepo.Path + pkgrepo.SourcesFile
	}
	if lists[builds.RPM] {
		out[builds.RPM] = s.cfg.PublicURL + pkgrepo.Path + pkgrepo.RepoFile
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
