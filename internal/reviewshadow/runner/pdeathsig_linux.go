//go:build linux

package runner

import "syscall"

// setPdeathsig has the kernel kill the command if the runner dies.
// PROTOTYPE. It reaches only that direct child: anything the command
// started outlives a killed runner unless the command takes it down. (Linux
// delivers the signal when the thread that started the command exits.)
func setPdeathsig(a *syscall.SysProcAttr) { a.Pdeathsig = syscall.SIGKILL }
