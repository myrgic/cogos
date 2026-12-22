//go:build unix

package runner

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// ownedByUser refuses a directory this user does not own. PROTOTYPE.
func ownedByUser(fi fs.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("cannot read its owner")
	}
	if int(st.Uid) != os.Getuid() {
		return errors.New("not owned by this user")
	}
	return nil
}

// profileEnv points the review's profile and temp variables into its own
// directories.
func profileEnv(d reviewDirs) map[string]string {
	return map[string]string{"HOME": d.home, "TMPDIR": d.tmp}
}

// platformEnv adds nothing off Windows.
var platformEnv []string
