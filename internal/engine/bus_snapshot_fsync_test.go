package engine

import (
	"os"
	"path/filepath"
	"testing"
)

// The staged snapshot must be fsynced while the live file is still in place
// (before either rename), and the directory fsynced after the install.
func TestRotationSnapshot_FsyncsStageBeforeRenameAndDirAfter(t *testing.T) {
	setRotationThreshold(t, 256*1024)
	root := t.TempDir()
	mgr := NewBusSessionManager(root)
	busDir := filepath.Join(root, ".cog", ".state", "buses", BusSessions)
	live := filepath.Join(busDir, "events.jsonl")

	var fileSyncs, dirSyncs int
	var liveWasOldAtFileSync, liveWasSnapshotAtDirSync bool
	origF, origD := fsyncFile, fsyncDir
	t.Cleanup(func() { fsyncFile, fsyncDir = origF, origD })
	fsyncFile = func(f *os.File) error {
		fileSyncs++
		if fi, err := os.Stat(live); err == nil && fi.Size() >= eventsFileMaxBytes {
			liveWasOldAtFileSync = true
		}
		return origF(f)
	}
	fsyncDir = func(dir string) error {
		dirSyncs++
		if line, term, err := readFirstLine(live); err == nil && term && validSnapshotLine(line) {
			liveWasSnapshotAtDirSync = true
		}
		return origD(dir)
	}

	driveUntilRotations(t, mgr, BusSessions, 1, 0, sessionsGen)
	if fileSyncs != 1 || !liveWasOldAtFileSync {
		t.Fatalf("stage fsync: count=%d, before-rename=%v", fileSyncs, liveWasOldAtFileSync)
	}
	if dirSyncs != 1 || !liveWasSnapshotAtDirSync {
		t.Fatalf("dir fsync: count=%d, after-install=%v", dirSyncs, liveWasSnapshotAtDirSync)
	}
}
