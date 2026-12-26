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
