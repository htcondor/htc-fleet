//go:build !linux

package guard

import (
	"errors"
	"fmt"
	"os"
)

func guard() int {
	if err := serve(listen); err != nil {
		fmt.Fprintf(os.Stderr, "guard: %v\n", err)
		return 1
	}
	return 0
}

func listen() (kernel, error) {
	return nil, errors.New("the guard follows the kernel's routes through netlink, which only Linux has")
}
