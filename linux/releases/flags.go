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

// ParseFlags reads the options of render: --image, --version, --epoch,
// --minimum-version, --variant, --source and --files, before or among the other arguments,
// which it returns. Its errors are *UsageError.
//
// --vpn, --wsl and --mac are the old names of the variants chtc-spark-vpn,
// chtc-wsl, chtc-wsl-vpn and chtc-mac, kept until the release workflow
// renders the variants directory.
func ParseFlags(args []string) (Options, []string, error) {
	var o Options
	var vpn, wsl, mac bool
	fs := flag.NewFlagSet("render", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.Image, "image", "", "")
	fs.StringVar(&o.Version, "version", "", "")
	fs.Int64Var(&o.Epoch, "epoch", 0, "")
	fs.StringVar(&o.MinimumVersion, "minimum-version", "", "")
	fs.StringVar(&o.Variant, "variant", "", "")
	fs.BoolVar(&vpn, "vpn", false, "")
	fs.BoolVar(&wsl, "wsl", false, "")
	fs.BoolVar(&mac, "mac", false, "")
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
	if vpn || wsl || mac {
		switch {
		case o.Variant != "":
			return o, nil, &UsageError{"--variant takes no --vpn, --wsl or --mac"}
		case mac && (o.Image != "" || vpn || wsl):
			return o, nil, &UsageError{"--mac takes no --image, --vpn or --wsl"}
		case mac:
			o.Variant = "chtc-mac"
		case wsl && vpn:
			o.Variant = "chtc-wsl-vpn"
		case wsl:
			o.Variant = "chtc-wsl"
		default:
			o.Variant = "chtc-spark-vpn"
		}
	}
	if err := o.Check(); err != nil {
		return o, nil, err
	}
	return o, rest, nil
}
