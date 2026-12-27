//go:build !unix

package runner

import (
	"errors"
	"io/fs"
)

// checkConfigFile does nothing off unix. On Windows a file's owner and
// access come from its ACL, which fs.FileInfo does not expose; checking it
// would need the Windows security API, which this prototype does not use.
// A Windows operator must keep the config file's ACL to their own account.
// LoadConfig still refuses a link and anything but a regular file.
func checkConfigFile(fs.FileInfo) error { return nil }

// checkConfigDir does nothing off unix, for the same reason: the
// directory's ACL (and those of the directories above it) must be kept to
// the operator's own account.
func checkConfigDir(string) error { return nil }

// checkAncestors always refuses off unix: a directory's owner and access
// cannot be checked here, so nothing that needs them (every review given
// the login token) runs.
func checkAncestors(string) error {
	return errors.New("the owner and access of the directories above the review folder cannot be checked off unix")
}

// checkPrivateAncestors always refuses off unix, for the same reason.
func checkPrivateAncestors(string) error {
	return errors.New("the owner and access of the directories above the workdir cannot be checked off unix")
}
