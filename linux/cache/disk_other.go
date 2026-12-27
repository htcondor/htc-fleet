//go:build !unix

package cache

import "errors"

func device(string) (uint64, error) { return 0, errors.New("no devices here") }

func blocks(string) int64 { return 0 }
