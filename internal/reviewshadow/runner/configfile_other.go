//go:build !unix

package runner

import "io/fs"

// checkConfigFile does nothing off unix. On Windows a file's owner and
// access come from its ACL, which fs.FileInfo does not expose; checking it
// would need the Windows security API, which this prototype does not use.
// A Windows operator must keep the config file's ACL to their own account.
// LoadConfig still refuses a link and anything but a regular file.
func checkConfigFile(fs.FileInfo) error { return nil }

// checkConfigDir does nothing off unix, for the same reason: the
// directory's ACL must be kept to the operator's own account.
func checkConfigDir(string) error { return nil }
