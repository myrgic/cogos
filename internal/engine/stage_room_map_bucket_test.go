// stage_room_map_bucket_test.go — review round 1, M2: the room map is written
// once per bucket, not once per StageRoomMap value.
package engine

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func stageRoomMapBucketLines(t *testing.T, root string) int {
	t.Helper()
	b, err := os.ReadFile(stageRoomMapBucketPath(root))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, l := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(l) != "" {
			n++
		}
	}
	return n
}

// Two instances on one root: the second Write is refused, the bucket holds
// exactly one write, and an instance opened afterwards replays the first.
func TestStageRoomMap_TwoInstancesOneRoot(t *testing.T) {
	root := t.TempDir()
	a, b := NewStageRoomMap(root), NewStageRoomMap(root)
	if err := a.Write(testAttemptA, map[string]string{"r-one": "kernel-1"}, "first"); err != nil {
		t.Fatal(err)
	}
	if err := b.Write(testAttemptB, map[string]string{"r-two": "kernel-2"}, "second"); !errors.Is(err, ErrStageRoomMapAlreadyWritten) {
		t.Fatalf("second instance Write = %v, want ErrStageRoomMapAlreadyWritten", err)
	}
	if b.Written() {
		t.Error("the refused instance reads as written")
	}
	if n := stageRoomMapBucketLines(t, root); n != 1 {
		t.Fatalf("bucket holds %d writes, want exactly 1", n)
	}
	c, err := OpenStageRoomMap(root)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Written() || !slices.Equal(c.PythonRoomIDs(), []string{"r-one"}) {
		t.Fatalf("a third instance replays %v (written %v), want the first map", c.PythonRoomIDs(), c.Written())
	}
	if k, _ := c.Lookup("r-one"); k != "kernel-1" {
		t.Fatalf("replayed r-one -> %q", k)
	}
}

// N goroutines, each with its own instance on the same root: exactly one
// succeeds, the rest are refused as already written, and the bucket opens.
func TestStageRoomMap_ConcurrentInstancesExactlyOneWins(t *testing.T) {
	root := t.TempDir()
	const n = 24
	var wins atomic.Int32
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := NewStageRoomMap(root)
			<-start
			errs[i] = m.Write(fmt.Sprintf("%08x", i+1), map[string]string{fmt.Sprintf("r-%d", i): fmt.Sprintf("kernel-%d", i)}, fmt.Sprintf("w%d", i))
			if errs[i] == nil {
				wins.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d writes succeeded, want exactly 1 (%v)", wins.Load(), errs)
	}
	for i, err := range errs {
		if err != nil && !errors.Is(err, ErrStageRoomMapAlreadyWritten) {
			t.Errorf("goroutine %d: %v, want nil or ErrStageRoomMapAlreadyWritten", i, err)
		}
	}
	if got := stageRoomMapBucketLines(t, root); got != 1 {
		t.Fatalf("bucket holds %d writes, want 1", got)
	}
	m, err := OpenStageRoomMap(root)
	if err != nil || !m.Written() || m.Len() != 1 {
		t.Fatalf("OpenStageRoomMap after the race: %v written %v len %d", err, m.Written(), m.Len())
	}
}

// An empty bucket file does not count as a write; anything unreadable in it
// refuses with the invalid-bucket error and is left as it was.
func TestStageRoomMap_WriteChecksTheBucketItself(t *testing.T) {
	root := t.TempDir()
	m := NewStageRoomMap(root)
	if err := m.Write(testAttemptA, map[string]string{"r-one": "kernel-1"}, "t"); err != nil {
		t.Fatal(err)
	}
	path := stageRoomMapBucketPath(root)

	// Emptied bucket: a new instance may write.
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := NewStageRoomMap(root).Write(testAttemptA, map[string]string{"r-two": "kernel-2"}, "t"); err != nil {
		t.Fatalf("write into an empty bucket file: %v", err)
	}

	// A torn line, written behind this instance's back.
	if err := os.WriteFile(path, []byte("{not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := NewStageRoomMap(root) // never saw the bucket
	if err := fresh.Write(testAttemptA, map[string]string{"r-three": "kernel-3"}, "t"); !errors.Is(err, ErrStageRoomMapInvalid) {
		t.Fatalf("write over a torn bucket = %v, want ErrStageRoomMapInvalid", err)
	}
	if b, _ := os.ReadFile(path); string(b) != "{not json\n" {
		t.Fatalf("a refused write changed the bucket: %q", b)
	}
}
