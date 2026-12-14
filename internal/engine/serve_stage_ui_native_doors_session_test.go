// serve_stage_ui_native_doors_session_test.go — review round 1, S3: MCP
// sessions on the key door are bound to the key that created them.
package engine

import (
	"context"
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

// A tool call runs as the key that presented it: the link the backend sees in
// the call's context is the presenting key's link, per session, and a session
// cannot be borrowed by another key to run as its owner.
func TestNativeDoors_ToolCallAttributionMatchesPresentingKey(t *testing.T) {
	f := newNativeFixture(t, StageUIUpstreamNone, true)
	tbl, err := NewConnectorBindingStore("", []byte("synthetic-binding-hmac-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tbl.Import(ConnectorBindingImport{IDHash: tbl.IDHash("CW-1A2B"), Room: "r-one", LastUsedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.StageRoomMap().Write(map[string]string{"r-one": f.roomA}, "test"); err != nil {
		t.Fatal(err)
	}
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
			t.Errorf("post %d ran as link %q, want the presenting key's %q", i, last, want)
		}
	}
	// B presenting A's session id gets no call through, so it cannot make a
	// post that runs as A.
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
