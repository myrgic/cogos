//go:build unix

package stageimportop

import (
	"os"
	"syscall"
)

// ownerUID is the numeric owner of fi, when the platform reports one.
func ownerUID(fi os.FileInfo) (int, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return -1, false
	}
	return int(st.Uid), true
}
