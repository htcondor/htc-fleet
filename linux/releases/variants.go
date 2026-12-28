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
	"fmt"
	"slices"

	"github.com/htcondor/htc-fleet/release"
)

// need returns the components of names, in order, or an error that names
// the first that the release lacks. The pointers hold until the release's
// components are added to or moved.
func need(r *release.Release, names ...string) ([]*release.Component, error) {
	var out []*release.Component
	for _, n := range names {
		i := slices.IndexFunc(r.Components, func(c release.Component) bool { return c.Name == n })
		if i < 0 {
			return nil, fmt.Errorf("the release has no component %s", n)
		}
		out = append(out, &r.Components[i])
	}
	return out, nil
}

// addVPN turns chtc-spark into chtc-spark-vpn.
func addVPN(r *release.Release) error {
	p, err := need(r, "guard", "cache", "ep")
	if err != nil {
		return err
	}
	guard, cache, ep := p[0], p[1], p[2]
	jobNetwork, ok := r.Variables["HTC_EP_JOB_NETWORK"]
	if !ok {
		return fmt.Errorf("the release has no variable HTC_EP_JOB_NETWORK")
	}
	if ep.DockerJobs == nil {
		return fmt.Errorf("ep has no docker_jobs")
	}
	r.Name += "-vpn"
	jobNetwork.Default = ptr("vpn")
	jobNetwork.Enum = []string{"vpn", "none"}
	jobNetwork.Description = "What jobs can reach. vpn: what the broker's exit allows, from the exit's address. none: nothing."
	r.Variables["HTC_EP_JOB_NETWORK"] = jobNetwork
	r.Variables["CCB_OUTBOUND_NEXT_HOP"] = release.Variable{
		Type: "string", Pattern: `wss://[A-Za-z0-9._:/-]+`,
		Description: "The broker at the other end of the tunnel, such as wss://ccb.example.org/ccb/tunnel"}
	r.Variables["USE_OUTBOUND_CCB"] = release.Variable{
		Type: "bool", Default: ptr("false"),
		Description: "Whether HTCondor's own connections, to the pool and to access points, go through the tunnel too. " +
			"Images and files that jobs name by URL are still fetched directly."}
	sockets := release.Mount{Type: "bind", Source: "/run/htc-ccb", Target: "/run/htc-ccb", Create: true}
	plugins := release.Mount{Type: "bind", Source: "/run/docker/plugins", Target: "/run/docker/plugins", Create: true}
	vpnPart := release.Component{
		Name: "vpn", Image: guard.Image, Command: []string{"/usr/local/bin/htc-ccb-vpn", "plugin"},
		After: []string{"guard"}, Network: "host", CapAdd: []string{"DAC_OVERRIDE", "NET_ADMIN"}, Devices: []string{"/dev/net/tun"},
		Mounts: []release.Mount{plugins, sockets}, PidsLimit: 1024, StopTimeoutSeconds: 10}
	r.Networks = slices.DeleteFunc(r.Networks, func(n release.Network) bool { return n.Name == "chtc-jobs" })
	r.Networks = append(r.Networks, release.Network{Name: "chtc-vpn", Driver: "htc-ccb-vpn", Subnet: "10.77.0.0/24", Gateway: "10.77.0.1", After: "vpn"})
	// The cache downloads through the exit as well.
	cache.Network = "chtc-vpn"
	cache.DNS = []string{"10.77.0.1"}
	cache.After = append(cache.After, "vpn")
	// The guard lets the execution point reach the broker.
	for i := range guard.Files {
		if guard.Files[i].Template == "@guard.network" {
			guard.Files[i].Template = "@guard.vpn.network"
		}
	}
	ep.After = append(ep.After, "vpn")
	ep.DockerJobs.Networks = []string{"none", "chtc-vpn"}
	ep.DockerJobs.DNS = []string{"10.77.0.1"}
	plugins.ReadOnly = true
	ep.Mounts = append(ep.Mounts, sockets, plugins)
	first, _, err := layers(ep.Files)
	if err != nil {
		return err
	}
	ep.Files = slices.Insert(ep.Files, first, release.File{Path: "condor.d/15-vpn.conf", Template: "@ep.vpn.conf"})
	// After the last layer, whose USE_OUTBOUND_CCB it reads
	if ep.Files, err = addAfterLayers(ep.Files, release.File{Path: "condor.d/85-outbound.conf", Template: "@ep.outbound.conf"}); err != nil {
		return err
	}
	// The vpn component goes third. The cache goes last: it is listed after
	// ep, whose broker its network needs, but does not wait for ep, and
	// keeps running while ep is replaced.
	r.Components = slices.Insert(r.Components, min(2, len(r.Components)), vpnPart)
	at := slices.IndexFunc(r.Components, func(c release.Component) bool { return c.Name == "cache" })
	moved := r.Components[at]
	r.Components = append(slices.Delete(r.Components, at, at+1), moved)
	return nil
}

func ptr(s string) *string { return &s }

// layers are where in the execution point's files the layers of settings
// start, and where they end.
func layers(files []release.File) (first, after int, err error) {
	first = slices.IndexFunc(files, func(f release.File) bool { return f.Layer != "" })
	if first < 0 {
		return 0, 0, fmt.Errorf("the execution point's files have no layers")
	}
	for i, f := range files {
		if f.Layer != "" {
			after = i + 1
		}
	}
	return first, after, nil
}

// addAfterLayers puts a file after the layers of settings, among those there
// in the order HTCondor reads them.
func addAfterLayers(files []release.File, file release.File) ([]release.File, error) {
	_, at, err := layers(files)
	if err != nil {
		return nil, err
	}
	for at < len(files) && files[at].Path < file.Path {
		at++
	}
	return slices.Insert(files, at, file), nil
}

// wslDefaults are the defaults of chtc-wsl, where they are not chtc-spark's,
// and the most that each memory setting comes to, which ep.wsl.conf computes.
var wslDefaults = []struct{ name, value, most string }{
	{"RESERVED_MEMORY", "4096", "an eighth of the virtual machine's memory, or 1536 if that is more"},
	{"RESERVED_DISK", "8192", ""},
	{"StartFreeMemory", "8192", "a quarter of the virtual machine's memory"},
	{"EvictFreeMemory", "1024", "a 16th of the virtual machine's memory"},
	{"HurryFreeMemory", "768", "a 24th of the virtual machine's memory"},
	{"KillFreeMemory", "512", "a 32nd of the virtual machine's memory"},
}

// addWSL turns chtc-spark into chtc-wsl. /run/htc-wsl is not created: without
// htc-wsl-link, guard and watch do not start, and no job does.
func addWSL(r *release.Release) error {
	p, err := need(r, "ep", "guard", "watch")
	if err != nil {
		return err
	}
	r.Name = "chtc-wsl"
	r.Host = "wsl"
	for _, d := range wslDefaults {
		v, ok := r.Variables[d.name]
		if !ok {
			return fmt.Errorf("the release has no variable %s", d.name)
		}
		v.Default = ptr(d.value)
		if d.most != "" {
			v.Description += ". At most " + d.most + "."
		}
		r.Variables[d.name] = v
	}
	if p[0].Files, err = addAfterLayers(p[0].Files, release.File{Path: "condor.d/80-wsl.conf", Template: "@ep.wsl.conf"}); err != nil {
		return err
	}
	for _, c := range p[1:] {
		c.Mounts = append(c.Mounts, release.Mount{Type: "bind", Source: "/run/htc-wsl", Target: "/run/htc-wsl", ReadOnly: true})
	}
	// watch asks nvidia-smi about the owner, who is on Windows, out of its
	// sight.
	p[2].GPUs = false
	r.Variables["HTC_EP_SHARE_GPU"] = release.Variable{
		Type: "bool", Default: ptr("false"),
		Description: "Whether jobs may use the NVIDIA GPU that Windows lends, if it lends one. A job that asks for it " +
			"starts only while Windows reports that the owner leaves the GPU free. Jobs that ask for no GPU run either way.",
	}
	return nil
}
