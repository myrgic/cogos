//go:build windows

package engine

import "os"

// fileIno returns 0: os.FileInfo carries no file index on Windows, so changes
// there are detected by mtime and size alone.
func fileIno(os.FileInfo) uint64 { return 0 }
