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
