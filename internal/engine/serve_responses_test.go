package engine

import (
	"bufio"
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

func newResponsesTestServer(t *testing.T, stub *StubProvider) *Server {
	t.Helper()
	srv := newTestServer(t)
	router := NewSimpleRouter(RoutingConfig{Default: "stub"})
	router.RegisterProvider(stub)
	srv.SetRouter(router)
	return srv
}

func postResponses(t *testing.T, srv *Server, body string, ctx context.Context) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	w := httptest.NewRecorder()
	srv.handleResponses(w, req)
	return w
}

func decodeResponseObject(t *testing.T, w *httptest.ResponseRecorder) responsesObject {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", w.Code, w.Body.String())
	}
	var obj responsesObject
	if err := json.Unmarshal(w.Body.Bytes(), &obj); err != nil {
		t.Fatalf("decode: %v; body=%s", err, w.Body.String())
	}
	return obj
}

func outputText(obj responsesObject) string {
	var b strings.Builder
	for _, it := range obj.Output {
		if it.Type == "message" {
			for _, c := range it.Content {
				b.WriteString(c.Text)
			}
		}
	}
	return b.String()
}

// ── non-streaming ────────────────────────────────────────────────────────────

func TestResponses_NonStreaming_Text(t *testing.T) {
	t.Parallel()
	stub := NewStubProvider("stub", "hello world")
	srv := newResponsesTestServer(t, stub)

	w := postResponses(t, srv, `{"model":"stub","input":"say hi","instructions":"be brief","metadata":{"k":"v"}}`, nil)
	obj := decodeResponseObject(t, w)

	if !strings.HasPrefix(obj.ID, "resp_") || obj.Object != "response" || obj.Status != "completed" {
		t.Fatalf("bad envelope: id=%q object=%q status=%q", obj.ID, obj.Object, obj.Status)
	}
	if got := outputText(obj); got != "hello world" {
		t.Fatalf("output text = %q", got)
	}
	if len(obj.Output) != 1 || obj.Output[0].Role != "assistant" || !strings.HasPrefix(obj.Output[0].ID, "msg_") {
		t.Fatalf("output items = %+v", obj.Output)
	}
	if obj.Metadata["k"] != "v" || obj.Instructions == nil || *obj.Instructions != "be brief" {
		t.Fatalf("echoed fields wrong: metadata=%v instructions=%v", obj.Metadata, obj.Instructions)
	}
	// Instructions arrive as a system message, the input as a user message.
	msgs := stub.lastRequest.Messages
	var sawSystem, sawUser bool
	for _, m := range msgs {
		if m.Role == "system" && strings.Contains(m.Content, "be brief") {
			sawSystem = true
		}
		if m.Role == "user" && m.Content == "say hi" {
			sawUser = true
		}
	}
	if !sawUser {
		t.Fatalf("provider did not get the user input: %+v", msgs)
	}
	if !sawSystem && !strings.Contains(stub.lastRequest.SystemPrompt, "be brief") {
		t.Fatalf("instructions did not reach the provider: system=%q msgs=%+v", stub.lastRequest.SystemPrompt, msgs)
	}
}

func TestResponses_NonStreaming_FunctionCall(t *testing.T) {
	t.Parallel()
	stub := NewStubProvider("stub", "")
	stub.toolCalls = []ToolCall{{ID: "call_1", Name: "get_weather", Arguments: `{"city":"SF"}`}}
	srv := newResponsesTestServer(t, stub)

	w := postResponses(t, srv, `{"model":"stub","input":"weather?",
		"tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}]}`, nil)
	obj := decodeResponseObject(t, w)

	var fc *responsesOutputItem
	for i := range obj.Output {
		if obj.Output[i].Type == "function_call" {
			fc = &obj.Output[i]
		}
	}
	if fc == nil {
		t.Fatalf("no function_call item: %+v", obj.Output)
	}
	if fc.CallID != "call_1" || fc.Name != "get_weather" || fc.Arguments == nil || *fc.Arguments != `{"city":"SF"}` {
		t.Fatalf("function_call = %+v", *fc)
	}
	if !strings.HasPrefix(fc.ID, "fc_") {
		t.Fatalf("function_call id = %q", fc.ID)
	}
	if len(stub.lastRequest.ExternalTools) != 1 {
		t.Fatalf("get_weather should be a client tool; ExternalTools=%+v", stub.lastRequest.ExternalTools)
	}
}

// ── chaining on the content-addressed log ───────────────────────────────────

func TestResponses_ChainRebuildsFromLog(t *testing.T) {
	t.Parallel()
	stub := NewStubProvider("stub", "")
	stub.toolCalls = []ToolCall{{ID: "call_1", Name: "get_weather", Arguments: `{"city":"SF"}`}}
	srv := newResponsesTestServer(t, stub)
	tools := `"tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}]`

	first := decodeResponseObject(t, postResponses(t, srv,
		`{"model":"stub","instructions":"first-only","input":"weather in SF?",`+tools+`}`, nil))
	if first.Cogos == nil || len(first.Cogos.LedgerRef) != 64 {
		t.Fatalf("first response lacks its ledger permalink: %+v", first.Cogos)
	}
	if len(first.Cogos.Output) != len(first.Output) {
		t.Fatalf("binding has %d output refs for %d items", len(first.Cogos.Output), len(first.Output))
	}

	// Second turn: the tool result, chained.
	stub.toolCalls = nil
	stub.response = "It is sunny."
	second := decodeResponseObject(t, postResponses(t, srv,
		`{"model":"stub","previous_response_id":"`+first.ID+`",
		  "input":[{"type":"function_call_output","call_id":"call_1","output":"sunny, 20C"}],`+tools+`}`, nil))
	if outputText(second) != "It is sunny." {
		t.Fatalf("second output = %q", outputText(second))
	}
	if second.Cogos == nil || second.Cogos.ParentRef != first.Cogos.LedgerRef {
		t.Fatalf("second response does not commit to its parent: %+v vs %s", second.Cogos, first.Cogos.LedgerRef)
	}
	if second.PreviousResponseID == nil || *second.PreviousResponseID != first.ID {
		t.Fatalf("previous_response_id not echoed")
	}

	// The provider saw the whole chain, in order, without the first turn's
	// instructions.
	msgs := stub.lastRequest.Messages
	var roles []string
	for _, m := range msgs {
		if strings.Contains(m.Content, "first-only") {
			t.Fatalf("instructions were carried into the chained turn: %+v", msgs)
		}
		if m.Role != "system" {
			roles = append(roles, m.Role)
		}
	}
	want := []string{"user", "assistant", "tool"}
	if strings.Join(roles, ",") != strings.Join(want, ",") {
		t.Fatalf("chained roles = %v; want %v (msgs=%+v)", roles, want, msgs)
	}
	var sawCall, sawResult bool
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			if tc.ID == "call_1" && tc.Name == "get_weather" {
				sawCall = true
			}
		}
		if m.Role == "tool" && m.ToolCallID == "call_1" && strings.Contains(m.Content, "sunny, 20C") {
			sawResult = true
		}
	}
	if !sawCall || !sawResult {
		t.Fatalf("tool call/result not replayed: %+v", msgs)
	}

	// Every item, and the response object itself, resolves at the blob route
	// by exactly the address the binding gives: the address is the permalink.
	refs := append(append([]responseItemRef{}, second.Cogos.Input...), second.Cogos.Output...)
	refs = append(refs, responseItemRef{ID: second.ID, Address: second.Cogos.Object})
	for _, ref := range refs {
		if !strings.HasPrefix(ref.Address, "sha256:") {
			t.Fatalf("item %s address %q is not a sha256: address", ref.ID, ref.Address)
		}
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/blobs/"+ref.Address, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET /v1/blobs/%s for item %s = %d: %s", ref.Address, ref.ID, w.Code, w.Body.String())
		}
	}
}

func TestResponses_FunctionCallOutputImageIsRefused(t *testing.T) {
	t.Parallel()
	srv := newResponsesTestServer(t, NewStubProvider("stub", ""))
	w := postResponses(t, srv, `{"model":"stub","input":[
		{"type":"function_call","call_id":"c1","name":"snap","arguments":"{}"},
		{"type":"function_call_output","call_id":"c1","output":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}]}`, nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "function_call_output part type") {
		t.Fatalf("image tool output = %d %s; want 400 naming the part type", w.Code, w.Body.String())
	}
}

func TestResponses_ChainErrorUnwrapsNotFound(t *testing.T) {
	t.Parallel()
	srv := newResponsesTestServer(t, NewStubProvider("stub", ""))
	_, err := srv.responsesState().history("", "resp_unknown", false)
	if !errors.Is(err, errResponseNotFound) {
		t.Fatalf("history(unknown) = %v; want errResponseNotFound through the chain error", err)
	}
}

func TestResponses_ChainSurvivesRestart(t *testing.T) {
	t.Parallel()
	stub := NewStubProvider("stub", "first answer")
	srv := newResponsesTestServer(t, stub)
	first := decodeResponseObject(t, postResponses(t, srv, `{"model":"stub","input":"one"}`, nil))

	// A fresh Server over the same workspace has no in-memory state: the
	// chain must come back from the ledger and blob store alone.
	fresh := NewServer(srv.cfg, srv.nucleus, NewProcess(srv.cfg, srv.nucleus))
	stub2 := NewStubProvider("stub", "second answer")
	router := NewSimpleRouter(RoutingConfig{Default: "stub"})
	router.RegisterProvider(stub2)
	fresh.SetRouter(router)

	second := decodeResponseObject(t, postResponses(t, fresh,
		`{"model":"stub","previous_response_id":"`+first.ID+`","input":"two"}`, nil))
	var joined []string
	for _, m := range stub2.lastRequest.Messages {
		if m.Role != "system" {
			joined = append(joined, m.Role+":"+m.Content)
		}
	}
	got := strings.Join(joined, "|")
	if got != "user:one|assistant:first answer|user:two" {
		t.Fatalf("rebuilt context = %q", got)
	}
	if second.Cogos.ParentRef != first.Cogos.LedgerRef {
		t.Fatalf("parent ref after restart = %q; want %q", second.Cogos.ParentRef, first.Cogos.LedgerRef)
	}

	// GET works from the log too.
	req := httptest.NewRequest(http.MethodGet, "/v1/responses/"+first.ID, nil)
	req.SetPathValue("id", first.ID)
	w := httptest.NewRecorder()
	fresh.handleGetResponse(w, req)
	got1 := decodeResponseObject(t, w)
	if got1.ID != first.ID || outputText(got1) != "first answer" || got1.Cogos.LedgerRef != first.Cogos.LedgerRef {
		t.Fatalf("GET after restart = %+v", got1)
	}
}

// Not parallel: the ledger's last-event cache is keyed by stream name across
// workspaces, so parallel tests writing their own "responses" streams would
// interleave prior hashes. Sequential top-level tests run while every
// parallel test is paused.
func TestResponses_LedgerEventsAreHashChained(t *testing.T) {
	resetLedgerCacheForTest()
	t.Cleanup(resetLedgerCacheForTest)
	srv := newResponsesTestServer(t, NewStubProvider("stub", "x"))
	a := decodeResponseObject(t, postResponses(t, srv, `{"model":"stub","input":"a"}`, nil))
	decodeResponseObject(t, postResponses(t, srv, `{"model":"stub","input":"b","previous_response_id":"`+a.ID+`"}`, nil))

	path := filepath.Join(srv.cfg.WorkspaceRoot, ".cog", "ledger", responsesLedgerSession, "events.jsonl")
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open ledger stream: %v", err)
	}
	defer f.Close()
	var envs []EventEnvelope
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var env EventEnvelope
		if err := json.Unmarshal(sc.Bytes(), &env); err != nil {
			t.Fatalf("decode event: %v", err)
		}
		envs = append(envs, env)
	}
	if len(envs) != 2 || envs[0].HashedPayload.Type != evtResponseStored {
		t.Fatalf("events = %+v", envs)
	}
	if envs[1].HashedPayload.PriorHash != envs[0].Metadata.Hash {
		t.Fatalf("second event does not chain to the first")
	}
	if envs[0].Metadata.Hash != a.Cogos.LedgerRef {
		t.Fatalf("binding ledger_ref %s != event hash %s", a.Cogos.LedgerRef, envs[0].Metadata.Hash)
	}
}

func TestResponses_StoreFalseIsNotChainable(t *testing.T) {
	t.Parallel()
	srv := newResponsesTestServer(t, NewStubProvider("stub", "x"))
	obj := decodeResponseObject(t, postResponses(t, srv, `{"model":"stub","input":"a","store":false}`, nil))
	if obj.Store || obj.Cogos != nil {
		t.Fatalf("store=false response was stored: store=%v cogos=%+v", obj.Store, obj.Cogos)
	}
	w := postResponses(t, srv, `{"model":"stub","input":"b","previous_response_id":"`+obj.ID+`"}`, nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("chaining onto an unstored response: status %d; body=%s", w.Code, w.Body.String())
	}
}

func TestResponses_DeleteIsATombstone(t *testing.T) {
	t.Parallel()
	srv := newResponsesTestServer(t, NewStubProvider("stub", "x"))
	a := decodeResponseObject(t, postResponses(t, srv, `{"model":"stub","input":"a"}`, nil))
	b := decodeResponseObject(t, postResponses(t, srv, `{"model":"stub","input":"b","previous_response_id":"`+a.ID+`"}`, nil))

	req := httptest.NewRequest(http.MethodDelete, "/v1/responses/"+a.ID, nil)
	req.SetPathValue("id", a.ID)
	w := httptest.NewRecorder()
	srv.handleDeleteResponse(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"deleted":true`) {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}

	// Deleted id: 404 on GET and on a second delete.
	req = httptest.NewRequest(http.MethodGet, "/v1/responses/"+a.ID, nil)
	req.SetPathValue("id", a.ID)
	w = httptest.NewRecorder()
	srv.handleGetResponse(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET deleted: %d", w.Code)
	}

	// Continuing the child fails with a 400 naming the missing ancestor.
	w = postResponses(t, srv, `{"model":"stub","input":"c","previous_response_id":"`+b.ID+`"}`, nil)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), a.ID) {
		t.Fatalf("chain through a deleted ancestor: %d %s", w.Code, w.Body.String())
	}

	// The tombstone survives a restart.
	fresh := NewServer(srv.cfg, srv.nucleus, NewProcess(srv.cfg, srv.nucleus))
	req = httptest.NewRequest(http.MethodGet, "/v1/responses/"+a.ID, nil)
	req.SetPathValue("id", a.ID)
	w = httptest.NewRecorder()
	fresh.handleGetResponse(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET deleted after restart: %d", w.Code)
	}
}

func TestResponses_OwnerScoping(t *testing.T) {
	t.Parallel()
	srv := newResponsesTestServer(t, NewStubProvider("stub", "x"))
	alice := contextWithGrant(context.Background(), &IdentityGrant{Surface: "dot", Actor: "chaz"})
	bob := contextWithGrant(context.Background(), &IdentityGrant{Surface: "other", Actor: "someone"})

	a := decodeResponseObject(t, postResponses(t, srv, `{"model":"stub","input":"a"}`, alice))

	if w := postResponses(t, srv, `{"model":"stub","input":"b","previous_response_id":"`+a.ID+`"}`, bob); w.Code != http.StatusNotFound {
		t.Fatalf("another owner chained onto the response: %d", w.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/responses/"+a.ID, nil).WithContext(bob)
	req.SetPathValue("id", a.ID)
	w := httptest.NewRecorder()
	srv.handleGetResponse(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("another owner read the response: %d", w.Code)
	}
	if w := postResponses(t, srv, `{"model":"stub","input":"b","previous_response_id":"`+a.ID+`"}`, alice); w.Code != http.StatusOK {
		t.Fatalf("owner could not chain: %d %s", w.Code, w.Body.String())
	}
}

func TestResponses_SameMessageSameAddress(t *testing.T) {
	t.Parallel()
	srv := newResponsesTestServer(t, NewStubProvider("stub", "same"))
	a := decodeResponseObject(t, postResponses(t, srv, `{"model":"stub","input":"identical"}`, nil))
	b := decodeResponseObject(t, postResponses(t, srv, `{"model":"stub","input":"identical"}`, nil))
	if a.Cogos.Input[0].Address != b.Cogos.Input[0].Address {
		t.Fatalf("same input stored under two addresses")
	}
	if a.Cogos.Output[0].Address != b.Cogos.Output[0].Address {
		t.Fatalf("same output stored under two addresses despite different item ids")
	}
	if a.Cogos.LedgerRef == b.Cogos.LedgerRef {
		t.Fatalf("two responses share one ledger event")
	}
}

// ── tier-agnostic resolution ────────────────────────────────────────────────

type mapHolder map[string][]byte

func (m mapHolder) get(a string) ([]byte, bool)  { b, ok := m[a]; return b, ok }
func (m mapHolder) put(a string, b []byte) error { m[a] = b; return nil }

func TestContentResolver_VerifiesAndPromotes(t *testing.T) {
	t.Parallel()
	hot, warm, cold := mapHolder{}, mapHolder{}, mapHolder{}
	cr := &contentResolver{holders: []contentHolder{hot, warm, cold}}

	content := []byte(`{"role":"user"}`)
	addr := hashBytes(content)
	cold[addr] = content
	warm[addr] = []byte(`tampered`) // wrong bytes under the right address

	got, ok := cr.get(addr)
	if !ok || string(got) != string(content) {
		t.Fatalf("get = %q, %v", got, ok)
	}
	if string(hot[addr]) != string(content) || string(warm[addr]) != string(content) {
		t.Fatalf("content not promoted under the same address: hot=%q warm=%q", hot[addr], warm[addr])
	}
	if _, ok := cr.get(hashBytes([]byte("missing"))); ok {
		t.Fatalf("resolved content no tier holds")
	}
}

// ── streaming ────────────────────────────────────────────────────────────────

type sseEvent struct {
	name string
	data map[string]any
}

func parseSSE(t *testing.T, body string) []sseEvent {
	t.Helper()
	var out []sseEvent
	for _, frame := range strings.Split(body, "\n\n") {
		frame = strings.TrimSpace(frame)
		if frame == "" {
			continue
		}
		var ev sseEvent
		for _, line := range strings.Split(frame, "\n") {
			switch {
			case strings.HasPrefix(line, "event: "):
				ev.name = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev.data); err != nil {
					t.Fatalf("bad data line %q: %v", line, err)
				}
			}
		}
		out = append(out, ev)
	}
	return out
}

func TestResponses_Streaming_TextEvents(t *testing.T) {
	t.Parallel()
	stub := NewStubProvider("stub", "")
	stub.chunks = []string{"Hel", "lo"}
	srv := newResponsesTestServer(t, stub)

	w := postResponses(t, srv, `{"model":"stub","input":"hi","stream":true}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content type %q", ct)
	}
	events := parseSSE(t, w.Body.String())
	var names []string
	var text strings.Builder
	for i, ev := range events {
		names = append(names, ev.name)
		if ev.data["type"] != ev.name {
			t.Fatalf("event %d: type %v != event name %q", i, ev.data["type"], ev.name)
		}
		if seq, _ := ev.data["sequence_number"].(float64); int(seq) != i {
			t.Fatalf("event %d has sequence_number %v", i, ev.data["sequence_number"])
		}
		if ev.name == "response.output_text.delta" {
			text.WriteString(ev.data["delta"].(string))
		}
	}
	want := []string{
		"response.created", "response.in_progress",
		"response.output_item.added", "response.content_part.added",
		"response.output_text.delta", "response.output_text.delta",
		"response.output_text.done", "response.content_part.done",
		"response.output_item.done", "response.completed",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v\nwant   %v", names, want)
	}
	if text.String() != "Hello" {
		t.Fatalf("streamed text %q", text.String())
	}
	final := events[len(events)-1].data["response"].(map[string]any)
	if final["status"] != "completed" {
		t.Fatalf("final status %v", final["status"])
	}
	cg, _ := final["cogos"].(map[string]any)
	if cg == nil || len(cg["ledger_ref"].(string)) != 64 {
		t.Fatalf("completed event lacks the ledger binding: %v", final["cogos"])
	}

	// The streamed response is chainable straight away.
	id := final["id"].(string)
	stub.chunks = nil
	stub.response = "again"
	next := decodeResponseObject(t, postResponses(t, srv, `{"model":"stub","input":"more","previous_response_id":"`+id+`"}`, nil))
	if outputText(next) != "again" {
		t.Fatalf("chained after stream: %q", outputText(next))
	}
	var sawPrior bool
	for _, m := range stub.lastRequest.Messages {
		if m.Role == "assistant" && m.Content == "Hello" {
			sawPrior = true
		}
	}
	if !sawPrior {
		t.Fatalf("streamed answer not in the rebuilt context: %+v", stub.lastRequest.Messages)
	}
}

func TestResponses_Streaming_FunctionCallEvents(t *testing.T) {
	t.Parallel()
	stub := NewStubProvider("stub", "")
	stub.chunks = []string{""}
	stub.toolCalls = []ToolCall{{ID: "call_9", Name: "lookup", Arguments: `{"q":"x"}`}}
	srv := newResponsesTestServer(t, stub)

	w := postResponses(t, srv, `{"model":"stub","input":"go","stream":true,
		"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]}`, nil)
	events := parseSSE(t, w.Body.String())
	var sawArgsDone bool
	var doneItem map[string]any
	for _, ev := range events {
		switch ev.name {
		case "response.function_call_arguments.done":
			sawArgsDone = ev.data["arguments"] == `{"q":"x"}`
		case "response.output_item.done":
			if it := ev.data["item"].(map[string]any); it["type"] == "function_call" {
				doneItem = it
			}
		}
	}
	if !sawArgsDone || doneItem == nil || doneItem["call_id"] != "call_9" || doneItem["name"] != "lookup" {
		t.Fatalf("function call events wrong: argsDone=%v item=%v\n%s", sawArgsDone, doneItem, w.Body.String())
	}
	if last := events[len(events)-1]; last.name != "response.completed" {
		t.Fatalf("last event %q", last.name)
	}
}

// ── refusals ─────────────────────────────────────────────────────────────────

func TestResponses_UnsupportedFeaturesAre400(t *testing.T) {
	t.Parallel()
	srv := newResponsesTestServer(t, NewStubProvider("stub", "x"))
	cases := map[string]string{
		"conversation":   `{"model":"stub","input":"a","conversation":"conv_1"}`,
		"background":     `{"model":"stub","input":"a","background":true}`,
		"hosted tool":    `{"model":"stub","input":"a","tools":[{"type":"web_search"}]}`,
		"input_file":     `{"model":"stub","input":[{"role":"user","content":[{"type":"input_file","file_id":"f"}]}]}`,
		"json_schema":    `{"model":"stub","input":"a","text":{"format":{"type":"json_schema","name":"x","schema":{}}}}`,
		"no input":       `{"model":"stub"}`,
		"bad item type":  `{"model":"stub","input":[{"type":"item_reference","id":"x"}]}`,
		"malformed json": `{"model":`,
	}
	for name, body := range cases {
		w := postResponses(t, srv, body, nil)
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d; body=%s", name, w.Code, w.Body.String())
			continue
		}
		var e struct {
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil || e.Error.Type != "invalid_request_error" || e.Error.Message == "" {
			t.Errorf("%s: error body %s", name, w.Body.String())
		}
	}
}

func TestResponses_UnknownPreviousIs404(t *testing.T) {
	t.Parallel()
	srv := newResponsesTestServer(t, NewStubProvider("stub", "x"))
	w := postResponses(t, srv, `{"model":"stub","input":"a","previous_response_id":"resp_nope"}`, nil)
	if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "previous_response_not_found") {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
}

func TestResponses_SourceLabel(t *testing.T) {
	t.Parallel()
	stub := NewStubProvider("stub", "x")
	srv := newResponsesTestServer(t, stub)
	decodeResponseObject(t, postResponses(t, srv, `{"model":"stub","input":"a"}`, nil))
	if got := stub.lastRequest.Metadata.Source; got != "http-responses" {
		t.Fatalf("source = %q; want http-responses", got)
	}
}
