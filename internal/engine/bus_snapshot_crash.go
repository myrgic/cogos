package engine

// Crash safety for the rotation snapshot (bus_snapshot.go).
//
// Rotation stages the snapshot as events.jsonl.snapshot.tmp, renames the live
// file to its archive, then renames the stage into place. Three things this
// file closes:
//
//   - a crash between the two renames leaves no events.jsonl and an orphaned
//     stage: recoverSnapshotStage installs it at start-up / EnsureBus;
//   - the stage and the directory entry are fsynced so power loss cannot leave
//     an empty or torn first line (fsyncFile, fsyncDir);
//   - a state-bearing bus that rotated but does not open with a readable
//     snapshot logs at error level (auditSnapshotContinuity), because that is
//     silent state loss otherwise.

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
)

const snapshotStageSuffix = ".snapshot.tmp"

// rotateLockName is the per-bus lock file that serialises rotation across
// processes. m.mu only covers one process, but the serve daemon and a
// "cogos mcp serve" process can run managers on the same workspace. Rotation
// holds the lock from before it stages the snapshot until the stage is
// installed or removed; recovery only acts while it holds the lock itself.
// The kernel releases the lock if its holder dies, so a crashed rotation
// leaves the stage recoverable at once, with no age heuristic.
const rotateLockName = "events.rotate.lock"

// acquireRotateLock takes the bus directory's rotation lock. block selects
// waiting (rotation) or giving up at once (recovery, ok=false when a live
// rotation holds it). A lock that cannot be created or taken is reported as
// ok=true with a no-op release and logged: losing cross-process exclusion is
// the pre-existing behaviour and must not stop rotation or recovery.
func acquireRotateLock(busDir, busID string, block bool) (release func(), ok bool) {
	f, err := os.OpenFile(filepath.Join(busDir, rotateLockName), os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		slog.Warn("bus: rotation lock unavailable; proceeding without cross-process exclusion", "bus_id", busID, "err", err)
		return func() {}, true
	}
	got, err := lockFileExclusive(f, block)
	if err != nil {
		f.Close()
		slog.Warn("bus: rotation lock failed; proceeding without cross-process exclusion", "bus_id", busID, "err", err)
		return func() {}, true
	}
	if !got {
		f.Close()
		return nil, false
	}
	return func() { f.Close() }, true
}

// Seams so tests can observe ordering. Production values do the real fsync.
var (
	fsyncFile = func(f *os.File) error { return f.Sync() }
	fsyncDir  = func(dir string) error {
		d, err := os.Open(dir)
		if err != nil {
			return err
		}
		defer d.Close()
		return d.Sync()
	}
)

// writeFileSynced writes data to path and fsyncs it before returning.
func writeFileSynced(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := fsyncFile(f); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// syncDirBestEffort fsyncs dir. Some platforms cannot fsync a directory; a
// failure is logged, not fatal, since the data itself is already durable.
func syncDirBestEffort(dir, busID string) {
	if err := fsyncDir(dir); err != nil {
		slog.Warn("bus: directory fsync after snapshot install failed", "bus_id", busID, "err", err)
	}
}

// readFirstLine returns the first line of path (without newline) and whether
// the line was newline-terminated. A missing or empty file yields ("", false, nil).
func readFirstLine(path string) (string, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	line, err := bufio.NewReaderSize(f, 256*1024).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", false, err
	}
	if n := len(line); n > 0 && line[n-1] == '\n' {
		return line[:n-1], true, nil
	}
	return line, false, nil
}

// validSnapshotLine reports whether line is a complete snapshot event.
func validSnapshotLine(line string) bool {
	var b BusBlock
	if json.Unmarshal([]byte(line), &b) != nil {
		return false
	}
	return IsBusSnapshot(&b) && b.Seq == 1
}

// recoverSnapshotStage repairs the crash window between rotation's two
// renames: events.jsonl is gone and a complete staged snapshot is waiting.
// It installs the stage as events.jsonl and returns true. A stage that is not
// a complete snapshot is renamed aside (kept as evidence) and logged at error
// level. When events.jsonl exists the stage is stale (crash while staging) and
// is left alone unless removeStale is set, which only the single-threaded
// constructor sweep uses (an in-process rotation may be mid-staging otherwise).
// Recovery runs only while holding the rotation lock (rotateLockName): if a
// rotation in another process holds it, the stage is live and is left alone.
// Caller must still serialise in-process against rotation (hold m.mu, or be
// the constructor).
func recoverSnapshotStage(eventsFile, busID string, removeStale bool) bool {
	stage := eventsFile + snapshotStageSuffix
	if _, err := os.Stat(stage); err != nil {
		return false
	}
	release, ok := acquireRotateLock(filepath.Dir(eventsFile), busID, false)
	if !ok {
		return false // a rotation in another process is mid-flight
	}
	defer release()
	if _, err := os.Stat(eventsFile); err == nil {
		if removeStale {
			_ = os.Remove(stage)
		}
		return false
	}
	line, terminated, err := readFirstLine(stage)
	if err != nil || !terminated || !validSnapshotLine(line) {
		slog.Error("bus: orphaned rotation snapshot is not a complete snapshot; state NOT recovered",
			"bus_id", busID, "stage", stage, "err", err)
		_ = os.Rename(stage, stage+".corrupt")
		return false
	}
	if err := os.Rename(stage, eventsFile); err != nil {
		slog.Error("bus: orphaned rotation snapshot install failed", "bus_id", busID, "err", err)
		return false
	}
	syncDirBestEffort(filepath.Dir(eventsFile), busID)
	slog.Warn("bus: recovered rotation snapshot orphaned by a crash between renames", "bus_id", busID)
	return true
}

// recoverOrphanedSnapshots sweeps every bus directory at construction.
func (m *BusSessionManager) recoverOrphanedSnapshots() {
	entries, err := os.ReadDir(m.BusesDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		eventsFile := filepath.Join(m.BusesDir(), e.Name(), "events.jsonl")
		recoverSnapshotStage(eventsFile, e.Name(), true)
	}
}

// auditSnapshotContinuity logs at error level when a state-bearing bus's
// events file cannot carry its state: the first line is torn/unparseable, or
// the bus has rotated (generation > 0) yet does not open with a snapshot at
// seq 1. Both used to be silent (ReadEventsSince skips unparseable lines).
func (m *BusSessionManager) auditSnapshotContinuity(busID string) {
	if _, ok := busSnapshotBuilders[busID]; !ok {
		return
	}
	line, terminated, err := readFirstLine(m.EventsPath(busID))
	if err != nil {
		return // no file: nothing rotated into it
	}
	m.mu.Lock()
	gen := m.currentGenerationLocked(busID)
	m.mu.Unlock()

	if line != "" {
		var b BusBlock
		if jerr := json.Unmarshal([]byte(line), &b); jerr != nil || !terminated {
			slog.Error("bus: first line of events file is torn or unparseable; its state is lost on replay",
				"bus_id", busID, "generation", gen, "terminated", terminated, "err", jerr)
			return
		}
		if gen == 0 || (IsBusSnapshot(&b) && b.Seq == 1) {
			return
		}
	} else if gen == 0 {
		return
	}
	slog.Error("bus: state-bearing bus has rotated but its file has no snapshot at seq 1; state lost on replay",
		"bus_id", busID, "generation", gen)
}

// auditAllSnapshotBuses runs auditSnapshotContinuity over every state-bearing bus.
func (m *BusSessionManager) auditAllSnapshotBuses() {
	for busID := range busSnapshotBuilders {
		m.auditSnapshotContinuity(busID)
	}
}
