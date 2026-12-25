//go:build !unix

package kernelrestart

import "os/exec"

// killWithChildren does nothing here: a restart needs systemd.
func killWithChildren(*exec.Cmd) {}
