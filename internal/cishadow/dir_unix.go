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

// jobUmask is the file-creation mask a run uses, GitHub's runners' own:
// files and folders a job makes (the checkout included) are not writable by
// group or others, whatever the node's own umask is. Some of the
// repository's tests refuse a group-writable folder among their parents.
const jobUmask = 0o022

// useJobUmask sets the runner's umask to jobUmask, which the jobs inherit,
// and returns a func that restores the old one.
func useJobUmask() (restore func()) {
	old := syscall.Umask(jobUmask)
	return func() { syscall.Umask(old) }
}
