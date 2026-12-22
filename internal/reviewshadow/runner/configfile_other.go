//go:build !unix

package runner

import "io/fs"

// checkConfigFile does nothing off unix. On Windows a file's owner and
// access come from its ACL, which fs.FileInfo does not expose; checking it
// would need the Windows security API, which this prototype does not use.
// A Windows operator must keep the config file's ACL to their own account.
func checkConfigFile(fs.FileInfo) error { return nil }
