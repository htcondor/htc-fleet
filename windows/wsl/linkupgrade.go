package wsl

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
)

// MaxLink is the largest link that ReadLink takes from a root file system.
const MaxLink = 64 << 20

// ReadLink reads the link from the distribution's root file system, a
// gzipped tar: the program that the package carries. It stops when ctx ends.
func ReadLink(ctx context.Context, rootfs io.Reader) ([]byte, error) {
	zr, err := gzip.NewReader(ctxReader{ctx, rootfs})
	if err != nil {
		return nil, err
	}
	defer func() { _ = zr.Close() }()
	want := strings.TrimPrefix(LinkProgram, "/")
	tr := tar.NewReader(zr)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("the root file system has no %s", LinkProgram)
		}
		if err != nil {
			return nil, err
		}
		if strings.TrimPrefix(path.Clean("/"+h.Name), "/") != want {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("%s in the root file system is not a file", LinkProgram)
		}
		if h.Size <= 0 || h.Size > MaxLink {
			return nil, fmt.Errorf("%s in the root file system has %d bytes", LinkProgram, h.Size)
		}
		data, err := io.ReadAll(io.LimitReader(tr, h.Size))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) != h.Size {
			return nil, fmt.Errorf("%s in the root file system is cut short", LinkProgram)
		}
		return data, nil
	}
}

// ctxReader reads until its context ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// Digest is the SHA-256 of data, in hexadecimal.
func Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// linkUpgrade is the shell script that installs a link from its standard
// input, as root in the distribution, unless the link there has the digest
// $1: it writes the new one beside the link at $2, checks its digest, syncs
// it and renames it over the link. A link that runs keeps running; the new
// one runs when the service next starts it. It prints "current" or
// "replaced". It is one line: wsl.exe passes it as one argument.
var linkUpgrade = strings.Join([]string{
	`set -e`,
	`link="$2"`,
	`tmp="${link%/*}/.htc-wsl-link.new"`,
	`have=$(sha256sum "$link" 2>/dev/null | cut -c1-64)`,
	`if [ "x$have" = "x$1" ]; then cat >/dev/null; echo current; exit 0; fi`,
	`rm -f "$tmp"`,
	`cat >"$tmp"`,
	`got=$(sha256sum "$tmp" | cut -c1-64)`,
	`if [ "x$got" != "x$1" ]; then rm -f "$tmp"; echo received a link with the digest "$got"; exit 3; fi`,
	`chmod 0755 "$tmp"`,
	`sync "$tmp"`,
	`mv -f "$tmp" "$link"`,
	`sync "${link%/*}" || true`,
	`echo replaced`,
}, "; ")

// UpgradeLinkArgs are wsl.exe's arguments to install, from its standard
// input, the link whose digest is digest, unless the distribution has it.
func UpgradeLinkArgs(digest string) []string {
	return []string{"--distribution", Distribution, "--user", "root", "--exec", "/bin/sh", "-c", linkUpgrade, "sh", digest, LinkProgram}
}

// UpgradedLink reads what the script of UpgradeLinkArgs printed, and how it
// ended, and says whether it replaced the link.
func UpgradedLink(out string, err error) (bool, error) {
	text := strings.TrimSpace(strings.ReplaceAll(out, "\x00", ""))
	last := text
	if i := strings.LastIndexByte(text, '\n'); i >= 0 {
		last = strings.TrimSpace(text[i+1:])
	}
	switch {
	case err != nil:
		return false, fmt.Errorf("%w: %s", err, text)
	case last == "replaced":
		return true, nil
	case last == "current":
		return false, nil
	}
	return false, fmt.Errorf("the distribution said %q", text)
}
