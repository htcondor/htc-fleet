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

// Command idlemonitor answers for GNOME's idle monitor, with the milliseconds
// in /idle, on the session bus at /run/user/1000/bus. The test's desktop
// image has it as gnome-shell.
package main

import (
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
)

const (
	bus   = "unix:path=/run/user/1000/bus"
	name  = "org.gnome.Mutter.IdleMonitor"
	path  = dbus.ObjectPath("/org/gnome/Mutter/IdleMonitor/Core")
	idles = "/idle"
)

// Monitor is GNOME's idle monitor, with the idle time in a file.
type Monitor struct{ File string }

// GetIdletime is the milliseconds since the owner last did anything.
func (m Monitor) GetIdletime() (uint64, *dbus.Error) {
	data, err := os.ReadFile(m.File)
	if err != nil {
		return 0, dbus.MakeFailedError(err)
	}
	n, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, dbus.MakeFailedError(err)
	}
	return n, nil
}

func main() {
	conn, err := dbus.Connect(bus)
	if err != nil {
		log.Fatal(err)
	}
	if err := conn.Export(Monitor{File: idles}, path, name); err != nil {
		log.Fatal(err)
	}
	node := &introspect.Node{
		Name: string(path),
		Interfaces: []introspect.Interface{
			introspect.IntrospectData,
			{Name: name, Methods: []introspect.Method{{Name: "GetIdletime", Args: []introspect.Arg{{Name: "idletime", Type: "t", Direction: "out"}}}}},
		},
	}
	if err := conn.Export(introspect.NewIntrospectable(node), path, "org.freedesktop.DBus.Introspectable"); err != nil {
		log.Fatal(err)
	}
	reply, err := conn.RequestName(name, dbus.NameFlagDoNotQueue)
	if err != nil {
		log.Fatal(err)
	}
	if reply != dbus.RequestNameReplyPrimaryOwner {
		log.Fatalf("%s is taken", name)
	}
	for {
		time.Sleep(time.Hour)
	}
}
