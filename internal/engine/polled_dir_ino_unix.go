//go:build unix

package engine

import (
	"os"
	"syscall"
)

// fileIno returns the inode number behind info, or 0 if it is not available.
func fileIno(info os.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Ino)
	}
	return 0
}
