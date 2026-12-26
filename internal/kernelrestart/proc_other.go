//go:build !unix

package kernelrestart

import (
	"os"
	"os/exec"
)

// killWithChildren does nothing here: a restart needs systemd.
func killWithChildren(*exec.Cmd) {}

// noFollow is not there; openLedger still checks for a link before and after.
const noFollow = 0

// ownedByMe cannot be told here; the permission checks still hold.
func ownedByMe(os.FileInfo) bool { return true }
