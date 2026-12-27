//go:build !linux && !windows

package engine

import "os"

// openedFilePathSupported is false here: this platform has no portable way
// for Go to name an open file. openGuardedContent then opens only through
// os.Root (so the open cannot leave the workspace root, and an absolute
// symlink is refused) and re-resolves the path after the open, requiring the
// same real path and the same file (os.SameFile) as before it.
const openedFilePathSupported = false

func openedFileRealPath(*os.File) (string, bool, error) { return "", false, nil }
