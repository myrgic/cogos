//go:build linux || darwin

package engine

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// cpuSecondsSelf returns this process's cumulative user+system CPU seconds.
func cpuSecondsSelf() (float64, error) {
	var ru unix.Rusage
	if err := unix.Getrusage(unix.RUSAGE_SELF, &ru); err != nil {
		return 0, fmt.Errorf("process_vitals: getrusage: %w", err)
	}
	tv := func(t unix.Timeval) float64 { return float64(t.Sec) + float64(t.Usec)/1e6 }
	return tv(ru.Utime) + tv(ru.Stime), nil
}
