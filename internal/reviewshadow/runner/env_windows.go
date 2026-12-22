//go:build windows

package runner

// platformEnv is what a Windows process needs to start and find its
// profile. PROTOTYPE.
var platformEnv = []string{"SYSTEMROOT", "SYSTEMDRIVE", "PATHEXT", "COMSPEC", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "TEMP", "TMP"}
