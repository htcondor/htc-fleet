//go:build !linux

package firewall

import "errors"

func dialRoute() (conn, error) {
	return nil, errors.New("the routes are read through netlink, which only Linux has")
}
