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

	p2, s2 := providerAt(t, root, srv.URL)
	p2.gapFill(context.Background())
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

func TestGapFillSkipsChannelWithNoCursor(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer srv.Close()
	p, _ := providerAt(t, t.TempDir(), srv.URL)
	p.gapFill(context.Background())
	if called {
		t.Fatal("gap fill called history with no cursor to start from")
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
