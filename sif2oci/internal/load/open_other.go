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

//go:build !linux && !darwin

package load

import (
	"errors"
	"os"
)

// open opens the file at path. Owners are not compared here.
func open(path string, sameOwner bool) (*os.File, error) {
	if sameOwner {
		return nil, errors.New("--same-owner is for Linux and macOS")
	}
	return os.Open(path) //nolint:gosec // the file its user names
}
