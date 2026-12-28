//go:build !linux

package cishadow

import "time"

// Outside Linux the runner cannot adopt what a step orphans outside its
// process group; such a process keeps running after the step, though the
// runner no longer waits for it.
func becomeSubreaper()                               {}
func reapLeftovers(time.Duration) (killed, left int) { return 0, 0 }
