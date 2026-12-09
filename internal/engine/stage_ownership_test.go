package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func openTestOwnershipStore(t *testing.T, root string) *StageOwnershipStore {
	t.Helper()
	st, err := OpenStageOwnershipStore(root)
	if err != nil {
		t.Fatalf("OpenStageOwnershipStore: %v", err)
	}
	return st
}

func TestStageOwnership_DefaultOwnerIsPython(t *testing.T) {
	t.Parallel()
	st := openTestOwnershipStore(t, t.TempDir())
	for _, subject := range []string{"room:abc", "group:approvals"} {
		rec, err := st.Get(subject)
		if err != nil {
			t.Fatalf("Get(%s): %v", subject, err)
		}
		if rec.Owner != StageOwnerPython || rec.Fence != 0 || !rec.Default || rec.ChangedAt != nil {
			t.Errorf("Get(%s) = %+v; want the python default at fence 0", subject, rec)
		}
		if st.KernelMayWrite(subject) {
			t.Errorf("KernelMayWrite(%s) = true for a subject never written", subject)
		}
	}
	if got := st.List(); len(got) != 0 {
		t.Errorf("List() = %v; want empty", got)
	}
	var nilStore *StageOwnershipStore
	if nilStore.KernelMayWrite("room:abc") {
		t.Error("a nil store must answer false")
	}
}

func TestStageOwnership_FlipIncrementsFence(t *testing.T) {
	t.Parallel()
	st := openTestOwnershipStore(t, t.TempDir())
	rec, err := st.Set("room:abc", StageOwnerKernel, 0, "test", "move the room")
	if err != nil {
		t.Fatalf("Set to kernel: %v", err)
	}
	if rec.Owner != StageOwnerKernel || rec.Fence != 1 || rec.ChangedBy != "test" || rec.Reason != "move the room" || rec.ChangedAt == nil || rec.Default {
		t.Fatalf("after flip = %+v", rec)
	}
	if !st.KernelMayWrite("room:abc") {
		t.Error("KernelMayWrite = false after the room flipped to the kernel")
	}
	if st.KernelMayWrite("room:other") {
		t.Error("a flip of one room must not reach another")
	}
	// Setting the owner it already has changes nothing.
	same, err := st.Set("room:abc", StageOwnerKernel, 1, "test", "again")
	if err != nil || same.Fence != 1 || same.Reason != "move the room" {
		t.Fatalf("same-owner set = %+v, %v; want unchanged fence 1", same, err)
	}
	back, err := st.Set("room:abc", StageOwnerPython, 1, "test", "roll back")
	if err != nil {
		t.Fatalf("Set back to python: %v", err)
	}
	if back.Owner != StageOwnerPython || back.Fence != 2 {
		t.Fatalf("after rollback = %+v; want python at fence 2", back)
	}
	if st.KernelMayWrite("room:abc") {
		t.Error("KernelMayWrite = true after the room went back to python")
	}
	if got := st.List(); len(got) != 1 || got[0].Subject != "room:abc" {
		t.Errorf("List() = %+v", got)
	}
}

func TestStageOwnership_StaleFenceRefused(t *testing.T) {
	t.Parallel()
	st := openTestOwnershipStore(t, t.TempDir())
	if _, err := st.Set("group:push", StageOwnerKernel, 0, "test", "flip"); err != nil {
		t.Fatalf("first flip: %v", err)
	}
	for _, fence := range []uint64{0, 2, 99} {
		_, err := st.Set("group:push", StageOwnerPython, fence, "test", "stale")
		if !errors.Is(err, ErrStageOwnershipConflict) {
			t.Errorf("Set with fence %d: err = %v; want a fence conflict", fence, err)
		}
	}
	rec, _ := st.Get("group:push")
	if rec.Owner != StageOwnerKernel || rec.Fence != 1 {
		t.Errorf("a refused flip changed the record: %+v", rec)
	}
}

func TestStageOwnership_BadSubjectRefused(t *testing.T) {
	t.Parallel()
	st := openTestOwnershipStore(t, t.TempDir())
	bad := []string{
		"", "room", "room:", "group:", "rooms:abc", "user:abc", "abc",
		"room:../x", "room:.hidden", "room:a b", "room:a/b", "group:Approvals",
		"group:1push", "group:a.b", "ROOM:abc", "room:" + strings.Repeat("a", 129),
	}
	for _, subject := range bad {
		if ValidStageOwnershipSubject(subject) {
			t.Errorf("ValidStageOwnershipSubject(%q) = true", subject)
		}
		if _, err := st.Get(subject); !errors.Is(err, ErrStageOwnershipInvalid) {
			t.Errorf("Get(%q): err = %v; want invalid", subject, err)
		}
		if _, err := st.Set(subject, StageOwnerKernel, 0, "test", "x"); !errors.Is(err, ErrStageOwnershipInvalid) {
			t.Errorf("Set(%q): err = %v; want invalid", subject, err)
		}
		if st.KernelMayWrite(subject) {
			t.Errorf("KernelMayWrite(%q) = true", subject)
		}
	}
	for _, subject := range []string{"room:abc", "room:A_b-c.d", "room:" + strings.Repeat("f", 64), "group:approvals", "group:boards"} {
		if !ValidStageOwnershipSubject(subject) {
			t.Errorf("ValidStageOwnershipSubject(%q) = false", subject)
		}
	}
	// A good subject with a bad owner, reason or caller is refused too.
	for _, c := range []struct{ owner, by, reason string }{
		{"both", "test", "x"}, {"", "test", "x"}, {"Kernel", "test", "x"},
		{StageOwnerKernel, "test", ""}, {StageOwnerKernel, "test", "   "},
		{StageOwnerKernel, "", "x"}, {StageOwnerKernel, "test", strings.Repeat("r", 501)},
	} {
		if _, err := st.Set("room:abc", c.owner, 0, c.by, c.reason); !errors.Is(err, ErrStageOwnershipInvalid) {
			t.Errorf("Set(owner=%q by=%q reason len %d): err = %v; want invalid", c.owner, c.by, len(c.reason), err)
		}
	}
	if len(st.List()) != 0 {
		t.Error("a refused write was recorded")
	}
}

func TestStageOwnership_PersistsAcrossReopen(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	st := openTestOwnershipStore(t, root)
	mustSet := func(subject, owner string, fence uint64) {
		t.Helper()
		if _, err := st.Set(subject, owner, fence, "test", "persist "+subject); err != nil {
			t.Fatalf("Set(%s, %s, %d): %v", subject, owner, fence, err)
		}
	}
	mustSet("room:abc", StageOwnerKernel, 0)
	mustSet("room:abc", StageOwnerPython, 1)
	mustSet("room:abc", StageOwnerKernel, 2)
	mustSet("group:approvals", StageOwnerKernel, 0)

	if _, err := os.Stat(filepath.Join(root, ".cog", "ledger", StageOwnershipLedgerBucket, "events.jsonl")); err != nil {
		t.Fatalf("the ownership log is not under .cog/ledger: %v", err)
	}
	want := st.List()

	re := openTestOwnershipStore(t, root)
	got := re.List()
	if len(got) != len(want) {
		t.Fatalf("after reopen List() = %+v; want %+v", got, want)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Subject != w.Subject || g.Owner != w.Owner || g.Fence != w.Fence ||
			g.ChangedBy != w.ChangedBy || g.Reason != w.Reason || !g.ChangedAt.Equal(*w.ChangedAt) {
			t.Errorf("after reopen %+v; want %+v", g, w)
		}
	}
	if !re.KernelMayWrite("room:abc") || !re.KernelMayWrite("group:approvals") {
		t.Error("the reopened store lost a kernel-owned subject")
	}
	// The reopened store continues the fence sequence.
	if _, err := re.Set("room:abc", StageOwnerPython, 2, "test", "stale"); !errors.Is(err, ErrStageOwnershipConflict) {
		t.Errorf("stale fence after reopen: err = %v", err)
	}
	if rec, err := re.Set("room:abc", StageOwnerPython, 3, "test", "after reopen"); err != nil || rec.Fence != 4 {
		t.Errorf("flip after reopen = %+v, %v; want fence 4", rec, err)
	}
}

func TestStageOwnership_CorruptLogFailsClosed(t *testing.T) {
	t.Parallel()
	cases := map[string]func(good string) string{
		"unparseable line": func(good string) string { return good + "{not json\n" },
		"torn last line":   func(good string) string { return good + good[:len(good)/2] },
		"fence gap": func(good string) string {
			return good + strings.Replace(firstOwnershipLogLine(good), `"fence":1`, `"fence":3`, 1) + "\n"
		},
		"repeated fence": func(good string) string { return good + firstOwnershipLogLine(good) + "\n" },
		"bad owner":      func(good string) string { return strings.Replace(good, `"owner":"kernel"`, `"owner":"both"`, 1) },
		"bad subject": func(good string) string {
			return strings.Replace(good, `"subject":"room:abc"`, `"subject":"room:../x"`, 1)
		},
		"foreign event type": func(good string) string {
			return strings.Replace(good, StageOwnershipEventType, "stage.ownership.other", 1)
		},
		"missing changed_at":  func(good string) string { return strings.Replace(good, `"changed_at"`, `"changed_atx"`, 1) },
		"non-integral fence":  func(good string) string { return strings.Replace(good, `"fence":1`, `"fence":1.5`, 1) },
		"line of plain words": func(good string) string { return "corrupted\n" + good },
	}
	for name, corrupt := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			st := openTestOwnershipStore(t, root)
			if _, err := st.Set("room:abc", StageOwnerKernel, 0, "test", "flip"); err != nil {
				t.Fatalf("Set: %v", err)
			}
			path := stageOwnershipLogPath(root)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read log: %v", err)
			}
			if err := os.WriteFile(path, []byte(corrupt(string(raw))), 0o644); err != nil {
				t.Fatalf("write log: %v", err)
			}
			re, err := OpenStageOwnershipStore(root)
			if err == nil {
				t.Fatalf("OpenStageOwnershipStore accepted a corrupt log (%s)", name)
			}
			t.Logf("refused: %v", err)
			if re != nil {
				t.Fatal("a store was returned alongside the replay error")
			}
			if re.KernelMayWrite("room:abc") {
				t.Error("the kernel may write with no store loaded")
			}
		})
	}
}

func firstOwnershipLogLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

func TestStageOwnership_ConcurrentFlipsOneWins(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	st := openTestOwnershipStore(t, root)
	const n = 32
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		wins      int
		conflicts int
	)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := st.Set("room:race", StageOwnerKernel, 0, "test", "race")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
			case errors.Is(err, ErrStageOwnershipConflict):
				conflicts++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if wins != 1 || conflicts != n-1 {
		t.Fatalf("wins = %d, conflicts = %d; want exactly one win", wins, conflicts)
	}
	rec, _ := st.Get("room:race")
	if rec.Fence != 1 || rec.Owner != StageOwnerKernel {
		t.Errorf("record = %+v; want kernel at fence 1", rec)
	}
	raw, err := os.ReadFile(stageOwnershipLogPath(root))
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if lines := strings.Count(string(raw), "\n"); lines != 1 {
		t.Errorf("log holds %d lines; want exactly one change", lines)
	}
}

// The change is on disk and fsynced before memory moves; a failed append or
// fsync leaves memory alone and stops all writes (the kernel owns nothing).
func TestStageOwnership_WriteAheadAndFailClosed(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	st := openTestOwnershipStore(t, root)
	var calls []string
	realAppend, realSync := st.appendEvent, st.syncFile
	st.appendEvent = func(ws, bucket string, env *EventEnvelope) error {
		if _, ok := st.subjects["room:abc"]; ok {
			t.Error("memory changed before the append")
		}
		calls = append(calls, "append")
		return realAppend(ws, bucket, env)
	}
	st.syncFile = func(path string) error {
		if _, ok := st.subjects["room:abc"]; ok {
			t.Error("memory changed before the fsync")
		}
		raw, _ := os.ReadFile(path)
		if !strings.Contains(string(raw), `"subject":"room:abc"`) {
			t.Error("fsync ran before the change was appended")
		}
		calls = append(calls, "sync")
		return realSync(path)
	}
	if _, err := st.Set("room:abc", StageOwnerKernel, 0, "test", "flip"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if strings.Join(calls, ",") != "append,sync" {
		t.Fatalf("calls = %v; want append then sync", calls)
	}
	st.appendEvent = realAppend

	st.syncFile = func(string) error { return errors.New("disk gone") }
	if _, err := st.Set("room:abc", StageOwnerPython, 1, "test", "flip back"); !errors.Is(err, ErrStageOwnershipUnavailable) {
		t.Fatalf("Set with a failing fsync: err = %v; want unavailable", err)
	}
	if rec, _ := st.Get("room:abc"); rec.Owner != StageOwnerKernel || rec.Fence != 1 {
		t.Errorf("memory changed after a failed fsync: %+v", rec)
	}
	if !st.Broken() || st.KernelMayWrite("room:abc") {
		t.Error("after a failed fsync the store must be broken and the kernel must own nothing")
	}
	st.syncFile = realSync
	if _, err := st.Set("group:push", StageOwnerKernel, 0, "test", "x"); !errors.Is(err, ErrStageOwnershipUnavailable) {
		t.Errorf("Set on a broken store: err = %v; want unavailable", err)
	}

	st2 := openTestOwnershipStore(t, t.TempDir())
	st2.appendEvent = func(string, string, *EventEnvelope) error { return errors.New("append failed") }
	if _, err := st2.Set("room:abc", StageOwnerKernel, 0, "test", "flip"); !errors.Is(err, ErrStageOwnershipUnavailable) {
		t.Fatalf("Set with a failing append: err = %v; want unavailable", err)
	}
	if rec, _ := st2.Get("room:abc"); !rec.Default {
		t.Errorf("memory changed after a failed append: %+v", rec)
	}
}

// NewServer keeps booting on a corrupt log but loads no record: the routes
// answer 503 and the kernel may write nothing.
func TestStageOwnership_ServerFailsClosedOnCorruptLog(t *testing.T) {
	t.Parallel()
	root := makeWorkspace(t)
	path := stageOwnershipLogPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := makeConfig(t, root)
	srv := NewServer(cfg, makeNucleus("Test", "unit-tester"), NewProcess(cfg, makeNucleus("Test", "unit-tester")))
	if srv.stageOwnership != nil {
		t.Fatal("a store was loaded from a corrupt log")
	}
	if srv.StageKernelMayWrite("room:abc") {
		t.Error("the kernel may write with no record loaded")
	}
	rec := doOwnershipRequest(t, srv, "GET", "/v1/stage/ownership/room:abc", "", "")
	if rec.Code != 503 {
		t.Errorf("GET with no record loaded = %d; want 503", rec.Code)
	}
}
