//go:build !unix

package runner

import (
	"errors"
	"io/fs"
)

// ownedByUser cannot check ownership and mode off unix, so a dedicated
// login profile is refused there; each review still gets a fresh one.
// PROTOTYPE.
func ownedByUser(fs.FileInfo) error {
	return errors.New("a dedicated reviewer home is only supported on unix, where its owner and mode can be checked")
}

// profileEnv points the review's profile and temp variables into its own
// directories.
func profileEnv(d reviewDirs) map[string]string {
	return map[string]string{
		"HOME": d.home, "USERPROFILE": d.home,
		"APPDATA": d.home + `\AppData\Roaming`, "LOCALAPPDATA": d.home + `\AppData\Local`,
		"TEMP": d.tmp, "TMP": d.tmp,
	}
}

// platformEnv is what a Windows process needs to start.
var platformEnv = []string{"SYSTEMROOT", "SYSTEMDRIVE", "PATHEXT", "COMSPEC"}
