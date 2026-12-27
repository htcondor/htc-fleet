//go:build windows

package winsvc

import (
	"fmt"
	"net/netip"
	"os"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"

	"github.com/htcondor/htc-fleet/windows/wsl"
)

// readHost reads Windows' IPv4 routes and addresses.
func readHost() (wsl.Host, error) {
	rows, err := winipcfg.GetIPForwardTable2(windows.AF_INET)
	if err != nil {
		return wsl.Host{}, fmt.Errorf("GetIpForwardTable2: %w", err)
	}
	type iface struct {
		hardware, up bool
		metric       uint32
	}
	ifaces := map[winipcfg.LUID]iface{}
	look := func(luid winipcfg.LUID) iface {
		if i, ok := ifaces[luid]; ok {
			return i
		}
		var i iface
		if row, err := luid.Interface(); err == nil {
			i.hardware = row.InterfaceAndOperStatusFlags&winipcfg.IAOSFHardwareInterface != 0
			i.up = row.OperStatus == winipcfg.IfOperStatusUp
		}
		if ip, err := luid.IPInterface(windows.AF_INET); err == nil {
			i.metric = ip.Metric
		}
		ifaces[luid] = i
		return i
	}
	routes := make([]wsl.Route, 0, len(rows))
	for i := range rows {
		r := &rows[i]
		f := look(r.InterfaceLUID)
		routes = append(routes, wsl.Route{Prefix: r.DestinationPrefix.Prefix(), NextHop: r.NextHop.Addr(),
			Metric: r.Metric + f.metric, Hardware: f.hardware, Up: f.up})
	}
	addrRows, err := winipcfg.GetUnicastIPAddressTable(windows.AF_INET)
	if err != nil {
		return wsl.Host{}, fmt.Errorf("GetUnicastIpAddressTable: %w", err)
	}
	addrs := make([]netip.Addr, 0, len(addrRows))
	for i := range addrRows {
		addrs = append(addrs, addrRows[i].Address.Addr())
	}
	return wsl.HostFrom(routes, addrs, "nat"), nil
}

// watchHost calls changed whenever Windows' routes or addresses change.
// The returned function stops it.
func watchHost(changed func()) (func(), error) {
	rc, err := winipcfg.RegisterRouteChangeCallback(func(winipcfg.MibNotificationType, *winipcfg.MibIPforwardRow2) { changed() })
	if err != nil {
		return nil, err
	}
	ac, err := winipcfg.RegisterUnicastAddressChangeCallback(func(winipcfg.MibNotificationType, *winipcfg.MibUnicastIPAddressRow) {
		changed()
	})
	if err != nil {
		_ = rc.Unregister()
		return nil, err
	}
	return func() { _ = rc.Unregister(); _ = ac.Unregister() }, nil
}

// loadMeter measures how many processors Windows keeps busy outside
// htc-fleet's virtual machine.
type loadMeter struct {
	last     time.Time
	lastBusy uint64 // all processors' busy time, 100 ns
	lastVM   map[uint32]uint64
}

// measure returns the load since the last call, or -1 the first time and
// when it cannot be told. When the machine's processes are not known, it
// leaves out every process that WSL's machines run as.
func (m *loadMeter) measure(now time.Time, vm wsl.OurVM) float64 {
	idle, kernel, user, err := systemTimes()
	if err != nil {
		return -1
	}
	busy := kernel + user - idle // kernel time includes idle time
	pids := vm.PIDs
	if vm.Problem != "" {
		pids = map[uint32]bool{}
		for _, p := range vm.ByName {
			pids[p] = true
		}
	}
	times := processTimes(pids)
	defer func() { m.last, m.lastBusy, m.lastVM = now, busy, times }()
	if m.last.IsZero() || busy < m.lastBusy {
		return -1
	}
	var vmDelta uint64
	for pid, t := range times {
		if before, ok := m.lastVM[pid]; ok && t >= before {
			vmDelta += t - before
		}
	}
	elapsed := now.Sub(m.last).Seconds()
	if elapsed <= 0 {
		return -1
	}
	owner := float64(busy-m.lastBusy) - float64(vmDelta)
	return max(0, owner/1e7/elapsed)
}

// processTimes are the processor times of some processes.
func processTimes(pids map[uint32]bool) map[uint32]uint64 {
	out := map[uint32]uint64{}
	for pid := range pids {
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
		if err != nil {
			continue
		}
		var c, x, k, u windows.Filetime
		if windows.GetProcessTimes(h, &c, &x, &k, &u) == nil {
			out[pid] = ft(k) + ft(u)
		}
		_ = windows.CloseHandle(h)
	}
	return out
}

// readMachine is what Windows knows of the PC.
func readMachine(reportingKey string) wsl.Machine {
	m := wsl.Machine{ReportingKey: reportingKey}
	m.Hostname, _ = os.Hostname()
	if raw, err := firmwareTable(); err == nil {
		m.Manufacturer, m.Model, m.Serial, _ = wsl.ParseSMBIOS(raw)
	}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE); err == nil {
		build, _, _ := k.GetStringValue("CurrentBuild")
		ubr, _, _ := k.GetIntegerValue("UBR")
		m.WindowsBuild = fmt.Sprintf("%s.%d", build, ubr)
		_ = k.Close()
	}
	return m
}
