// serve_stage_ui_native_doors_session_test.go — review round 1, S3: MCP
// sessions on the key door are bound to the key that created them.
package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type sdkProbeCtxKey struct{}

type sdkProbeIn struct{}
type sdkProbeOut struct {
	Who string `json:"who"`
}

type headerRT struct {
	who  *atomic.Value
	base http.RoundTripper
}

func (h headerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Probe-Who", h.who.Load().(string))
	return h.base.RoundTrip(r)
}

// Where does go-sdk v1.5.0 take a tool handler's context values from: the
// request that carried the initialize call, or the request that carries each
// call? The door's design (one attribution per session, set at initialize, or
// re-set per request) depends on the answer, so it is measured here, not read.
func TestSDKToolContextValuesComeFrom(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "probe", Version: "1"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "who"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ sdkProbeIn) (*mcp.CallToolResult, sdkProbeOut, error) {
		v, _ := ctx.Value(sdkProbeCtxKey{}).(string)
		return nil, sdkProbeOut{Who: v}, nil
	})
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{DisableLocalhostProtection: true})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), sdkProbeCtxKey{}, r.Header.Get("X-Probe-Who"))
		h.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(ts.Close)

	var who atomic.Value
	who.Store("initialize-request")
	c := mcp.NewClient(&mcp.Implementation{Name: "probe-client", Version: "1"}, nil)
	sess, err := c.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   ts.URL,
		HTTPClient: &http.Client{Transport: headerRT{who: &who, base: http.DefaultTransport}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	who.Store("call-request")
	res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "who"})
	if err != nil {
		t.Fatal(err)
	}
	got := probeResultText(res)
	t.Logf("tool handler saw context value from: %s", got)
	if got != `{"who":"initialize-request"}` {
		t.Fatalf("tool handler context came from %s; the door's session binding assumes the initialize request", got)
	}
}

// listBody is a tools/list call, sent raw so a test chooses the key and the
// session id independently of the client's own.
const listBody = `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`

func (f *nativeFixture) rawSession(method, key, sid string) (int, string) {
	f.t.Helper()
	hdr := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
	if sid != "" {
		hdr[stageMCPSessionHeader] = sid
	}
	body := listBody
	if method != http.MethodPost {
		body = ""
		if method == http.MethodGet {
			// A GET opens the SSE stream and would block; the door refuses
			// before the SDK for every case tested with it.
			hdr["Accept"] = "text/event-stream"
		}
	}
	code, out, _ := f.raw(method, "/mcp-connector/"+key+"/mcp", hdr, body)
	return code, out
}

func (f *nativeFixture) linkID(key string) string {
	f.t.Helper()
	l, ok := f.links.Resolve(key)
	if !ok {
		f.t.Fatalf("key %q does not resolve", key)
	}
	return l.LinkID
}

// A session is bound to the key that opened it: another key, no key, a wrong
// key and an expired key are refused with the Stage's 403 body; the opening
// key is served; after that key is revoked the next request is refused and the
// session ends.
func TestNativeDoors_SessionBoundToKey(t *testing.T) {
	f := newNativeFixture(t, StageUIUpstreamNone, true)
	sess := f.connect(nativeKeyWeb)
	sid := sess.ID()
	if sid == "" {
		t.Fatal("the session has no id")
	}
	refused := string(stageConnectorKeyRefusal)

	for name, key := range map[string]string{"key B": nativeKeyWebB, "no key": "", "unknown key": nativeKeyBad, "another actor's key": nativeKeyOther} {
		for _, method := range []string{http.MethodPost, http.MethodDelete} {
			if code, body := f.rawSession(method, key, sid); code != 403 || body != refused {
				t.Errorf("%s with A's session, %s = %d %q, want the Stage's 403", name, method, code, body)
			}
		}
	}
	// The refusals changed nothing: A still works, on the client's own session.
	if code, body := f.rawSession(http.MethodPost, nativeKeyWeb, sid); code != 200 || !strings.Contains(body, "post_message") {
		t.Fatalf("key A with its own session = %d %q, want the tool list", code, body)
	}
	if got := f.call(sess, "memory_search", map[string]any{"query": "nothing"}); !strings.Contains(got, `"results"`) {
		t.Fatalf("A's client after the refusals: %s", got)
	}
	// An id nobody holds is the SDK's 404, with either key.
	for _, key := range []string{nativeKeyWeb, nativeKeyWebB} {
		if code, _ := f.rawSession(http.MethodPost, key, "no-such-session"); code != 404 {
			t.Errorf("unknown session id with %s = %d, want 404", key[len(key)-2:], code)
		}
	}
	if n := f.doors().sessions.len(); n != 1 {
		t.Fatalf("the door tracks %d sessions, want 1", n)
	}

	// B has a session of its own, and it is bound to B.
	sessB := f.connect(nativeKeyWebB)
	if code, body := f.rawSession(http.MethodPost, nativeKeyWeb, sessB.ID()); code != 403 || body != refused {
		t.Errorf("key A with B's session = %d %q, want the Stage's 403", code, body)
	}

	// Revoke A: its next request is refused, and the session ends with it.
	if _, err := f.links.Revoke(f.linkID(nativeKeyWeb)); err != nil {
		t.Fatal(err)
	}
	if code, body := f.rawSession(http.MethodPost, nativeKeyWeb, sid); code != 403 || body != refused {
		t.Fatalf("revoked key A with its session = %d %q, want the Stage's 403", code, body)
	}
	if _, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "memory_search", Arguments: map[string]any{"query": "x"}}); err == nil {
		t.Error("A's client could still call a tool after its key was revoked")
	}
	// B, still live, is not affected and cannot revive A's session.
	if code, _ := f.rawSession(http.MethodPost, nativeKeyWebB, sid); code != 404 {
		t.Errorf("key B with A's ended session = %d, want 404", code)
	}
	if got := f.call(sessB, "memory_search", map[string]any{"query": "nothing"}); !strings.Contains(got, `"results"`) {
		t.Errorf("B's session after A's revocation: %s", got)
	}
}

// DELETE ends the session and its record; the door's table holds nothing for
// an id after the SDK session is gone, however it ended.
func TestNativeDoors_SessionRecordEnds(t *testing.T) {
	f := newNativeFixture(t, StageUIUpstreamNone, true)
	doors := f.doors()

	sess := f.connect(nativeKeyWeb)
	sid := sess.ID()
	if code, _ := f.rawSession(http.MethodDelete, nativeKeyWebB, sid); code != 403 {
		t.Fatalf("DELETE with another key = %d, want 403", code)
	}
	if code, _ := f.rawSession(http.MethodDelete, nativeKeyWeb, sid); code != 204 {
		t.Fatalf("DELETE with the bound key = %d, want 204", code)
	}
	if doors.sessions.len() != 0 {
		t.Fatalf("record survived DELETE: %d", doors.sessions.len())
	}
	if code, _ := f.rawSession(http.MethodPost, nativeKeyWeb, sid); code != 404 {
		t.Fatalf("a deleted session = %d, want 404", code)
	}

	// Ended on the server side (idle timeout, transport close): the watcher
	// drops the record.
	sess2 := f.connect(nativeKeyWeb)
	if doors.sessions.len() != 1 {
		t.Fatalf("records = %d, want 1", doors.sessions.len())
	}
	closeStageSession(f.m, sess2.ID())
	deadline := time.Now().Add(5 * time.Second)
	for doors.sessions.len() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := doors.sessions.len(); n != 0 {
		t.Fatalf("record survived the end of its session: %d", n)
	}
}

// The record is capped; the oldest goes first and its SDK session goes with it.
func TestStageSessionTable_CapEvictsOldest(t *testing.T) {
	tb := newStageSessionTable(3)
	for _, id := range []string{"s1", "s2", "s3"} {
		if ev := tb.bind(id, "h-"+id); ev != "" {
			t.Fatalf("bind %s evicted %q below the cap", id, ev)
		}
	}
	if ev := tb.bind("s4", "h-s4"); ev != "s1" {
		t.Fatalf("evicted %q, want the oldest, s1", ev)
	}
	if tb.len() != 3 || tb.check("s1", "h-s1") != stageSessionUnknown || tb.check("s4", "h-s4") != stageSessionBound ||
		tb.check("s4", "other") != stageSessionMismatch {
		t.Fatalf("table state wrong after eviction (len %d)", tb.len())
	}
	if ev := tb.bind("s4", "h-s4"); ev != "" || tb.len() != 3 {
		t.Fatalf("rebinding an id evicted %q (len %d)", ev, tb.len())
	}
	tb.drop("s2")
	if tb.len() != 2 {
		t.Fatalf("len %d after drop", tb.len())
	}
}

// doors returns the native doors the fixture's listener serves.
func (f *nativeFixture) doors() *stageNativeDoors {
	f.t.Helper()
	if f.native == nil {
		f.t.Fatal("the listener has no native doors")
	}
	return f.native
}

// The link a tool call's backend sees equals the link of the key that
// presented the call, and a session cannot be borrowed by another key.
//
// What is measured, and why it holds: the SDK runs a session's tool handlers
// with the context of the request that carried initialize
// (TestSDKToolContextValuesComeFrom), so the link the backend reads is the one
// the session was OPENED under, not one resolved for the call's own request.
// It equals the presenting key's link because the door serves a request on a
// session only when that request's resolved hash and link id both match what
// was recorded at initialize; anything else is refused before the SDK is
// reached (this test's last step, and TestNativeDoors_SessionBoundToLinkIdentity
// for the re-imported token). The test does not show the backend re-reads the
// presenting key on each call; it does not.
func TestNativeDoors_ToolCallAttributionMatchesPresentingKey(t *testing.T) {
	f := newNativeFixture(t, StageUIUpstreamNone, true)
	tbl, err := NewConnectorBindingStore("", []byte("synthetic-binding-hmac-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tbl.Import(ConnectorBindingImport{IDHash: tbl.IDHash("CW-1A2B"), Room: "r-one", LastUsedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.StageRoomMap().WriteWithAccess(testAttemptA, map[string]string{"r-one": f.roomA}, map[string]StageRoomAccess{"r-one": {}}, "test"); err != nil {
		t.Fatal(err)
	}
	f.memberKey("claude-web", "r-one") // in both home keys' scope
	if _, err := f.own.Set(StageWritesSubject, StageOwnerKernel, 0, "test", "attribution test"); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen []string
	f.m.SetStageBackend(&StageBackend{
		Rooms:    f.rooms,
		Bindings: &stageMappedBindings{bindings: func() *ConnectorBindingStore { return tbl }, roomMap: f.s.StageRoomMap(), rooms: f.rooms},
		Attribute: func(ctx context.Context) (StageAttribution, bool) {
			id, _ := stageKeyLinkFromContext(ctx)
			mu.Lock()
			seen = append(seen, id)
			mu.Unlock()
			return stageAttributionFromContext(ctx)
		},
		KernelMayWrite: f.own.KernelMayWrite,
	})
	post := func(sess *mcp.ClientSession) string {
		return f.call(sess, "post_message", map[string]any{"binding_id": "CW-1A2B", "text": "hello", "turn": "none"})
	}
	a, b := f.connect(nativeKeyWeb), f.connect(nativeKeyWebB)
	for i, tc := range []struct {
		sess *mcp.ClientSession
		key  string
	}{{a, nativeKeyWeb}, {b, nativeKeyWebB}, {a, nativeKeyWeb}} {
		if got := post(tc.sess); !strings.Contains(got, `"message_id"`) {
			t.Fatalf("post %d: %s", i, got)
		}
		mu.Lock()
		last := seen[len(seen)-1]
		mu.Unlock()
		if want := f.linkID(tc.key); last != want {
			t.Errorf("post %d: the backend saw the initialise-time link %q, want the presenting key's %q (they must agree: the door refuses a request whose link differs from the session's)", i, last, want)
		}
	}
	// B presenting A's session id gets no call through (the door refuses it
	// before the SDK), so it cannot make a post that the backend would see
	// under A's initialise-time link.
	mu.Lock()
	before := len(seen)
	mu.Unlock()
	hdr := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream", stageMCPSessionHeader: a.ID()}
	call := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"post_message","arguments":{"binding_id":"CW-1A2B","text":"borrowed","turn":"none"}}}`
	if code, body, _ := f.raw(http.MethodPost, "/mcp-connector/"+nativeKeyWebB+"/mcp", hdr, call); code != 403 {
		t.Errorf("B's call on A's session = %d %q, want 403", code, body)
	}
	mu.Lock()
	after := len(seen)
	mu.Unlock()
	if after != before {
		t.Errorf("a refused call reached the backend (%d -> %d attributions)", before, after)
	}
}

// ─── session binding on link identity, per-key cap, no key oracle ────────

// A session is bound to the link that opened it, not only to the key's hash:
// revoke the link, import the same token again (a new link id), and the old
// session is refused with the Stage's 403 and ended, while a fresh initialise
// with the same key works.
func TestNativeDoors_SessionBoundToLinkIdentity(t *testing.T) {
	f := newNativeFixture(t, StageUIUpstreamNone, true)
	refused := string(stageConnectorKeyRefusal)
	sess := f.connect(nativeKeyWeb)
	sid := sess.ID()
	oldLink := f.linkID(nativeKeyWeb)
	if code, body := f.rawSession(http.MethodPost, nativeKeyWeb, sid); code != 200 || !strings.Contains(body, "post_message") {
		t.Fatalf("before the revocation: %d %q", code, body)
	}
	if n := f.doors().sessions.len(); n != 1 {
		t.Fatalf("records = %d, want 1", n)
	}

	if _, err := f.links.Revoke(oldLink); err != nil {
		t.Fatal(err)
	}
	if _, err := f.links.Import(ShareLinkImport{Kind: ShareLinkKindShare, Surface: "stage/home/claude-web", Actor: "claude-web",
		Role: "guest", Scope: []string{"stage:home"}, IntegrityHash: sha256Hex(nativeKeyWeb)}, ""); err != nil {
		t.Fatalf("re-importing the token: %v", err)
	}
	if newLink := f.linkID(nativeKeyWeb); newLink == oldLink {
		t.Fatalf("the re-imported token kept link id %s; the test needs a new one", oldLink)
	}

	// The old session, presented with the same (now re-imported) key: 403, and
	// it ends.
	if code, body := f.rawSession(http.MethodPost, nativeKeyWeb, sid); code != 403 || body != refused {
		t.Fatalf("old session after the token was re-imported = %d %q, want the Stage's 403", code, body)
	}
	if n := f.doors().sessions.len(); n != 0 {
		t.Fatalf("the record survived: %d", n)
	}
	if code, _ := f.rawSession(http.MethodPost, nativeKeyWeb, sid); code != 404 {
		t.Errorf("the ended session = %d, want 404", code)
	}
	if _, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "memory_search", Arguments: map[string]any{"query": "x"}}); err == nil {
		t.Error("the old client could still call a tool")
	}

	// A fresh initialise under the new link works, and is bound to it.
	sess2 := f.connect(nativeKeyWeb)
	if got := f.call(sess2, "memory_search", map[string]any{"query": "nothing"}); !strings.Contains(got, `"results"`) {
		t.Fatalf("fresh session after the re-import: %s", got)
	}
	if code, _ := f.rawSession(http.MethodPost, nativeKeyWeb, sess2.ID()); code != 200 {
		t.Errorf("fresh session's own key = %d", code)
	}
}

// One key cannot push another key's sessions out below the global cap: a key
// at its per-key cap evicts its own oldest.
func TestStageSessionTable_PerKeyCap(t *testing.T) {
	tb := newStageSessionTable(10)
	tb.perKey = 3
	for _, id := range []string{"a1", "a2", "a3"} {
		if ev := tb.bindLink(id, "hA", "lA"); ev != "" {
			t.Fatalf("bind %s evicted %q below the per-key cap", id, ev)
		}
	}
	for _, id := range []string{"b1", "b2"} {
		if ev := tb.bindLink(id, "hB", "lB"); ev != "" {
			t.Fatalf("bind %s evicted %q", id, ev)
		}
	}
	if ev := tb.bindLink("a4", "hA", "lA"); ev != "a1" {
		t.Fatalf("A's fourth session evicted %q, want A's oldest, a1", ev)
	}
	if ev := tb.bindLink("a5", "hA", "lA"); ev != "a2" {
		t.Fatalf("A's fifth session evicted %q, want a2", ev)
	}
	for i := 0; i < 20; i++ {
		if ev := tb.bindLink(fmt.Sprintf("a-more-%d", i), "hA", "lA"); strings.HasPrefix(ev, "b") {
			t.Fatalf("A's session evicted B's %q", ev)
		}
	}
	for _, id := range []string{"b1", "b2"} {
		if tb.checkLinkID(id, "hB", "lB") != stageSessionBound {
			t.Errorf("B's %s is gone", id)
		}
	}
	if n := tb.len(); n != 3+2 {
		t.Fatalf("table holds %d, want 3 of A + 2 of B", n)
	}
	// Rebinding a known id evicts nothing.
	if ev := tb.bindLink("b1", "hB", "lB"); ev != "" {
		t.Fatalf("rebind evicted %q", ev)
	}

	// The global cap stays as a backstop for keys under their own cap.
	g := newStageSessionTable(4)
	g.perKey = 3
	for _, b := range []struct{ id, h string }{{"x1", "hX"}, {"x2", "hX"}, {"x3", "hX"}, {"y1", "hY"}} {
		g.bindLink(b.id, b.h, "l")
	}
	if ev := g.bindLink("z1", "hZ", "l"); ev != "x1" || g.len() != 4 {
		t.Fatalf("global backstop evicted %q (len %d), want the oldest, x1", ev, g.len())
	}
}

// At the door: a key that opens more than stageDoorSessionsPerKey sessions
// loses its own oldest, and another key's session is untouched.
func TestNativeDoors_PerKeySessionCapAtTheDoor(t *testing.T) {
	f := newNativeFixture(t, StageUIUpstreamNone, true)
	b := f.connect(nativeKeyWebB)
	first := f.connect(nativeKeyWeb)
	var last *mcp.ClientSession
	for i := 1; i < stageDoorSessionsPerKey+1; i++ {
		last = f.connect(nativeKeyWeb)
	}
	if n := f.doors().sessions.len(); n != stageDoorSessionsPerKey+1 {
		t.Fatalf("door tracks %d sessions, want %d of A plus B's one", n, stageDoorSessionsPerKey+1)
	}
	if code, _ := f.rawSession(http.MethodPost, nativeKeyWeb, first.ID()); code != 404 {
		t.Errorf("A's oldest session = %d, want 404 (evicted)", code)
	}
	if code, body := f.rawSession(http.MethodPost, nativeKeyWeb, last.ID()); code != 200 || !strings.Contains(body, "post_message") {
		t.Errorf("A's newest session = %d %q", code, body)
	}
	if code, body := f.rawSession(http.MethodPost, nativeKeyWebB, b.ID()); code != 200 || !strings.Contains(body, "post_message") {
		t.Errorf("B's session after A filled its cap = %d %q, want served", code, body)
	}
}

// With no MCP server behind the door, a valid key and an invalid one get the
// same answer, so the status says nothing about which keys are live.
func TestNativeDoors_NoMCPServerNoKeyOracle(t *testing.T) {
	links := NewShareLinkStoreWithLedger("")
	links.appendEvent = func(string, string, *EventEnvelope) error { return nil }
	imp := func(kind, surface, actor, tok string) *ShareLink {
		l, err := links.Import(ShareLinkImport{Kind: kind, Surface: surface, Actor: actor, Role: "guest",
			Scope: []string{"stage:home"}, IntegrityHash: sha256Hex(tok)}, "")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	imp(ShareLinkKindShare, "stage/home/claude-web", "claude-web", nativeKeyWeb)
	imp(ShareLinkKindShare, "stage/home/vroku", "vroku", nativeKeyOther)
	revoked := imp(ShareLinkKindShare, "stage/home/claude-web-b", "claude-web", nativeKeyWebB)
	if _, err := links.Revoke(revoked.LinkID); err != nil {
		t.Fatal(err)
	}
	c := StageUIConfig{Upstream: StageUIUpstreamNone, NativeDoors: true, nativeMCP: func() *MCPServer { return nil }}
	c.shareLinks = func() *ShareLinkStore { return links }
	h := stageUIHandlerOf(t, c)

	type answer struct {
		code int
		body string
	}
	var got []answer
	keys := []string{nativeKeyWeb, nativeKeyBad, nativeKeyOther, nativeKeyWebB, nativeKeyGuest}
	for _, key := range keys {
		for _, method := range []string{http.MethodPost, http.MethodGet} {
			rec := ownedRequest(t, h, method, "/mcp-connector/"+key+"/mcp", map[string]string{stageMCPSessionHeader: "some-session"})
			got = append(got, answer{rec.Code, rec.Body.String()})
		}
	}
	for i, a := range got {
		if a != got[0] {
			t.Errorf("answer %d (key %s) = %+v, differs from the valid key's %+v", i/2, keys[i/2], a, got[0])
		}
	}
	if got[0].code != http.StatusNotFound {
		t.Errorf("the no-server answer is %+v, want the listener's 404", got[0])
	}
	// Contrast: with a server behind the door an invalid key is the Stage's 403,
	// so a test passing here is not a test of a door that answers 404 to everyone.
	f := newNativeFixture(t, StageUIUpstreamNone, true)
	if code, _, _ := f.raw("POST", "/mcp-connector/"+nativeKeyBad+"/mcp", nil, "{}"); code != 403 {
		t.Fatalf("invalid key with a server = %d, want 403", code)
	}
}

// orderRW records what the door's session table held at the instant the first
// byte (WriteHeader, Write or Flush) reached the underlying writer.
type orderRW struct {
	mu       sync.Mutex
	rec      *httptest.ResponseRecorder
	d        *stageNativeDoors
	hash     string
	events   []string
	sidFirst string
	bound    bool
	recorded bool
}

func (w *orderRW) first(what string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.recorded {
		return
	}
	w.recorded = true
	w.events = append(w.events, what)
	w.sidFirst = w.rec.Header().Get(stageMCPSessionHeader)
	w.bound = w.sidFirst != "" && w.d.sessions.check(w.sidFirst, w.hash) == stageSessionBound
}

func (w *orderRW) Header() http.Header { return w.rec.Header() }
func (w *orderRW) WriteHeader(c int) {
	w.first("WriteHeader")
	w.rec.WriteHeader(c)
}
func (w *orderRW) Write(p []byte) (int, error) {
	w.first("Write")
	return w.rec.Write(p)
}
func (w *orderRW) Flush() {
	w.first("Flush")
	w.rec.Flush()
}

// The session record exists before any response byte: when the first
// WriteHeader, Write or Flush reaches the writer under the door, the session id
// the response carries is already bound to the key in the table.
func TestNativeDoors_SessionRecordExistsBeforeFirstByte(t *testing.T) {
	f := newNativeFixture(t, StageUIUpstreamNone, true)
	d := f.doors()
	const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"order-test","version":"1"}}}`
	path := "/mcp-connector/" + nativeKeyWeb + "/mcp"
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(initBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	rw := &orderRW{rec: httptest.NewRecorder(), d: d, hash: sha256Hex(nativeKeyWeb)}
	if !d.serve(rw, req, path) {
		t.Fatal("the door did not serve the request")
	}
	t.Cleanup(func() { closeStageSession(f.m, rw.rec.Header().Get(stageMCPSessionHeader)) })
	if !rw.recorded {
		t.Fatal("no byte reached the writer; the test is vacuous")
	}
	if rw.rec.Code != 200 {
		t.Fatalf("initialize = %d %s", rw.rec.Code, rw.rec.Body.String())
	}
	if rw.sidFirst == "" {
		t.Fatalf("at the first %s the response carried no session id yet", rw.events[0])
	}
	if !rw.bound {
		t.Fatalf("at the first %s (session %s) the table did not hold the binding: the client could use the id ahead of its record", rw.events[0], rw.sidFirst)
	}
}

// A door URL with a query string (a client may append one) reaches the door:
// the key comes from the path alone.
func TestNativeDoors_QueryStringReachesTheDoor(t *testing.T) {
	f := newNativeFixture(t, StageUIUpstreamNone, true)
	c := mcp.NewClient(&mcp.Implementation{Name: "native-doors-query", Version: "1"}, nil)
	sess, err := c.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   "http://" + f.addr + "/mcp-connector/" + nativeKeyWeb + "/mcp?client=claude&v=2",
		HTTPClient: f.client(),
	}, nil)
	if err != nil {
		t.Fatalf("connect with a query string: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	if got := f.call(sess, "memory_search", map[string]any{"query": "nothing"}); !strings.Contains(got, `"results"`) {
		t.Fatalf("tool call through a door URL with a query: %s", got)
	}
	// An invalid key with a query is still the Stage's 403, not a route miss.
	code, body, _ := f.raw("POST", "/mcp-connector/"+nativeKeyBad+"/mcp?client=claude", map[string]string{"Content-Type": "application/json"}, "{}")
	if code != 403 || body != string(stageConnectorKeyRefusal) {
		t.Errorf("invalid key with a query = %d %q, want the Stage's 403", code, body)
	}
	// And the valid key with a query on a raw request is served.
	if code, body := f.rawQuery(nativeKeyWeb, "?x=1"); code == 403 || code == 404 {
		t.Errorf("valid key with a query, raw initialize = %d %q", code, body)
	}
}

func (f *nativeFixture) rawQuery(key, q string) (int, string) {
	f.t.Helper()
	const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"q","version":"1"}}}`
	code, body, hdr := f.raw(http.MethodPost, "/mcp-connector/"+key+"/mcp"+q,
		map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}, initBody)
	if sid := hdr.Get(stageMCPSessionHeader); sid != "" {
		closeStageSession(f.m, sid)
	}
	return code, body
}
