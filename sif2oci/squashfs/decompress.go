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

package squashfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/klauspost/compress/zlib"
	"github.com/klauspost/compress/zstd"
	"github.com/pierrec/lz4/v4"
	"github.com/ulikunitz/xz"
)

// maxXZDict is the largest dictionary an xz block may declare: mksquashfs
// keeps it within the block size, at most 1 MiB.
const maxXZDict = 2 << 20

// decompressor decompresses a block to at most limit bytes, or to exactly
// limit if exact is set.
type decompressor interface {
	decompress(src []byte, limit int, exact bool) ([]byte, error)
}

func newDecompressor(id uint16) (decompressor, error) {
	switch id {
	case compGzip:
		return &gzipDec{}, nil
	case compZstd:
		d, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(0), zstd.WithDecoderMaxMemory(4<<20), zstd.WithDecoderMaxWindow(4<<20))
		if err != nil {
			return nil, err
		}
		return zstdDec{d}, nil
	case compXZ:
		return xzDec{}, nil
	case compLZ4:
		return lz4Dec{}, nil
	}
	if name, ok := compNames[id]; ok {
		return nil, fmt.Errorf("%w: the file system is compressed with %s, which is not read here; gzip, zstd, xz and lz4 are", ErrCompression, name)
	}
	return nil, bad("compression %d", id)
}

var errTooBig = errors.New("a block decompresses to more than it may")

// ErrCompression is a file system compressed in a way that is not read here.
var ErrCompression = errors.New("unsupported compression")

func checkSize(out []byte, limit int, exact bool) ([]byte, error) {
	if len(out) > limit {
		return nil, errTooBig
	}
	if exact && len(out) != limit {
		return nil, fmt.Errorf("a block decompresses to %d bytes, not %d", len(out), limit)
	}
	return out, nil
}

// gzipDec is zlib, as squashfs calls gzip.
type gzipDec struct {
	pool sync.Pool
}

func (g *gzipDec) decompress(src []byte, limit int, exact bool) ([]byte, error) {
	var r io.ReadCloser
	if v := g.pool.Get(); v != nil {
		r = v.(io.ReadCloser)                                                      //nolint:forcetypeassert // only these are put in the pool
		if err := r.(zlib.Resetter).Reset(bytes.NewReader(src), nil); err != nil { //nolint:forcetypeassert // zlib's readers reset
			return nil, err
		}
	} else {
		var err error
		if r, err = zlib.NewReader(bytes.NewReader(src)); err != nil {
			return nil, err
		}
	}
	defer g.pool.Put(r)
	return readLimited(r, limit, exact)
}

type zstdDec struct{ d *zstd.Decoder }

func (z zstdDec) decompress(src []byte, limit int, exact bool) ([]byte, error) {
	out, err := z.d.DecodeAll(src, make([]byte, 0, limit))
	if err != nil {
		return nil, err
	}
	return checkSize(out, limit, exact)
}

// xzDec is xz streams, one to a block, with no filter but LZMA2.
type xzDec struct{}

func (xzDec) decompress(src []byte, limit int, exact bool) ([]byte, error) {
	r, err := xz.ReaderConfig{DictCap: maxXZDict, SingleStream: true}.NewReader(bytes.NewReader(src))
	if err != nil {
		return nil, err
	}
	return readLimited(r, limit, exact)
}

// lz4Dec is LZ4's block format, which squashfs uses without frames.
type lz4Dec struct{}

func (lz4Dec) decompress(src []byte, limit int, exact bool) ([]byte, error) {
	out := make([]byte, limit)
	n, err := lz4.UncompressBlock(src, out)
	if err != nil {
		return nil, fmt.Errorf("lz4: %w", err)
	}
	return checkSize(out[:n], limit, exact)
}

// readLimited reads all of r, which may not be more than limit bytes. A
// stream that ends early is an error.
func readLimited(r io.Reader, limit int, exact bool) ([]byte, error) {
	out := make([]byte, limit+1)
	n := 0
	for n < len(out) {
		m, err := r.Read(out[n:])
		n += m
		if errors.Is(err, io.EOF) {
			return checkSize(out[:n], limit, exact)
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, errTooBig
}
