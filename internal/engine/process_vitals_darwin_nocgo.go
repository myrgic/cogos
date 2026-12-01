//go:build darwin && !cgo

package engine

import "errors"

// rssBytesSelf: without cgo macOS has no current-RSS reading (getrusage
// gives only the peak), so the field is omitted, never fabricated.
func rssBytesSelf() (uint64, error) {
	return 0, errors.New("process_vitals: rss needs cgo on darwin")
}
