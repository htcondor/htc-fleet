package releases

import (
	"flag"
	"fmt"
	"io"
)

// ParseFlags reads the options of render: --image, --version, --epoch, --vpn,
// --wsl, --mac, --source and --files, before or among the other arguments,
// which it returns. Its errors are *UsageError.
func ParseFlags(args []string) (Options, []string, error) {
	var o Options
	var epoch string
	fs := flag.NewFlagSet("render", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.Image, "image", "", "")
	fs.StringVar(&o.Version, "version", "", "")
	fs.StringVar(&epoch, "epoch", "", "")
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
		return o, nil, &UsageError{"the following arguments are required: --version, --epoch"}
	}
	n, ok := pyInt(epoch)
	if !ok || !n.IsInt64() {
		return o, nil, &UsageError{fmt.Sprintf("argument --epoch: invalid int value: %s", strRepr(epoch))}
	}
	o.Epoch = n.Int64()
	if err := o.Check(); err != nil {
		return o, nil, err
	}
	return o, rest, nil
}
