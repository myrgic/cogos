//go:build unix

package engine

import (
	"fmt"
	"os"
	"syscall"
)

// agentFileID is the device and inode numbers of fi, for the agent-config
// scan's cache key (agentScanPlan.key): a file replaced by another, or a
// symlink pointed elsewhere, changes it even when size and mtime match.
func agentFileID(fi os.FileInfo) string {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("dev=%v ino=%v", st.Dev, st.Ino)
	}
	return ""
}
