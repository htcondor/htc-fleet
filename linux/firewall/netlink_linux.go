package firewall

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// socket is a netlink socket.
type socket int

func dialRoute() (conn, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return nil, os.NewSyscallError("socket", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		_ = unix.Close(fd)
		return nil, os.NewSyscallError("bind", err)
	}
	return socket(fd), nil
}

func (s socket) Send(b []byte) error {
	_, err := unix.Write(int(s), b)
	return os.NewSyscallError("write", err)
}

func (s socket) Recv(b []byte) (int, error) {
	for {
		n, _, err := unix.Recvfrom(int(s), b, 0)
		if !errors.Is(err, unix.EINTR) {
			return n, os.NewSyscallError("recvfrom", err)
		}
	}
}

func (s socket) Close() error { return unix.Close(int(s)) }
