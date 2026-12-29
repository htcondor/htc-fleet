// Copyright 2026 Morgridge Institute for Research
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package sifimage

import (
	"context"
	"crypto/md5" //nolint:gosec // md5 is how the federation may report a checksum, not a protection
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// client is an HTTP client that reaches the Pelican cache's socket.
func client(socket string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", socket)
			},
			DisableCompression: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// digests reads RFC 3230 Digest headers: algorithm names in lower case.
func digests(h http.Header) map[string]string {
	out := map[string]string{}
	for _, line := range h.Values("Digest") {
		for part := range strings.SplitSeq(line, ",") {
			name, value, ok := strings.Cut(strings.TrimSpace(part), "=")
			if ok && value != "" {
				out[strings.ToLower(name)] = value
			}
		}
	}
	return out
}

func decodeBase64(s string) ([]byte, error) {
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// Object is what the cache said of an object.
type Object struct {
	Path     string
	Size     int64
	Checksum string // as in a name: "md5-HEX"
}

// Lookup asks the cache, at its socket, for an object's size and MD5. It is
// false if the cache does not answer, or gives no MD5.
func Lookup(ctx context.Context, socket, path string) (Object, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "http://localhost"+path, nil)
	if err != nil {
		return Object{}, false
	}
	req.Header.Set("Want-Digest", "md5")
	resp, err := client(socket, 60*time.Second).Do(req)
	if err != nil {
		return Object{}, false
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Object{}, false
	}
	size, err := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	if err != nil || size <= 0 {
		return Object{}, false
	}
	sum, ok := checksum(digests(resp.Header))
	if !ok {
		return Object{}, false
	}
	return Object{Path: path, Size: size, Checksum: sum}, true
}

// fixCRC reads a crc32c in base64, as XRootD may give it, as hex.
func fixCRC(d map[string]string) map[string]string {
	if v, ok := d["crc32c"]; ok && strings.HasSuffix(v, "=") {
		if b, err := decodeBase64(v); err == nil && len(b) == 4 {
			d["crc32c"] = hex.EncodeToString(b)
		}
	}
	return d
}

// Sums are the checksums of what was read.
type Sums struct {
	Size   int64
	SHA256 string
	CRC32C string
	MD5    string
}

// Matches is whether what was read has the checksum a name gives.
func (s Sums) Matches(checksum string) bool {
	alg, value, _ := strings.Cut(checksum, "-")
	return alg == "md5" && value == s.MD5
}

// hasher hashes what passes through it.
type hasher struct {
	n                int64
	sha, md5, crc32c hash.Hash
}

func newHasher() *hasher {
	return &hasher{sha: sha256.New(), md5: md5.New(), crc32c: crc32.New(crc32.MakeTable(crc32.Castagnoli))} //nolint:gosec // see the import
}

func (h *hasher) Write(b []byte) (int, error) {
	h.n += int64(len(b))
	_, _ = h.sha.Write(b)
	_, _ = h.md5.Write(b)
	_, _ = h.crc32c.Write(b)
	return len(b), nil
}

func (h *hasher) sums() Sums {
	var crc [4]byte
	binary.BigEndian.PutUint32(crc[:], h.crc32c.(hash.Hash32).Sum32()) //nolint:forcetypeassert // crc32's hash is one
	return Sums{Size: h.n, SHA256: hex.EncodeToString(h.sha.Sum(nil)), MD5: hex.EncodeToString(h.md5.Sum(nil)), CRC32C: hex.EncodeToString(crc[:])}
}

// Hash reads all of r and is its checksums.
func Hash(r io.Reader) (Sums, error) {
	h := newHasher()
	_, err := io.Copy(h, r)
	return h.sums(), err
}

// Fetch downloads an object from the cache into w, and is the checksums of
// the bytes it read. If the cache gives the object's crc32c, the download
// must have it.
func Fetch(ctx context.Context, socket, path string, w io.Writer) (Sums, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost"+path, nil)
	if err != nil {
		return Sums{}, err
	}
	req.Header.Set("Want-Digest", "crc32c")
	resp, err := client(socket, 0).Do(req)
	if err != nil {
		return Sums{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return Sums{}, fmt.Errorf("the cache answered %s", resp.Status)
	}
	h := newHasher()
	if _, err := io.Copy(io.MultiWriter(w, h), resp.Body); err != nil {
		return Sums{}, err
	}
	s := h.sums()
	if resp.ContentLength >= 0 && s.Size != resp.ContentLength {
		return Sums{}, errors.New("the download ended early")
	}
	if crc, ok := fixCRC(digests(resp.Header))["crc32c"]; ok && strings.ToLower(crc) != s.CRC32C {
		return Sums{}, errors.New("the download does not have the crc32c the cache gave")
	}
	return s, nil
}
