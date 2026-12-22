//go:build unix

package runner

import (
	"errors"
	"io/fs"
)

// checkConfigFile refuses a config file that is not a regular file, is not
// owned by this user, or is writable by its group or by others. PROTOTYPE.
func checkConfigFile(fi fs.FileInfo) error {
	if !fi.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	if err := ownedByUser(fi); err != nil {
		return err
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return errors.New("writable by its group or by others")
	}
	return nil
}
