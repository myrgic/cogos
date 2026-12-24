// stage_room_map_lockwait_test.go — review of #794, follow-up 3: Write and
// Retire must not hold the map's state lock while they wait for the bucket's
// file lock, or every lookup stalls behind another process for up to
// stageRoomMapLockTimeout.
package engine

import (
	"errors"
	"testing"
	"time"

	"github.com/myrgic/cogos/pkg/filelock"
)

// stageRoomMapReadsWithin runs every reader of m and fails if they do not all
// return within d.
func stageRoomMapReadsWithin(t *testing.T, what string, m *StageRoomMap, d time.Duration) (attempt, room string) {
	t.Helper()
	type res struct{ attempt, room string }
	done := make(chan res, 1)
	go func() {
		_ = m.Written()
		_ = m.Len()
		_ = m.PythonRoomIDs()
		r, _ := m.Lookup("r-a")
		done <- res{m.CurrentAttempt(), r}
	}()
	select {
	case r := <-done:
		return r.attempt, r.room
	case <-time.After(d):
		t.Fatalf("%s: readers blocked for more than %v behind a writer waiting for the bucket lock", what, d)
		return "", ""
	}
}

// While another holder has the bucket's file lock, a Retire and a Write wait
// for it; readers are answered at once, from the state before the transition,
// for the whole of that wait. When the holder lets go the transitions finish
// and readers see them.
func TestStageRoomMap_ReadersDoNotWaitOnTheBucketLock(t *testing.T) {
	root := t.TempDir()
	old := stageRoomMapLockTimeout
	stageRoomMapLockTimeout = 20 * time.Second
	t.Cleanup(func() { stageRoomMapLockTimeout = old })

	m := NewStageRoomMap(root)
	if err := m.Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t"); err != nil {
		t.Fatal(err)
	}
	held, err := filelock.Acquire(stageRoomMapBucketPath(root)+".lock", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	t.Cleanup(func() {
		if !released {
			_ = held.Release()
		}
	})

	retired := make(chan error, 1)
	go func() { retired <- m.Retire(testAttemptA) }()
	// A second writer on the same instance queues behind the first.
	wrote := make(chan error, 1)
	go func() { wrote <- m.Write(testAttemptB, map[string]string{"r-a": "k-b"}, "t") }()

	// Readers are served throughout the wait, and see the map as it was.
	deadline := time.Now().Add(1500 * time.Millisecond)
	for i := 0; time.Now().Before(deadline); i++ {
		attempt, room := stageRoomMapReadsWithin(t, "during the wait", m, time.Second)
		if attempt != testAttemptA || room != "k-a" {
			t.Fatalf("read %d during the wait: attempt %q room %q, want the map from before the transition", i, attempt, room)
		}
		time.Sleep(50 * time.Millisecond)
	}
	select {
	case err := <-retired:
		t.Fatalf("Retire returned while the bucket lock was held elsewhere: %v", err)
	case err := <-wrote:
		t.Fatalf("Write returned while the bucket lock was held elsewhere: %v", err)
	default:
	}

	released = true
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	// Retire(A) and Write(B) run in either order once the lock is free:
	// Retire first empties the Stage and lets B write; Write first is refused
	// (a map is current) and Retire then empties the Stage.
	rerr, werr := <-retired, <-wrote
	if rerr != nil {
		t.Fatalf("Retire after the lock was released: %v", rerr)
	}
	attempt, room := stageRoomMapReadsWithin(t, "after the release", m, time.Second)
	switch {
	case werr == nil:
		if attempt != testAttemptB || room != "k-b" {
			t.Fatalf("after Retire(A) then Write(B): attempt %q room %q", attempt, room)
		}
	case errors.Is(werr, ErrStageRoomMapAlreadyWritten):
		if attempt != "" || room != "" {
			t.Fatalf("after a refused Write(B) then Retire(A): attempt %q room %q", attempt, room)
		}
	default:
		t.Fatalf("Write(B) = %v", werr)
	}
	if got := reopenMap(t, root); got.CurrentAttempt() != attempt {
		t.Fatalf("replay says attempt %q, the instance says %q", got.CurrentAttempt(), attempt)
	}
}

// A writer that gives up on the bucket lock leaves the readers' state alone.
func TestStageRoomMap_LockTimeoutLeavesReadersState(t *testing.T) {
	root := t.TempDir()
	old := stageRoomMapLockTimeout
	stageRoomMapLockTimeout = 200 * time.Millisecond
	t.Cleanup(func() { stageRoomMapLockTimeout = old })

	m := NewStageRoomMap(root)
	if err := m.Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t"); err != nil {
		t.Fatal(err)
	}
	held, err := filelock.Acquire(stageRoomMapBucketPath(root)+".lock", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	if err := m.Retire(testAttemptA); !errors.Is(err, ErrStageRoomMapLedgerAppendFailed) {
		t.Fatalf("Retire under a foreign lock = %v, want ErrStageRoomMapLedgerAppendFailed", err)
	}
	if attempt, room := stageRoomMapReadsWithin(t, "after the timeout", m, time.Second); attempt != testAttemptA || room != "k-a" {
		t.Fatalf("after a timed-out Retire: attempt %q room %q", attempt, room)
	}
}
