//go:build !unix

package report

import "io/fs"

// inodeOf is a file's inode.
func inodeOf(fs.FileInfo) (uint64, bool) { return 0, false }
