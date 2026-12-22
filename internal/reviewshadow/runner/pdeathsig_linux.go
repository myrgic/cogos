//go:build linux

package runner

import "syscall"

// setPdeathsig has the kernel kill the command if the runner dies, so a
// killed runner leaves no reviewer behind. PROTOTYPE. (Linux delivers it
// when the thread that started the command exits; the Go runtime does not
// retire threads that started a child.)
func setPdeathsig(a *syscall.SysProcAttr) { a.Pdeathsig = syscall.SIGKILL }
