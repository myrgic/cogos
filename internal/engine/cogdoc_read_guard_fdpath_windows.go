//go:build windows

package engine

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// openedFilePathSupported reports that openedFileRealPath names an open file
// on this platform.
const openedFilePathSupported = true

// openedFileRealPath returns where the open file f lives, from the handle
// (GetFinalPathNameByHandle), so no path lookup stands between the open and
// the answer.
func openedFileRealPath(f *os.File) (real string, named bool, err error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return "", false, nil
	}
	var out string
	var gerr error
	if cerr := rc.Control(func(h uintptr) {
		buf := make([]uint16, windows.MAX_LONG_PATH)
		n, e := windows.GetFinalPathNameByHandle(windows.Handle(h), &buf[0], uint32(len(buf)), 0)
		if e != nil || n == 0 || int(n) > len(buf) {
			gerr = errContentReadRefused
			return
		}
		out = windows.UTF16ToString(buf[:n])
	}); cerr != nil {
		return "", false, nil
	}
	if gerr != nil {
		return "", true, gerr
	}
	switch {
	case strings.HasPrefix(out, `\\?\UNC\`):
		out = `\\` + out[len(`\\?\UNC\`):]
	case strings.HasPrefix(out, `\\?\`):
		out = out[len(`\\?\`):]
	}
	return filepath.Clean(out), true, nil
}
