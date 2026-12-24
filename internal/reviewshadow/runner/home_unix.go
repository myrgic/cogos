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
// directories: HOME and TMPDIR always, and, when the review has its own
// fresh HOME (no configured Home), XDG_CONFIG_HOME, XDG_CACHE_HOME,
// XDG_DATA_HOME and XDG_STATE_HOME too, each a fresh 0700 directory in the
// review's folder.
func profileEnv(d reviewDirs) map[string]string {
	m := map[string]string{"HOME": d.home, "TMPDIR": d.tmp}
	for k, v := range d.xdg {
		m[k] = v
	}
	return m
}

// platformEnv adds nothing off Windows.
var platformEnv []string
