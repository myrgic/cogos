package slackrelay

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPostRouteRefusesWithoutCallerResolver(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer srv.Close()
	p, sink := newTestProvider(t, srv.URL)
	rec := httptest.NewRecorder()
	p.PostHandler()(rec, httptest.NewRequest(http.MethodPost, PostRoute[len("POST "):], strings.NewReader(`{"channel":"relay","text":"x"}`)))
	if rec.Code != http.StatusServiceUnavailable || called || len(sink.types()) != 0 {
		t.Fatalf("status %d called %v ledger %v", rec.Code, called, sink.types())
	}
}

func TestInProcessPostIsAttributed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"ok":true,"ts":"1.2"}`)
	}))
	defer srv.Close()
	p, sink := newTestProvider(t, srv.URL)
	if _, err := p.Post(context.Background(), PostRequest{Channel: "relay", Text: "x"}); err != nil {
		t.Fatal(err)
	}
	c, _ := sink.ledger[0].data["caller"].(map[string]string)
	if c["kind"] != "in-process" {
		t.Fatalf("caller %v", sink.ledger[0].data["caller"])
	}
}

func TestPostRouteRefusesWithoutVerifiedGrant(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer srv.Close()
	p, sink := newTestProvider(t, srv.URL)
	p.SetCallerResolver(func(*http.Request) map[string]string { return nil })
	rec := httptest.NewRecorder()
	p.PostHandler()(rec, httptest.NewRequest(http.MethodPost, "/v1/relay/slack/post", strings.NewReader(`{"channel":"relay","text":"x"}`)))
	if rec.Code != http.StatusForbidden || called || len(sink.types()) != 0 {
		t.Fatalf("status %d called %v ledger %v", rec.Code, called, sink.types())
	}
}

func TestReactionWithoutEventIDIsDedupedByItsOwnKey(t *testing.T) {
	root := t.TempDir()
	ev := map[string]any{"type": "reaction_added", "user": "U2", "reaction": "eyes", "event_ts": "10.6",
		"item": map[string]any{"type": "message", "channel": "C1", "ts": "10.5"}}
	p1, s1 := providerAt(t, root, "")
	p1.handleFrame(context.Background(), eventFrame(t, "", ev))
	p1.handleFrame(context.Background(), eventFrame(t, "", ev))
	if len(s1.ledger) != 1 {
		t.Fatalf("same reaction twice: %v", s1.types())
	}
	p1.replay.flush()
	p2, s2 := providerAt(t, root, "")
	p2.handleFrame(context.Background(), eventFrame(t, "", ev))
	if len(s2.ledger) != 0 {
		t.Fatalf("after restart: %v", s2.types())
	}
}

// A record that could not be written is a server fault, not a bad request.
func TestPostRouteRecordFailureIs503(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true }))
	defer srv.Close()
	p, sink := newTestProvider(t, srv.URL)
	sink.fail = true
	p.SetCallerResolver(func(*http.Request) map[string]string { return map[string]string{"grant_id": "g1"} })
	rec := httptest.NewRecorder()
	p.PostHandler()(rec, httptest.NewRequest(http.MethodPost, "/v1/relay/slack/post", strings.NewReader(`{"channel":"relay","text":"x"}`)))
	if rec.Code != http.StatusServiceUnavailable || called {
		t.Fatalf("status %d called %v body %s", rec.Code, called, rec.Body.String())
	}
	if got := rec.Body.String(); !strings.Contains(got, ErrNotRecorded.Error()) || strings.Contains(got, "ledger down") {
		t.Fatalf("body carries more than the fixed message: %s", got)
	}
}
