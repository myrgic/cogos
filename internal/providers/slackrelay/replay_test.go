package slackrelay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// providerAt builds a provider on a fixed workspace root, so a test can
// stand up a second provider on the same root to play a kernel restart.
func providerAt(t *testing.T, root, apiBase string) (*Provider, *mockSink) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, ".cog", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath(root), []byte(testConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(BotTokenEnv, "fake-bot-token")
	t.Setenv(AppTokenEnv, "")
	p := NewProvider()
	if apiBase != "" {
		p.api.base = apiBase
	}
	if _, err := p.LoadConfig(root); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.replay.flush)
	sink := &mockSink{}
	p.SetEventSink(sink)
	return p, sink
}

func msg(ts, text string) map[string]any {
	return map[string]any{"type": "message", "user": "U2", "channel": "C1", "ts": ts, "text": text}
}

func TestRetryAfterRestartIsNotRecordedTwice(t *testing.T) {
	root := t.TempDir()
	p1, s1 := providerAt(t, root, "")
	p1.handleFrame(context.Background(), eventFrame(t, "E1", msg("10.000100", "hi")))
	if len(s1.ledger) != 1 {
		t.Fatalf("first record: %v", s1.types())
	}
	if s1.ledger[0].data["dedupe_key"] != "slack:C1:10.000100" || s1.ledger[0].data["via"] != "socket" {
		t.Fatalf("record %+v", s1.ledger[0].data)
	}

	p1.replay.flush()
	// Restart: a fresh provider on the same root, with an empty in-memory
	// event-id list, gets Slack's retry of the same message.
	p2, s2 := providerAt(t, root, "")
	f := eventFrame(t, "E1", msg("10.000100", "hi"))
	f.RetryAttempt = 1
	if !p2.handleFrame(context.Background(), f) {
		t.Fatal("a retry of a recorded message should be acked")
	}
	if len(s2.ledger) != 0 {
		t.Fatalf("retry after restart recorded again: %v", s2.types())
	}
	// A new message still records.
	p2.handleFrame(context.Background(), eventFrame(t, "E2", msg("11", "next")))
	if len(s2.ledger) != 1 {
		t.Fatalf("new message after restart: %v", s2.types())
	}
}

func TestGapFillRecordsMissedMessages(t *testing.T) {
	var gotForm string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/conversations.history") {
			http.Error(w, "unexpected", http.StatusNotFound)
			return
		}
		if got := r.Header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
			t.Errorf("content type %q", got)
		}
		_ = r.ParseForm()
		if r.Form.Get("channel") != "C1" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": []any{}})
			return
		}
		gotForm = r.Form.Encode()
		// Newest first, as Slack returns them; 10.0001 is already recorded.
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": []map[string]any{
			{"type": "message", "user": "U3", "ts": "12.5", "text": "second"},
			{"type": "message", "user": "U2", "ts": "11", "text": "first"},
			{"type": "message", "user": "U2", "ts": "10.000100", "text": "hi"},
		}})
	}))
	defer srv.Close()

	root := t.TempDir()
	p1, _ := providerAt(t, root, srv.URL)
	p1.handleFrame(context.Background(), eventFrame(t, "E1", msg("10.000100", "hi")))
	p1.replay.flush()

	p2, s2 := providerAt(t, root, srv.URL)
	p2.gapFill(context.Background(), p2.beginGapFill())
	if !strings.Contains(gotForm, "oldest=10.000100") || !strings.Contains(gotForm, "inclusive=false") {
		t.Fatalf("history asked for %q", gotForm)
	}
	var texts []string
	for _, r := range s2.ledger {
		if r.eventType == EventMessageReceived {
			if r.data["via"] != "history" {
				t.Fatalf("gap-fill record not marked: %+v", r.data)
			}
			texts = append(texts, r.data["text"].(string))
		}
	}
	if strings.Join(texts, ",") != "first,second" {
		t.Fatalf("gap fill recorded %v, want first,second in order", texts)
	}
	// The live event for a filled message, arriving late, is not recorded again.
	p2.handleFrame(context.Background(), eventFrame(t, "E9", map[string]any{"type": "message", "user": "U3", "channel": "C1", "ts": "12.5", "text": "second"}))
	count := 0
	for _, r := range s2.ledger {
		if r.eventType == EventMessageReceived {
			count++
		}
	}
	if count != 2 {
		t.Fatalf("late live event recorded again: %v", s2.types())
	}
}

// A channel with no cursor starts at the hello, less a margin, and is filled
// from there, so its downtime is covered from its first connect on. The
// outcome carries upto, which a rebuild uses when state.json is gone.
func TestFreshChannelStartsAtHello(t *testing.T) {
	var oldest []string
	fail := false
	srv := historyServer(t, &fail, &oldest, nil)
	root := t.TempDir()
	p, s := providerAt(t, root, srv.URL)
	now := time.Unix(1000, 0)
	p.now = func() time.Time { return now }
	p.gapFill(context.Background(), p.beginGapFill())
	if len(oldest) != 1 || oldest[0] != "940.000000" {
		t.Fatalf("fresh channel filled from %v, want 940.000000", oldest)
	}
	if got := p.replay.Cursors["C1"]; got != "940.000000" {
		t.Fatalf("cursor %q", got)
	}

	// Restart with no state file and no message on record: the cursor
	// comes back from the fill outcome's upto.
	p.replay.flush()
	_ = os.Remove(filepath.Join(root, ".cog", "run", "slack-relay", "state.json"))
	p2, _ := providerAt(t, root, srv.URL)
	p2.SetRecordReader(ledgerReader(s))
	p2.seedReplay()
	if got := p2.replay.Cursors["C1"]; got != "940.000000" {
		t.Fatalf("cursor after restart %q, want 940.000000", got)
	}
}

func TestEditRecordsNestedAuthor(t *testing.T) {
	p, sink := newTestProvider(t, "")
	p.handleFrame(context.Background(), eventFrame(t, "E5", map[string]any{
		"type": "message", "subtype": "message_changed", "channel": "C1", "ts": "20",
		"message": map[string]any{"user": "UBOT", "text": "edited", "ts": "19"},
	}))
	d := sink.ledger[0].data
	if d["sender"] != "UBOT" || d["verified"] != true || d["text"] != "edited" || d["message_ts"] != "19" || d["subtype"] != "message_changed" {
		t.Fatalf("edit record %+v", d)
	}
}

func TestReactionCarriesVerified(t *testing.T) {
	p, sink := newTestProvider(t, "")
	p.handleFrame(context.Background(), eventFrame(t, "E6", map[string]any{
		"type": "reaction_added", "user": "U2", "reaction": "eyes", "item": map[string]any{"channel": "C1", "ts": "3"},
	}))
	if d := sink.ledger[0].data; d["verified"] != false || d["reaction"] != "eyes" {
		t.Fatalf("reaction record %+v", d)
	}
}

func TestRateSlotReleasedWhenRecordFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1"})
	}))
	defer srv.Close()
	p, sink := newTestProvider(t, srv.URL)
	sink.fail = true
	for i := 0; i < 3; i++ {
		if _, err := p.Post(context.Background(), PostRequest{Channel: "relay", Text: "x"}); errors.Is(err, ErrRateLimited) {
			t.Fatal("failed records used up the rate limit")
		}
	}
	sink.fail = false
	if _, err := p.Post(context.Background(), PostRequest{Channel: "relay", Text: "x"}); err != nil {
		t.Fatalf("post after failures: %v", err)
	}
}

func TestPostRecordsVerifiedCaller(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1"})
	}))
	defer srv.Close()
	p, sink := newTestProvider(t, srv.URL)
	p.SetCallerResolver(func(*http.Request) map[string]string { return map[string]string{"grant_id": "g-1", "surface": "cog"} })
	body := strings.NewReader(`{"channel":"relay","text":"hello"}`)
	rec := httptest.NewRecorder()
	p.PostHandler()(rec, httptest.NewRequest(http.MethodPost, "/v1/relay/slack/post", body))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	caller, _ := sink.ledger[0].data["caller"].(map[string]string)
	if caller["grant_id"] != "g-1" {
		t.Fatalf("sending record lacks caller: %+v", sink.ledger[0].data)
	}
	// A caller field in the body is refused, not trusted.
	rec = httptest.NewRecorder()
	p.PostHandler()(rec, httptest.NewRequest(http.MethodPost, "/v1/relay/slack/post", strings.NewReader(`{"channel":"relay","text":"x","caller":{"grant_id":"forged"}}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("forged caller field status %d", rec.Code)
	}
}

func TestTSOrdering(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"10.5", "10.000100", true}, {"10.000100", "10.5", false}, {"11", "10.999999", true}, {"1", "", true}, {"", "", false}} {
		if got := tsAfter(c.a, c.b); got != c.want {
			t.Errorf("tsAfter(%q,%q) = %v", c.a, c.b, got)
		}
	}
}

func TestDialErrorHidesSocketURL(t *testing.T) {
	url := "wss://wss-primary.slack.com/link/?ticket=secret-ticket&app_id=A1"
	err := scrubDialErr(errors.New("failed to WebSocket dial: "+url+": 503"), url)
	if strings.Contains(err.Error(), "secret-ticket") || !strings.Contains(err.Error(), "<socket-url>") {
		t.Fatalf("dial error %q", err)
	}
}

func TestSecretsReadAndUnsetAtConstruction(t *testing.T) {
	t.Setenv(BotTokenEnv, " fake-bot-token ")
	t.Setenv(AppTokenEnv, "fake-app-token")
	p := NewProvider()
	if _, ok := os.LookupEnv(BotTokenEnv); ok {
		t.Fatal("bot token still in the environment after NewProvider")
	}
	if _, ok := os.LookupEnv(AppTokenEnv); ok {
		t.Fatal("app token still in the environment after NewProvider")
	}
	if p.sec.botToken != "fake-bot-token" || p.sec.appToken != "fake-app-token" {
		t.Fatal("tokens not kept by the provider")
	}
}

func TestReactionRetryAfterRestartIsNotRecordedTwice(t *testing.T) {
	root := t.TempDir()
	ev := map[string]any{"type": "reaction_added", "user": "U2", "reaction": "eyes", "item": map[string]any{"type": "message", "channel": "C1", "ts": "10.5"}}
	p1, s1 := providerAt(t, root, "")
	p1.handleFrame(context.Background(), eventFrame(t, "E7", ev))
	if len(s1.ledger) != 1 {
		t.Fatalf("first record: %v", s1.types())
	}
	p1.replay.flush()

	p2, s2 := providerAt(t, root, "")
	f := eventFrame(t, "E7", ev)
	f.RetryAttempt = 1
	if !p2.handleFrame(context.Background(), f) || len(s2.ledger) != 0 {
		t.Fatalf("reaction retry after restart: %v", s2.types())
	}
}

// A live message that lands while the gap fill runs must not move the
// cursor past the messages the fill has yet to record; if the fill then
// fails, the next connect starts from the old cursor again.
func TestLiveMessageDuringFailedFillKeepsCursor(t *testing.T) {
	fail := true
	var oldest []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.Form.Get("channel") != "C1" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": []any{}})
			return
		}
		oldest = append(oldest, r.Form.Get("oldest"))
		if fail {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "messages": []map[string]any{
			{"type": "message", "user": "U2", "ts": "15", "text": "live"},
			{"type": "message", "user": "U2", "ts": "11", "text": "missed"},
		}})
	}))
	defer srv.Close()

	p, s := providerAt(t, t.TempDir(), srv.URL)
	p.handleFrame(context.Background(), eventFrame(t, "E1", msg("10", "hi")))

	from := p.beginGapFill() // the hello: cursors freeze at 10
	p.handleFrame(context.Background(), eventFrame(t, "E2", msg("15", "live")))
	p.gapFill(context.Background(), from)
	if got := p.replay.Cursors["C1"]; got != "10" {
		t.Fatalf("cursor after failed fill %q, want 10", got)
	}

	fail = false
	p.gapFill(context.Background(), p.beginGapFill())
	if strings.Join(oldest, ",") != "10,10" {
		t.Fatalf("fills started from %v", oldest)
	}
	var texts []string
	for _, r := range s.ledger {
		if r.eventType == EventMessageReceived {
			texts = append(texts, r.data["text"].(string))
		}
	}
	if strings.Join(texts, ",") != "hi,live,missed" {
		t.Fatalf("recorded %v", texts)
	}
	if got := p.replay.Cursors["C1"]; got != "15" {
		t.Fatalf("cursor after good fill %q, want 15", got)
	}
}

func TestReplayWritesCoalesce(t *testing.T) {
	root := t.TempDir()
	p, _ := providerAt(t, root, "")
	for i := 0; i < 50; i++ {
		p.handleFrame(context.Background(), eventFrame(t, "E"+string(rune('a'+i%26))+string(rune('a'+i/26)), msg("2"+strings.Repeat("0", 0)+"."+string(rune('0'+i/10))+string(rune('0'+i%10)), "m")))
	}
	p.replay.flush()
	data, err := os.ReadFile(filepath.Join(root, ".cog", "run", "slack-relay", "state.json"))
	if err != nil || !strings.Contains(string(data), `"C1":"2.49"`) {
		t.Fatalf("state %s %v", data, err)
	}
}

// With state.json gone, the plane still knows what it recorded: the rebuild
// from the kernel record marks those messages and events seen and restores
// the cursor, so a replayed message is not recorded twice.
func TestReplayRebuildsFromRecordWithoutStateFile(t *testing.T) {
	root := t.TempDir()
	p, s := providerAt(t, root, "")
	p.SetRecordReader(func(eventType string, since time.Time, limit int) ([]map[string]interface{}, error) {
		if limit <= 0 || since.IsZero() {
			t.Errorf("read since %v limit %d", since, limit)
		}
		switch eventType {
		case EventMessageReceived:
			return []map[string]interface{}{
				{"channel": "C1", "ts": "10.000100", "event_id": "E1"},
				{"channel": "C1", "ts": "12", "event_id": "E2"},
			}, nil
		case EventReactionReceived:
			return []map[string]interface{}{{"channel": "C1", "item_ts": "10.000100", "event_id": "E3"}}, nil
		}
		return nil, nil
	})
	p.seedReplay()
	if got := p.replay.Cursors["C1"]; got != "12" {
		t.Fatalf("cursor %q, want 12", got)
	}
	p.handleFrame(context.Background(), eventFrame(t, "E9", msg("10.000100", "hi")))
	ev := map[string]any{"type": "reaction_added", "user": "U2", "reaction": "eyes", "item": map[string]any{"type": "message", "channel": "C1", "ts": "10.000100"}}
	p.handleFrame(context.Background(), eventFrame(t, "E3", ev))
	if len(s.ledger) != 0 {
		t.Fatalf("recorded again after rebuild: %v", s.types())
	}
}

func TestReplayRebuildFailureStillStarts(t *testing.T) {
	p, s := providerAt(t, t.TempDir(), "")
	p.SetRecordReader(func(string, time.Time, int) ([]map[string]interface{}, error) {
		return nil, errors.New("ledger unreadable")
	})
	p.seedReplay()
	if got := s.types(); len(got) != 1 || got[0] != EventListenerState || s.ledger[0].data["state"] != "replay-rebuild-failed" {
		t.Fatalf("failed rebuild not recorded: %v", got)
	}
	p.handleFrame(context.Background(), eventFrame(t, "E1", msg("10", "hi")))
	if len(s.ledger) != 2 {
		t.Fatalf("plane stopped recording after a failed rebuild: %v", s.types())
	}
	// Tried again later, and a success marks the state seeded.
	p.SetRecordReader(func(string, time.Time, int) ([]map[string]interface{}, error) { return nil, nil })
	p.seedReplay()
	if !p.replay.seeded {
		t.Fatal("rebuild not retried")
	}
}
