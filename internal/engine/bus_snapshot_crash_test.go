package engine

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// snapLogRecorder swaps the default slog logger for one that records every record.
type snapLogRecorder struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (c *snapLogRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (c *snapLogRecorder) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recs = append(c.recs, r)
	return nil
}
func (c *snapLogRecorder) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *snapLogRecorder) WithGroup(string) slog.Handler      { return c }

// errorsFor returns error-level messages that mention busID in an attribute.
func (c *snapLogRecorder) errorsFor(busID string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, r := range c.recs {
		if r.Level < slog.LevelError {
			continue
		}
		hit := false
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "bus_id" && a.Value.String() == busID {
				hit = true
			}
			return true
		})
		if hit {
			out = append(out, r.Message)
		}
	}
	return out
}

func recordSnapLogs(t *testing.T) *snapLogRecorder {
	t.Helper()
	c := &snapLogRecorder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(c))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return c
}

// rotatedSessionsRoot drives bus_sessions through `rotations` rotations with
// no tail, so the live file holds exactly the seq-1 snapshot, and returns the
// root plus the full history.
func rotatedSessionsRoot(t *testing.T, rotations int64) (string, *BusSessionManager, []BusBlock) {
	t.Helper()
	setRotationThreshold(t, 256*1024)
	root := t.TempDir()
	mgr := NewBusSessionManager(root)
	if err := mgr.RegisterBus(BusSessions, "s", "test"); err != nil {
		t.Fatal(err)
	}
	all := driveUntilRotations(t, mgr, BusSessions, rotations, 0, sessionsGen)
	return root, mgr, all
}

// simulateCrashBetweenRenames reproduces the on-disk state of a crash after
// rotation renamed events.jsonl to its archive and before it renamed the stage
// into place: no events.jsonl, the snapshot waiting as the stage.
func simulateCrashBetweenRenames(t *testing.T, root string) {
	t.Helper()
	live := filepath.Join(root, ".cog", ".state", "buses", BusSessions, "events.jsonl")
	if err := os.Rename(live, live+".snapshot.tmp"); err != nil {
		t.Fatal(err)
	}
}

// busEventsPath returns the sessions bus events file under root.
func busEventsPath(root string) string {
	return filepath.Join(root, ".cog", ".state", "buses", BusSessions, "events.jsonl")
}

// holdRotateLock simulates a live rotation in another process.
func holdRotateLock(t *testing.T, root string) func() {
	t.Helper()
	release, ok := acquireRotateLock(filepath.Dir(busEventsPath(root)), BusSessions, false)
	if !ok {
		t.Fatal("rotation lock already held")
	}
	return release
}

// A stage beside a missing live file while a rotation holds the lock is a
// rotation between its renames: a second manager must not install it.
func TestSnapshotCrash_LiveRotationStageNotInstalledBySecondManager(t *testing.T) {
	root, _, _ := rotatedSessionsRoot(t, 1)
	live := busEventsPath(root)
	stage := live + snapshotStageSuffix
	if err := os.Rename(live, stage); err != nil {
		t.Fatal(err)
	}
	release := holdRotateLock(t, root)
	defer release()
	m := NewBusSessionManager(root)
	if _, err := os.Stat(stage); err != nil {
		t.Fatalf("stage of a live rotation was consumed by a second manager's sweep: %v", err)
	}
	if _, err := os.Stat(live); !os.IsNotExist(err) {
		t.Fatalf("stage of a live rotation was installed: %v", err)
	}
	// EnsureBus must not install it either.
	_ = m.EnsureBus(BusSessions)
	if _, err := os.Stat(stage); err != nil {
		t.Fatalf("EnsureBus consumed the stage of a live rotation: %v", err)
	}
}

// The common crash pattern: a stage written milliseconds ago, rotation dead
// (lock released), prompt restart. Recovery must install it without waiting
// for any age.
func TestSnapshotCrash_FreshOrphanStageInstalledOnPromptRestart(t *testing.T) {
	root, _, _ := rotatedSessionsRoot(t, 1)
	live := busEventsPath(root)
	stage := live + snapshotStageSuffix
	if err := os.Rename(live, stage); err != nil { // fresh mtime
		t.Fatal(err)
	}
	_ = NewBusSessionManager(root)
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("fresh orphaned stage not installed on prompt restart: %v", err)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatalf("stage still present after install: %v", err)
	}
}

// Same via EnsureBus cold path (no constructor sweep involved).
func TestSnapshotCrash_FreshOrphanStageInstalledByEnsureBus(t *testing.T) {
	root, _, _ := rotatedSessionsRoot(t, 1)
	m := NewBusSessionManager(root)
	live := busEventsPath(root)
	stage := live + snapshotStageSuffix
	if err := os.Rename(live, stage); err != nil {
		t.Fatal(err)
	}
	if err := m.EnsureBus(BusSessions); err != nil {
		t.Fatal(err)
	}
	line, _, err := readFirstLine(live)
	if err != nil || !validSnapshotLine(line) {
		t.Fatalf("live file is not the recovered snapshot (err=%v, line len %d)", err, len(line))
	}
}

func TestSnapshotCrash_StaleStageBesideLiveFileLockAware(t *testing.T) {
	root, _, _ := rotatedSessionsRoot(t, 1)
	stage := busEventsPath(root) + snapshotStageSuffix
	if err := os.WriteFile(stage, []byte("partial"), 0644); err != nil {
		t.Fatal(err)
	}
	release := holdRotateLock(t, root)
	_ = NewBusSessionManager(root)
	if _, err := os.Stat(stage); err != nil {
		t.Fatalf("stage of a live rotation was removed: %v", err)
	}
	release()
	_ = NewBusSessionManager(root)
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatalf("orphaned stage beside live file not removed: %v", err)
	}
}

func TestSnapshotCrash_BetweenRenamesRecoveredOnRestart(t *testing.T) {
	root, _, all := rotatedSessionsRoot(t, 2)
	wantReg, wantFork := expectedSessionState(all)
	if wantReg.Len() < 50 {
		t.Fatalf("scenario too small: %d sessions", wantReg.Len())
	}
	simulateCrashBetweenRenames(t, root)

	gotReg, gotFork := replayedSessionState(t, root)
	if g, w := jsonOf(t, gotReg.exportRows()), jsonOf(t, wantReg.exportRows()); g != w {
		t.Fatalf("session state after crash+restart differs: got %d sessions want %d", gotReg.Len(), wantReg.Len())
	}
	if g, w := jsonOf(t, gotFork.export()), jsonOf(t, wantFork.export()); g != w {
		t.Fatalf("fork state after crash+restart differs")
	}
	buses := filepath.Join(root, ".cog", ".state", "buses", BusSessions)
	if _, err := os.Stat(filepath.Join(buses, "events.jsonl.snapshot.tmp")); !os.IsNotExist(err) {
		t.Fatalf("stage still present after recovery: %v", err)
	}
}

func TestSnapshotCrash_BetweenRenamesRecoveredByEnsureBus(t *testing.T) {
	// A manager that was already running when the files were found in this
	// state (no restart): the next append must install the stage, not create
	// an empty events.jsonl over it.
	root, _, all := rotatedSessionsRoot(t, 2)
	wantReg, _ := expectedSessionState(all)
	mgr2 := NewBusSessionManager(root)
	simulateCrashBetweenRenames(t, root)

	evt, err := mgr2.AppendEvent(BusSessions, EvtSessionRegister, "after", map[string]interface{}{
		"session_id": "after", "workspace": "w", "role": "r",
	})
	if err != nil {
		t.Fatal(err)
	}
	if evt.Seq != 2 {
		t.Fatalf("append after crash got seq %d, want 2 (snapshot is seq 1)", evt.Seq)
	}
	reg, _ := replayedSessionState(t, root)
	if reg.Len() != wantReg.Len()+1 {
		t.Fatalf("state after crash+append: %d sessions, want %d", reg.Len(), wantReg.Len()+1)
	}
}

func TestSnapshotCrash_TornFirstLineReportedAtErrorLevel(t *testing.T) {
	root, _, _ := rotatedSessionsRoot(t, 1)
	live := filepath.Join(root, ".cog", ".state", "buses", BusSessions, "events.jsonl")
	data, err := os.ReadFile(live)
	if err != nil {
		t.Fatal(err)
	}
	// Power loss after rename without fsync: the first line is cut short.
	if err := os.WriteFile(live, bytes.TrimSpace(data)[:len(data)/2], 0644); err != nil {
		t.Fatal(err)
	}

	logs := recordSnapLogs(t)
	reg, _ := replayedSessionState(t, root)
	if reg.Len() != 0 {
		t.Fatalf("torn snapshot should restore nothing, got %d sessions", reg.Len())
	}
	if errs := logs.errorsFor(BusSessions); len(errs) == 0 {
		t.Fatalf("torn snapshot first line was skipped silently; no error-level log for %s", BusSessions)
	}
}

func TestSnapshotCrash_RotatedWithoutSnapshotLogsError(t *testing.T) {
	// Rotate with snapshotting off (the file ends up with no snapshot at
	// seq 1), then restart with it on: state loss must be visible.
	saved := busSnapshotBuilders
	busSnapshotBuilders = map[string]busSnapshotBuilder{}
	root, _, _ := rotatedSessionsRoot(t, 1)
	busSnapshotBuilders = saved

	logs := recordSnapLogs(t)
	_ = NewBusSessionManager(root)
	errs := logs.errorsFor(BusSessions)
	if len(errs) == 0 {
		t.Fatalf("rotated bus with no snapshot at seq 1 logged nothing at error level")
	}
	if !strings.Contains(strings.Join(errs, "|"), "no snapshot") {
		t.Fatalf("unexpected error messages: %v", errs)
	}
}

func TestSnapshotCrash_HealthyBusDoesNotLog(t *testing.T) {
	root, _, _ := rotatedSessionsRoot(t, 1)
	logs := recordSnapLogs(t)
	_ = NewBusSessionManager(root)
	if errs := logs.errorsFor(BusSessions); len(errs) != 0 {
		t.Fatalf("healthy snapshot file logged errors: %v", errs)
	}
}
