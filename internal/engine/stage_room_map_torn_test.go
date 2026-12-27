// stage_room_map_torn_test.go — review of #794, follow-up 2: a torn final
// fragment in the stage-room-map bucket (an append cut short by a crash) no
// longer fails closed until hand repair. Replay ignores it without touching
// the file; the next Write or Retire that appends cuts it off first, under
// the bucket's file lock. Everything else unreadable still fails closed.
package engine

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

// tornMapFragment is the start of a retire event for an attempt nothing else
// in these tests uses, so it can be told from every whole line.
const tornMapFragment = `{"hashed_payload":{"type":"stage.room_map.retired","data":{"attempt":"dddd4444`

// putMapBucketRaw writes the bucket byte for byte.
func putMapBucketRaw(t *testing.T, root, content string) {
	t.Helper()
	putMapBucket(t, root) // creates the directory
	if err := os.WriteFile(stageRoomMapBucketPath(root), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readMapBucketRaw(t *testing.T, root string) string {
	t.Helper()
	b, err := os.ReadFile(stageRoomMapBucketPath(root))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// requireWholeMapBucket fails unless the bucket ends in a newline and every
// line of it is JSON.
func requireWholeMapBucket(t *testing.T, root string) {
	t.Helper()
	raw := readMapBucketRaw(t, root)
	if !strings.HasSuffix(raw, "\n") {
		t.Fatalf("the bucket does not end in a newline: %q", raw)
	}
	for i, l := range strings.Split(strings.TrimSuffix(raw, "\n"), "\n") {
		if !json.Valid([]byte(l)) {
			t.Fatalf("bucket line %d is not JSON: %q", i+1, l)
		}
	}
}

// A torn fragment after a good write: the map is served and usable, replay
// and refused calls leave the file alone, and the Retire that appends cuts
// the fragment off so the bucket replays cleanly ever after.
func TestStageRoomMap_TornFinalFragmentIsIgnoredThenCut(t *testing.T) {
	logs := captureSlog(t)
	root := t.TempDir()
	written := rawWritten(t, testAttemptA, map[string]interface{}{"r-a": "k-a"})
	torn := written + "\n" + tornMapFragment
	putMapBucketRaw(t, root, torn)

	m, err := OpenStageRoomMap(root)
	if err != nil {
		t.Fatalf("OpenStageRoomMap over a torn final fragment: %v", err)
	}
	if got, ok := m.Lookup("r-a"); !ok || got != "k-a" || m.CurrentAttempt() != testAttemptA {
		t.Fatalf("the map before the fragment is not served: attempt %q lookup %q %v", m.CurrentAttempt(), got, ok)
	}
	if !strings.Contains(logs.String(), "torn final fragment") {
		t.Errorf("the fragment was not logged: %s", logs.String())
	}
	if got := readMapBucketRaw(t, root); got != torn {
		t.Fatalf("replay changed the bucket: %q", got)
	}

	// Refused and no-op calls append nothing, so they cut nothing.
	if err := m.Write(testAttemptB, map[string]string{"r-b": "k-b"}, "t"); !errors.Is(err, ErrStageRoomMapAlreadyWritten) {
		t.Fatalf("Write while A is current = %v", err)
	}
	if err := m.Retire(testAttemptB); !errors.Is(err, ErrStageRoomMapNotCurrent) {
		t.Fatalf("Retire of a non-current attempt = %v", err)
	}
	if got := readMapBucketRaw(t, root); got != torn {
		t.Fatalf("a refused call changed the bucket: %q", got)
	}

	// The retire that appends cuts the fragment, then appends a whole line.
	if err := m.Retire(testAttemptA); err != nil {
		t.Fatalf("Retire over a torn final fragment: %v", err)
	}
	requireEmptyMap(t, "after the retire", m)
	requireWholeMapBucket(t, root)
	raw := readMapBucketRaw(t, root)
	if !strings.HasPrefix(raw, written+"\n") || strings.Contains(raw, tornMapFragment) {
		t.Fatalf("the bucket lost a whole line or kept the fragment: %q", raw)
	}
	if got := mapEventTypes(t, root); len(got) != 2 || got[0] != "written" || got[1] != "retired" {
		t.Fatalf("events %v, want written then retired", got)
	}
	requireEmptyMap(t, "reopened", reopenMap(t, root))

	// A retry writes and replays as usual.
	if err := m.Write(testAttemptB, map[string]string{"r-b": "k-b"}, "t"); err != nil {
		t.Fatalf("Write(B) after the cut: %v", err)
	}
	if got := reopenMap(t, root); got.CurrentAttempt() != testAttemptB {
		t.Fatalf("reopened attempt %q", got.CurrentAttempt())
	}
}

// A bucket that holds nothing but a fragment (the very first append was torn)
// is the empty state, and the first Write leaves exactly one whole line.
func TestStageRoomMap_TornOnlyBucketIsEmptyAndWritable(t *testing.T) {
	root := t.TempDir()
	putMapBucketRaw(t, root, tornMapFragment)
	m, err := OpenStageRoomMap(root)
	if err != nil {
		t.Fatalf("OpenStageRoomMap over a fragment-only bucket: %v", err)
	}
	requireEmptyMap(t, "fragment only", m)
	if err := m.Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t"); err != nil {
		t.Fatalf("Write over a fragment-only bucket: %v", err)
	}
	requireWholeMapBucket(t, root)
	if n := stageRoomMapBucketLines(t, root); n != 1 {
		t.Fatalf("the bucket holds %d lines, want 1", n)
	}
	if got := reopenMap(t, root); got.CurrentAttempt() != testAttemptA {
		t.Fatalf("reopened attempt %q", got.CurrentAttempt())
	}
}

// An instance that was opened on a clean bucket, and a fresh instance, both
// get past a fragment left behind their back by another process's crash.
func TestStageRoomMap_TornFragmentBehindARunningInstance(t *testing.T) {
	root := t.TempDir()
	m := NewStageRoomMap(root)
	if err := m.Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t"); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(stageRoomMapBucketPath(root), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(tornMapFragment); err != nil {
		t.Fatal(err)
	}
	f.Close()

	if err := m.Retire(testAttemptA); err != nil {
		t.Fatalf("Retire from the running instance: %v", err)
	}
	requireWholeMapBucket(t, root)
	if err := NewStageRoomMap(root).Write(testAttemptB, map[string]string{"r-b": "k-b"}, "t"); err != nil {
		t.Fatalf("Write from a fresh instance: %v", err)
	}
	requireWholeMapBucket(t, root)
	if got := reopenMap(t, root); got.CurrentAttempt() != testAttemptB {
		t.Fatalf("reopened attempt %q", got.CurrentAttempt())
	}
}

// If the cut fails, nothing is appended, the fragment stays and the state is
// as it was; once the cut works the same call goes through.
func TestStageRoomMap_TornCutFailureAppendsNothing(t *testing.T) {
	root := t.TempDir()
	written := rawWritten(t, testAttemptA, map[string]interface{}{"r-a": "k-a"})
	torn := written + "\n" + tornMapFragment
	putMapBucketRaw(t, root, torn)
	m := reopenMap(t, root)

	old := stageRoomMapCutTornTail
	t.Cleanup(func() { stageRoomMapCutTornTail = old })
	var gotPath string
	var gotLen int64
	stageRoomMapCutTornTail = func(path string, bodyLen int64) error {
		gotPath, gotLen = path, bodyLen
		return errors.New("disk says no")
	}
	if err := m.Retire(testAttemptA); !errors.Is(err, ErrStageRoomMapLedgerAppendFailed) {
		t.Fatalf("Retire with a failing cut = %v, want ErrStageRoomMapLedgerAppendFailed", err)
	}
	if gotPath != stageRoomMapBucketPath(root) || gotLen != int64(len(written)+1) {
		t.Fatalf("cut asked for %q at %d, want the bucket at %d", gotPath, gotLen, len(written)+1)
	}
	if got := readMapBucketRaw(t, root); got != torn {
		t.Fatalf("a failed cut changed the bucket: %q", got)
	}
	if got, ok := m.Lookup("r-a"); !ok || got != "k-a" {
		t.Fatal("a failed cut changed the served map")
	}

	stageRoomMapCutTornTail = old
	if err := m.Retire(testAttemptA); err != nil {
		t.Fatalf("Retire once the cut works: %v", err)
	}
	requireWholeMapBucket(t, root)
}

// What is still refused, and what an unterminated but whole final line does.
func TestStageRoomMap_OnlyATornFinalFragmentIsSpared(t *testing.T) {
	valid := map[string]interface{}{"r-a": "k-a"}
	written := rawWritten(t, testAttemptA, valid)

	for name, content := range map[string]string{
		"fragment that ends in a newline":            written + "\n" + tornMapFragment + "\n",
		"fragment in the middle, then a fragment":    tornMapFragment + "\n" + written + "\n" + tornMapFragment,
		"garbage line, then a fragment":              "not json at all\n" + tornMapFragment,
		"unterminated whole line of an unknown type": written + "\n" + rawMapLine(t, "stage.room_map.edited", map[string]interface{}{"attempt": testAttemptA}),
		"unterminated second write":                  written + "\n" + rawWritten(t, testAttemptB, valid),
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			putMapBucketRaw(t, root, content)
			m, err := OpenStageRoomMap(root)
			if err == nil {
				t.Fatal("OpenStageRoomMap returned no error")
			}
			requireEmptyMap(t, name, m)
			if err := m.Write(testAttemptC, map[string]string{"r-x": "k-x"}, "t"); !errors.Is(err, ErrStageRoomMapInvalid) {
				t.Errorf("Write = %v, want ErrStageRoomMapInvalid", err)
			}
			if err := NewStageRoomMap(root).Retire(testAttemptA); !errors.Is(err, ErrStageRoomMapInvalid) {
				t.Errorf("Retire from a fresh instance = %v, want ErrStageRoomMapInvalid", err)
			}
			if got := readMapBucketRaw(t, root); got != content {
				t.Errorf("a refused call changed the bucket: %q", got)
			}
		})
	}

	// A final line with no newline that is a whole, valid event is an event:
	// it is served, nothing is cut, and the next append leaves both lines whole.
	root := t.TempDir()
	retired := rawRetired(t, testAttemptA)
	putMapBucketRaw(t, root, written+"\n"+retired)
	m, err := OpenStageRoomMap(root)
	if err != nil {
		t.Fatalf("an unterminated whole final line: %v", err)
	}
	requireEmptyMap(t, "write then unterminated retire", m)
	if err := m.Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t"); !errors.Is(err, ErrStageRoomMapAttemptRetired) {
		t.Fatalf("Write under the attempt the unterminated line retired = %v", err)
	}
	cut := false
	old := stageRoomMapCutTornTail
	t.Cleanup(func() { stageRoomMapCutTornTail = old })
	stageRoomMapCutTornTail = func(path string, bodyLen int64) error { cut = true; return old(path, bodyLen) }
	if err := m.Write(testAttemptB, map[string]string{"r-b": "k-b"}, "t"); err != nil {
		t.Fatalf("Write(B) after an unterminated whole line: %v", err)
	}
	if cut {
		t.Fatal("a whole final line was cut")
	}
	requireWholeMapBucket(t, root)
	if raw := readMapBucketRaw(t, root); !strings.HasPrefix(raw, written+"\n"+retired+"\n") {
		t.Fatalf("the unterminated line was not kept whole: %q", raw)
	}
	if got := reopenMap(t, root); got.CurrentAttempt() != testAttemptB {
		t.Fatalf("reopened attempt %q", got.CurrentAttempt())
	}
}
