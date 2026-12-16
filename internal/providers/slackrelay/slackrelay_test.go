package slackrelay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/myrgic/cogos/pkg/substrate/reconcile"
)

type recorded struct {
	eventType string
	data      map[string]interface{}
}

type mockSink struct {
	mu     sync.Mutex
	ledger []recorded
	bus    []recorded
	fail   bool
}

func (m *mockSink) EmitLedgerEvent(t string, d map[string]interface{}) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail {
		return errors.New("ledger down")
	}
	m.ledger = append(m.ledger, recorded{t, d})
	return nil
}

func (m *mockSink) EmitBusEvent(_, t, _ string, d map[string]interface{}) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bus = append(m.bus, recorded{t, d})
	return nil
}

func (m *mockSink) types() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, len(m.ledger))
	for i, r := range m.ledger {
		out[i] = r.eventType
	}
	return out
}

const testConfig = `team_id: T1
bot_user_id: UBOT
channels:
  relay: C1
  beats: C2
posts_per_minute: 2
`

func newTestProvider(t *testing.T, apiBase string) (*Provider, *mockSink) {
	t.Helper()
	root := t.TempDir()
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

func TestLoadConfigAbsentIsSuspended(t *testing.T) {
	p := NewProvider()
	cfg, err := p.LoadConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.(*Config).Enabled {
		t.Fatal("absent config should not be enabled")
	}
	if h := p.Health(); h.Health != reconcile.HealthSuspended {
		t.Fatalf("health = %v", h.Health)
	}
}

func TestTokensAreUnsetAfterRead(t *testing.T) {
	p, _ := newTestProvider(t, "")
	p.sec.load()
	if _, ok := os.LookupEnv(BotTokenEnv); ok {
		t.Fatal("bot token still in the environment after load")
	}
	if p.sec.botToken != "fake-bot-token" {
		t.Fatal("bot token not kept")
	}
}

func TestPostRecordsBeforeSending(t *testing.T) {
	var sink *mockSink
	var sawSendingFirst bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat.postMessage") {
			t.Errorf("unexpected call %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer fake-bot-token" {
			t.Errorf("missing bot token")
		}
		types := sink.types()
		sawSendingFirst = len(types) == 1 && types[0] == EventMessageSending
		var m postMessage
		_ = json.NewDecoder(r.Body).Decode(&m)
		if m.Channel != "C1" || !strings.HasPrefix(m.Text, EnvelopeHeader) {
			t.Errorf("posted %+v", m)
		}
		_, _ = io.WriteString(w, `{"ok":true,"ts":"1.2"}`)
	}))
	defer srv.Close()
	p, s := newTestProvider(t, srv.URL)
	sink = s
	res, err := p.Post(context.Background(), PostRequest{Channel: "relay", Text: "hi", Envelope: &Envelope{Seat: "cog", Topic: "test"}})
	if err != nil {
		t.Fatal(err)
	}
	if !sawSendingFirst {
		t.Fatal("chat.postMessage was called before the sending record was written")
	}
	if res.TS != "1.2" || res.Channel != "C1" || !strings.HasPrefix(res.ID, "slk-") {
		t.Fatalf("result %+v", res)
	}
	if got := sink.types(); len(got) != 2 || got[1] != EventMessageSent {
		t.Fatalf("ledger = %v", got)
	}
	if sink.ledger[0].data["plane"] != "slack" {
		t.Fatal("plane not recorded")
	}
}

func TestPostNotSentWhenRecordFails(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer srv.Close()
	p, sink := newTestProvider(t, srv.URL)
	sink.fail = true
	if _, err := p.Post(context.Background(), PostRequest{Channel: "relay", Text: "hi"}); err == nil {
		t.Fatal("expected an error")
	}
	if called {
		t.Fatal("message was sent although the record write failed")
	}
}

func TestPostRejectsUndeclaredChannelAndRateLimits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true,"ts":"1"}`)
	}))
	defer srv.Close()
	p, _ := newTestProvider(t, srv.URL)
	if _, err := p.Post(context.Background(), PostRequest{Channel: "C999", Text: "x"}); err == nil {
		t.Fatal("undeclared channel accepted")
	}
	for i := 0; i < 2; i++ {
		if _, err := p.Post(context.Background(), PostRequest{Channel: "C2", Text: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.Post(context.Background(), PostRequest{Channel: "beats", Text: "x"}); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("third post in a minute: %v", err)
	}
}

func TestPostFailureIsRecorded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"ok":false,"error":"not_in_channel"}`)
	}))
	defer srv.Close()
	p, sink := newTestProvider(t, srv.URL)
	if _, err := p.Post(context.Background(), PostRequest{Channel: "relay", Text: "x"}); err == nil || !strings.Contains(err.Error(), "not_in_channel") {
		t.Fatalf("err = %v", err)
	}
	if got := sink.types(); len(got) != 2 || got[1] != EventMessageFailed {
		t.Fatalf("ledger = %v", got)
	}
}

func eventFrame(t *testing.T, eventID string, ev map[string]any) frame {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"event_id": eventID, "team_id": "T1", "event": ev})
	return frame{Type: "events_api", EnvelopeID: "env-" + eventID, Payload: payload}
}

func TestInboundMessageIsObservedWithProvenance(t *testing.T) {
	p, sink := newTestProvider(t, "")
	text := (&Envelope{Seat: "dot", Topic: "wake"}).Format("hello")
	if !p.handleFrame(context.Background(), eventFrame(t, "E1", map[string]any{"type": "message", "user": "U2", "channel": "C1", "ts": "3.4", "text": text})) {
		t.Fatal("recorded frame should be acked")
	}
	if len(sink.ledger) != 1 || sink.ledger[0].eventType != EventMessageReceived {
		t.Fatalf("ledger = %v", sink.types())
	}
	d := sink.ledger[0].data
	if d["plane"] != "slack" || d["sender"] != "U2" || d["channel_name"] != "relay" || d["verified"] != false {
		t.Fatalf("provenance %+v", d)
	}
	if env, ok := d["envelope"].(*Envelope); !ok || env.Seat != "dot" {
		t.Fatalf("envelope %+v", d["envelope"])
	}
	// A Slack retry of the same event is acked but not recorded twice.
	p.handleFrame(context.Background(), eventFrame(t, "E1", map[string]any{"type": "message", "user": "U2", "channel": "C1", "ts": "3.4", "text": text}))
	if len(sink.ledger) != 1 {
		t.Fatalf("retry recorded twice: %v", sink.types())
	}
}

func TestOwnBotPostIsVerifiedEcho(t *testing.T) {
	p, sink := newTestProvider(t, "")
	p.handleFrame(context.Background(), eventFrame(t, "E2", map[string]any{"type": "message", "user": "UBOT", "channel": "C2", "ts": "5", "text": "x"}))
	if d := sink.ledger[0].data; d["verified"] != true || d["echo"] != true {
		t.Fatalf("got %+v", d)
	}
}

func TestUndeclaredChannelIsIgnored(t *testing.T) {
	p, sink := newTestProvider(t, "")
	if !p.handleFrame(context.Background(), eventFrame(t, "E3", map[string]any{"type": "message", "user": "U2", "channel": "C9", "text": "x"})) {
		t.Fatal("ignored frame should still be acked")
	}
	if len(sink.ledger) != 0 {
		t.Fatal("undeclared channel recorded")
	}
}

func TestUnrecordedFrameIsNotAcked(t *testing.T) {
	p, sink := newTestProvider(t, "")
	sink.fail = true
	if p.handleFrame(context.Background(), eventFrame(t, "E4", map[string]any{"type": "message", "user": "U2", "channel": "C1", "text": "x"})) {
		t.Fatal("frame acked although it was not recorded")
	}
	sink.fail = false
	if !p.handleFrame(context.Background(), eventFrame(t, "E4", map[string]any{"type": "message", "user": "U2", "channel": "C1", "text": "x"})) {
		t.Fatal("retry after recovery should be recorded and acked")
	}
	if len(sink.ledger) != 1 {
		t.Fatalf("ledger = %v", sink.types())
	}
}

func TestBlockActionIsObservationWithoutAuthority(t *testing.T) {
	p, sink := newTestProvider(t, "")
	payload, _ := json.Marshal(map[string]any{
		"type": "block_actions", "trigger_id": "TR1",
		"user": map[string]string{"id": "U2"}, "channel": map[string]string{"id": "C1"},
		"actions": []map[string]string{{"action_id": "approve", "value": "ap-1"}},
	})
	p.handleFrame(context.Background(), frame{Type: "interactive", EnvelopeID: "e", Payload: payload})
	if len(sink.ledger) != 1 || sink.ledger[0].eventType != EventActionReceived {
		t.Fatalf("ledger = %v", sink.types())
	}
	if sink.ledger[0].data["authority"] != "none" {
		t.Fatal("a Slack button must carry no authority")
	}
}

// TestListenerAcksRecordedFrames runs the real Socket Mode loop against a
// local websocket server.
func TestListenerAcksRecordedFrames(t *testing.T) {
	acks := make(chan string, 1)
	var wsURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/apps.connections.open", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer xapp-test" {
			t.Errorf("app token not used")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "url": wsURL})
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"hello"}`))
		f := eventFrame(t, "E9", map[string]any{"type": "message", "user": "U2", "channel": "C1", "ts": "1", "text": "x"})
		b, _ := json.Marshal(f)
		_ = c.Write(ctx, websocket.MessageText, b)
		_, ack, err := c.Read(ctx)
		if err == nil {
			acks <- string(ack)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	wsURL = "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws"

	p, sink := newTestProvider(t, srv.URL)
	l := newListener(p.api, "xapp-test", p.handleFrame, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go l.run(ctx)
	select {
	case ack := <-acks:
		if !strings.Contains(ack, `"env-E9"`) {
			t.Fatalf("ack = %s", ack)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no ack")
	}
	if len(sink.ledger) != 1 {
		t.Fatalf("ledger = %v", sink.types())
	}
}
