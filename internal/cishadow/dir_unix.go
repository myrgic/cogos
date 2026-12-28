//go:build unix

package cishadow

import (
	"fmt"
	"os"
	"syscall"
)

// checkPrivateDir refuses a work folder that another user could reach into
// or swap: it must be a real directory (not a link), owned by this user,
// with no access for group or others. The default work folder is under the
// shared temp directory, where another user could have made it first.
func checkPrivateDir(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("work dir %s is not a directory (or is a link)", path)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("work dir %s is not owned by this user", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("work dir %s is open to other users (mode %o); want 0700", path, fi.Mode().Perm())
	}
	return nil
}
