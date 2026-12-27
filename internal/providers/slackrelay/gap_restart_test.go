package slackrelay

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// historyServer answers conversations.history for C1 with msgs, or 500 while
// *fail is set, and notes each fill's oldest.
func historyServer(t *testing.T, fail *bool, oldest *[]string, msgs []map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("channel") != "C1" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": []any{}})
			return
		}
		*oldest = append(*oldest, r.Form.Get("oldest"))
		if *fail {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": msgs})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// ledgerReader serves a provider's records back, as the kernel record would.
func ledgerReader(sinks ...*mockSink) RecordReader {
	return func(eventType string, _ time.Time, _ int) ([]map[string]interface{}, error) {
		var rows []map[string]interface{}
		for _, s := range sinks {
			s.mu.Lock()
			for _, r := range s.ledger {
				if r.eventType == eventType {
					rows = append(rows, r.data)
				}
			}
			s.mu.Unlock()
		}
		return rows, nil
	}
}

func failedFillThenLive(t *testing.T, root, base string) *mockSink {
	t.Helper()
	p, s := providerAt(t, root, base)
	p.handleFrame(context.Background(), eventFrame(t, "E1", msg("10", "hi")))
	from := p.beginGapFill()
	p.handleFrame(context.Background(), eventFrame(t, "E2", msg("15", "live")))
	p.gapFill(context.Background(), from) // fails
	p.replay.flush()
	return s
}

// The gap left by a failed fill survives a restart: the next process fills
// from the old cursor, whether it has state.json or only the record.
func TestFailedFillGapSurvivesRestart(t *testing.T) {
	for _, keepFile := range []bool{true, false} {
		name := map[bool]string{true: "with state file", false: "record only"}[keepFile]
		t.Run(name, func(t *testing.T) {
			fail := true
			var oldest []string
			srv := historyServer(t, &fail, &oldest, []map[string]any{
				{"type": "message", "user": "U2", "ts": "15", "text": "live"},
				{"type": "message", "user": "U2", "ts": "11", "text": "missed"},
			})
			root := t.TempDir()
			s1 := failedFillThenLive(t, root, srv.URL)
			if !keepFile {
				if err := os.Remove(filepath.Join(root, ".cog", "run", "slack-relay", "state.json")); err != nil {
					t.Fatal(err)
				}
			}

			fail = false
			p2, s2 := providerAt(t, root, srv.URL)
			p2.SetRecordReader(ledgerReader(s1))
			p2.seedReplay()
			if got := p2.replay.Cursors["C1"]; got != "10" {
				t.Fatalf("cursor after restart %q, want 10", got)
			}
			p2.gapFill(context.Background(), p2.beginGapFill())
			if oldest[len(oldest)-1] != "10" {
				t.Fatalf("fill after restart started from %v", oldest)
			}
			var texts []string
			for _, r := range s2.ledger {
				if r.eventType == EventMessageReceived {
					texts = append(texts, r.data["text"].(string))
				}
			}
			if strings.Join(texts, ",") != "missed" {
				t.Fatalf("after restart recorded %v, want only the missed one", texts)
			}
			if got := p2.replay.Cursors["C1"]; got != "15" {
				t.Fatalf("cursor after the good fill %q, want 15", got)
			}
		})
	}
}

// Two fills of one channel at once (a quick reconnect): the cursor moves
// only once the last one ends, and not at all if that one failed.
func TestOverlappingFillsMoveCursorOnlyWhenAllDone(t *testing.T) {
	s := newReplayState("")
	s.Cursors["C1"] = "10"
	s.beginFill([]string{"C1"}, "")
	s.beginFill([]string{"C1"}, "")
	s.recorded("C1", "20")
	s.endFill("C1", true)
	if s.Cursors["C1"] != "10" {
		t.Fatalf("cursor moved with a fill still running: %q", s.Cursors["C1"])
	}
	s.endFill("C1", false)
	if s.Cursors["C1"] != "10" || !s.frozen["C1"] {
		t.Fatalf("cursor %q frozen %v after the last fill failed", s.Cursors["C1"], s.frozen["C1"])
	}
	s.beginFill([]string{"C1"}, "")
	s.endFill("C1", true)
	if s.Cursors["C1"] != "20" || s.frozen["C1"] {
		t.Fatalf("cursor %q frozen %v after a good fill", s.Cursors["C1"], s.frozen["C1"])
	}
}

func TestTruncatedFillIsRecorded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("channel") != "C1" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": []any{}})
			return
		}
		ts := "2" + strings.Repeat("0", 1) + "." + r.Form.Get("cursor") + "1"
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "has_more": true,
			"response_metadata": map[string]any{"next_cursor": r.Form.Get("cursor") + "1"},
			"messages":          []map[string]any{{"type": "message", "user": "U2", "ts": ts, "text": "m"}}})
	}))
	defer srv.Close()
	p, s := providerAt(t, t.TempDir(), srv.URL)
	p.handleFrame(context.Background(), eventFrame(t, "E1", msg("10", "hi")))
	p.gapFill(context.Background(), p.beginGapFill())
	for _, r := range s.ledger {
		if r.eventType == EventListenerState && r.data["channel"] == "C1" {
			if r.data["state"] != fillDone || r.data["truncated"] != true {
				t.Fatalf("outcome %+v", r.data)
			}
			return
		}
	}
	t.Fatalf("no fill outcome recorded: %v", s.types())
}

// A fill that ends early, here for want of a token, still counts its
// channels down, so a later good fill can move the cursor.
func TestFillWithoutTokenDoesNotPinCursor(t *testing.T) {
	fail := false
	var oldest []string
	srv := historyServer(t, &fail, &oldest, []map[string]any{
		{"type": "message", "user": "U2", "ts": "15", "text": "live"},
		{"type": "message", "user": "U2", "ts": "11", "text": "missed"},
	})
	p, _ := providerAt(t, t.TempDir(), srv.URL)
	p.handleFrame(context.Background(), eventFrame(t, "E1", msg("10", "hi")))
	setBot := func(v string) {
		p.sec.mu.Lock()
		p.sec.botToken = v
		p.sec.mu.Unlock()
	}
	setBot("")
	p.gapFill(context.Background(), p.beginGapFill())
	p.replay.mu.Lock()
	running, frozen, cur := p.replay.running["C1"], p.replay.frozen["C1"], p.replay.Cursors["C1"]
	p.replay.mu.Unlock()
	if running != 0 || !frozen || cur != "10" || len(oldest) != 0 {
		t.Fatalf("after no-token fill: running %d frozen %v cursor %q reads %v", running, frozen, cur, oldest)
	}
	setBot("fake-bot-token")
	p.gapFill(context.Background(), p.beginGapFill())
	p.replay.mu.Lock()
	running, frozen, cur = p.replay.running["C1"], p.replay.frozen["C1"], p.replay.Cursors["C1"]
	p.replay.mu.Unlock()
	if running != 0 || frozen || cur != "15" {
		t.Fatalf("after good fill: running %d frozen %v cursor %q", running, frozen, cur)
	}
}

// A channel dropped from the config while its fill is planned is counted
// down too.
func TestFillCountsDownChannelsItDoesNotReach(t *testing.T) {
	p, _ := providerAt(t, t.TempDir(), "")
	p.replay.mu.Lock()
	p.replay.Cursors["C9"] = "5"
	p.replay.mu.Unlock()
	from := p.replay.beginFill([]string{"C9"}, "")
	p.gapFill(context.Background(), fillPlan{from: from, upto: ""})
	p.replay.mu.Lock()
	defer p.replay.mu.Unlock()
	if p.replay.running["C9"] != 0 || !p.replay.frozen["C9"] {
		t.Fatalf("running %d frozen %v", p.replay.running["C9"], p.replay.frozen["C9"])
	}
}
