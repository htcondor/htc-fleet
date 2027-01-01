// Package pkgrepotest writes files of repository indexes, as the release
// workflow does, for tests.
package pkgrepotest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/clearsign"
)

// Files are the indexes of packages, by file name and content, signed by
// key: rpm/repodata/repomd.xml, its primary.xml.gz and repomd.xml.asc, and
// deb/Packages, Packages.gz, Release, Release.gpg and InRelease.
func Files(packages map[string][]byte, key *openpgp.Entity) (map[string][]byte, error) {
	files := map[string][]byte{}
	var primary, debs bytes.Buffer
	primary.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n" + `<metadata xmlns="http://linux.duke.edu/metadata/common" packages="0">` + "\n")
	for _, name := range slices.Sorted(maps.Keys(packages)) {
		sum := Sum(packages[name])
		if strings.HasSuffix(name, ".rpm") {
			fmt.Fprintf(&primary, "<package type=\"rpm\"><name>htc-zygote</name><checksum type=\"sha256\" pkgid=\"YES\">%s</checksum><location href=\"%s\"/></package>\n", sum, name)
		} else {
			fmt.Fprintf(&debs, "Package: htc-zygote\nFilename: ./%s\nSize: %d\nSHA256: %s\n\n", name, len(packages[name]), sum)
		}
	}
	primary.WriteString("</metadata>\n")
	gz := func(data []byte) []byte {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		_, _ = w.Write(data) // to memory
		_ = w.Close()
		return b.Bytes()
	}
	detached := func(data []byte) ([]byte, error) {
		var b bytes.Buffer
		err := openpgp.ArmoredDetachSign(&b, key, bytes.NewReader(data), nil)
		return b.Bytes(), err
	}
	p := gz(primary.Bytes())
	primaryName := "repodata/" + Sum(p) + "-primary.xml.gz"
	files["rpm/"+primaryName] = p
	repomd := fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8"?>
<repomd xmlns="http://linux.duke.edu/metadata/repo">
  <revision>1</revision>
  <data type="primary">
    <checksum type="sha256">%s</checksum>
    <location href="%s"/>
  </data>
</repomd>
`, Sum(p), primaryName)
	files["rpm/repodata/repomd.xml"] = repomd
	var err error
	if files["rpm/repodata/repomd.xml.asc"], err = detached(repomd); err != nil {
		return nil, err
	}
	files["deb/Packages"] = debs.Bytes()
	files["deb/Packages.gz"] = gz(debs.Bytes())
	release := fmt.Appendf(nil, "Origin: htc-fleet\nLabel: htc-fleet\nDate: Fri, 01 Jan 2027 00:00:00 UTC\nSHA256:\n %s %d Packages\n %s %d Packages.gz\n",
		Sum(files["deb/Packages"]), len(files["deb/Packages"]), Sum(files["deb/Packages.gz"]), len(files["deb/Packages.gz"]))
	files["deb/Release"] = release
	if files["deb/Release.gpg"], err = detached(release); err != nil {
		return nil, err
	}
	var inline bytes.Buffer
	w, err := clearsign.Encode(&inline, key.PrivateKey, nil)
	if err != nil {
		return nil, err
	}
	// As gpg does, the last line's end is not signed.
	if _, err := w.Write(bytes.TrimSuffix(release, []byte("\n"))); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	inline.WriteByte('\n')
	files["deb/InRelease"] = inline.Bytes()
	return files, nil
}

// Tar is files in a tar file, with the directories that the release
// workflow's tar has.
func Tar(files map[string][]byte) []byte {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, dir := range []string{"deb/", "rpm/", "rpm/repodata/"} {
		_ = tw.WriteHeader(&tar.Header{Name: dir, Typeflag: tar.TypeDir, Mode: 0o755}) // to memory
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		_ = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(files[name]))})
		_, _ = tw.Write(files[name])
	}
	_ = tw.Close()
	return b.Bytes()
}

// Sum is the SHA-256 of data, in hex.
func Sum(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}
