//go:build !unix

package cishadow

import (
	"fmt"
	"os"
)

// checkPrivateDir refuses a work folder that is a link or not a directory.
// Outside unix it cannot check the owner (jobs cannot run there anyway).
func checkPrivateDir(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return fmt.Errorf("work dir %s is not a directory (or is a link)", path)
	}
	return nil
}

// useJobUmask does nothing outside unix, which has no umask.
func useJobUmask() (restore func()) { return func() {} }
