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

// Package sif2oci converts a .sif image, as Apptainer and SingularityCE
// build them, to an archive that "docker load" reads. It finds the image's
// SquashFS partition, reads the file system without mounting it, and streams
// its files as the image's one layer, in the order of their data, with a
// configuration whose entrypoint is Apptainer's "exec" action.
//
// Inspect reads what an image's superblock says, so that the memory
// (Memory) and disk (Need, Room) a conversion takes are known before Write
// starts. Punch frees the image's blocks as they are written, for when the
// .sif file is not wanted afterwards.
package sif2oci
