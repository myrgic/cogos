package engine

// ledger_long_line_test.go — GetLastEvent and the append path on ledger lines
// longer than bufio.Scanner's 64 KiB default. A Stage import room entry
// (~250 KiB) in the rooms bucket made the first append after every restart
// (empty lastEventCache) fail with "get last event: bufio.Scanner: token too
// long", so nothing was written.

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/myrgic/cogos/pkg/pathsafe"
)

// longLineForgetCache drops one session's cached last event, which is what a
// kernel restart does to every session.
func longLineForgetCache(sessionID string) {
	lastEventCache.mu.Lock()
	defer lastEventCache.mu.Unlock()
	delete(lastEventCache.bySession, sessionID)
}

func longLineEventsPath(root, sessionID string) string {
	return filepath.Join(root, ".cog", "ledger", pathsafe.SanitizeComponent(sessionID), "events.jsonl")
}

func longLineAppend(t *testing.T, root, sessionID, typ string, data map[string]interface{}) *EventEnvelope {
	t.Helper()
	env := &EventEnvelope{
		HashedPayload: EventPayload{Type: typ, Timestamp: nowISO(), SessionID: sessionID, Data: data},
		Metadata:      EventMetadata{Source: "test"},
	}
	if err := AppendEvent(root, sessionID, env); err != nil {
		t.Fatalf("AppendEvent %s: %v", typ, err)
	}
	return env
}

func longLineAppendRaw(t *testing.T, root, sessionID, raw string) {
	t.Helper()
	f, err := os.OpenFile(longLineEventsPath(root, sessionID), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	defer f.Close()
	if _, err := f.WriteString(raw); err != nil {
		t.Fatalf("write ledger: %v", err)
	}
}

// longLineReadAll parses every line of the ledger without a line-length cap.
func longLineReadAll(t *testing.T, root, sessionID string) []EventEnvelope {
	t.Helper()
	raw, err := os.ReadFile(longLineEventsPath(root, sessionID))
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	var out []EventEnvelope
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var env EventEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			t.Fatalf("unmarshal ledger line: %v", err)
		}
		out = append(out, env)
	}
	return out
}

const longLineBlobBytes = 5 << 20

func TestGetLastEvent_ReturnsFiveMiBFinalLine(t *testing.T) {
	root := t.TempDir()
	sid := "long-line-last-event"
	t.Cleanup(func() { longLineForgetCache(sid) })

	longLineAppend(t, root, sid, "test.small", map[string]interface{}{"n": 1})
	big := longLineAppend(t, root, sid, "test.big", map[string]interface{}{"blob": strings.Repeat("x", longLineBlobBytes)})
	if fi, err := os.Stat(longLineEventsPath(root, sid)); err != nil || fi.Size() <= longLineBlobBytes {
		t.Fatalf("ledger size = %v (err %v); want > %d", fi, err, longLineBlobBytes)
	}
	longLineForgetCache(sid)

	got, err := GetLastEvent(root, sid)
	if err != nil {
		t.Fatalf("GetLastEvent: %v", err)
	}
	if got == nil {
		t.Fatal("GetLastEvent = nil; want the 5 MiB event")
	}
	if got.Metadata.Hash != big.Metadata.Hash || got.Metadata.Seq != 2 {
		t.Errorf("GetLastEvent = seq %d hash %s; want seq 2 hash %s", got.Metadata.Seq, got.Metadata.Hash, big.Metadata.Hash)
	}
	if blob, _ := got.HashedPayload.Data["blob"].(string); len(blob) != longLineBlobBytes {
		t.Errorf("blob length = %d; want %d", len(blob), longLineBlobBytes)
	}
}

// The production failure: the first append after a restart, onto a ledger
// whose last line is longer than 64 KiB.
func TestAppendEvent_ColdCacheAfterFiveMiBLine(t *testing.T) {
	root := t.TempDir()
	sid := "long-line-cold-append"
	t.Cleanup(func() { longLineForgetCache(sid) })

	first := longLineAppend(t, root, sid, "test.small", map[string]interface{}{"n": 1})
	big := longLineAppend(t, root, sid, "test.big", map[string]interface{}{"blob": strings.Repeat("y", longLineBlobBytes)})
	longLineForgetCache(sid) // restart

	next := longLineAppend(t, root, sid, "test.after", map[string]interface{}{"n": 3})
	if next.Metadata.Seq != 3 {
		t.Errorf("seq after cold append = %d; want 3", next.Metadata.Seq)
	}
	if next.HashedPayload.PriorHash != big.Metadata.Hash {
		t.Errorf("prior_hash = %s; want the 5 MiB event's hash %s", next.HashedPayload.PriorHash, big.Metadata.Hash)
	}

	events := longLineReadAll(t, root, sid)
	if len(events) != 3 {
		t.Fatalf("ledger holds %d events; want 3", len(events))
	}
	want := []*EventEnvelope{first, big, next}
	for i, ev := range events {
		if ev.Metadata.Hash != want[i].Metadata.Hash || ev.Metadata.Seq != int64(i+1) {
			t.Errorf("event[%d] = seq %d hash %s; want seq %d hash %s", i, ev.Metadata.Seq, ev.Metadata.Hash, i+1, want[i].Metadata.Hash)
		}
		if i > 0 && ev.HashedPayload.PriorHash != events[i-1].Metadata.Hash {
			t.Errorf("event[%d].prior_hash = %s; want %s", i, ev.HashedPayload.PriorHash, events[i-1].Metadata.Hash)
		}
		canon, err := CanonicalizeEvent(&ev.HashedPayload)
		if err != nil {
			t.Fatalf("canonicalize event[%d]: %v", i, err)
		}
		if h, err := HashEvent(canon, GetHashAlgorithm(root)); err != nil || h != ev.Metadata.Hash {
			t.Errorf("event[%d] recomputed hash = %s (err %v); want %s", i, h, err, ev.Metadata.Hash)
		}
	}

	got, err := GetLastEvent(root, sid)
	if err != nil || got == nil || got.Metadata.Hash != next.Metadata.Hash {
		t.Errorf("GetLastEvent after cold append = %+v, %v; want hash %s", got, err, next.Metadata.Hash)
	}
}

func TestGetLastEvent_TornOrBlankTailFallsBackToPreviousEvent(t *testing.T) {
	cases := map[string]string{
		"short torn fragment":     `{"hashed_payload":{"type":"torn"`,
		"torn fragment over 64KB": `{"hashed_payload":{"type":"torn","data":{"blob":"` + strings.Repeat("z", 300<<10),
		"blank and CR lines":      "\n\r\n   \n\n",
		"newline then fragment":   "\n" + `{"metadata":{"seq":`,
	}
	for name, tail := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			sid := "long-line-torn"
			t.Cleanup(func() { longLineForgetCache(sid) })

			longLineAppend(t, root, sid, "test.small", map[string]interface{}{"n": 1})
			// The previous complete event spans several read chunks.
			prev := longLineAppend(t, root, sid, "test.prev", map[string]interface{}{"blob": strings.Repeat("p", 200<<10)})
			longLineAppendRaw(t, root, sid, tail)
			longLineForgetCache(sid)

			got, err := GetLastEvent(root, sid)
			if err != nil {
				t.Fatalf("GetLastEvent: %v", err)
			}
			if got == nil || got.Metadata.Hash != prev.Metadata.Hash {
				t.Fatalf("GetLastEvent = %v; want the previous complete event %s", got, prev.Metadata.Hash)
			}

			next := longLineAppend(t, root, sid, "test.after", nil)
			if next.Metadata.Seq != 3 || next.HashedPayload.PriorHash != prev.Metadata.Hash {
				t.Errorf("append after torn tail = seq %d prior %s; want seq 3 prior %s", next.Metadata.Seq, next.HashedPayload.PriorHash, prev.Metadata.Hash)
			}
		})
	}
}

// A complete final line with no trailing newline still counts, as it did
// for the forward scanner.
func TestGetLastEvent_FinalLineWithoutNewline(t *testing.T) {
	root := t.TempDir()
	sid := "long-line-no-newline"
	t.Cleanup(func() { longLineForgetCache(sid) })

	longLineAppend(t, root, sid, "test.small", nil)
	line, err := json.Marshal(EventEnvelope{
		HashedPayload: EventPayload{Type: "test.unterminated", SessionID: sid},
		Metadata:      EventMetadata{Hash: "unterminated-hash", Seq: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	longLineAppendRaw(t, root, sid, string(line))

	got, err := GetLastEvent(root, sid)
	if err != nil || got == nil || got.Metadata.Hash != "unterminated-hash" {
		t.Fatalf("GetLastEvent = %+v, %v; want the unterminated final line", got, err)
	}
}

func TestGetLastEvent_EmptyOrUnparseableFileIsNil(t *testing.T) {
	for name, content := range map[string]string{
		"empty":       "",
		"blank lines": "\n\n\r\n",
		"only junk":   "not json\n{\"hashed_payload\":\n",
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			sid := "long-line-empty"
			path := longLineEventsPath(root, sid)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			got, err := GetLastEvent(root, sid)
			if err != nil || got != nil {
				t.Fatalf("GetLastEvent = %+v, %v; want nil, nil", got, err)
			}
		})
	}
}

func TestGetLastEvent_MissingFileIsNotExist(t *testing.T) {
	got, err := GetLastEvent(t.TempDir(), "long-line-missing")
	if got != nil || !os.IsNotExist(err) {
		t.Fatalf("GetLastEvent = %+v, %v; want nil and a not-exist error", got, err)
	}
}
