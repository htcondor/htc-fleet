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
)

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
	}
	if name, ok := compNames[id]; ok {
		return nil, fmt.Errorf("the file system is compressed with %s; only gzip and zstd are read here", name)
	}
	return nil, bad("compression %d", id)
}

var errTooBig = errors.New("a block decompresses to more than it may")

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
	out := make([]byte, limit+1)
	n, err := io.ReadFull(r, out)
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		err = nil
	}
	if err != nil {
		return nil, err
	}
	if n > limit {
		return nil, errTooBig
	}
	return checkSize(out[:n], limit, exact)
}

type zstdDec struct{ d *zstd.Decoder }

func (z zstdDec) decompress(src []byte, limit int, exact bool) ([]byte, error) {
	out, err := z.d.DecodeAll(src, make([]byte, 0, limit))
	if err != nil {
		return nil, err
	}
	return checkSize(out, limit, exact)
}
