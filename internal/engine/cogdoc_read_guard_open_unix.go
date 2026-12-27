//go:build unix

package engine

import (
	"os"
	"syscall"
)

// contentOpenFlags opens a guarded read without blocking: opening a FIFO for
// reading otherwise waits for a writer. A regular file reads as usual; the
// guard refuses anything else after the open (cogdoc_read_guard.go).
const contentOpenFlags = os.O_RDONLY | syscall.O_NONBLOCK
