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

package sif

import (
	"bytes"
	"errors"
	"os"
	"testing"

	"github.com/htcondor/htc-fleet/sif2oci/internal/siftest"
)

// TestPartitions: the primary squashfs is found; an encrypted one is
// refused by name; a bare squashfs file is taken whole.
func TestPartitions(t *testing.T) {
	fsys, err := os.ReadFile("../squashfs/testdata/gzip.sqfs")
	if err != nil {
		t.Fatal(err)
	}
	image := siftest.Wrap(fsys, siftest.Squash, "04")
	p, err := FindPartition(bytes.NewReader(image), int64(len(image)))
	if err != nil || p.Offset != 8192 || p.Size != int64(len(fsys)) || p.Arch != "arm64" || p.Created != 1700000000 {
		t.Errorf("%+v %v", p, err)
	}
	enc := siftest.Wrap(fsys, siftest.EncryptedSquash, "04")
	if _, err := FindPartition(bytes.NewReader(enc), int64(len(enc))); !errors.Is(err, ErrEncrypted) {
		t.Errorf("encrypted: %v", err)
	}
	if p, err := FindPartition(bytes.NewReader(fsys), int64(len(fsys))); err != nil || p.Offset != 0 || p.Size != int64(len(fsys)) {
		t.Errorf("bare: %+v %v", p, err)
	}
	if _, err := FindPartition(bytes.NewReader([]byte("#!/bin/sh\necho no\n")), 18); err == nil {
		t.Error("a script is an image")
	}
	short := image[:len(image)-100]
	if _, err := FindPartition(bytes.NewReader(short), int64(len(short))); err == nil {
		t.Error("a partition past the end of the file")
	}
}
