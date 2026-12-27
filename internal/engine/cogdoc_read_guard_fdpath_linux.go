//go:build linux

package engine

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// openedFilePathSupported reports that openedFileRealPath names an open file
// on this platform.
const openedFilePathSupported = true

// openedFileRealPath returns where the open file f lives, read from the
// kernel's own record of the descriptor (/proc/self/fd), so no path lookup
// stands between the open and the answer. named is false when /proc is not
// available (the caller then re-resolves and compares). A file unlinked
// since it was opened has no path to judge and is refused.
func openedFileRealPath(f *os.File) (real string, named bool, err error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return "", false, nil
	}
	var link string
	var lerr error
	if cerr := rc.Control(func(fd uintptr) {
		link, lerr = os.Readlink("/proc/self/fd/" + strconv.FormatUint(uint64(fd), 10))
	}); cerr != nil || lerr != nil {
		return "", false, nil
	}
	if strings.HasSuffix(link, " (deleted)") || !filepath.IsAbs(link) {
		return "", true, errContentReadRefused
	}
	return filepath.Clean(link), true, nil
}
