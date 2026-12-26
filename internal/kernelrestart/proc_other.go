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

// ownedByMe cannot be told here. The mode checks of the ledger's files still
// run, and refuse here always: Go reports no mode bits that they take.
func ownedByMe(os.FileInfo) bool { return true }

// inode is not told here; size and time still are.
func inode(os.FileInfo) uint64 { return 0 }
