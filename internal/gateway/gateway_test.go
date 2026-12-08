package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// ---- mock providers ----------------------------------------------------------------

// mockProviders serves scripted Anthropic Messages, Chat Completions and Responses
// streams. Turn one reasons, says a line and calls get_weather; turn two (once a tool
// result is present) answers. It records every request body.
type mockProviders struct {
	mu     sync.Mutex
	bodies map[string][]string // path -> bodies
	status int                 // non-zero: fail every call with this status
}

func (m *mockProviders) record(path string, b []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bodies[path] = append(m.bodies[path], string(b))
}

func (m *mockProviders) last(path string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.bodies[path]
	if len(l) == 0 {
		return ""
	}
	return l[len(l)-1]
}

func (m *mockProviders) count(path string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.bodies[path])
}

func sse(w io.Writer, event string, v any) {
	b, _ := json.Marshal(v)
	if event != "" {
		fmt.Fprintf(w, "event: %s\n", event)
	}
	fmt.Fprintf(w, "data: %s\n\n", b)
}

func (m *mockProviders) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	m.record(r.URL.Path, b)
	if m.status != 0 {
		w.WriteHeader(m.status)
		_, _ = w.Write([]byte(`{"error":{"message":"slow down","type":"rate_limit_error"}}`))
		return
	}
	var body map[string]any
	_ = json.Unmarshal(b, &body)
	w.Header().Set("Content-Type", "text/event-stream")
	s := string(b)
	switch r.URL.Path {
	case "/v1/messages":
		if r.Header.Get("anthropic-version") == "" || r.Header.Get("x-api-key") == "" {
			http.Error(w, `{"error":{"message":"missing headers"}}`, 400)
			return
		}
		model := str(body, "model")
		if strings.Contains(s, `"tool_result"`) {
			sse(w, "message_start", obj{"type": "message_start", "message": obj{"id": "msg_up2", "model": model, "usage": obj{"input_tokens": 30, "output_tokens": 1}}})
			sse(w, "content_block_start", obj{"type": "content_block_start", "index": 0, "content_block": obj{"type": "text", "text": ""}})
			sse(w, "content_block_delta", obj{"type": "content_block_delta", "index": 0, "delta": obj{"type": "text_delta", "text": "It is sunny "}})
			sse(w, "content_block_delta", obj{"type": "content_block_delta", "index": 0, "delta": obj{"type": "text_delta", "text": "in Paris."}})
			sse(w, "content_block_stop", obj{"type": "content_block_stop", "index": 0})
			sse(w, "message_delta", obj{"type": "message_delta", "delta": obj{"stop_reason": "end_turn"}, "usage": obj{"output_tokens": 6}})
			sse(w, "message_stop", obj{"type": "message_stop"})
			return
		}
		sse(w, "message_start", obj{"type": "message_start", "message": obj{"id": "msg_up1", "model": model, "usage": obj{"input_tokens": 20, "cache_read_input_tokens": 4, "output_tokens": 1}}})
		sse(w, "content_block_start", obj{"type": "content_block_start", "index": 0, "content_block": obj{"type": "thinking", "thinking": "", "signature": ""}})
		sse(w, "content_block_delta", obj{"type": "content_block_delta", "index": 0, "delta": obj{"type": "thinking_delta", "thinking": "Let me check."}})
		sse(w, "content_block_delta", obj{"type": "content_block_delta", "index": 0, "delta": obj{"type": "signature_delta", "signature": "sig-anth-1"}})
		sse(w, "content_block_stop", obj{"type": "content_block_stop", "index": 0})
		sse(w, "content_block_start", obj{"type": "content_block_start", "index": 1, "content_block": obj{"type": "text", "text": ""}})
		sse(w, "content_block_delta", obj{"type": "content_block_delta", "index": 1, "delta": obj{"type": "text_delta", "text": "Checking the weather."}})
		sse(w, "content_block_stop", obj{"type": "content_block_stop", "index": 1})
		sse(w, "content_block_start", obj{"type": "content_block_start", "index": 2, "content_block": obj{"type": "tool_use", "id": "toolu_1", "name": "get_weather", "input": obj{}}})
		sse(w, "content_block_delta", obj{"type": "content_block_delta", "index": 2, "delta": obj{"type": "input_json_delta", "partial_json": `{"city":`}})
		sse(w, "content_block_delta", obj{"type": "content_block_delta", "index": 2, "delta": obj{"type": "input_json_delta", "partial_json": `"Paris"}`}})
		sse(w, "content_block_stop", obj{"type": "content_block_stop", "index": 2})
		sse(w, "message_delta", obj{"type": "message_delta", "delta": obj{"stop_reason": "tool_use"}, "usage": obj{"output_tokens": 20}})
		sse(w, "message_stop", obj{"type": "message_stop"})
	case "/v1/chat/completions":
		chunk := func(delta obj, finish any) {
			sse(w, "", obj{"id": "chatcmpl-up", "object": "chat.completion.chunk", "model": str(body, "model"), "choices": []obj{{"index": 0, "delta": delta, "finish_reason": finish}}})
		}
		usage := func(in, out int) {
			sse(w, "", obj{"id": "chatcmpl-up", "object": "chat.completion.chunk", "choices": []obj{}, "usage": obj{"prompt_tokens": in, "completion_tokens": out, "prompt_tokens_details": obj{"cached_tokens": 0}}})
		}
		if strings.Contains(s, `"role":"tool"`) {
			chunk(obj{"role": "assistant", "content": ""}, nil)
			chunk(obj{"content": "It is sunny "}, nil)
			chunk(obj{"content": "in Paris."}, nil)
			chunk(obj{}, "stop")
			usage(30, 6)
		} else {
			chunk(obj{"role": "assistant", "content": ""}, nil)
			chunk(obj{"reasoning_content": "Let me check."}, nil)
			chunk(obj{"content": "Checking the weather."}, nil)
			chunk(obj{"tool_calls": []obj{{"index": 0, "id": "call_1", "type": "function", "function": obj{"name": "get_weather", "arguments": ""}}}}, nil)
			chunk(obj{"tool_calls": []obj{{"index": 0, "function": obj{"arguments": `{"city":`}}}}, nil)
			chunk(obj{"tool_calls": []obj{{"index": 0, "function": obj{"arguments": `"Paris"}`}}}}, nil)
			chunk(obj{}, "tool_calls")
			usage(20, 20)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	case "/v1/responses":
		seq := 0
		ev := func(typ string, f obj) {
			f["type"] = typ
			f["sequence_number"] = seq
			seq++
			sse(w, typ, f)
		}
		resp := obj{"id": "resp_up", "object": "response", "status": "in_progress", "model": str(body, "model"), "output": []any{}}
		ev("response.created", obj{"response": resp})
		if strings.Contains(s, `"function_call_output"`) {
			ev("response.output_item.added", obj{"output_index": 0, "item": obj{"type": "message", "id": "msg_r2", "role": "assistant", "status": "in_progress", "content": []any{}}})
			ev("response.content_part.added", obj{"item_id": "msg_r2", "output_index": 0, "content_index": 0, "part": obj{"type": "output_text", "text": ""}})
			ev("response.output_text.delta", obj{"item_id": "msg_r2", "output_index": 0, "content_index": 0, "delta": "It is sunny "})
			ev("response.output_text.delta", obj{"item_id": "msg_r2", "output_index": 0, "content_index": 0, "delta": "in Paris."})
			ev("response.output_text.done", obj{"item_id": "msg_r2", "output_index": 0, "content_index": 0, "text": "It is sunny in Paris."})
			ev("response.content_part.done", obj{"item_id": "msg_r2", "output_index": 0, "content_index": 0, "part": obj{"type": "output_text", "text": "It is sunny in Paris."}})
			ev("response.output_item.done", obj{"output_index": 0, "item": obj{"type": "message", "id": "msg_r2", "role": "assistant", "status": "completed", "content": []any{obj{"type": "output_text", "text": "It is sunny in Paris.", "annotations": []any{}}}}})
			resp["status"] = "completed"
			resp["usage"] = obj{"input_tokens": 30, "output_tokens": 6, "input_tokens_details": obj{"cached_tokens": 0}, "output_tokens_details": obj{"reasoning_tokens": 0}}
			ev("response.completed", obj{"response": resp})
			return
		}
		ev("response.output_item.added", obj{"output_index": 0, "item": obj{"type": "reasoning", "id": "rs_1", "summary": []any{}}})
		ev("response.reasoning_summary_part.added", obj{"item_id": "rs_1", "output_index": 0, "summary_index": 0, "part": obj{"type": "summary_text", "text": ""}})
		ev("response.reasoning_summary_text.delta", obj{"item_id": "rs_1", "output_index": 0, "summary_index": 0, "delta": "Let me check."})
		ev("response.output_item.done", obj{"output_index": 0, "item": obj{"type": "reasoning", "id": "rs_1", "summary": []any{obj{"type": "summary_text", "text": "Let me check."}}, "encrypted_content": "enc-resp-1"}})
		ev("response.output_item.added", obj{"output_index": 1, "item": obj{"type": "message", "id": "msg_r1", "role": "assistant", "status": "in_progress", "content": []any{}}})
		ev("response.content_part.added", obj{"item_id": "msg_r1", "output_index": 1, "content_index": 0, "part": obj{"type": "output_text", "text": ""}})
		ev("response.output_text.delta", obj{"item_id": "msg_r1", "output_index": 1, "content_index": 0, "delta": "Checking the weather."})
		ev("response.output_text.done", obj{"item_id": "msg_r1", "output_index": 1, "content_index": 0, "text": "Checking the weather."})
		ev("response.content_part.done", obj{"item_id": "msg_r1", "output_index": 1, "content_index": 0, "part": obj{"type": "output_text", "text": "Checking the weather."}})
		ev("response.output_item.done", obj{"output_index": 1, "item": obj{"type": "message", "id": "msg_r1", "role": "assistant", "status": "completed"}})
		ev("response.output_item.added", obj{"output_index": 2, "item": obj{"type": "function_call", "id": "fc_1", "call_id": "call_r1", "name": "get_weather", "arguments": ""}})
		ev("response.function_call_arguments.delta", obj{"item_id": "fc_1", "output_index": 2, "delta": `{"city":`})
		ev("response.function_call_arguments.delta", obj{"item_id": "fc_1", "output_index": 2, "delta": `"Paris"}`})
		ev("response.function_call_arguments.done", obj{"item_id": "fc_1", "output_index": 2, "arguments": `{"city":"Paris"}`})
		ev("response.output_item.done", obj{"output_index": 2, "item": obj{"type": "function_call", "id": "fc_1", "call_id": "call_r1", "name": "get_weather", "arguments": `{"city":"Paris"}`, "status": "completed"}})
		resp["status"] = "completed"
		resp["usage"] = obj{"input_tokens": 20, "output_tokens": 20, "input_tokens_details": obj{"cached_tokens": 0}, "output_tokens_details": obj{"reasoning_tokens": 8}}
		ev("response.completed", obj{"response": resp})
	default:
		http.NotFound(w, r)
	}
}

var providerPath = map[Format]string{FormatAnthropic: "/v1/messages", FormatChat: "/v1/chat/completions", FormatResponses: "/v1/responses"}
var upstreamModel = map[Format]string{FormatAnthropic: "claude-opus-5-5", FormatChat: "local-qwen", FormatResponses: "gpt-up"}

// ---- harness ------------------------------------------------------------------------

type harness struct {
	t       *testing.T
	mock    *mockProviders
	gw      *Gateway
	srv     *httptest.Server
	upSrv   *httptest.Server
	routeTo Format
	route   func(Route) Route
}

func newHarness(t *testing.T, to Format) *harness {
	h := &harness{t: t, mock: &mockProviders{bodies: map[string][]string{}}, routeTo: to}
	h.upSrv = httptest.NewServer(h.mock)
	store, err := OpenStore("", "")
	if err != nil {
		t.Fatal(err)
	}
	h.gw = &Gateway{Store: store, Resolve: func(ctx context.Context, req *Request) (Route, error) {
		base := h.upSrv.URL
		if h.routeTo != FormatAnthropic {
			base += "/v1"
		}
		r := Route{Name: "mock-" + string(h.routeTo), Provider: h.routeTo, BaseURL: base, Model: upstreamModel[h.routeTo], Headers: map[string]string{"x-api-key": "test-key", "authorization": "Bearer test-key"}}
		if h.routeTo == FormatAnthropic {
			r.Headers["anthropic-version"] = AnthropicVersion
		}
		if h.route != nil {
			r = h.route(r)
		}
		return r, nil
	}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages", func(w http.ResponseWriter, r *http.Request) { h.gw.Handle(w, r, FormatAnthropic) })
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) { h.gw.Handle(w, r, FormatChat) })
	mux.HandleFunc("POST /v1/responses", func(w http.ResponseWriter, r *http.Request) { h.gw.Handle(w, r, FormatResponses) })
	mux.HandleFunc("GET /v1/responses/{id}", func(w http.ResponseWriter, r *http.Request) { h.gw.HandleGetResponse(w, r.PathValue("id"), "") })
	h.srv = httptest.NewServer(mux)
	t.Cleanup(func() { h.srv.Close(); h.upSrv.Close() })
	return h
}

func (h *harness) post(path string, body any, hdr map[string]string) *http.Response {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", h.srv.URL+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	return resp
}

func readEvents(t *testing.T, r io.Reader) []SSE {
	var out []SSE
	if err := readSSE(r, func(e SSE) error { out = append(out, e); return nil }); err != nil {
		t.Fatal(err)
	}
	return out
}

func jsonOf(t *testing.T, s string) map[string]any {
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("bad json %q: %v", s, err)
	}
	return m
}

// turn is what a client takes from a reply.
type turn struct {
	text     string
	callID   string
	callName string
	args     map[string]any
	echo     []any // what the client sends back as the assistant turn
	id       string
	degraded string
	receipt  string
}

const weatherQ = "What is the weather in Paris?"

var weatherSchema = obj{"type": "object", "properties": obj{"city": obj{"type": "string"}}, "required": []string{"city"}}

// ---- Anthropic client ---------------------------------------------------------------

func anthropicTurn(t *testing.T, resp *http.Response, stream bool) turn {
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	tr := turn{degraded: resp.Header.Get("X-Cogos-Degraded"), receipt: resp.Header.Get("X-Cogos-Receipt")}
	var content []any
	if !stream {
		b, _ := io.ReadAll(resp.Body)
		m := jsonOf(t, string(b))
		if str(m, "type") != "message" || str(m, "role") != "assistant" {
			t.Fatalf("not a message: %s", b)
		}
		content = listOf(m["content"])
		tr.id = str(m, "id")
	} else {
		blocks := map[int]map[string]any{}
		partial := map[int]string{}
		var order []int
		sawStop := false
		for _, e := range readEvents(t, resp.Body) {
			d := jsonOf(t, e.Data)
			if e.Event != str(d, "type") {
				t.Fatalf("event name %q != type %q", e.Event, str(d, "type"))
			}
			i := num(d, "index")
			switch e.Event {
			case "message_start":
				tr.id = str(mapOf(d["message"]), "id")
			case "content_block_start":
				blocks[i] = mapOf(d["content_block"])
				order = append(order, i)
			case "content_block_delta":
				x := mapOf(d["delta"])
				b := blocks[i]
				switch str(x, "type") {
				case "text_delta":
					b["text"] = str(b, "text") + str(x, "text")
				case "thinking_delta":
					b["thinking"] = str(b, "thinking") + str(x, "thinking")
				case "signature_delta":
					b["signature"] = str(b, "signature") + str(x, "signature")
				case "input_json_delta":
					partial[i] += str(x, "partial_json")
				}
			case "content_block_stop":
				if blocks[i]["type"] == "tool_use" {
					var in any
					if err := json.Unmarshal([]byte(partial[i]), &in); err != nil {
						t.Fatalf("tool input %q: %v", partial[i], err)
					}
					blocks[i]["input"] = in
				}
			case "message_stop":
				sawStop = true
			}
		}
		if !sawStop {
			t.Fatal("no message_stop")
		}
		for _, i := range order {
			content = append(content, blocks[i])
		}
	}
	for _, c := range content {
		cm := mapOf(c)
		switch str(cm, "type") {
		case "text":
			tr.text += str(cm, "text")
		case "tool_use":
			tr.callID, tr.callName, tr.args = str(cm, "id"), str(cm, "name"), mapOf(cm["input"])
		}
	}
	tr.echo = []any{obj{"role": "assistant", "content": content}}
	return tr
}

func anthropicConversation(t *testing.T, h *harness, stream bool) (turn, turn) {
	tools := []obj{{"name": "get_weather", "description": "Weather for a city", "input_schema": weatherSchema}}
	msgs := []any{obj{"role": "user", "content": weatherQ}}
	t1 := anthropicTurn(t, h.post("/v1/messages", obj{"model": "stage-model", "max_tokens": 1000, "system": "Be brief.", "messages": msgs, "tools": tools, "stream": stream}, nil), stream)
	msgs = append(msgs, t1.echo...)
	msgs = append(msgs, obj{"role": "user", "content": []obj{{"type": "tool_result", "tool_use_id": t1.callID, "content": "sunny"}}})
	t2 := anthropicTurn(t, h.post("/v1/messages", obj{"model": "stage-model", "max_tokens": 1000, "system": "Be brief.", "messages": msgs, "tools": tools, "stream": stream}, nil), stream)
	return t1, t2
}

// ---- Chat client --------------------------------------------------------------------

func chatTurn(t *testing.T, resp *http.Response, stream bool) turn {
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	tr := turn{degraded: resp.Header.Get("X-Cogos-Degraded"), receipt: resp.Header.Get("X-Cogos-Receipt")}
	msg := obj{"role": "assistant"}
	if !stream {
		b, _ := io.ReadAll(resp.Body)
		m := jsonOf(t, string(b))
		tr.id = str(m, "id")
		msg = mapOf(mapOf(listOf(m["choices"])[0])["message"])
	} else {
		var text strings.Builder
		calls := map[int]obj{}
		done, usage := false, false
		for _, e := range readEvents(t, resp.Body) {
			if e.Data == "[DONE]" {
				done = true
				continue
			}
			d := jsonOf(t, e.Data)
			tr.id = str(d, "id")
			if d["usage"] != nil {
				usage = true
			}
			for _, c := range listOf(d["choices"]) {
				x := mapOf(mapOf(c)["delta"])
				text.WriteString(str(x, "content"))
				for _, tc := range listOf(x["tool_calls"]) {
					tm := mapOf(tc)
					k := num(tm, "index")
					if calls[k] == nil {
						calls[k] = obj{"id": str(tm, "id"), "type": "function", "function": obj{"name": str(mapOf(tm["function"]), "name"), "arguments": ""}}
					}
					fn := calls[k]["function"].(obj)
					fn["arguments"] = fn["arguments"].(string) + str(mapOf(tm["function"]), "arguments")
				}
			}
		}
		if !done || !usage {
			t.Fatalf("stream done=%v usage=%v", done, usage)
		}
		if text.Len() > 0 {
			msg["content"] = text.String()
		}
		var keys []int
		for k := range calls {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		var tcs []any
		for _, k := range keys {
			tcs = append(tcs, calls[k])
		}
		if len(tcs) > 0 {
			msg["tool_calls"] = tcs
		}
	}
	tr.text = str(msg, "content")
	for _, tc := range listOf(msg["tool_calls"]) {
		tm := mapOf(tc)
		fn := mapOf(tm["function"])
		tr.callID, tr.callName = str(tm, "id"), str(fn, "name")
		_ = json.Unmarshal([]byte(str(fn, "arguments")), &tr.args)
	}
	tr.echo = []any{msg}
	return tr
}

func chatConversation(t *testing.T, h *harness, stream bool) (turn, turn) {
	tools := []obj{{"type": "function", "function": obj{"name": "get_weather", "description": "Weather for a city", "parameters": weatherSchema}}}
	msgs := []any{obj{"role": "system", "content": "Be brief."}, obj{"role": "user", "content": weatherQ}}
	body := func() obj {
		b := obj{"model": "stage-model", "messages": msgs, "tools": tools, "stream": stream}
		if stream {
			b["stream_options"] = obj{"include_usage": true}
		}
		return b
	}
	t1 := chatTurn(t, h.post("/v1/chat/completions", body(), nil), stream)
	msgs = append(msgs, t1.echo...)
	msgs = append(msgs, obj{"role": "tool", "tool_call_id": t1.callID, "content": "sunny"})
	t2 := chatTurn(t, h.post("/v1/chat/completions", body(), nil), stream)
	return t1, t2
}

// ---- Responses client ---------------------------------------------------------------

func responsesTurn(t *testing.T, resp *http.Response, stream bool) turn {
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	tr := turn{degraded: resp.Header.Get("X-Cogos-Degraded"), receipt: resp.Header.Get("X-Cogos-Receipt")}
	var output []any
	if !stream {
		b, _ := io.ReadAll(resp.Body)
		m := jsonOf(t, string(b))
		if str(m, "object") != "response" {
			t.Fatalf("not a response: %s", b)
		}
		tr.id = str(m, "id")
		output = listOf(m["output"])
	} else {
		items := map[int]any{}
		seq := -1
		completed := false
		var deltaText strings.Builder
		for _, e := range readEvents(t, resp.Body) {
			d := jsonOf(t, e.Data)
			if n := num(d, "sequence_number"); n != seq+1 {
				t.Fatalf("sequence_number %d after %d", n, seq)
			} else {
				seq = n
			}
			switch str(d, "type") {
			case "response.created":
				tr.id = str(mapOf(d["response"]), "id")
			case "response.output_text.delta":
				deltaText.WriteString(str(d, "delta"))
			case "response.output_item.done":
				items[num(d, "output_index")] = d["item"]
			case "response.completed":
				completed = true
				final := mapOf(d["response"])
				if str(final, "id") != tr.id || len(listOf(final["output"])) != len(items) {
					t.Fatalf("completed response does not match stream: %v", final)
				}
			}
		}
		if !completed {
			t.Fatal("no response.completed")
		}
		for i := 0; i < len(items); i++ {
			if items[i] == nil {
				t.Fatalf("output_index %d missing", i)
			}
			output = append(output, items[i])
		}
		defer func() {
			if deltaText.String() != tr.text {
				t.Errorf("delta text %q != item text %q", deltaText.String(), tr.text)
			}
		}()
	}
	for _, o := range output {
		om := mapOf(o)
		switch str(om, "type") {
		case "message":
			for _, c := range listOf(om["content"]) {
				tr.text += str(mapOf(c), "text")
			}
		case "function_call":
			tr.callID, tr.callName = str(om, "call_id"), str(om, "name")
			_ = json.Unmarshal([]byte(str(om, "arguments")), &tr.args)
		}
	}
	tr.echo = output
	return tr
}

func responsesConversation(t *testing.T, h *harness, stream, chained bool) (turn, turn) {
	tools := []obj{{"type": "function", "name": "get_weather", "description": "Weather for a city", "parameters": weatherSchema}}
	input := []any{obj{"role": "user", "content": weatherQ}}
	t1 := responsesTurn(t, h.post("/v1/responses", obj{"model": "stage-model", "instructions": "Be brief.", "input": input, "tools": tools, "stream": stream}, nil), stream)
	out := obj{"type": "function_call_output", "call_id": t1.callID, "output": "sunny"}
	var body obj
	if chained {
		body = obj{"model": "stage-model", "instructions": "Be brief.", "previous_response_id": t1.id, "input": []any{out}, "tools": tools, "stream": stream}
	} else {
		input = append(input, t1.echo...)
		input = append(input, out)
		body = obj{"model": "stage-model", "instructions": "Be brief.", "input": input, "tools": tools, "stream": stream, "store": false}
	}
	t2 := responsesTurn(t, h.post("/v1/responses", body, nil), stream)
	return t1, t2
}

// ---- the matrix ---------------------------------------------------------------------

func TestRoundTripMatrix(t *testing.T) {
	type client struct {
		name string
		run  func(*testing.T, *harness, bool) (turn, turn)
	}
	clients := []client{
		{"anthropic", anthropicConversation},
		{"chat", chatConversation},
		{"responses", func(t *testing.T, h *harness, s bool) (turn, turn) { return responsesConversation(t, h, s, false) }},
		{"responses-chained", func(t *testing.T, h *harness, s bool) (turn, turn) { return responsesConversation(t, h, s, true) }},
	}
	for _, c := range clients {
		for _, to := range []Format{FormatAnthropic, FormatChat, FormatResponses} {
			for _, stream := range []bool{false, true} {
				name := fmt.Sprintf("%s->%s/stream=%v", c.name, to, stream)
				t.Run(name, func(t *testing.T) {
					h := newHarness(t, to)
					t1, t2 := c.run(t, h, stream)
					if t1.callName != "get_weather" || t1.args["city"] != "Paris" {
						t.Fatalf("turn 1 tool call: %+v", t1)
					}
					if !strings.Contains(t1.text, "Checking the weather.") {
						t.Errorf("turn 1 text %q", t1.text)
					}
					if t2.text != "It is sunny in Paris." {
						t.Fatalf("turn 2 text %q", t2.text)
					}
					if t1.receipt == "" || t2.receipt == "" {
						t.Error("missing X-Cogos-Receipt")
					}
					path := providerPath[to]
					if n := h.mock.count(path); n != 2 {
						t.Fatalf("provider calls %d", n)
					}
					second := h.mock.last(path)
					// The tool result reaches the provider under the provider's own call id.
					wantID := map[Format]string{FormatAnthropic: "toolu_1", FormatChat: "call_1", FormatResponses: "call_r1"}[to]
					if t1.callID != wantID || !strings.Contains(second, wantID) || !strings.Contains(second, "sunny") {
						t.Errorf("call id %q not round-tripped; second request: %s", t1.callID, second)
					}
					// Reasoning goes back to the model that produced it, whatever format the
					// client speaks: carried by the client, or restored from the stash.
					switch to {
					case FormatAnthropic:
						if !strings.Contains(second, `"signature":"sig-anth-1"`) {
							t.Errorf("thinking not replayed to anthropic: %s", second)
						}
						if strings.Contains(second, "temperature") {
							t.Error("temperature sent to anthropic")
						}
					case FormatResponses:
						if !strings.Contains(second, `"encrypted_content":"enc-resp-1"`) {
							t.Errorf("reasoning not replayed to responses: %s", second)
						}
						sb := jsonOf(t, second)
						if sb["store"] != false || !strings.Contains(second, "reasoning.encrypted_content") || !strings.Contains(second, `"strict":false`) {
							t.Errorf("responses request shape: %s", second)
						}
					}
					// Receipts: two calls, the shared prefix stored once.
					rs := h.gw.Store.Receipts("", "", 0)
					if len(rs) != 2 {
						t.Fatalf("receipts %d", len(rs))
					}
					if rs[0].ID != t1.receipt || rs[1].ID != t2.receipt {
						t.Errorf("receipt ids do not match headers")
					}
					if len(rs[1].Window) <= len(rs[0].Window) || rs[1].Window[0] != rs[0].Window[0] {
						t.Errorf("windows: %v / %v", rs[0].Window, rs[1].Window)
					}
					if len(rs[0].Reply) != 1 || rs[1].Stop != StopEnd || rs[0].Stop != StopToolCalls {
						t.Errorf("receipt replies: %+v %+v", rs[0], rs[1])
					}
					if rs[1].NewBlocks >= rs[0].NewBlocks+len(rs[1].Window) {
						t.Errorf("no dedupe: %d new blocks", rs[1].NewBlocks)
					}
				})
			}
		}
	}
}

func TestGetStoredResponse(t *testing.T) {
	h := newHarness(t, FormatAnthropic)
	t1, _ := responsesConversation(t, h, false, true)
	resp, err := http.Get(h.srv.URL + "/v1/responses/" + t1.id)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	m := jsonOf(t, readAll(resp.Body))
	if resp.StatusCode != 200 || str(m, "id") != t1.id || len(listOf(m["output"])) == 0 {
		t.Fatalf("GET response: %d %v", resp.StatusCode, m)
	}
	resp2, _ := http.Get(h.srv.URL + "/v1/responses/resp_missing")
	if resp2.StatusCode != 404 {
		t.Fatalf("missing response status %d", resp2.StatusCode)
	}
}

func readAll(r io.Reader) string { b, _ := io.ReadAll(r); return string(b) }

// Anthropic reasoning must never reach a Responses model, even when the client carries it.
func TestReasoningNeverCrossesProviders(t *testing.T) {
	h := newHarness(t, FormatAnthropic)
	t1, _ := anthropicConversation(t, h, false)
	h.routeTo = FormatResponses
	msgs := []any{obj{"role": "user", "content": weatherQ}}
	msgs = append(msgs, t1.echo...)
	msgs = append(msgs, obj{"role": "user", "content": []obj{{"type": "tool_result", "tool_use_id": t1.callID, "content": "sunny"}}})
	tr := anthropicTurn(t, h.post("/v1/messages", obj{"model": "stage-model", "max_tokens": 100, "messages": msgs}, nil), false)
	second := h.mock.last("/v1/responses")
	if strings.Contains(second, "sig-anth-1") || strings.Contains(second, "Let me check.") {
		t.Fatalf("anthropic reasoning leaked to responses: %s", second)
	}
	if !strings.Contains(tr.degraded, "reasoning_replay") {
		t.Errorf("no degraded note: %q", tr.degraded)
	}
}

func TestReasoningFromAnotherModelIsDropped(t *testing.T) {
	store, _ := OpenStore("", "")
	op := raw(obj{"type": "thinking", "thinking": "x", "signature": "sig-x"})
	store.RegisterReasoning(Part{Type: PartReasoning, Provider: FormatAnthropic, Model: "claude-sonnet-5-5", Opaque: op})
	g := &Gateway{Store: store}
	req := &Request{Model: "m", Items: []Item{{Role: RoleUser, Parts: []Part{{Type: PartText, Text: "hi"}}}, {Role: RoleAssistant, Parts: []Part{{Type: PartReasoning, Provider: FormatAnthropic, Opaque: op}, {Type: PartText, Text: "yo"}}}, {Role: RoleUser, Parts: []Part{{Type: PartText, Text: "again"}}}}}
	if err := g.restore(req); err != nil {
		t.Fatal(err)
	}
	plan, err := Negotiate(req, Route{Provider: FormatAnthropic, Model: "claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plan.Req.Items[1].Parts {
		if p.Type == PartReasoning {
			t.Fatal("reasoning from claude-sonnet-5-5 sent to claude-opus-5-5")
		}
	}
	plan, _ = Negotiate(req, Route{Provider: FormatAnthropic, Model: "claude-sonnet-5-5"})
	if plan.Req.Items[1].Parts[0].Type != PartReasoning {
		t.Fatal("reasoning dropped for its own model")
	}
}

func TestDegradeNoteAndStrict(t *testing.T) {
	h := newHarness(t, FormatAnthropic)
	body := obj{"model": "stage-model", "temperature": 0.2, "messages": []obj{{"role": "user", "content": "hi"}}}
	resp := h.post("/v1/chat/completions", body, nil)
	m := jsonOf(t, readAll(resp.Body))
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("X-Cogos-Degraded"), "temperature=degrade") {
		t.Fatalf("status %d header %q", resp.StatusCode, resp.Header.Get("X-Cogos-Degraded"))
	}
	if !strings.Contains(fmt.Sprint(mapOf(m["_meta"])["degraded"]), "temperature") {
		t.Errorf("_meta.degraded: %v", m["_meta"])
	}
	resp = h.post("/v1/chat/completions", body, map[string]string{"X-Cogos-Strict": "1"})
	m = jsonOf(t, readAll(resp.Body))
	if resp.StatusCode != 400 || str(mapOf(m["error"]), "code") != "feature_rejected" {
		t.Fatalf("strict: %d %v", resp.StatusCode, m)
	}
	h.route = func(r Route) Route { r.Pinned = true; return r }
	resp = h.post("/v1/chat/completions", obj{"model": "stage-model", "messages": []obj{{"role": "user", "content": "hi"}}}, nil)
	if resp.StatusCode != 400 || !strings.Contains(readAll(resp.Body), "pinned") {
		t.Fatalf("pinned: %d", resp.StatusCode)
	}
}

func TestForcedToolChoiceEmulated(t *testing.T) {
	req := &Request{Model: "m", Items: []Item{{Role: RoleUser, Parts: []Part{{Type: PartText, Text: "hi"}}}}, Tools: []ToolDef{{Name: "f", Schema: raw(weatherSchema)}}, Settings: Settings{ToolChoice: &ToolChoice{Type: "tool", Name: "f"}}}
	plan, err := Negotiate(req, Route{Provider: FormatAnthropic, Model: "claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Req.Settings.ToolChoice.Type != "auto" || !strings.Contains(joinText(plan.Req.Items[len(plan.Req.Items)-1].Parts), "`f`") {
		t.Fatalf("not emulated: %+v", plan.Req.Settings.ToolChoice)
	}
	plan, _ = Negotiate(req, Route{Provider: FormatAnthropic, Model: "claude-haiku-4-5"})
	if plan.Req.Settings.ToolChoice.Type != "tool" {
		t.Fatal("forced choice changed for a model that supports it")
	}
}

func TestUpstreamErrorInCallerShape(t *testing.T) {
	h := newHarness(t, FormatChat)
	h.mock.status = 429
	resp := h.post("/v1/messages", obj{"model": "stage-model", "max_tokens": 10, "messages": []obj{{"role": "user", "content": "hi"}}, "stream": true}, nil)
	m := jsonOf(t, readAll(resp.Body))
	if resp.StatusCode != 429 || str(m, "type") != "error" || !strings.Contains(str(mapOf(m["error"]), "message"), "slow down") {
		t.Fatalf("%d %v", resp.StatusCode, m)
	}
	rs := h.gw.Store.Receipts("", "", 0)
	if len(rs) != 1 || rs[0].Error == "" || len(rs[0].Window) != 1 {
		t.Fatalf("failed call receipt: %+v", rs)
	}
}

func TestNEmulated(t *testing.T) {
	h := newHarness(t, FormatAnthropic)
	resp := h.post("/v1/chat/completions", obj{"model": "stage-model", "n": 2, "messages": []obj{{"role": "user", "content": "hi"}}}, nil)
	m := jsonOf(t, readAll(resp.Body))
	if len(listOf(m["choices"])) != 2 || h.mock.count("/v1/messages") != 2 {
		t.Fatalf("choices %v", m["choices"])
	}
}

func TestParseRenderPreservesAnthropicBlocks(t *testing.T) {
	// A Messages request round-trips through the turn format to the Anthropic wire
	// without losing cache_control, documents with citations, or tool hints.
	body := `{"model":"m","max_tokens":5,"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],
	"messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"The sky is blue."},"title":"Sky","citations":{"enabled":true}},{"type":"text","text":"Color?","cache_control":{"type":"ephemeral","ttl":"1h"}}]}],
	"tools":[{"name":"f","input_schema":{"type":"object"},"eager_input_streaming":true}],"output_config":{"effort":"high"}}`
	req, err := anthropicIn{}.Parse([]byte(body), http.Header{})
	if err != nil {
		t.Fatal(err)
	}
	req.Settings.Stream = true
	plan, err := Negotiate(req, Route{Provider: FormatAnthropic, Model: "claude-opus-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	_, _, out, err := anthropicOut{}.Build(plan.Req, Route{Provider: FormatAnthropic, Model: "claude-opus-5-5", BaseURL: "http://x"})
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, want := range []string{`"cache_control":{"ttl":"1h","type":"ephemeral"}`, `"citations":{"enabled":true}`, `"eager_input_streaming":true`, `"effort":"high"`, `"title":"Sky"`} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %s in %s", want, s)
		}
	}
	if len(plan.Degraded) != 0 {
		t.Errorf("degraded on its own provider: %v", plan.Degraded)
	}
}

func TestStoreEncryptionAndReload(t *testing.T) {
	dir := t.TempDir()
	s, err := OpenStore(dir, "passphrase")
	if err != nil {
		t.Fatal(err)
	}
	h, isNew := s.PutBlock(Part{Type: PartText, Text: "secret words"})
	if !isNew {
		t.Fatal("first put not new")
	}
	if _, again := s.PutBlock(Part{Type: PartText, Text: "secret words"}); again {
		t.Fatal("duplicate block stored twice")
	}
	s.RegisterReasoning(Part{Type: PartReasoning, Provider: FormatAnthropic, Model: "model-plain-marker", Opaque: raw(obj{"signature": "sig-plain-marker"})})
	s.Stash("k", []Part{{Type: PartReasoning, Provider: FormatAnthropic, Opaque: raw(obj{"signature": "sig-plain-marker"})}})
	var found bool
	_ = filepath.Walk(filepath.Join(dir, "blocks"), func(p string, info os.FileInfo, err error) error {
		if info != nil && !info.IsDir() {
			b, _ := os.ReadFile(p)
			found = true
			if strings.Contains(string(b), "secret") || !strings.HasPrefix(string(b), "enc1:") {
				t.Errorf("block not sealed: %s", b)
			}
		}
		return nil
	})
	if !found {
		t.Fatal("no block files")
	}
	for _, name := range []string{"provenance", "stash"} {
		f, _ := os.Open(filepath.Join(dir, "index", name+".jsonl"))
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			// Random base64 ciphertext can contain any short string, so the markers are long.
			if strings.Contains(sc.Text(), "plain-marker") {
				t.Errorf("index %s not sealed: %s", name, sc.Text())
			}
		}
		f.Close()
	}
	s2, err := OpenStore(dir, "passphrase")
	if err != nil {
		t.Fatal(err)
	}
	var p Part
	if !s2.GetBlock(h, &p) || p.Text != "secret words" {
		t.Fatal("reload failed")
	}
	if _, model, _, ok := s2.LookupReasoning(raw(obj{"signature": "sig-plain-marker", "thinking": "changed"})); !ok || model != "model-plain-marker" {
		t.Fatal("provenance lost on reload")
	}
	if len(s2.Unstash("k")) != 1 {
		t.Fatal("stash lost on reload")
	}
	s3, _ := OpenStore(dir, "")
	if s3 != nil && s3.GetBlock(h, &p) {
		t.Fatal("read sealed block without key")
	}
}
