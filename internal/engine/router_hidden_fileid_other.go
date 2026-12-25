//go:build !unix

package engine

import "os"

// agentFileID has no device or inode numbers to give on this platform; the
// agent-config scan's cache key (agentScanPlan.key) uses size and mtime.
func agentFileID(os.FileInfo) string { return "" }
