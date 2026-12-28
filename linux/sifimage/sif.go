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

// Package sifimage makes a Docker image of a .sif image: it reads the SIF's
// descriptors, finds its squashfs file system, and streams the files as the
// one layer of an archive that "docker load" reads. It also names such
// images, and the .sif images that jobs name by an osdf:// or pelican:// URL.
package sifimage

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
)

// The SIF format, as Apptainer writes it: a header, then descriptors, then
// the data objects they describe. Every number is little-endian.
const (
	headerSize     = 128
	descriptorSize = 585
	maxDescriptors = 1 << 16

	dataPartition = 0x4004

	fsSquash          = 1
	fsEncryptedSquash = 5

	partSystem  = 1
	partPrimary = 2
)

var sifMagic = []byte("SIF_MAGIC\x00")

// sifArch are the architectures the SIF header numbers, by Go's names.
var sifArch = map[string]string{"01": "386", "02": "amd64", "03": "arm", "04": "arm64", "05": "ppc64", "06": "ppc64le",
	"07": "mips", "08": "mipsle", "09": "mips64", "10": "mips64le", "11": "s390x", "12": "riscv64", "13": "loong64"}

// ErrEncrypted is a .sif image whose file system is encrypted.
var ErrEncrypted = errors.New("the .sif image is encrypted, which is not supported here")

// Partition is where an image's file system is in its file.
type Partition struct {
	Offset, Size int64
	Arch         string // as Go names it; empty if not known
	Created      int64  // seconds since 1970, from the SIF header
}

// signed is a number of the format as an int64; one too large for that is
// as large as an int64 can be, which then fails the checks that follow.
func signed(u uint64) int64 {
	if u > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(u) //nolint:gosec // checked above
}

// FindPartition finds the squashfs file system in a .sif image, or takes a
// file that is a squashfs file system as a whole.
func FindPartition(r io.ReaderAt, size int64) (Partition, error) {
	head := make([]byte, headerSize)
	if size < 4 {
		return Partition{}, errors.New("the image is too short")
	}
	n, err := r.ReadAt(head[:min(int64(headerSize), size)], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return Partition{}, err
	}
	head = head[:n]
	if len(head) >= 4 && binary.LittleEndian.Uint32(head) == 0x73717368 {
		return Partition{Offset: 0, Size: size}, nil
	}
	if len(head) < headerSize || string(head[32:42]) != string(sifMagic) {
		return Partition{}, errors.New("the image is neither a .sif image nor a squashfs file system")
	}
	le := binary.LittleEndian
	created := signed(le.Uint64(head[64:]))
	total := signed(le.Uint64(head[88:]))
	offset := signed(le.Uint64(head[96:]))
	if total <= 0 || total > maxDescriptors || offset < headerSize || offset > size || total*descriptorSize > size-offset {
		return Partition{}, fmt.Errorf("the .sif image has %d descriptors at %d", total, offset)
	}
	descriptors := make([]byte, total*descriptorSize)
	if _, err := r.ReadAt(descriptors, offset); err != nil {
		return Partition{}, err
	}
	var found, system []Partition
	encrypted := false
	for i := range total {
		d := descriptors[i*descriptorSize:]
		used := d[4] != 0
		if !used || int32(le.Uint32(d)) != dataPartition { //nolint:gosec // the format's signed number
			continue
		}
		at, length := signed(le.Uint64(d[17:])), signed(le.Uint64(d[25:]))
		extra := d[201:]
		fsType, partType := int32(le.Uint32(extra)), int32(le.Uint32(extra[4:])) //nolint:gosec // the format's signed numbers
		if partType != partPrimary && partType != partSystem {
			continue
		}
		if fsType == fsEncryptedSquash {
			encrypted = true
			continue
		}
		if fsType != fsSquash {
			continue
		}
		if at < headerSize || length <= 0 || at > size || length > size-at {
			return Partition{}, fmt.Errorf("the .sif image's file system is outside it")
		}
		p := Partition{Offset: at, Size: length, Arch: sifArch[string(extra[8:10])], Created: created}
		if partType == partPrimary {
			found = append(found, p)
		} else {
			system = append(system, p)
		}
	}
	switch {
	case len(found) == 1:
		return found[0], nil
	case len(found) > 1:
		return Partition{}, errors.New("the .sif image has more than one primary file system")
	case encrypted:
		return Partition{}, ErrEncrypted
	case len(system) == 1:
		return system[0], nil
	}
	return Partition{}, errors.New("the .sif image has no squashfs file system")
}
