package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func openTestOwnershipStore(t *testing.T, root string) *StageOwnershipStore {
	t.Helper()
	st, err := OpenStageOwnershipStore(root)
	if err != nil {
		t.Fatalf("OpenStageOwnershipStore: %v", err)
	}
	return st
}

func mustListOwnership(t *testing.T, st *StageOwnershipStore) []StageOwnership {
	t.Helper()
	out, err := st.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	return out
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
	if got := mustListOwnership(t, st); len(got) != 0 {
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
	if got := mustListOwnership(t, st); len(got) != 1 || got[0].Subject != "room:abc" {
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
		"room:../x", "room:.hidden", "room:a b", "room:a/b", "group:Approvals", "room:ABC", "room:aBc",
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
	for _, subject := range []string{"room:abc", "room:a_b-c.d", "room:" + strings.Repeat("f", 64), "group:approvals", "group:boards"} {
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
	if len(mustListOwnership(t, st)) != 0 {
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
	want := mustListOwnership(t, st)

	re := openTestOwnershipStore(t, root)
	got := mustListOwnership(t, re)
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
		// A torn fragment that a newline closed (here followed by nothing,
		// in the middle case by a good line) is a malformed whole line.
		"terminated torn line": func(good string) string { return good + good[:len(good)/2] + "\n" },
		"torn line mid-file":   func(good string) string { return good + good[:len(good)/2] + "\n" + good },
		"unterminated line that parses but is wrong": func(good string) string {
			return good + strings.TrimSuffix(good, "\n")
		},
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
	if rec := st.subjects["room:abc"]; rec.Owner != StageOwnerKernel || rec.Fence != 1 {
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
	if _, ok := st2.subjects["room:abc"]; ok {
		t.Errorf("memory changed after a failed append: %+v", st2.subjects["room:abc"])
	}
	if _, err := st2.Get("room:abc"); !errors.Is(err, ErrStageOwnershipUnavailable) {
		t.Errorf("Get after a failed append: err = %v; want unavailable", err)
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

// After a failed fsync the change may be on disk, so the store answers no
// reads at all (not the stale in-memory owner), and a restart replays it.
func TestStageOwnership_FailedFsyncFailsReadsClosed(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	st := openTestOwnershipStore(t, root)
	if _, err := st.Set("room:abc", StageOwnerKernel, 0, "test", "flip"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	st.syncFile = func(string) error { return errors.New("disk gone") }
	rec, err := st.Set("room:abc", StageOwnerPython, 1, "test", "flip back")
	if !errors.Is(err, ErrStageOwnershipUnavailable) || !strings.Contains(err.Error(), "may have been recorded") {
		t.Fatalf("Set with a failing fsync: err = %v; want unavailable, saying the change may be recorded", err)
	}
	if rec != (StageOwnership{}) {
		t.Errorf("a failed Set returned a record: %+v", rec)
	}
	for _, subject := range []string{"room:abc", "group:push"} {
		if _, err := st.Get(subject); !errors.Is(err, ErrStageOwnershipUnavailable) {
			t.Errorf("Get(%s) on a broken store: err = %v; want unavailable", subject, err)
		}
		if st.KernelMayWrite(subject) {
			t.Errorf("KernelMayWrite(%s) = true on a broken store", subject)
		}
	}
	if got, err := st.List(); !errors.Is(err, ErrStageOwnershipUnavailable) || got != nil {
		t.Errorf("List on a broken store = %v, %v; want nil, unavailable", got, err)
	}
	// The line reached the file before the fsync failed: a restart replays it.
	re := openTestOwnershipStore(t, root)
	if got, err := re.Get("room:abc"); err != nil || got.Owner != StageOwnerPython || got.Fence != 2 {
		t.Errorf("after restart = %+v, %v; want python at fence 2", got, err)
	}
}

// Subscribers hear of a change only after its fsync, and never of one whose
// fsync failed.
func TestStageOwnership_PublishOnlyAfterFsync(t *testing.T) {
	t.Parallel()
	st := openTestOwnershipStore(t, t.TempDir())
	var calls []string
	realAppend, realSync := st.appendEvent, st.syncFile
	st.appendEvent = func(ws, bucket string, env *EventEnvelope) error {
		calls = append(calls, "append")
		return realAppend(ws, bucket, env)
	}
	st.syncFile = func(path string) error {
		calls = append(calls, "sync")
		return realSync(path)
	}
	var published []*EventEnvelope
	st.publish = func(env *EventEnvelope) {
		calls = append(calls, "publish")
		published = append(published, env)
	}
	if _, err := st.Set("room:pub", StageOwnerKernel, 0, "test", "flip"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if strings.Join(calls, ",") != "append,sync,publish" {
		t.Fatalf("calls = %v; want append, sync, publish", calls)
	}
	if len(published) != 1 || published[0].HashedPayload.Type != StageOwnershipEventType ||
		published[0].HashedPayload.Data["subject"] != "room:pub" || published[0].Metadata.Hash == "" {
		t.Fatalf("published = %+v", published)
	}
	calls = nil
	st.syncFile = func(string) error {
		calls = append(calls, "sync")
		return errors.New("disk gone")
	}
	if _, err := st.Set("room:pub", StageOwnerPython, 1, "test", "flip back"); !errors.Is(err, ErrStageOwnershipUnavailable) {
		t.Fatalf("Set with a failing fsync: err = %v", err)
	}
	if strings.Join(calls, ",") != "append,sync" || len(published) != 1 {
		t.Errorf("calls = %v, published %d; a change whose fsync failed was published", calls, len(published))
	}
}

// The production path end to end: a registered broker sees the change after
// a successful Set and nothing from the reserved-bucket append itself.
func TestStageOwnership_PublishReachesBroker(t *testing.T) {
	b := NewEventBroker(EventBrokerOptions{})
	RegisterBroker(b)
	t.Cleanup(func() { UnregisterBroker(b) })
	root := t.TempDir()
	// Other tests' brokers and events share the registry, so count only
	// this test's subject.
	subject := "room:broker-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	mine := func() int {
		n := 0
		for _, env := range b.RingReplay(EventFilter{EventTypePattern: StageOwnershipEventType}, time.Time{}) {
			if env.HashedPayload.Data["subject"] == subject {
				n++
			}
		}
		return n
	}
	env := &EventEnvelope{HashedPayload: EventPayload{
		Type: StageOwnershipEventType, Timestamp: nowISO(), SessionID: StageOwnershipLedgerBucket,
		Data: map[string]any{"subject": subject},
	}}
	if err := appendReservedLedgerEvent(t.TempDir(), StageOwnershipLedgerBucket, env); err != nil {
		t.Fatalf("appendReservedLedgerEvent: %v", err)
	}
	if n := mine(); n != 0 {
		t.Fatalf("the reserved-bucket append published %d events itself", n)
	}
	st := openTestOwnershipStore(t, root)
	if _, err := st.Set(subject, StageOwnerKernel, 0, "test", "flip"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if n := mine(); n != 1 {
		t.Errorf("broker saw %d events for the flip; want 1", n)
	}
}

// Nothing but the store writes the reserved bucket: AppendEvent refuses it,
// in any spelling that lands on the same directory.
func TestLedger_StageOwnershipBucketReserved(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, id := range []string{StageOwnershipLedgerBucket, "Stage-Ownership", "STAGE-OWNERSHIP"} {
		env := &EventEnvelope{HashedPayload: EventPayload{Type: "session.event", Timestamp: nowISO(), SessionID: id}}
		if err := AppendEvent(root, id, env); !errors.Is(err, ErrLedgerBucketReserved) {
			t.Errorf("AppendEvent(%q): err = %v; want reserved", id, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, ".cog", "ledger")); !os.IsNotExist(err) {
		t.Errorf("a refused append touched the ledger: %v", err)
	}
	// A neighbouring name is an ordinary session.
	env := &EventEnvelope{HashedPayload: EventPayload{Type: "session.event", Timestamp: nowISO(), SessionID: "stage-ownership-x"}}
	if err := AppendEvent(root, "stage-ownership-x", env); err != nil {
		t.Errorf("AppendEvent(stage-ownership-x): %v", err)
	}
}

// An unterminated final fragment that does not parse is a torn append: it is
// logged, cut off the file and ignored, and the next append and replay work.
func TestStageOwnership_TornFinalFragmentIgnored(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	st := openTestOwnershipStore(t, root)
	if _, err := st.Set("room:abc", StageOwnerKernel, 0, "test", "flip"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	path := stageOwnershipLogPath(root)
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	torn := string(good) + string(good[:len(good)/2])
	if err := os.WriteFile(path, []byte(torn), 0o644); err != nil {
		t.Fatal(err)
	}
	re, err := OpenStageOwnershipStore(root)
	if err != nil {
		t.Fatalf("OpenStageOwnershipStore refused a torn final fragment: %v", err)
	}
	if got, err := re.Get("room:abc"); err != nil || got.Owner != StageOwnerKernel || got.Fence != 1 {
		t.Fatalf("after replay = %+v, %v; want kernel at fence 1", got, err)
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(good) {
		t.Errorf("the torn fragment was not cut off the log:\n%q", after)
	}
	// The next change appends cleanly and the log still replays.
	if _, err := re.Set("room:abc", StageOwnerPython, 1, "test", "after torn tail"); err != nil {
		t.Fatalf("Set after a torn tail: %v", err)
	}
	again := openTestOwnershipStore(t, root)
	if got, _ := again.Get("room:abc"); got.Owner != StageOwnerPython || got.Fence != 2 {
		t.Errorf("after a second replay = %+v; want python at fence 2", got)
	}
	// A torn file with no newline at all holds no change.
	root2 := t.TempDir()
	path2 := stageOwnershipLogPath(root2)
	if err := os.MkdirAll(filepath.Dir(path2), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path2, good[:len(good)/3], 0o644); err != nil {
		t.Fatal(err)
	}
	only, err := OpenStageOwnershipStore(root2)
	if err != nil {
		t.Fatalf("OpenStageOwnershipStore on a lone torn fragment: %v", err)
	}
	if got := mustListOwnership(t, only); len(got) != 0 {
		t.Errorf("List() = %+v; want empty", got)
	}
}

// Replay takes a change only from the subject's current owner to the other.
func TestStageOwnership_ReplayRequiresOwnerTransition(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	st := openTestOwnershipStore(t, root)
	if _, err := st.Set("room:abc", StageOwnerKernel, 0, "test", "flip"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if _, err := st.Set("room:abc", StageOwnerPython, 1, "test", "back"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	path := stageOwnershipLogPath(root)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitAfter(string(raw), "\n")
	first, second := lines[0], lines[1]
	for name, log := range map[string]string{
		// fence 2 records kernel -> kernel.
		"same owner": first + strings.Replace(second, `"owner":"python"`, `"owner":"kernel"`, 1),
		// fence 1 claims to come from the kernel, but a new subject is python's.
		"mismatched previous_owner": strings.Replace(first, `"previous_owner":"python"`, `"previous_owner":"kernel"`, 1),
		"missing previous_owner":    strings.Replace(first, `"previous_owner"`, `"previous_ownerx"`, 1),
		// fence 1 python -> python.
		"no-op from default": strings.Replace(first, `"owner":"kernel"`, `"owner":"python"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			p := stageOwnershipLogPath(root)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(log), 0o644); err != nil {
				t.Fatal(err)
			}
			if re, err := OpenStageOwnershipStore(root); err == nil || re != nil {
				t.Fatalf("replay accepted a bad transition (%s)", name)
			} else {
				t.Logf("refused: %v", err)
			}
		})
	}
	// The real log still replays.
	if _, err := OpenStageOwnershipStore(root); err != nil {
		t.Fatalf("the untouched log no longer replays: %v", err)
	}
}

// Room ids are lowercase only, so one room cannot be two subjects.
func TestStageOwnership_RoomIDsLowercaseOnly(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	st := openTestOwnershipStore(t, root)
	if _, err := st.Set("room:abc", StageOwnerKernel, 0, "test", "flip"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	for _, subject := range []string{"room:ABC", "room:Abc"} {
		if _, err := st.Set(subject, StageOwnerPython, 0, "test", "alias"); !errors.Is(err, ErrStageOwnershipInvalid) {
			t.Errorf("Set(%s): err = %v; want invalid", subject, err)
		}
		if _, err := st.Get(subject); !errors.Is(err, ErrStageOwnershipInvalid) {
			t.Errorf("Get(%s): err = %v; want invalid", subject, err)
		}
		if st.KernelMayWrite(subject) {
			t.Errorf("KernelMayWrite(%s) = true", subject)
		}
	}
	if got := mustListOwnership(t, st); len(got) != 1 || got[0].Subject != "room:abc" {
		t.Errorf("List() = %+v; want only room:abc", got)
	}
	// A log line naming an uppercase room does not replay.
	raw, _ := os.ReadFile(stageOwnershipLogPath(root))
	if err := os.WriteFile(stageOwnershipLogPath(root), []byte(strings.Replace(string(raw), `"room:abc"`, `"room:ABC"`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStageOwnershipStore(root); err == nil {
		t.Error("replay accepted an uppercase room id")
	}
}
