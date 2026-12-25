//go:build unix

package kernelrestart

import (
	"os/exec"
	"syscall"
)

// killWithChildren makes the end of cmd's context end what cmd started too, like
// git's transport or a compiler, which would otherwise go on in the kernel's unit.
func killWithChildren(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
}
