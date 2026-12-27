//go:build !unix

package logs

import "os"

// inode is a file's number on its file system, which is not known here.
func inode(os.FileInfo) uint64 { return 0 }
