// stage_room_map_attempts_test.go — the room map as an append-only state
// machine per import attempt (write, retire, replay, fail closed), the bucket's
// cross-process lock, and the resolver that reads it.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/myrgic/cogos/pkg/filelock"
)

const (
	testAttemptA = "a1a1a1a1"
	testAttemptB = "b2b2b2b2"
	testAttemptC = "c3c3c3c3"
)

func mapLines(t *testing.T, root string) []string {
	t.Helper()
	b, err := os.ReadFile(stageRoomMapBucketPath(root))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

func mapEventTypes(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	for _, l := range mapLines(t, root) {
		var env EventEnvelope
		if err := json.Unmarshal([]byte(l), &env); err != nil {
			t.Fatal(err)
		}
		out = append(out, strings.TrimPrefix(env.HashedPayload.Type, "stage.room_map."))
	}
	return out
}

// rawMapLine builds one bucket line the way the store would, for tests that
// forge a sequence.
func rawMapLine(t *testing.T, typ string, data map[string]interface{}) string {
	t.Helper()
	env := stageRoomMapEnvelope(typ, time.Now().UTC(), data)
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func rawWritten(t *testing.T, attempt string, entries map[string]interface{}) string {
	d := map[string]interface{}{"entries": entries, "count": len(entries), "written_by": "forged"}
	if attempt != "-" {
		d["attempt"] = attempt
	}
	return rawMapLine(t, StageRoomMapEventType, d)
}

func rawRetired(t *testing.T, attempt string) string {
	d := map[string]interface{}{}
	if attempt != "-" {
		d["attempt"] = attempt
	}
	return rawMapLine(t, StageRoomMapRetiredEventType, d)
}

func putMapBucket(t *testing.T, root string, lines ...string) {
	t.Helper()
	p := stageRoomMapBucketPath(root)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func reopenMap(t *testing.T, root string) *StageRoomMap {
	t.Helper()
	m, err := OpenStageRoomMap(root)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	return m
}

func requireEmptyMap(t *testing.T, what string, m *StageRoomMap) {
	t.Helper()
	if m.Written() || m.CurrentAttempt() != "" || m.Len() != 0 || len(m.PythonRoomIDs()) != 0 {
		t.Fatalf("%s: map is not empty (written %v attempt %q ids %v)", what, m.Written(), m.CurrentAttempt(), m.PythonRoomIDs())
	}
	if _, ok := m.Lookup("r-a"); ok {
		t.Fatalf("%s: lookup still resolves", what)
	}
}

// Write A is served; Retire A empties the Stage at once and after a reopen; B
// then writes its own map, live and after a reopen, and A cannot come back.
func TestStageRoomMap_AttemptLifecycle(t *testing.T) {
	root := t.TempDir()
	m := NewStageRoomMap(root)
	if err := m.Write(testAttemptA, map[string]string{"r-a": "k-a1", "r-both": "k-a2"}, "test"); err != nil {
		t.Fatal(err)
	}
	if !m.Written() || m.CurrentAttempt() != testAttemptA {
		t.Fatalf("after Write(A): written %v attempt %q", m.Written(), m.CurrentAttempt())
	}
	if k, ok := m.Lookup("r-a"); !ok || k != "k-a1" {
		t.Fatalf("A not served: %q %v", k, ok)
	}

	if err := m.Retire(testAttemptA); err != nil {
		t.Fatal(err)
	}
	requireEmptyMap(t, "after Retire(A), live", m)
	requireEmptyMap(t, "after Retire(A), reopened", reopenMap(t, root))

	if err := m.Write(testAttemptB, map[string]string{"r-b": "k-b1", "r-both": "k-b2"}, "test"); err != nil {
		t.Fatalf("B after A's retire: %v", err)
	}
	for _, mm := range []*StageRoomMap{m, reopenMap(t, root)} {
		if mm.CurrentAttempt() != testAttemptB || !slices.Equal(mm.PythonRoomIDs(), []string{"r-b", "r-both"}) {
			t.Fatalf("B's map: attempt %q ids %v", mm.CurrentAttempt(), mm.PythonRoomIDs())
		}
		if _, ok := mm.Lookup("r-a"); ok {
			t.Error("A's room still resolves under B's map")
		}
		if k, _ := mm.Lookup("r-both"); k != "k-b2" {
			t.Errorf("r-both -> %q, want B's k-b2", k)
		}
	}
	if got := mapEventTypes(t, root); !slices.Equal(got, []string{"written", "retired", "written"}) {
		t.Fatalf("bucket events = %v", got)
	}
}

// A second write while a map is current is refused with the already-written
// error whatever the attempt (a new one, the current one, a retired one), and
// the bucket does not grow.
func TestStageRoomMap_WriteWhileCurrentRefused(t *testing.T) {
	root := t.TempDir()
	m := NewStageRoomMap(root)
	if err := m.Write(testAttemptC, map[string]string{"r-c": "k-c"}, "t"); err != nil {
		t.Fatal(err)
	}
	if err := m.Retire(testAttemptC); err != nil {
		t.Fatal(err)
	}
	if err := m.Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t"); err != nil {
		t.Fatal(err)
	}
	before := len(mapLines(t, root))
	for _, at := range []string{testAttemptB, testAttemptA, testAttemptC} {
		for _, mm := range []*StageRoomMap{m, NewStageRoomMap(root)} {
			if err := mm.Write(at, map[string]string{"r-x": "k-x"}, "t"); !errors.Is(err, ErrStageRoomMapAlreadyWritten) {
				t.Errorf("Write(%s) while A is current = %v, want ErrStageRoomMapAlreadyWritten", at, err)
			}
		}
	}
	if n := len(mapLines(t, root)); n != before {
		t.Fatalf("refused writes grew the bucket: %d -> %d", before, n)
	}
	if m.CurrentAttempt() != testAttemptA {
		t.Fatalf("current attempt %q", m.CurrentAttempt())
	}
}

// A retired attempt never writes again, live, from a fresh instance, and after
// a reopen.
func TestStageRoomMap_RetiredAttemptCannotWrite(t *testing.T) {
	root := t.TempDir()
	m := NewStageRoomMap(root)
	if err := m.Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t"); err != nil {
		t.Fatal(err)
	}
	if err := m.Retire(testAttemptA); err != nil {
		t.Fatal(err)
	}
	for name, mm := range map[string]*StageRoomMap{"live": m, "fresh instance": NewStageRoomMap(root), "reopened": reopenMap(t, root)} {
		if err := mm.Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t"); !errors.Is(err, ErrStageRoomMapAttemptRetired) {
			t.Errorf("%s: Write(retired A) = %v, want ErrStageRoomMapAttemptRetired", name, err)
		}
		requireEmptyMap(t, name, mm)
	}
	if got := mapEventTypes(t, root); !slices.Equal(got, []string{"written", "retired"}) {
		t.Fatalf("bucket events = %v", got)
	}
}

// Retiring an attempt that never wrote marks it, so a write that arrives late
// is refused: a rollback before the map step still fences it.
func TestStageRoomMap_RetireOfNeverWrittenFences(t *testing.T) {
	root := t.TempDir()
	m := NewStageRoomMap(root)
	if err := m.Retire(testAttemptC); err != nil {
		t.Fatalf("Retire(never wrote): %v", err)
	}
	requireEmptyMap(t, "after fencing", m)
	for name, mm := range map[string]*StageRoomMap{"live": m, "fresh instance": NewStageRoomMap(root), "reopened": reopenMap(t, root)} {
		if err := mm.Write(testAttemptC, map[string]string{"r-c": "k-c"}, "t"); !errors.Is(err, ErrStageRoomMapAttemptRetired) {
			t.Errorf("%s: late Write(C) = %v, want ErrStageRoomMapAttemptRetired", name, err)
		}
	}
	// The fence is per attempt: another attempt writes.
	if err := m.Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t"); err != nil {
		t.Fatalf("another attempt after a fence: %v", err)
	}
	if got := mapEventTypes(t, root); !slices.Equal(got, []string{"retired", "written"}) {
		t.Fatalf("bucket events = %v", got)
	}
}

// With a map current, retiring any other attempt is refused with its own
// sentinel and changes nothing, including not fencing that attempt.
func TestStageRoomMap_RetireOfNonCurrentRefused(t *testing.T) {
	root := t.TempDir()
	m := NewStageRoomMap(root)
	if err := m.Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t"); err != nil {
		t.Fatal(err)
	}
	before := mapLines(t, root)
	for _, mm := range []*StageRoomMap{m, NewStageRoomMap(root)} {
		if err := mm.Retire(testAttemptB); !errors.Is(err, ErrStageRoomMapNotCurrent) {
			t.Fatalf("Retire(B) while A is current = %v, want ErrStageRoomMapNotCurrent", err)
		}
	}
	if !slices.Equal(mapLines(t, root), before) {
		t.Fatal("a refused retire changed the bucket")
	}
	if m.CurrentAttempt() != testAttemptA || !m.Written() {
		t.Fatal("a refused retire changed the state")
	}
	// B was not fenced: after A is retired B writes.
	if err := m.Retire(testAttemptA); err != nil {
		t.Fatal(err)
	}
	if err := m.Write(testAttemptB, map[string]string{"r-b": "k-b"}, "t"); err != nil {
		t.Fatalf("B was fenced by a refused retire: %v", err)
	}
}

// Retiring an attempt already retired appends nothing and returns nil, for a
// written one, a never-written one, and one retired earlier while another map
// is current.
func TestStageRoomMap_RetireIsIdempotent(t *testing.T) {
	root := t.TempDir()
	m := NewStageRoomMap(root)
	if err := m.Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := m.Retire(testAttemptA); err != nil {
			t.Fatalf("Retire(A) #%d: %v", i, err)
		}
	}
	if err := m.Retire(testAttemptC); err != nil {
		t.Fatal(err)
	}
	if err := m.Retire(testAttemptC); err != nil {
		t.Fatal(err)
	}
	if got := mapEventTypes(t, root); !slices.Equal(got, []string{"written", "retired", "retired"}) {
		t.Fatalf("bucket events = %v, want one retire per attempt", got)
	}
	// B current; the earlier retirements stay no-ops, from a fresh instance too.
	if err := m.Write(testAttemptB, map[string]string{"r-b": "k-b"}, "t"); err != nil {
		t.Fatal(err)
	}
	n := len(mapLines(t, root))
	for _, mm := range []*StageRoomMap{m, NewStageRoomMap(root)} {
		for _, at := range []string{testAttemptA, testAttemptC} {
			if err := mm.Retire(at); err != nil {
				t.Errorf("Retire(%s) with B current = %v, want nil", at, err)
			}
		}
	}
	if len(mapLines(t, root)) != n || m.CurrentAttempt() != testAttemptB {
		t.Fatal("an idempotent retire changed something")
	}
	if err := (*StageRoomMap)(nil).Retire(testAttemptA); !errors.Is(err, ErrStageRoomMapInvalid) {
		t.Errorf("nil map Retire = %v", err)
	}
	for _, bad := range []string{"", "xyz", "ABCDEF12", "abc", strings.Repeat("a", 65)} {
		if err := m.Retire(bad); !errors.Is(err, ErrStageRoomMapInvalid) {
			t.Errorf("Retire(%q) = %v, want ErrStageRoomMapInvalid", bad, err)
		}
		if err := m.Write(bad, map[string]string{"r": "k"}, "t"); !errors.Is(err, ErrStageRoomMapInvalid) {
			t.Errorf("Write(%q) = %v, want ErrStageRoomMapInvalid", bad, err)
		}
	}
}

// A failed append, on Write and on Retire, changes neither memory nor bucket,
// and the operation can be tried again.
func TestStageRoomMap_AppendFailureLeavesStateUnchanged(t *testing.T) {
	root := t.TempDir()
	m := NewStageRoomMap(root)
	good := m.appendEvent
	boom := errors.New("disk full")
	m.appendEvent = func(string, string, *EventEnvelope) error { return boom }

	if err := m.Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t"); !errors.Is(err, ErrStageRoomMapLedgerAppendFailed) {
		t.Fatalf("Write with a failing append = %v", err)
	}
	requireEmptyMap(t, "after a failed Write", m)
	if len(mapLines(t, root)) != 0 {
		t.Fatal("a failed Write left a line")
	}
	// A failed fence leaves the attempt unfenced.
	if err := m.Retire(testAttemptC); !errors.Is(err, ErrStageRoomMapLedgerAppendFailed) {
		t.Fatalf("Retire(never wrote) with a failing append = %v", err)
	}
	m.appendEvent = good
	if err := m.Write(testAttemptC, map[string]string{"r-c": "k-c"}, "t"); err != nil {
		t.Fatalf("C was fenced by a Retire whose append failed: %v", err)
	}
	if err := m.Retire(testAttemptC); err != nil {
		t.Fatal(err)
	}
	if err := m.Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t"); err != nil {
		t.Fatal(err)
	}

	// A failed retire of the current attempt keeps serving it.
	m.appendEvent = func(string, string, *EventEnvelope) error { return boom }
	n := len(mapLines(t, root))
	if err := m.Retire(testAttemptA); !errors.Is(err, ErrStageRoomMapLedgerAppendFailed) {
		t.Fatalf("Retire(current) with a failing append = %v", err)
	}
	if !m.Written() || m.CurrentAttempt() != testAttemptA {
		t.Fatal("a failed Retire emptied the map")
	}
	if k, ok := m.Lookup("r-a"); !ok || k != "k-a" {
		t.Fatalf("A no longer served after a failed Retire: %q %v", k, ok)
	}
	if len(mapLines(t, root)) != n || reopenMap(t, root).CurrentAttempt() != testAttemptA {
		t.Fatal("a failed Retire changed the bucket")
	}
	m.appendEvent = good
	if err := m.Retire(testAttemptA); err != nil {
		t.Fatal(err)
	}
	requireEmptyMap(t, "after the retried Retire", m)
}

// Every sequence the state machine could not have produced replays as an empty
// Stage with writes and retires refused, an error returned, the reason logged
// and the bucket left alone. Valid sequences are served.
func TestStageRoomMap_InvalidSequencesFailClosed(t *testing.T) {
	ent := func(kv ...string) map[string]interface{} {
		m := map[string]interface{}{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	valid := ent("r-a", "k-a")
	type tc struct {
		name   string
		lines  func(t *testing.T) []string
		reason string
	}
	cases := []tc{
		{"two unretired writes", func(t *testing.T) []string {
			return []string{rawWritten(t, testAttemptA, valid), rawWritten(t, testAttemptB, valid)}
		}, "second write while a map is current"},
		{"same attempt twice", func(t *testing.T) []string {
			return []string{rawWritten(t, testAttemptA, valid), rawWritten(t, testAttemptA, valid)}
		}, "second write while a map is current"},
		{"written event for a retired attempt", func(t *testing.T) []string {
			return []string{rawWritten(t, testAttemptA, valid), rawRetired(t, testAttemptA), rawWritten(t, testAttemptA, valid)}
		}, "retired or wrote before"},
		{"written event for a fenced attempt", func(t *testing.T) []string {
			return []string{rawRetired(t, testAttemptC), rawWritten(t, testAttemptC, valid)}
		}, "retired or wrote before"},
		{"retire of another attempt while a map is current", func(t *testing.T) []string {
			return []string{rawWritten(t, testAttemptA, valid), rawRetired(t, testAttemptB)}
		}, "not the current map's"},
		{"second retire of one attempt", func(t *testing.T) []string {
			return []string{rawWritten(t, testAttemptA, valid), rawRetired(t, testAttemptA), rawRetired(t, testAttemptA)}
		}, "second retire"},
		{"legacy written event with no attempt", func(t *testing.T) []string {
			return []string{rawWritten(t, "-", valid)}
		}, "missing or malformed attempt"},
		{"written event with a malformed attempt", func(t *testing.T) []string {
			return []string{rawWritten(t, "NOT-HEX", valid)}
		}, "missing or malformed attempt"},
		{"retired event with no attempt", func(t *testing.T) []string {
			return []string{rawRetired(t, "-")}
		}, "missing or malformed attempt"},
		{"retired event with a malformed attempt", func(t *testing.T) []string {
			return []string{rawRetired(t, "zz")}
		}, "missing or malformed attempt"},
		{"unknown event type", func(t *testing.T) []string {
			return []string{rawMapLine(t, "stage.room_map.edited", map[string]interface{}{"attempt": testAttemptA})}
		}, "unknown event type"},
		{"torn line", func(t *testing.T) []string {
			return []string{rawWritten(t, testAttemptA, valid), `{"hashed_payload":{"type":"stage.room_ma`}
		}, "unreadable line"},
		{"garbage line", func(t *testing.T) []string { return []string{"not json at all"} }, "unreadable line"},
		{"invalid map", func(t *testing.T) []string {
			return []string{rawWritten(t, testAttemptA, ent("r-a", "k", "r-b", "k"))}
		}, "invalid map"},
		{"non-string entry", func(t *testing.T) []string {
			return []string{rawWritten(t, testAttemptA, map[string]interface{}{"r-a": 7})}
		}, "non-string entry"},
		{"written after a good prefix, then garbage", func(t *testing.T) []string {
			return []string{rawWritten(t, testAttemptA, valid), rawRetired(t, testAttemptA), "}{"}
		}, "unreadable line"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			logs := captureSlog(t)
			root := t.TempDir()
			putMapBucket(t, root, c.lines(t)...)
			before, _ := os.ReadFile(stageRoomMapBucketPath(root))
			m, err := OpenStageRoomMap(root)
			if err == nil {
				t.Fatal("OpenStageRoomMap returned no error")
			}
			requireEmptyMap(t, "bad bucket", m)
			if !strings.Contains(logs.String(), c.reason) {
				t.Errorf("the reason %q was not logged: %s", c.reason, logs.String())
			}
			if err := m.Write(testAttemptB, map[string]string{"r-x": "k-x"}, "t"); !errors.Is(err, ErrStageRoomMapInvalid) {
				t.Errorf("Write on a bad bucket = %v, want ErrStageRoomMapInvalid", err)
			}
			if err := m.Retire(testAttemptB); !errors.Is(err, ErrStageRoomMapInvalid) {
				t.Errorf("Retire on a bad bucket = %v, want ErrStageRoomMapInvalid", err)
			}
			// Even a fresh instance (which replays again) is refused.
			if err := NewStageRoomMap(root).Write(testAttemptB, map[string]string{"r-x": "k-x"}, "t"); !errors.Is(err, ErrStageRoomMapInvalid) {
				t.Errorf("Write from a fresh instance on a bad bucket = %v, want ErrStageRoomMapInvalid", err)
			}
			if err := NewStageRoomMap(root).Retire(testAttemptB); !errors.Is(err, ErrStageRoomMapInvalid) {
				t.Errorf("Retire from a fresh instance on a bad bucket = %v, want ErrStageRoomMapInvalid", err)
			}
			if after, _ := os.ReadFile(stageRoomMapBucketPath(root)); string(after) != string(before) {
				t.Error("a refused call changed the bad bucket")
			}
		})
	}

	// What replay accepts, for contrast: the sequences the machine produces.
	for name, tcase := range map[string]struct {
		lines []string
		want  string
	}{
		"write":                  {[]string{rawWritten(t, testAttemptA, valid)}, testAttemptA},
		"write retire":           {[]string{rawWritten(t, testAttemptA, valid), rawRetired(t, testAttemptA)}, ""},
		"write retire write":     {[]string{rawWritten(t, testAttemptA, valid), rawRetired(t, testAttemptA), rawWritten(t, testAttemptB, valid)}, testAttemptB},
		"fence then write other": {[]string{rawRetired(t, testAttemptC), rawWritten(t, testAttemptA, valid)}, testAttemptA},
		"fence only":             {[]string{rawRetired(t, testAttemptC)}, ""},
		"retired old, B current": {[]string{rawWritten(t, testAttemptA, valid), rawRetired(t, testAttemptA), rawWritten(t, testAttemptB, valid), ""}, testAttemptB},
	} {
		root := t.TempDir()
		putMapBucket(t, root, tcase.lines...)
		m, err := OpenStageRoomMap(root)
		if err != nil || m.CurrentAttempt() != tcase.want {
			t.Errorf("%s: err %v attempt %q, want %q", name, err, m.CurrentAttempt(), tcase.want)
		}
	}
}

// 24 instances on one root, distinct attempts: one wins, the others are
// refused as already written, and the bucket replays as the winner's.
func TestStageRoomMap_ConcurrentWritersOneWins(t *testing.T) {
	root := t.TempDir()
	const n = 24
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m := NewStageRoomMap(root)
			<-start
			errs[i] = m.Write(fmt.Sprintf("%08x", 0xa0+i), map[string]string{fmt.Sprintf("r-%d", i): fmt.Sprintf("k-%d", i)}, "t")
		}()
	}
	close(start)
	wg.Wait()
	winner := -1
	for i, err := range errs {
		switch {
		case err == nil && winner < 0:
			winner = i
		case err == nil:
			t.Fatalf("two writers won: %d and %d", winner, i)
		case !errors.Is(err, ErrStageRoomMapAlreadyWritten):
			t.Errorf("writer %d: %v", i, err)
		}
	}
	if winner < 0 {
		t.Fatal("no writer won")
	}
	if got := len(mapLines(t, root)); got != 1 {
		t.Fatalf("bucket holds %d lines, want 1", got)
	}
	m := reopenMap(t, root)
	if m.CurrentAttempt() != fmt.Sprintf("%08x", 0xa0+winner) || m.Len() != 1 {
		t.Fatalf("replay: attempt %q len %d", m.CurrentAttempt(), m.Len())
	}
}

// Write and Retire racing on separate instances always leave a bucket that
// replays, and the outcomes are only the ones the state machine allows.
func TestStageRoomMap_ConcurrentWriteAndRetire(t *testing.T) {
	// Same attempt: Write(A) against Retire(A). Either the write lands and the
	// retire ends it, or the retire fences first and the write is refused.
	for round := 0; round < 40; round++ {
		root := t.TempDir()
		var werr, rerr error
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			werr = NewStageRoomMap(root).Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t")
		}()
		go func() { defer wg.Done(); <-start; rerr = NewStageRoomMap(root).Retire(testAttemptA) }()
		close(start)
		wg.Wait()
		if rerr != nil {
			t.Fatalf("round %d: Retire(A) = %v", round, rerr)
		}
		m, err := OpenStageRoomMap(root)
		if err != nil {
			t.Fatalf("round %d: bucket does not replay: %v", round, err)
		}
		requireEmptyMap(t, fmt.Sprintf("round %d", round), m)
		switch {
		case werr == nil:
			if got := mapEventTypes(t, root); !slices.Equal(got, []string{"written", "retired"}) {
				t.Fatalf("round %d: write won, events %v", round, got)
			}
		case errors.Is(werr, ErrStageRoomMapAttemptRetired):
			if got := mapEventTypes(t, root); !slices.Equal(got, []string{"retired"}) {
				t.Fatalf("round %d: retire first, events %v", round, got)
			}
		default:
			t.Fatalf("round %d: Write(A) = %v", round, werr)
		}
	}
	// A is current; B's write races A's retire.
	for round := 0; round < 40; round++ {
		root := t.TempDir()
		if err := NewStageRoomMap(root).Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t"); err != nil {
			t.Fatal(err)
		}
		var werr, rerr error
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			werr = NewStageRoomMap(root).Write(testAttemptB, map[string]string{"r-b": "k-b"}, "t")
		}()
		go func() { defer wg.Done(); <-start; rerr = NewStageRoomMap(root).Retire(testAttemptA) }()
		close(start)
		wg.Wait()
		if rerr != nil {
			t.Fatalf("round %d: Retire(A) = %v", round, rerr)
		}
		m, err := OpenStageRoomMap(root)
		if err != nil {
			t.Fatalf("round %d: bucket does not replay: %v", round, err)
		}
		switch {
		case werr == nil:
			if m.CurrentAttempt() != testAttemptB {
				t.Fatalf("round %d: B won but replay serves %q", round, m.CurrentAttempt())
			}
		case errors.Is(werr, ErrStageRoomMapAlreadyWritten):
			requireEmptyMap(t, fmt.Sprintf("round %d", round), m)
		default:
			t.Fatalf("round %d: Write(B) = %v", round, werr)
		}
	}
}

// The bucket's file lock is really taken by Write and Retire (a holder from
// outside this instance blocks them until it lets go), sits beside the events
// file, and disturbs neither replay nor the reserved-bucket guard.
func TestStageRoomMap_BucketFileLock(t *testing.T) {
	root := t.TempDir()
	old := stageRoomMapLockTimeout
	stageRoomMapLockTimeout = 300 * time.Millisecond
	t.Cleanup(func() { stageRoomMapLockTimeout = old })

	m := NewStageRoomMap(root)
	if err := m.Write(testAttemptA, map[string]string{"r-a": "k-a"}, "t"); err != nil {
		t.Fatal(err)
	}
	lockPath := stageRoomMapBucketPath(root) + ".lock"
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("no lock file beside the events file: %v", err)
	}
	if filepath.Dir(lockPath) != filepath.Dir(stageRoomMapBucketPath(root)) {
		t.Fatal("the lock file is not in the bucket directory")
	}

	// Another holder (another process, here another descriptor) blocks both.
	held, err := filelock.Acquire(lockPath, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	n := len(mapLines(t, root))
	if err := m.Retire(testAttemptA); !errors.Is(err, ErrStageRoomMapLedgerAppendFailed) {
		t.Errorf("Retire under a foreign lock = %v, want a refusal", err)
	}
	if err := NewStageRoomMap(root).Write(testAttemptB, map[string]string{"r-b": "k-b"}, "t"); !errors.Is(err, ErrStageRoomMapLedgerAppendFailed) {
		t.Errorf("Write under a foreign lock = %v, want a refusal", err)
	}
	if !m.Written() || len(mapLines(t, root)) != n {
		t.Error("a call that could not take the lock changed something")
	}
	// Reads are not blocked.
	if got := reopenMap(t, root); got.CurrentAttempt() != testAttemptA {
		t.Errorf("replay under a foreign lock: %q", got.CurrentAttempt())
	}
	if err := held.Release(); err != nil {
		t.Fatal(err)
	}
	if err := m.Retire(testAttemptA); err != nil {
		t.Fatalf("Retire after the lock was released: %v", err)
	}

	// The lock file is not a ledger line, and the guard still holds.
	if got := mapEventTypes(t, root); !slices.Equal(got, []string{"written", "retired"}) {
		t.Fatalf("events %v", got)
	}
	requireEmptyMap(t, "reopened with a lock file present", reopenMap(t, root))
	env := &EventEnvelope{HashedPayload: EventPayload{Type: StageRoomMapEventType, Timestamp: time.Now().Format(time.RFC3339),
		SessionID: StageRoomMapLedgerBucket, Data: map[string]interface{}{"attempt": testAttemptB}}}
	if err := AppendEvent(root, StageRoomMapLedgerBucket, env); !errors.Is(err, ErrLedgerBucketReserved) {
		t.Fatalf("AppendEvent into the reserved bucket = %v, want ErrLedgerBucketReserved", err)
	}
}

// ─── the resolver over the server's cached map ────────────────────────────

// Bindings resolve under A's map, refuse after Retire(A) through the server's
// cached instance with the same text as "no map yet" (at once, and after a
// reopen), and resolve to B's rooms under B's map.
func TestStageBackend_ResolverFollowsAttempts(t *testing.T) {
	root := t.TempDir()
	rooms := NewRoomBoardStore("")
	if err := rooms.ConfigureNodeKey(newRoomStoreFixture(t).certDir); err != nil {
		t.Fatal(err)
	}
	roomA, _, err := rooms.CreateRoom("a1b2c3", "attempt A room", RoomCaller{Actor: "chaz"})
	if err != nil {
		t.Fatal(err)
	}
	roomB, _, err := rooms.CreateRoom("att1-d4e5f6", "attempt B room", RoomCaller{Actor: "chaz"})
	if err != nil {
		t.Fatal(err)
	}
	tbl, err := NewConnectorBindingStore("", []byte("synthetic-binding-hmac-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tbl.Import(ConnectorBindingImport{IDHash: tbl.IDHash("CW-1A2B"), Room: "r-one", LastUsedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: makeConfig(t, root), roomBoard: rooms}
	// A claude-web seat on the key door (a room needs a door's attribution to be visible).
	seatCtx := withStageAttribution(context.Background(), StageAttribution{Legacy: true, By: stageClaudeWeb})
	res := &stageMappedBindings{bindings: func() *ConnectorBindingStore { return tbl }, roomMap: s.StageRoomMap(), rooms: rooms}
	resolve := func() (StageBinding, string) { return res.ResolveStageBinding(seatCtx, "CW-1A2B") }

	_, noMap := resolve()
	if !strings.Contains(noMap, "unknown binding") || !strings.Contains(noMap, "call attach_room first") {
		t.Fatalf("no map yet: %q", noMap)
	}

	if err := s.StageRoomMap().WriteWithAccess(testAttemptA, map[string]string{"r-one": roomA}, map[string]StageRoomAccess{"r-one": {}}, "test"); err != nil {
		t.Fatal(err)
	}
	if b, refusal := resolve(); refusal != "" || b.RoomID != roomA {
		t.Fatalf("under A: %+v %q, want room %s", b, refusal, roomA)
	}

	if err := s.StageRoomMap().Retire(testAttemptA); err != nil {
		t.Fatal(err)
	}
	if b, refusal := resolve(); refusal != noMap || b.RoomID != "" {
		t.Fatalf("after Retire(A): %+v %q, want exactly the no-map refusal %q", b, refusal, noMap)
	}
	// After a restart: a new Server replays the bucket and is still empty.
	s2 := &Server{cfg: makeConfig(t, root), roomBoard: rooms}
	res2 := &stageMappedBindings{bindings: func() *ConnectorBindingStore { return tbl }, roomMap: s2.StageRoomMap(), rooms: rooms}
	if _, refusal := res2.ResolveStageBinding(seatCtx, "CW-1A2B"); refusal != noMap {
		t.Fatalf("after a restart: %q, want %q", refusal, noMap)
	}

	if err := s.StageRoomMap().WriteWithAccess(testAttemptB, map[string]string{"r-one": roomB}, map[string]StageRoomAccess{"r-one": {}}, "test"); err != nil {
		t.Fatal(err)
	}
	if b, refusal := resolve(); refusal != "" || b.RoomID != roomB {
		t.Fatalf("under B: %+v %q, want room %s (not A's %s)", b, refusal, roomB, roomA)
	}
	s3 := &Server{cfg: makeConfig(t, root), roomBoard: rooms}
	res3 := &stageMappedBindings{bindings: func() *ConnectorBindingStore { return tbl }, roomMap: s3.StageRoomMap(), rooms: rooms}
	if b, refusal := res3.ResolveStageBinding(seatCtx, "CW-1A2B"); refusal != "" || b.RoomID != roomB {
		t.Fatalf("under B after a restart: %+v %q", b, refusal)
	}
}
