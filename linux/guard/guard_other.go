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

//go:build !linux

package guard

import (
	"errors"
	"fmt"
	"os"
)

func guard() int {
	if err := serve(listen); err != nil {
		fmt.Fprintf(os.Stderr, "guard: %v\n", err)
		return 1
	}
	return 0
}

func listen() (kernel, error) {
	return nil, errors.New("the guard follows the kernel's routes through netlink, which only Linux has")
}
