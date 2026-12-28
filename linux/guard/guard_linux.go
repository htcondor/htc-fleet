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

package guard

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/htcondor/htc-fleet/linux/firewall"
)

// From linux/rtnetlink.h and linux/netfilter/nfnetlink.h
const (
	rtmgrpLink       = 0x1
	rtmgrpIPv4Ifaddr = 0x10
	rtmgrpIPv4Route  = 0x40
	rtmgrpIPv4Rule   = 0x80 // the policy rules, which choose the way out
	nfnlgrpNftables  = 7
)

func guard() int {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-stop
		os.Exit(0)
	}()
	return mainWith(takeOver, func() error { return serve(listen) })
}

// takeOver waits until no other guard runs. The lock goes with this process.
func takeOver() (io.Closer, error) {
	lock, err := os.OpenFile(report+".lock", os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666) // #nosec G302 G304 -- the guard's own lock
	if err != nil {
		return nil, err
	}
	err = flock(lock, unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		say("another guard is at work; waiting for it to stop")
		if err = flock(lock, unix.LOCK_EX); err == nil {
			say("the other guard has stopped; taking over")
		}
	}
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}

func flock(f *os.File, how int) error {
	for {
		err := unix.Flock(int(f.Fd()), how) // #nosec G115 -- a file descriptor
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

// subscribe opens a netlink socket that hears a protocol's groups, with room
// for 4 MiB of notifications.
func subscribe(protocol int, groups uint32) (int, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, protocol)
	if err != nil {
		return -1, err
	}
	// SO_RCVBUFFORCE: past the system's limit, which NET_ADMIN allows
	if unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUFFORCE, 4<<20) != nil {
		err = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, 4<<20)
	}
	if err == nil {
		err = unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK, Groups: groups})
	}
	if err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// listener is a guard with the sockets it hears: the routes', nftables' if
// they can be followed, and one end of a pair that wakes it; and, in WSL,
// what it hears of Windows' report.
type listener struct {
	*Guard
	routes, tables, waker, wake int
	windows                     int // an inotify descriptor, or -1
}

func listen() (kernel, error) {
	l := &listener{tables: -1, windows: -1}
	var err error
	if l.routes, err = subscribe(unix.NETLINK_ROUTE, rtmgrpLink|rtmgrpIPv4Ifaddr|rtmgrpIPv4Route|rtmgrpIPv4Rule); err != nil {
		return nil, err
	}
	tables, terr := subscribe(unix.NETLINK_NETFILTER, 1<<(nfnlgrpNftables-1))
	if terr != nil {
		say(fmt.Sprintf("nftables' notifications cannot be followed, so the table is checked every %d s: %s",
			int(check.Seconds()), terr))
	} else {
		l.tables = tables
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	l.waker, l.wake = pair[0], pair[1]
	// In WSL, Windows' report changes without a notification from the
	// kernel; its directory is watched, so that a new report is read at once
	// rather than at the next check.
	if fi, err := os.Stat(firewall.Windows); err == nil && fi.IsDir() {
		if l.windows, err = watch(firewall.Windows); err != nil {
			say(fmt.Sprintf("Windows' report cannot be followed, so it is read every %d s: %s", int(check.Seconds()), err))
		}
	}
	return l, nil
}

// watch is an inotify descriptor that hears of files written, renamed or
// removed in a directory.
func watch(dir string) (int, error) {
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		return -1, err
	}
	const events = unix.IN_CLOSE_WRITE | unix.IN_MOVED_TO | unix.IN_MOVED_FROM | unix.IN_DELETE | unix.IN_CREATE
	if _, err := unix.InotifyAddWatch(fd, dir, events); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func (l *listener) poke(what byte) {
	_, _ = unix.Write(l.wake, []byte{what}) // a full pair has yet to be read
}

func (l *listener) run(g *Guard) error {
	l.Guard = g
	sockets := []int{l.routes}
	if l.tables >= 0 {
		sockets = append(sockets, l.tables)
	}
	if l.windows >= 0 {
		sockets = append(sockets, l.windows)
	}
	sockets = append(sockets, l.waker)
	start := time.Now()
	clock := func() float64 { return time.Since(start).Seconds() }
	changed, due, quietUntil := true, 0.0, 0.0
	for {
		now := clock()
		// After a socket could not be read, it is left alone until the next
		// check, so that one that stays readable does not keep this busy.
		watched := sockets
		if now < quietUntil {
			watched = []int{l.waker}
		}
		wait := 0.0
		if !changed {
			wait = max(0, due-now)
		}
		err := l.listen(watched, wait, &changed, &due)
		if err != nil {
			l.fail(err)
			quietUntil = clock() + check.Seconds()
			due = quietUntil
			continue
		}
		now = clock()
		if changed || now >= due {
			changed = false
			l.apply()
			if now >= due {
				due = now + check.Seconds()
			}
		}
	}
}

// listen waits up to wait seconds for the sockets, and reads what they have.
func (l *listener) listen(sockets []int, wait float64, changed *bool, due *float64) error {
	fds := make([]unix.PollFd, len(sockets))
	for i, s := range sockets {
		fds[i] = unix.PollFd{Fd: int32(s), Events: unix.POLLIN} // #nosec G115 -- a file descriptor
	}
	_, err := unix.Poll(fds, int(math.Ceil(wait*1000)))
	if errors.Is(err, unix.EINTR) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, fd := range fds {
		if fd.Revents == 0 {
			continue
		}
		calls, err := l.drain(int(fd.Fd))
		if err != nil {
			return err
		}
		*changed = *changed || len(calls) > 0
		if calls["check"] {
			*due = 0
		}
		if calls["foreign"] {
			l.foreign()
		}
	}
	return nil
}

// drain reads all that is waiting on a socket, and says what it calls for.
func (l *listener) drain(s int) (map[string]bool, error) {
	out := map[string]bool{}
	buf := make([]byte, 1<<20)
	for {
		var n int
		var err error
		if s == l.windows {
			n, err = unix.Read(s, buf)
		} else {
			n, _, err = unix.Recvfrom(s, buf, 0)
		}
		switch {
		case errors.Is(err, unix.EAGAIN), errors.Is(err, unix.EINTR):
			return out, nil
		case errors.Is(err, unix.ENOBUFS):
			// Notifications were lost: the routes may have changed, and the
			// table.
			out["check"] = true
			if s == l.tables {
				l.transactions.Lost()
			}
			continue
		case err != nil:
			return nil, err
		}
		switch s {
		case l.routes, l.windows:
			out["routes"] = true
		case l.tables:
			if l.transactions.Read(buf[:n]) {
				out["foreign"] = true
			}
		default:
			if n == 0 {
				return out, nil
			}
			if bytes.IndexByte(buf[:n], 'h') >= 0 {
				out["check"] = true
			} else {
				out["routes"] = true
			}
		}
	}
}
