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

package agent

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// resolversEvery is how often the agent reads the machine's name servers.
const resolversEvery = 5 * time.Second

// resolvConfs are where Docker finds the name servers it gives containers:
// the first, unless it names systemd-resolved's stub alone, and then the
// second, systemd-resolved's own list.
var resolvConfs = [2]string{"/etc/resolv.conf", "/run/systemd/resolve/resolv.conf"}

// maxResolvConf is the most of a resolv.conf that is read.
const maxResolvConf = 64 << 10

// nameservers are the addresses of a resolv.conf's nameserver lines.
func nameservers(path string) ([]netip.Addr, error) {
	f, err := os.Open(path) //nolint:gosec // one of resolvConfs
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []netip.Addr
	lines := bufio.NewScanner(io.LimitReader(f, maxResolvConf))
	for lines.Scan() {
		words := strings.Fields(lines.Text())
		if len(words) < 2 || words[0] != "nameserver" {
			continue
		}
		if a, err := netip.ParseAddr(words[1]); err == nil {
			out = append(out, a)
		}
	}
	return out, lines.Err()
}

// dockerResolvers are the name servers that Docker gives containers: those
// of the first of paths, or of the second when the first names 127.0.0.53
// alone, without loopback addresses, which containers cannot reach.
func dockerResolvers(paths [2]string) ([]netip.Addr, error) {
	found, err := nameservers(paths[0])
	if err == nil && slices.Equal(found, []netip.Addr{netip.AddrFrom4([4]byte{127, 0, 0, 53})}) {
		found, err = nameservers(paths[1])
	}
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(found, func(a netip.Addr) bool { return a.Unmap().IsLoopback() }), nil
}

// hostResolvers are dockerResolvers as resolv.conf's nameserver lines.
func hostResolvers(paths [2]string) ([]byte, error) {
	found, err := dockerResolvers(paths)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	for _, a := range found {
		fmt.Fprintf(&b, "nameserver %s\n", a)
	}
	return b.Bytes(), nil
}

// setResolvers gives components the machine's name servers, as Docker gives
// them to containers, in host/resolv.conf, when they have changed. Name
// servers that cannot be read remove the copy.
func (r *shared) setResolvers() error {
	r.resolversMu.Lock()
	defer r.resolversMu.Unlock()
	target := filepath.Join(r.run, "host", "resolv.conf")
	data, err := hostResolvers(r.resolvConfs)
	if err != nil {
		r.resolvers = nil
		if gone := os.Remove(target); gone != nil && !errors.Is(gone, fs.ErrNotExist) {
			err = errors.Join(err, gone)
		}
		return err
	}
	if r.resolvers != nil && bytes.Equal(data, r.resolvers) {
		return nil
	}
	if err := writeFile(r.run, target, data, 0o644); err != nil {
		r.resolvers = nil
		return err
	}
	r.resolvers = append([]byte{}, data...)
	return nil
}

// watchResolvers keeps host/resolv.conf current, and logs when it cannot.
func (a *Agent) watchResolvers(ctx context.Context) {
	tick := time.NewTicker(resolversEvery)
	defer tick.Stop()
	failed := ""
	for {
		why := ""
		if err := a.files.setResolvers(); err != nil {
			why = err.Error()
		}
		if why != failed && why != "" && ctx.Err() == nil {
			a.log.Warn("components cannot tell the machine's name servers", "error", why)
		}
		failed = why
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}
