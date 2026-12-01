//go:build linux

package engine

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// rssBytesSelf reads the current resident set from /proc/self/statm
// (second field, in pages).
func rssBytesSelf() (uint64, error) {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, fmt.Errorf("process_vitals: read statm: %w", err)
	}
	f := strings.Fields(string(b))
	if len(f) < 2 {
		return 0, fmt.Errorf("process_vitals: short statm %q", string(b))
	}
	pages, err := strconv.ParseUint(f[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("process_vitals: parse statm: %w", err)
	}
	return pages * uint64(os.Getpagesize()), nil
}
