//go:build !unix

package stageimportop

import "os"

// ownerUID cannot be read here, so every source is refused: the import
// requires a source owned by the kernel user.
func ownerUID(os.FileInfo) (int, bool) { return -1, false }
