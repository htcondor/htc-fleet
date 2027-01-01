package pkgrepo

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"

	"github.com/htcondor/htc-fleet/internal/fleetd/builds"
)

// The repositories below Path.
const (
	RPMDir = "rpm"
	DebDir = "deb"
)

// The files of the indexes, below Path.
const (
	repomdFile    = RPMDir + "/repodata/repomd.xml"
	repomdSigFile = repomdFile + ".asc"
	releaseFile   = DebDir + "/Release"
	releaseSig    = DebDir + "/Release.gpg"
	inRelease     = DebDir + "/InRelease"
	packagesFile  = DebDir + "/Packages"
)

// Bounds of the file of indexes.
const (
	maxIndexFile  = 32 << 20 // one file in it
	maxIndexTotal = 64 << 20 // all of them
	maxPrimary    = 64 << 20 // primary.xml, uncompressed
)

var (
	// indexEntry are the files that the file of indexes may hold.
	indexEntry = regexp.MustCompile(`^(rpm/repodata/[A-Za-z0-9][A-Za-z0-9._-]{0,200}|deb/(Packages|Packages\.gz|Release|Release\.gpg|InRelease))$`)
	sha256Hex  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Index is the indexes of a release's apt and dnf repositories, as the
// release workflow wrote and signed them, and the packages that they list.
type Index struct {
	files    map[string][]byte            // by path below Path
	packages map[string]map[string]string // by format: file name to SHA-256
	keyring  openpgp.EntityList           // that checked them
}

// ReadIndex reads the file of indexes, a tar file, and checks each index's
// signature against the release keys and the files that it lists. An index
// that is missing or does not check is left out, and the error says why. The
// Index is nil if neither is left; the error lists what went wrong, also
// beside an Index.
func ReadIndex(r io.Reader, release openpgp.EntityList) (*Index, error) {
	files, err := readIndexFiles(r)
	if err != nil {
		return nil, err
	}
	x := &Index{files: map[string][]byte{}, packages: map[string]map[string]string{}, keyring: release}
	var errs []error
	for _, f := range []struct {
		format, dir string
		check       func(map[string][]byte, openpgp.EntityList) (map[string]string, error)
	}{{builds.RPM, RPMDir, checkDNF}, {builds.Deb, DebDir, checkApt}} {
		pkgs, err := f.check(files, release)
		if err != nil {
			errs = append(errs, fmt.Errorf("the %s index: %w", f.format, err))
			continue
		}
		x.packages[f.format] = pkgs
		for name, data := range files {
			if strings.HasPrefix(name, f.dir+"/") {
				x.files[name] = data
			}
		}
	}
	if len(x.packages) == 0 {
		return nil, errors.Join(errs...)
	}
	return x, errors.Join(errs...)
}

// readIndexFiles reads the regular files of the tar file, which must all be
// among indexEntry, and its directories, rpm, rpm/repodata and deb.
func readIndexFiles(r io.Reader) (map[string][]byte, error) {
	tr := tar.NewReader(r)
	files := map[string][]byte{}
	total := 0
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("the file of indexes: %w", err)
		}
		name := strings.TrimSuffix(strings.TrimPrefix(h.Name, "./"), "/")
		switch {
		case h.Typeflag == tar.TypeDir && (name == "." || name == "" || name == RPMDir || name == RPMDir+"/repodata" || name == DebDir):
			continue
		case h.Typeflag != tar.TypeReg || !indexEntry.MatchString(name):
			return nil, fmt.Errorf("the file of indexes holds %q, which it may not", h.Name)
		case files[name] != nil:
			return nil, fmt.Errorf("the file of indexes holds %s twice", name)
		case h.Size > maxIndexFile || total+int(h.Size) > maxIndexTotal:
			return nil, fmt.Errorf("the file of indexes is too large at %s", name)
		}
		data, err := io.ReadAll(io.LimitReader(tr, h.Size))
		if err != nil {
			return nil, fmt.Errorf("the file of indexes: %s: %w", name, err)
		}
		total += len(data)
		files[name] = data
	}
	return files, nil
}

// Has reports whether the index of a format (builds.RPM or builds.Deb) is
// there.
func (x *Index) Has(format string) bool { return x != nil && x.packages[format] != nil }

// Lists returns the SHA-256 that the index of a format gives a package, or
// "" if it does not list it.
func (x *Index) Lists(format, name string) string {
	if x == nil {
		return ""
	}
	return x.packages[format][name]
}

// Listed returns the file names of the packages that the index of a format
// lists.
func (x *Index) Listed(format string) []string {
	if x == nil {
		return nil
	}
	out := make([]string, 0, len(x.packages[format]))
	for name := range x.packages[format] {
		out = append(out, name)
	}
	return out
}

// Drop leaves out the index of a format.
func (x *Index) Drop(format string) {
	dir := RPMDir
	if format == builds.Deb {
		dir = DebDir
	}
	delete(x.packages, format)
	for name := range x.files {
		if strings.HasPrefix(name, dir+"/") {
			delete(x.files, name)
		}
	}
}

// File returns a file of the indexes by its path below Path, such as
// rpm/repodata/repomd.xml, or nil if there is none.
func (x *Index) File(name string) []byte {
	if x == nil {
		return nil
	}
	return x.files[name]
}

// checkDNF checks repomd.xml against its signature, and the files that it
// lists against their SHA-256, and returns the RPMs that primary.xml lists.
func checkDNF(files map[string][]byte, release openpgp.EntityList) (map[string]string, error) {
	repomd, sig := files[repomdFile], files[repomdSigFile]
	if repomd == nil || sig == nil {
		return nil, errors.New("there is no repodata/repomd.xml, or no repomd.xml.asc")
	}
	if _, err := openpgp.CheckArmoredDetachedSignature(release, bytes.NewReader(repomd), bytes.NewReader(sig), nil); err != nil {
		return nil, fmt.Errorf("repomd.xml.asc: %w", err)
	}
	var md struct {
		Data []struct {
			Type     string   `xml:"type,attr"`
			Checksum checksum `xml:"checksum"`
			Location location `xml:"location"`
		} `xml:"data"`
	}
	if err := xml.Unmarshal(repomd, &md); err != nil {
		return nil, fmt.Errorf("repomd.xml: %w", err)
	}
	var primary string
	for _, d := range md.Data {
		name := RPMDir + "/" + d.Location.Href
		if !strings.HasPrefix(d.Location.Href, "repodata/") || files[name] == nil {
			return nil, fmt.Errorf("repomd.xml lists %q, which is not there", d.Location.Href)
		}
		if err := d.Checksum.matches(files[name]); err != nil {
			return nil, fmt.Errorf("%s: %w", d.Location.Href, err)
		}
		if d.Type == "primary" {
			primary = name
		}
	}
	if primary == "" {
		return nil, errors.New("repomd.xml lists no primary.xml")
	}
	var in io.Reader = bytes.NewReader(files[primary])
	switch {
	case strings.HasSuffix(primary, ".gz"):
		zr, err := gzip.NewReader(in)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path.Base(primary), err)
		}
		in = zr
	case !strings.HasSuffix(primary, ".xml"):
		return nil, fmt.Errorf("%s is compressed in a way that is not read; gzip is", path.Base(primary))
	}
	var p struct {
		Packages []struct {
			Checksum checksum `xml:"checksum"`
			Location location `xml:"location"`
		} `xml:"package"`
	}
	if err := xml.NewDecoder(io.LimitReader(in, maxPrimary)).Decode(&p); err != nil {
		return nil, fmt.Errorf("%s: %w", path.Base(primary), err)
	}
	out := map[string]string{}
	for _, pkg := range p.Packages {
		name, sum := pkg.Location.Href, strings.TrimSpace(pkg.Checksum.Value)
		if pp := builds.ParsePackageName(name); pp == nil || pp.Format != builds.RPM {
			return nil, fmt.Errorf("primary.xml lists %q, which is not an RPM of htc-zygote", name)
		}
		if pkg.Checksum.Type != "sha256" || !sha256Hex.MatchString(sum) {
			return nil, fmt.Errorf("primary.xml gives %s no SHA-256", name)
		}
		out[name] = sum
	}
	if len(out) == 0 {
		return nil, errors.New("primary.xml lists no RPM")
	}
	return out, nil
}

type checksum struct {
	Type  string `xml:"type,attr"`
	Value string `xml:",chardata"`
}

type location struct {
	Href string `xml:"href,attr"`
}

func (c checksum) matches(data []byte) error {
	if c.Type != "sha256" {
		return fmt.Errorf("the checksum is %s, not sha256", c.Type)
	}
	if got := sum(data); got != strings.TrimSpace(c.Value) {
		return fmt.Errorf("its SHA-256 is %s, not %s", got, strings.TrimSpace(c.Value))
	}
	return nil
}

func sum(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

// checkApt checks InRelease and Release.gpg against Release, Release against
// the files that it lists, and returns the debs that Packages lists.
func checkApt(files map[string][]byte, release openpgp.EntityList) (map[string]string, error) {
	rel, sig, inline, packages := files[releaseFile], files[releaseSig], files[inRelease], files[packagesFile]
	if rel == nil || sig == nil || inline == nil || packages == nil {
		return nil, errors.New("there is no Release, Release.gpg, InRelease or Packages")
	}
	if _, err := openpgp.CheckArmoredDetachedSignature(release, bytes.NewReader(rel), bytes.NewReader(sig), nil); err != nil {
		return nil, fmt.Errorf("deb/Release.gpg: %w", err)
	}
	b, _ := clearsign.Decode(inline)
	if b == nil {
		return nil, errors.New("deb/InRelease is not signed in the clear")
	}
	if _, err := b.VerifySignature(release, nil); err != nil {
		return nil, fmt.Errorf("deb/InRelease: %w", err)
	}
	if !sameText(b.Plaintext, rel) {
		return nil, errors.New("deb/InRelease does not hold Release")
	}
	listed, err := releaseSums(rel)
	if err != nil {
		return nil, err
	}
	if _, ok := listed["Packages"]; !ok {
		return nil, errors.New("deb/Release does not list Packages")
	}
	for name, want := range listed {
		data := files[DebDir+"/"+name]
		if data == nil {
			return nil, fmt.Errorf("deb/Release lists %s, which is not there", name)
		}
		if got := sum(data) + " " + strconv.Itoa(len(data)); got != want {
			return nil, fmt.Errorf("deb/Release gives %s the SHA-256 and size %s, not %s", name, want, got)
		}
	}
	return packageSums(packages)
}

// releaseSums reads the SHA256 field of Release: by file name, the SHA-256
// and the size.
func releaseSums(rel []byte) (map[string]string, error) {
	out := map[string]string{}
	in := false
	sc := bufio.NewScanner(bytes.NewReader(rel))
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, " ") {
			in = strings.TrimSpace(line) == "SHA256:"
			continue
		}
		if !in {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 3 || !sha256Hex.MatchString(f[0]) || strings.Contains(f[2], "/") {
			return nil, fmt.Errorf("deb/Release has a bad line in SHA256: %q", line)
		}
		if _, err := strconv.ParseUint(f[1], 10, 63); err != nil {
			return nil, fmt.Errorf("deb/Release has a bad line in SHA256: %q", line)
		}
		out[f[2]] = f[0] + " " + f[1]
	}
	return out, sc.Err()
}

// packageSums reads Packages: by file name, the SHA-256 of each deb.
func packageSums(packages []byte) (map[string]string, error) {
	out := map[string]string{}
	var name, sha string
	end := func() error {
		if name == "" && sha == "" {
			return nil
		}
		if pp := builds.ParsePackageName(name); pp == nil || pp.Format != builds.Deb {
			return fmt.Errorf("deb/Packages lists %q, which is not a deb of htc-zygote", name)
		}
		if !sha256Hex.MatchString(sha) {
			return fmt.Errorf("deb/Packages gives %s no SHA-256", name)
		}
		out[name] = sha
		name, sha = "", ""
		return nil
	}
	sc := bufio.NewScanner(bytes.NewReader(packages))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" {
			if err := end(); err != nil {
				return nil, err
			}
			continue
		}
		if v, ok := strings.CutPrefix(line, "Filename:"); ok {
			name = strings.TrimPrefix(strings.TrimSpace(v), "./")
		} else if v, ok := strings.CutPrefix(line, "SHA256:"); ok {
			sha = strings.TrimSpace(v)
		}
	}
	if err := errors.Join(sc.Err(), end()); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("deb/Packages lists no deb")
	}
	return out, nil
}

// sameText reports whether the text of InRelease is Release, whose last
// line's end a signature in the clear may leave out.
func sameText(plain, rel []byte) bool {
	return bytes.Equal(bytes.TrimRight(plain, "\n"), bytes.TrimRight(rel, "\n"))
}
