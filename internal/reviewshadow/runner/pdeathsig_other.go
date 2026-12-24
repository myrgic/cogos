//go:build unix && !linux

package runner

import "syscall"

// setPdeathsig has no equivalent off Linux. PROTOTYPE.
func setPdeathsig(*syscall.SysProcAttr) {}
