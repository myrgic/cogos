//go:build !unix

package engine

import "os"

// contentOpenFlags is a plain read-only open where O_NONBLOCK is not
// available (Windows has no FIFOs at a path; named pipes live under
// \\.\pipe\, outside every workspace).
const contentOpenFlags = os.O_RDONLY
