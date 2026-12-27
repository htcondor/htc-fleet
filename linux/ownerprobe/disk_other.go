//go:build !linux

package ownerprobe

import "errors"

// freeMB is the MB free to others than root on the file system a path is on.
func freeMB(string) (int64, error) { return 0, errors.New("free space is only known on Linux") }
