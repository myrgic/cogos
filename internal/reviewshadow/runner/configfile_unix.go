//go:build unix

package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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

// checkConfigDir refuses the directory holding the config file if its
// group or others can write it (sticky or not: they could replace the file
// or add a link beside it), and any directory above it that others can
// write unless it is sticky (like /tmp), since whoever can write a parent
// can swap the directory below it. PROTOTYPE.
func checkConfigDir(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return err
	}
	st, err := os.Stat(real)
	if err != nil {
		return err
	}
	if st.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("its directory %s is writable by its group or by others", real)
	}
	for d := filepath.Dir(real); ; d = filepath.Dir(d) {
		st, err := os.Stat(d)
		if err != nil {
			return err
		}
		if st.Mode().Perm()&0o022 != 0 && st.Mode()&fs.ModeSticky == 0 {
			return fmt.Errorf("directory %s above it is writable by others", d)
		}
		if next := filepath.Dir(d); next == d {
			return nil
		}
	}
}
