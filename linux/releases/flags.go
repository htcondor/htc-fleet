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

package releases

import (
	"flag"
	"io"
)

// ParseFlags reads the options of render: --image, --version, --epoch, --vpn,
// --wsl, --mac, --source and --files, before or among the other arguments,
// which it returns. Its errors are *UsageError.
func ParseFlags(args []string) (Options, []string, error) {
	var o Options
	fs := flag.NewFlagSet("render", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.Image, "image", "", "")
	fs.StringVar(&o.Version, "version", "", "")
	fs.Int64Var(&o.Epoch, "epoch", 0, "")
	fs.BoolVar(&o.VPN, "vpn", false, "")
	fs.BoolVar(&o.WSL, "wsl", false, "")
	fs.BoolVar(&o.Mac, "mac", false, "")
	fs.StringVar(&o.Source, "source", "", "")
	fs.StringVar(&o.Files, "files", "", "")
	var rest []string
	for {
		if err := fs.Parse(args); err != nil {
			return o, nil, &UsageError{err.Error()}
		}
		if fs.NArg() == 0 {
			break
		}
		rest = append(rest, fs.Arg(0))
		args = fs.Args()[1:]
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if !set["version"] || !set["epoch"] {
		return o, nil, &UsageError{"--version and --epoch are required"}
	}
	if err := o.Check(); err != nil {
		return o, nil, err
	}
	return o, rest, nil
}
