//go:build !linux && !darwin

package cache

import "errors"

func freeMB(string) (int64, error) { return 0, errors.New("the free space is known only on Linux") }
