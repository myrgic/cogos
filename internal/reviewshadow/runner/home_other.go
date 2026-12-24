//go:build !unix

package runner

import (
	"errors"
	"io/fs"
)

// ownedByUser cannot check ownership and mode off unix, so everything
// that needs it is refused there: a dedicated login profile, and every
// review given the login token (its workdir and review folder must be
// checked). Each review without either still gets a fresh profile.
// PROTOTYPE.
func ownedByUser(fs.FileInfo) error {
	return errors.New("its owner and mode cannot be checked off unix, so a dedicated reviewer home and a review given the login token are refused here")
}

// profileEnv points the review's profile and temp variables into its own
// directories, and, when the review has its own fresh HOME, the XDG base
// directory variables too.
func profileEnv(d reviewDirs) map[string]string {
	m := map[string]string{
		"HOME": d.home, "USERPROFILE": d.home,
		"APPDATA": d.home + `\AppData\Roaming`, "LOCALAPPDATA": d.home + `\AppData\Local`,
		"TEMP": d.tmp, "TMP": d.tmp,
	}
	for k, v := range d.xdg {
		m[k] = v
	}
	return m
}

// platformEnv is what a Windows process needs to start.
var platformEnv = []string{"SYSTEMROOT", "SYSTEMDRIVE", "PATHEXT", "COMSPEC"}
