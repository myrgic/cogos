//go:build !linux

package cishadow

// Outside Linux the runner cannot adopt what a step orphans outside its
// process group; such a process keeps running after the step, though the
// runner no longer waits for it.
func becomeSubreaper()   {}
func reapLeftovers() int { return 0 }
