//go:build unix

package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"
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
// or add a link beside it) or it is owned by anyone but this user or root,
// and any directory above it that checkAncestors refuses (writable by its
// group or by others and not sticky, or owned by anyone but this user or
// root), since whoever can write or chmod a parent can swap the directory
// below it. PROTOTYPE.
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
	if err := ownedByUserOrRoot(st); err != nil {
		return fmt.Errorf("its directory %s: %w", real, err)
	}
	if next := filepath.Dir(real); next != real {
		if err := checkAncestors(next); err != nil {
			return fmt.Errorf("a directory above it: %w", err)
		}
	}
	return nil
}

// checkAncestors refuses dir, or any directory above it, that its group or
// others can write unless it is sticky (like /tmp), or that is owned by
// anyone but this user or root: whoever can write a directory that is not
// sticky, or owns it (and so can chmod it), can rename or replace what is
// below it. dir should have its links resolved; a link met on the way is
// refused. PROTOTYPE.
func checkAncestors(dir string) error {
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		st, err := os.Lstat(d)
		if err != nil {
			return err
		}
		if st.Mode()&fs.ModeSymlink != 0 || !st.IsDir() {
			return fmt.Errorf("%s is not a directory (links are refused)", d)
		}
		if st.Mode().Perm()&0o022 != 0 && st.Mode()&fs.ModeSticky == 0 {
			return fmt.Errorf("directory %s is writable by its group or by others and not sticky", d)
		}
		if err := ownedByUserOrRoot(st); err != nil {
			return fmt.Errorf("directory %s: %w", d, err)
		}
		if next := filepath.Dir(d); next == d {
			return nil
		}
	}
}

// checkPrivateAncestors refuses dir, or any directory above it, that is a
// link or not a directory, that its group or others can write (sticky or
// not: a sticky directory still lets them add a name beside what is below
// it, such as a .git or an instruction file above a review folder), or
// that is owned by anyone but this user or root. dir should have its links
// resolved.
func checkPrivateAncestors(dir string) error {
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		st, err := os.Lstat(d)
		if err != nil {
			return err
		}
		if st.Mode()&fs.ModeSymlink != 0 || !st.IsDir() {
			return fmt.Errorf("%s is not a directory (links are refused)", d)
		}
		if st.Mode().Perm()&0o022 != 0 && !(st.Mode()&fs.ModeSticky != 0 && slices.Contains(stickyAncestorsAllowed, d)) {
			return fmt.Errorf("directory %s, above the workdir, is writable by its group or by others (sticky or not, they could add a .git or an instruction file above the review folder); use a workdir below directories only this user or root can write", d)
		}
		if err := ownedByUserOrRoot(st); err != nil {
			return fmt.Errorf("directory %s: %w", d, err)
		}
		if next := filepath.Dir(d); next == d {
			return nil
		}
	}
}

// ownedByUserOrRoot refuses a file owned by anyone but this user or root.
func ownedByUserOrRoot(fi fs.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("cannot read its owner")
	}
	if int(st.Uid) != os.Getuid() && st.Uid != 0 {
		return fmt.Errorf("owned by uid %d, neither this user nor root", st.Uid)
	}
	return nil
}
