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

// Package siftest makes small SIF files for tests.
package siftest

import (
	"encoding/binary"
	"slices"
)

// File system types of a SIF partition.
const (
	Squash          int32 = 1
	EncryptedSquash int32 = 5
)

// Layout of the SIF format; see package sif.
const (
	headerSize     = 128
	descriptorSize = 585
	dataPartition  = 0x4004
	partPrimary    = 2
)

// Wrap puts a file system in a SIF file as Apptainer lays one out: a header,
// a definition file and a primary partition descriptor, padding, then the
// data, which starts at 8192. arch is the header's number for the
// architecture, such as "02" for amd64. The header says it was made at
// 1700000000.
func Wrap(fsys []byte, fsType int32, arch string) []byte {
	const descs = 3
	dataOff := int64(4096)
	head := make([]byte, headerSize)
	copy(head, "#!/usr/bin/env run-singularity\n")
	copy(head[32:], "SIF_MAGIC\x00")
	copy(head[42:], "01\x00")
	copy(head[45:], "04\x00")
	le := binary.LittleEndian
	le.PutUint64(head[64:], 1700000000)
	le.PutUint64(head[88:], descs)
	le.PutUint64(head[96:], headerSize)
	le.PutUint64(head[104:], descs*descriptorSize)
	le.PutUint64(head[112:], uint64(dataOff))
	desc := make([]byte, descs*descriptorSize)
	def := []byte("Bootstrap: docker\nFrom: alpine\n")
	put := func(i int, kind int32, at, size int64) []byte {
		d := desc[i*descriptorSize:]
		le.PutUint32(d, uint32(kind)) //nolint:gosec // the format's signed number
		d[4] = 1
		le.PutUint32(d[5:], uint32(i+1))   //nolint:gosec // a small number
		le.PutUint64(d[17:], uint64(at))   //nolint:gosec // not negative
		le.PutUint64(d[25:], uint64(size)) //nolint:gosec // not negative
		return d
	}
	put(0, 0x4001, dataOff, int64(len(def)))
	fsAt := dataOff + 4096
	d := put(1, dataPartition, fsAt, int64(len(fsys)))
	le.PutUint32(d[201:], uint32(fsType)) //nolint:gosec // the format's signed number
	le.PutUint32(d[205:], uint32(partPrimary))
	copy(d[209:], arch)
	out := slices.Concat(head, desc)
	out = append(out, make([]byte, dataOff-int64(len(out)))...)
	out = append(out, def...)
	out = append(out, make([]byte, fsAt-int64(len(out)))...)
	return append(out, fsys...)
}
