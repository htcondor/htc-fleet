// Package sandbox confines the calling process, and all that it starts, to
// one directory, the system's own files and, if asked, the GPU.
package sandbox

import (
	_ "embed"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

//go:embed job.sb
var template string

// Options says what a job gets beyond its own directory.
type Options struct {
	Dir        string   // the job's directory
	Software   []string // directories of programs that all jobs may read; may be empty
	GPU        bool
	Port       int  // a local TCP port that the job may listen on and connect to; 0 for none
	Proxy      int  // the local TCP port of the proxy that leads to the network; 0 for no network
	Network    bool // the whole network, outward
	Semaphores bool // POSIX named semaphores whose names begin with /mp-, as Python's multiprocessing makes
}

// noSoftware stands for the software directory when there is none.
const noSoftware = "/var/empty/none"

// Profile returns the sandbox profile and its parameters. Paths travel as
// parameters, so that no name can add a rule.
func (o Options) Profile() (string, map[string]string, error) {
	software := o.Software
	if len(software) == 0 {
		software = []string{noSoftware}
	}
	params := map[string]string{"PORT": strconv.Itoa(o.Port), "PROXY": strconv.Itoa(o.Proxy)}
	dirs := map[string]string{"JOB": o.Dir}
	var subpaths, ancestors []string
	for i, dir := range software {
		name := "SOFTWARE"
		if i > 0 {
			name += "_" + strconv.Itoa(i)
		}
		dirs[name] = dir
		subpaths = append(subpaths, `(subpath (param "`+name+`"))`)
		ancestors = append(ancestors, `(path-ancestors (param "`+name+`"))`)
	}
	for name, dir := range dirs {
		if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || strings.Count(dir, "/") < 2 {
			return "", nil, fmt.Errorf("%s directory %q is not a clean path below a top directory", name, dir)
		}
		params[name] = dir
	}
	if o.Port < 0 || o.Port > 65535 || o.Proxy < 0 || o.Proxy > 65535 {
		return "", nil, errors.New("port out of range")
	}
	on := map[string]bool{"gpu": o.GPU, "port": o.Port != 0, "proxy": o.Proxy != 0, "net": o.Network, "sem": o.Semaphores}
	var out strings.Builder
	for line := range strings.Lines(template) {
		if rest, ok := strings.CutPrefix(line, ";@"); ok {
			name, rule, _ := strings.Cut(rest, " ")
			wanted, known := on[name]
			if !known {
				return "", nil, fmt.Errorf("unknown option %q in the profile", name)
			}
			if !wanted {
				continue
			}
			line = rule
		}
		// Each software directory gets the rules of the first.
		line = strings.ReplaceAll(line, `(subpath (param "SOFTWARE"))`, strings.Join(subpaths, " "))
		line = strings.ReplaceAll(line, `(path-ancestors (param "SOFTWARE"))`, strings.Join(ancestors, " "))
		out.WriteString(line)
	}
	return out.String(), params, nil
}
