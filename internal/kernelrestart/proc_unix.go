//go:build unix

package kernelrestart

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// killWithChildren makes the end of cmd's context end what cmd started too, like
// git's transport or a compiler, which would otherwise go on in the kernel's unit.
func killWithChildren(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone // it ended in time after all
		}
		return err
	}
}

// noFollow makes opening the review ledger fail on a symbolic link.
const noFollow = syscall.O_NOFOLLOW

// ownedByMe reports whether fi belongs to the user the kernel runs as.
func ownedByMe(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}

// inode is fi's inode number, so that a file put in place of another tells.
func inode(fi os.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Ino) //nolint:unconvert // not uint64 on every unix
	}
	return 0
}
