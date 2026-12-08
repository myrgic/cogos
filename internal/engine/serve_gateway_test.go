package engine

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// gatewayUpstream is a minimal Anthropic Messages and OpenAI Responses provider.
type gatewayUpstream struct {
	mu     sync.Mutex
	bodies map[string]string
	hdrs   map[string]http.Header
}

func (u *gatewayUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-opus-5-5"},{"id":"gpt-up"}]}`))
		return
	}
	b, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	u.bodies[r.URL.Path] = string(b)
	u.hdrs[r.URL.Path] = r.Header.Clone()
	u.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(event string, v map[string]any) {
		j, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, j)
	}
	switch r.URL.Path {
	case "/v1/messages":
		send("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_up", "model": "claude-opus-5-5", "usage": map[string]any{"input_tokens": 5, "output_tokens": 1}}})
		send("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "thinking", "thinking": "", "signature": ""}})
		send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "thinking_delta", "thinking": "hmm"}})
		send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "signature_delta", "signature": "sig-1"}})
		send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
		send("content_block_start", map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{"type": "text", "text": ""}})
		send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 1, "delta": map[string]any{"type": "text_delta", "text": "hi there"}})
		send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 1})
		send("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn"}, "usage": map[string]any{"output_tokens": 3}})
		send("message_stop", map[string]any{"type": "message_stop"})
	case "/v1/responses":
		send("response.created", map[string]any{"type": "response.created", "sequence_number": 0, "response": map[string]any{"id": "resp_up", "model": "gpt-up"}})
		send("response.output_item.added", map[string]any{"type": "response.output_item.added", "sequence_number": 1, "output_index": 0, "item": map[string]any{"type": "message", "id": "m1", "role": "assistant"}})
		send("response.content_part.added", map[string]any{"type": "response.content_part.added", "sequence_number": 2, "output_index": 0, "content_index": 0, "part": map[string]any{"type": "output_text", "text": ""}})
		send("response.output_text.delta", map[string]any{"type": "response.output_text.delta", "sequence_number": 3, "output_index": 0, "content_index": 0, "delta": "hello from responses"})
		send("response.content_part.done", map[string]any{"type": "response.content_part.done", "sequence_number": 4, "output_index": 0, "content_index": 0, "part": map[string]any{"type": "output_text", "text": "hello from responses"}})
		send("response.output_item.done", map[string]any{"type": "response.output_item.done", "sequence_number": 5, "output_index": 0, "item": map[string]any{"type": "message", "id": "m1"}})
		send("response.completed", map[string]any{"type": "response.completed", "sequence_number": 6, "response": map[string]any{"id": "resp_up", "status": "completed", "usage": map[string]any{"input_tokens": 4, "output_tokens": 3}}})
	default:
		http.NotFound(w, r)
	}
}

func newLosslessTestServer(t *testing.T, register func(upstream string) Provider) (*Server, *gatewayUpstream) {
	t.Helper()
	up := &gatewayUpstream{bodies: map[string]string{}, hdrs: map[string]http.Header{}}
	us := httptest.NewServer(up)
	t.Cleanup(us.Close)
	srv := newTestServer(t)
	p := register(us.URL)
	router := NewSimpleRouter(RoutingConfig{Default: p.Name()})
	router.RegisterProvider(p)
	srv.SetRouter(router)
	return srv, up
}

func anthropicGatewayProvider(t *testing.T) func(string) Provider {
	t.Setenv("COGOS_TEST_GATEWAY_KEY", "test-key")
	return func(u string) Provider {
		return NewAnthropicProvider("anth", ProviderConfig{Endpoint: u, Model: "claude-opus-5-5", APIKeyEnv: "COGOS_TEST_GATEWAY_KEY"})
	}
}

func TestMessagesLosslessOptIn(t *testing.T) {
	srv, up := newLosslessTestServer(t, anthropicGatewayProvider(t))
	body := `{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"temperature":0.3}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set(GatewayHeader, "lossless")
	w := httptest.NewRecorder()
	srv.handleAnthropicMessages(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if w.Header().Get(GatewayHeader) != "lossless" || w.Header().Get("X-Cogos-Receipt") == "" {
		t.Fatalf("headers: %v", w.Header())
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	content, _ := resp["content"].([]any)
	if len(content) != 2 || content[0].(map[string]any)["signature"] != "sig-1" || content[1].(map[string]any)["text"] != "hi there" {
		t.Fatalf("thinking or text lost: %s", w.Body.String())
	}
	if !strings.Contains(w.Header().Get("X-Cogos-Degraded"), "temperature") {
		t.Errorf("temperature not noted: %q", w.Header().Get("X-Cogos-Degraded"))
	}
	if up.hdrs["/v1/messages"].Get("x-api-key") != "test-key" {
		t.Error("provider key not sent upstream")
	}
	if strings.Contains(up.bodies["/v1/messages"], "Test") {
		t.Errorf("nucleus context injected on the lossless path: %s", up.bodies["/v1/messages"])
	}
	rs := srv.gatewayInstance().Store.Receipts("", "", 0)
	if len(rs) != 1 || rs[0].Route != "anth" || len(rs[0].Window) != 1 {
		t.Fatalf("receipts: %+v", rs)
	}
}

func TestMessagesWithoutOptInStaysLegacy(t *testing.T) {
	srv, _ := newLosslessTestServer(t, anthropicGatewayProvider(t))
	srv.cfg.GatewayLossless = false
	body := `{"model":"claude-opus-5-5","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	w := httptest.NewRecorder()
	srv.handleAnthropicMessages(w, req)
	if w.Header().Get(GatewayHeader) != "" || w.Header().Get("X-Cogos-Receipt") != "" {
		t.Fatalf("legacy request went through the gateway: %v", w.Header())
	}
}

func TestResponsesEndpoint(t *testing.T) {
	srv, up := newLosslessTestServer(t, func(u string) Provider {
		return NewOpenAICompatProvider("oai", ProviderConfig{Endpoint: u, Model: "gpt-up", Gateway: &GatewayProviderConfig{Wire: "openai-responses"}})
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-up","input":"hello"}`))
	w := httptest.NewRecorder()
	srv.handleResponses(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["object"] != "response" || resp["output_text"] != "hello from responses" {
		t.Fatalf("response: %s", w.Body.String())
	}
	sent := up.bodies["/v1/responses"]
	if !strings.Contains(sent, `"store":false`) || strings.Contains(sent, "prompt_cache_key") {
		t.Errorf("upstream body: %s", sent)
	}
	id, _ := resp["id"].(string)
	get := httptest.NewRequest(http.MethodGet, "/v1/responses/"+id, nil)
	get.SetPathValue("id", id)
	gw := httptest.NewRecorder()
	srv.handleGetResponse(gw, get)
	if gw.Code != http.StatusOK || !strings.Contains(gw.Body.String(), id) {
		t.Fatalf("GET stored response: %d %s", gw.Code, gw.Body.String())
	}
}

func TestResponsesNeedsAWireRoute(t *testing.T) {
	srv := newTestServer(t)
	router := NewSimpleRouter(RoutingConfig{Default: "stub"})
	router.RegisterProvider(NewStubProvider("stub", "x"))
	srv.SetRouter(router)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"anything","input":"hello"}`))
	w := httptest.NewRecorder()
	srv.handleResponses(w, req)
	if w.Code != http.StatusNotImplemented || !strings.Contains(w.Body.String(), "no_wire_route") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestResponsesRouteNeedsInferenceScope(t *testing.T) {
	for _, p := range []string{"/v1/responses", "/v1/responses/resp_x"} {
		r := httptest.NewRequest(http.MethodPost, p, nil)
		if got := requiredScopeForRequest(r); got != ScopeInference {
			t.Errorf("%s scope %q", p, got)
		}
	}
}
