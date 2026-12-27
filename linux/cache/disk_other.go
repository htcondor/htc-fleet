//go:build !unix

package cache

import (
	"errors"
	"os"
)

func device(string) (uint64, error) { return 0, errors.New("no devices here") }

func blocks(os.FileInfo) int64 { return 0 }
