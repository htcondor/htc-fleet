package releases

import (
	"fmt"
	"slices"
)

// parts are the release's components by name.
func parts(r *Object) map[string]*Object {
	out := map[string]*Object{}
	for _, c := range objects(r.list("components")) {
		out[c.str("name")] = c
	}
	return out
}

// need returns the components of names, or an error that names the first
// that the release lacks.
func need(r *Object, names ...string) (map[string]*Object, error) {
	p := parts(r)
	for _, n := range names {
		if p[n] == nil {
			return nil, fmt.Errorf("the release has no component %s", n)
		}
	}
	return p, nil
}

// addVPN turns chtc-spark into chtc-spark-vpn.
func addVPN(r *Object) error {
	p, err := need(r, "guard", "cache", "ep")
	if err != nil {
		return err
	}
	vars := r.obj("variables")
	jobNetwork := vars.obj("HTC_EP_JOB_NETWORK")
	if jobNetwork == nil {
		return fmt.Errorf("the release has no variable HTC_EP_JOB_NETWORK")
	}
	r.Set("name", r.str("name")+"-vpn")
	jobNetwork.Set("default", "vpn")
	jobNetwork.Set("enum", []any{"vpn", "none"})
	jobNetwork.Set("description", "What jobs can reach. vpn: what the broker's exit allows, from the exit's address. none: nothing.")
	vars.Set("CCB_OUTBOUND_NEXT_HOP", NewObject(
		"type", "string", "pattern", `wss://[A-Za-z0-9._:/-]+`,
		"description", "The broker at the other end of the tunnel, such as wss://ccb.example.org/ccb/tunnel"))
	vars.Set("USE_OUTBOUND_CCB", NewObject(
		"type", "bool", "default", "false",
		"description", "Whether HTCondor's own connections, to the pool and to access points, go through the tunnel too. "+
			"Images and files that jobs name by URL are still fetched directly."))
	sockets := func() *Object {
		return NewObject("type", "bind", "source", "/run/htc-ccb", "target", "/run/htc-ccb", "create", true)
	}
	plugins := func() *Object {
		return NewObject("type", "bind", "source", "/run/docker/plugins", "target", "/run/docker/plugins", "create", true)
	}
	guardImage, _ := p["guard"].Get("image")
	vpnPart := NewObject(
		"name", "vpn", "image", guardImage, "command", []any{"/usr/local/bin/htc-ccb-vpn", "plugin"},
		"after", []any{"guard"}, "network", "host", "cap_add", []any{"DAC_OVERRIDE", "NET_ADMIN"}, "devices", []any{"/dev/net/tun"},
		"mounts", []any{plugins(), sockets()}, "pids_limit", Int("1024"), "stop_timeout_seconds", Int("10"))
	components := r.list("components")
	components = slices.Insert(components, min(2, len(components)), any(vpnPart))
	vpn := NewObject("name", "chtc-vpn", "driver", "htc-ccb-vpn", "subnet", "10.77.0.0/24", "gateway", "10.77.0.1", "after", "vpn")
	networks := []any{}
	for _, n := range r.list("networks") {
		if o, ok := n.(*Object); ok && o.str("name") == "chtc-jobs" {
			continue
		}
		networks = append(networks, n)
	}
	r.Set("networks", append(networks, vpn))
	// The cache downloads through the exit as well. It is listed after ep, whose broker its
	// network needs, but does not wait for ep: it keeps running while ep is replaced.
	cache := p["cache"]
	cache.Set("network", "chtc-vpn")
	cache.Set("dns", []any{"10.77.0.1"})
	cache.Set("after", append(slices.Clone(cache.list("after")), "vpn"))
	at := slices.IndexFunc(components, func(v any) bool { return v == any(cache) })
	components = append(slices.Delete(components, at, at+1), cache)
	r.Set("components", components)
	// The guard lets the execution point reach the broker.
	guard := p["guard"]
	files := []any{}
	for _, f := range guard.list("files") {
		if o, ok := f.(*Object); ok && o.str("template") == "@guard.network" {
			o = o.Clone()
			o.Set("template", "@guard.vpn.network")
			f = o
		}
		files = append(files, f)
	}
	guard.Set("files", files)
	ep := p["ep"]
	ep.Set("after", append(ep.list("after"), "vpn"))
	jobs := ep.obj("docker_jobs")
	if jobs == nil {
		return fmt.Errorf("ep has no docker_jobs")
	}
	jobs.Set("networks", []any{"none", "chtc-vpn"})
	jobs.Set("dns", []any{"10.77.0.1"})
	readOnly := plugins()
	readOnly.Set("read_only", true)
	ep.Set("mounts", append(ep.list("mounts"), sockets(), readOnly))
	epFiles := ep.list("files")
	first, _, err := layers(epFiles)
	if err != nil {
		return err
	}
	epFiles = slices.Insert(epFiles, first, any(NewObject("path", "condor.d/15-vpn.conf", "template", "@ep.vpn.conf")))
	// After the last layer, whose USE_OUTBOUND_CCB it reads
	epFiles, err = addAfterLayers(epFiles, NewObject("path", "condor.d/85-outbound.conf", "template", "@ep.outbound.conf"))
	if err != nil {
		return err
	}
	ep.Set("files", epFiles)
	return nil
}

// layers are where in the execution point's files the layers of settings
// start, and where they end.
func layers(files []any) (first, after int, err error) {
	first = -1
	for i, f := range files {
		if o, ok := f.(*Object); ok && o.Has("layer") {
			if first < 0 {
				first = i
			}
			after = i + 1
		}
	}
	if first < 0 {
		return 0, 0, fmt.Errorf("the execution point's files have no layers")
	}
	return first, after, nil
}

// addAfterLayers puts a file after the layers of settings, among those there
// in the order HTCondor reads them.
func addAfterLayers(files []any, file *Object) ([]any, error) {
	_, at, err := layers(files)
	if err != nil {
		return nil, err
	}
	for at < len(files) {
		o, ok := files[at].(*Object)
		if !ok || o.str("path") >= file.str("path") {
			break
		}
		at++
	}
	return slices.Insert(files, at, any(file)), nil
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
func addWSL(r *Object) error {
	p, err := need(r, "ep", "guard", "watch")
	if err != nil {
		return err
	}
	r.Set("name", "chtc-wsl")
	r.Set("host", "wsl")
	vars := r.obj("variables")
	for _, d := range wslDefaults {
		v := vars.obj(d.name)
		if v == nil {
			return fmt.Errorf("the release has no variable %s", d.name)
		}
		v.Set("default", d.value)
		if d.most != "" {
			v.Set("description", pyStr(mustGet(v, "description"))+". At most "+d.most+".")
		}
	}
	files, err := addAfterLayers(p["ep"].list("files"), NewObject("path", "condor.d/80-wsl.conf", "template", "@ep.wsl.conf"))
	if err != nil {
		return err
	}
	p["ep"].Set("files", files)
	for _, name := range []string{"guard", "watch"} {
		windows := NewObject("type", "bind", "source", "/run/htc-wsl", "target", "/run/htc-wsl", "read_only", true)
		p[name].Set("mounts", append(p[name].list("mounts"), windows))
	}
	for _, c := range objects(r.list("components")) {
		c.Delete("gpus")
		if j := c.obj("docker_jobs"); j != nil {
			j.Delete("gpus")
			j.Delete("env")
		}
	}
	return nil
}

func mustGet(o *Object, key string) any {
	v, _ := o.Get(key)
	return v
}
