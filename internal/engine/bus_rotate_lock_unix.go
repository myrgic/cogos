//go:build unix

package engine

import (
	"os"
	"syscall"
)

// lockFileExclusive takes an exclusive advisory lock on f. With block false it
// returns (false, nil) when another holder has it. The kernel drops the lock
// when the descriptor closes or the process dies, so a crashed rotation never
// leaves it held.
func lockFileExclusive(f *os.File, block bool) (bool, error) {
	how := syscall.LOCK_EX
	if !block {
		how |= syscall.LOCK_NB
	}
	for {
		err := syscall.Flock(int(f.Fd()), how)
		switch err {
		case nil:
			return true, nil
		case syscall.EINTR:
			continue
		case syscall.EWOULDBLOCK:
			return false, nil
		default:
			return false, err
		}
	}
}
