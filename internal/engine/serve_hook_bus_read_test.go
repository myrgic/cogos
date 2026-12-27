package engine

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Everything here is in-process and synthetic: grants minted on the test
// server's own registry, requests served by the in-memory handler.

// canaryRead sends GET target the way the doc-activity canary does: the grant
// in X-Cogos-Grant and Accept-Encoding: identity, nothing else.
func canaryRead(srv *Server, method, target, tok string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set(GrantHeaderName, tok)
	req.Header.Set("Accept-Encoding", "identity")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

const canaryTarget = hookCanaryEventsPath + "?after_seq=0"

func TestHookGrant_CanaryBusRead_Allowed(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	tok := hookTestGrant(t, srv)
	for _, target := range []string{canaryTarget, hookCanaryEventsPath + "?after_seq=42"} {
		w := canaryRead(srv, http.MethodGet, target, tok)
		if got := gateRefusal(w); got != "" {
			t.Fatalf("GET %s as the hook grant refused (%s); want it through", target, got)
		}
		if w.Code != http.StatusOK {
			t.Errorf("GET %s as the hook grant = %d, want 200 (body %q)", target, w.Code, w.Body.String())
		}
	}
}

func TestHookGrant_CanaryBusRead_Refusals(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	hook := hookTestGrant(t, srv)
	otherSurface := mintScopedTestGrant(t, srv, "stage-studio", ScopeHook)
	// A hook-surface grant without the hook scope, on its own server: the
	// registry keeps one live grant per surface.
	srv2 := newScopeRoutesTestServer(t)
	hookNoScope := mintScopedTestGrant(t, srv2, hookGrantSurface, ScopeRelaySend)

	cases := []struct {
		name, method, target, tok string
		srv                       *Server
	}{
		{"another bus", http.MethodGet, "/v1/bus/bus_doc_activity/events?after_seq=0", hook, srv},
		{"another surface", http.MethodGet, canaryTarget, otherSurface, srv},
		{"hook surface without the hook scope", http.MethodGet, canaryTarget, hookNoScope, srv2},
		{"encoded slash", http.MethodGet, "/v1/bus/bus_doc_activity_canary%2Fevents?after_seq=0", hook, srv},
		{"dot-dot segment", http.MethodGet, hookCanaryEventsPath + "/../events?after_seq=0", hook, srv},
		{"dot-dot to another bus", http.MethodGet, "/v1/bus/bus_doc_activity_canary/events/../../bus_doc_activity/events?after_seq=0", hook, srv},
		{"stream", http.MethodGet, "/v1/bus/bus_doc_activity_canary/stream?after_seq=0", hook, srv},
		{"stream no query", http.MethodGet, "/v1/bus/bus_doc_activity_canary/stream", hook, srv},
		{"stats", http.MethodGet, "/v1/bus/bus_doc_activity_canary/stats", hook, srv},
		{"per-seq read", http.MethodGet, hookCanaryEventsPath + "/1", hook, srv},
		{"trailing slash", http.MethodGet, hookCanaryEventsPath + "/?after_seq=0", hook, srv},
		{"cross-bus search", http.MethodGet, "/v1/bus/events?bus_id=" + hookCanaryBus, hook, srv},
		{"peer awareness", http.MethodGet, "/v1/peer-awareness?sid=x", hook, srv},
		{"no query", http.MethodGet, hookCanaryEventsPath, hook, srv},
		{"extra query parameter", http.MethodGet, canaryTarget + "&limit=100000", hook, srv},
		{"other cursor name", http.MethodGet, hookCanaryEventsPath + "?after=0", hook, srv},
		{"negative cursor", http.MethodGet, hookCanaryEventsPath + "?after_seq=-1", hook, srv},
		{"HEAD", http.MethodHead, canaryTarget, hook, srv},
	}
	for _, c := range cases {
		w := canaryRead(c.srv, c.method, c.target, c.tok)
		if got := gateRefusal(w); got != "insufficient_scope" {
			t.Errorf("%s: %s %s = %d %q; want 403 insufficient_scope", c.name, c.method, c.target, w.Code, got)
		}
	}

	// No write: the read allowance gives the hook grant nothing on the bus
	// write routes beyond serve_hook_scope.go's exact-shape sends.
	for _, target := range []string{"/v1/bus/open", "/v1/bus/consumers/x"} {
		method := http.MethodPost
		if target == "/v1/bus/consumers/x" {
			method = http.MethodDelete
		}
		w := canaryRead(srv, method, target, hook)
		if got := gateRefusal(w); got != "insufficient_scope" {
			t.Errorf("%s %s as the hook grant = %d %q; want 403 insufficient_scope", method, target, w.Code, got)
		}
	}
}

// The request shape, checked directly: anything the canary does not send is
// refused, headers included.
func TestHookCanaryEventsRead_Shape(t *testing.T) {
	t.Parallel()
	hook := &IdentityGrant{GrantID: "g-fake", Surface: hookGrantSurface, Scope: []string{ScopeHook}}
	base := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, canaryTarget, nil)
		r.Header.Set(GrantHeaderName, "fake-token")
		r.Header.Set("Accept-Encoding", "identity")
		return r
	}
	if !hookCanaryEventsRead(hook, base()) {
		t.Fatal("the canary's own request shape is refused")
	}
	noAE := base()
	noAE.Header.Del("Accept-Encoding")
	if !hookCanaryEventsRead(hook, noAE) {
		t.Error("the shape without Accept-Encoding is refused")
	}
	for _, v := range []string{"close", "keep-alive", "Keep-Alive"} {
		r := base()
		r.Header.Set("Connection", v)
		if !hookCanaryEventsRead(hook, r) {
			t.Errorf("the shape with Connection: %s is refused", v)
		}
	}

	cases := map[string]func(r *http.Request){
		"Authorization instead of the grant header": func(r *http.Request) {
			r.Header.Del(GrantHeaderName)
			r.Header.Set("Authorization", "Bearer fake-token")
		},
		"x-api-key instead of the grant header": func(r *http.Request) {
			r.Header.Del(GrantHeaderName)
			r.Header.Set("x-api-key", "fake-token")
		},
		"grant header twice":     func(r *http.Request) { r.Header.Add(GrantHeaderName, "fake-token-2") },
		"gzip":                   func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip") },
		"extra header":           func(r *http.Request) { r.Header.Set("Range", "bytes=0-10") },
		"upgrade":                func(r *http.Request) { r.Header.Set("Upgrade", "websocket") },
		"event-stream accept":    func(r *http.Request) { r.Header.Set("Accept", "text/event-stream") },
		"a body":                 func(r *http.Request) { r.ContentLength = 3 },
		"chunked":                func(r *http.Request) { r.TransferEncoding = []string{"chunked"} },
		"leading zero cursor":    func(r *http.Request) { r.URL.RawQuery = "after_seq=01" },
		"oversized cursor":       func(r *http.Request) { r.URL.RawQuery = "after_seq=1234567890123456789" },
		"repeated cursor":        func(r *http.Request) { r.URL.RawQuery = "after_seq=0&after_seq=5" },
		"escaped query":          func(r *http.Request) { r.URL.RawQuery = "after%5Fseq=0" },
		"POST":                   func(r *http.Request) { r.Method = http.MethodPost },
		"escaped path":           func(r *http.Request) { r.URL.RawPath = "/v1/bus/bus_doc_activity_canary%2Fevents" },
		"case-variant bus":       func(r *http.Request) { r.URL.Path = "/v1/bus/BUS_DOC_ACTIVITY_CANARY/events" },
		"prefix of another bus":  func(r *http.Request) { r.URL.Path = "/v1/bus/bus_doc_activity_canary2/events" },
		"double slash":           func(r *http.Request) { r.URL.Path = "/v1/bus//bus_doc_activity_canary/events" },
		"no grant header at all": func(r *http.Request) { r.Header.Del(GrantHeaderName) },
		"connection upgrade":     func(r *http.Request) { r.Header.Set("Connection", "Upgrade") },
		"connection list":        func(r *http.Request) { r.Header.Set("Connection", "close, Upgrade") },
		"connection twice": func(r *http.Request) {
			r.Header.Set("Connection", "close")
			r.Header.Add("Connection", "keep-alive")
		},
		"connection empty":  func(r *http.Request) { r.Header.Set("Connection", "") },
		"urllib user-agent": func(r *http.Request) { r.Header.Set("User-Agent", "Python-urllib/3.13") },
	}
	for name, mutate := range cases {
		r := base()
		mutate(r)
		if hookCanaryEventsRead(hook, r) {
			t.Errorf("%s: allowed; want refused", name)
		}
	}

	grants := map[string]*IdentityGrant{
		"nil":                     nil,
		"another surface":         {GrantID: "g-fake", Surface: "stage-studio", Scope: []string{ScopeHook}},
		"hook surface, no scope":  {GrantID: "g-fake", Surface: hookGrantSurface, Scope: []string{ScopeRelaySend}},
		"hook surface, bus:read":  {GrantID: "g-fake", Surface: hookGrantSurface, Scope: []string{ScopeBusRead}},
		"hook-like surface":       {GrantID: "g-fake", Surface: hookGrantSurface + "-fake", Scope: []string{ScopeHook}},
		"hook surface, no scopes": {GrantID: "g-fake", Surface: hookGrantSurface},
	}
	for name, g := range grants {
		if hookCanaryEventsRead(g, base()) {
			t.Errorf("grant %s: allowed; want refused (only the hook grant qualifies)", name)
		}
	}
}

// ─── the session-awareness hook's peer-awareness read ───────────────────────

const peerAwarenessFakeSid = "0b1c2d3e-0000-4000-8000-00000000abcd"

var peerAwarenessHookTarget = peerAwarenessPath + "?sid=" + peerAwarenessFakeSid

// peerAwarenessHookRead sends GET target the way the session-awareness hook's
// urllib client does once it carries the grant: Accept-Encoding: identity,
// urllib's User-Agent and Connection: close.
func peerAwarenessHookRead(srv *Server, method, target, tok string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set(GrantHeaderName, tok)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "Python-urllib/3.13")
	req.Header.Set("Connection", "close")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

func TestHookGrant_PeerAwarenessRead_Allowed(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	tok := hookTestGrant(t, srv)
	w := peerAwarenessHookRead(srv, http.MethodGet, peerAwarenessHookTarget, tok)
	if got := gateRefusal(w); got != "" {
		t.Fatalf("GET %s as the hook grant refused (%s); want it through", peerAwarenessHookTarget, got)
	}
	if w.Code != http.StatusOK {
		t.Errorf("GET %s as the hook grant = %d, want 200 (body %q)", peerAwarenessHookTarget, w.Code, w.Body.String())
	}

	// Over a real loopback connection, so the Connection header reaches the
	// gate as net/http leaves it on the request.
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	conn, err := net.Dial("tcp", ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	raw := "GET " + peerAwarenessHookTarget + " HTTP/1.1\r\nAccept-Encoding: identity\r\nHost: 127.0.0.1\r\n" +
		"User-Agent: Python-urllib/3.13\r\n" + GrantHeaderName + ": " + tok + "\r\nConnection: close\r\n\r\n"
	if _, err := conn.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("loopback GET as urllib sends it = %d, want 200 (body %q)", resp.StatusCode, body)
	}
}

// TestHookGrant_PeerAwarenessRead_FromHookScript runs the real
// scripts/hooks/cogos_session_awareness.py (UserPromptSubmit) against this
// handler on loopback, with a minted hook grant in a fake vault under a
// temporary HOME, and checks its peer-awareness read gets through the gate.
// Without the vault file the same read is refused 401 missing_grant.
func TestHookGrant_PeerAwarenessRead_FromHookScript(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not on PATH")
	}
	hook, err := filepath.Abs(filepath.Join("..", "..", "scripts", "hooks", "cogos_session_awareness.py"))
	if err != nil {
		t.Fatal(err)
	}
	srv := newScopeRoutesTestServer(t)
	tok := hookTestGrant(t, srv)

	var mu sync.Mutex
	var codes []int
	var bodies []string
	h := srv.Handler()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != peerAwarenessPath {
			h.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		mu.Lock()
		codes = append(codes, rec.Code)
		bodies = append(bodies, rec.Body.String())
		mu.Unlock()
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	t.Cleanup(ts.Close)

	run := func(home string) (int, string) {
		t.Helper()
		ws := t.TempDir()
		if err := os.MkdirAll(filepath.Join(ws, ".cog", "config"), 0o700); err != nil {
			t.Fatal(err)
		}
		in := `{"hook_event_name":"UserPromptSubmit","session_id":"` + peerAwarenessFakeSid + `","cwd":"` + ws + `"}`
		cmd := exec.Command(py, "-I", hook)
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "COGOS_KERNEL_URL=" + ts.URL}
		cmd.Stdin = strings.NewReader(in)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			t.Fatalf("hook: %v (%s)", err, out.String())
		}
		if strings.Contains(out.String(), tok) {
			t.Fatal("hook output contains the grant")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(codes) != 1 {
			t.Fatalf("peer-awareness reads = %d, want 1", len(codes))
		}
		code, body := codes[0], bodies[0]
		codes, bodies = nil, nil
		return code, body
	}

	home := t.TempDir()
	vault := filepath.Join(home, ".cog", "vault")
	if err := os.MkdirAll(vault, 0o700); err != nil {
		t.Fatal(err)
	}
	if code, body := run(home); code != http.StatusUnauthorized || !strings.Contains(body, `"missing_grant"`) {
		t.Errorf("hook read with no vault grant = %d %q; want 401 missing_grant", code, body)
	}
	if err := os.WriteFile(filepath.Join(vault, "hook-grant"), []byte(tok+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, body := run(home); code != http.StatusOK {
		t.Errorf("hook read with the vault hook grant = %d %q; want 200", code, body)
	}
}

func TestHookGrant_PeerAwarenessRead_Refusals(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	hook := hookTestGrant(t, srv)
	otherSurface := mintScopedTestGrant(t, srv, "stage-studio", ScopeHook)
	srv2 := newScopeRoutesTestServer(t)
	hookNoScope := mintScopedTestGrant(t, srv2, hookGrantSurface, ScopeRelaySend)

	cases := []struct {
		name, method, target, tok string
		srv                       *Server
	}{
		{"another surface", http.MethodGet, peerAwarenessHookTarget, otherSurface, srv},
		{"hook surface without the hook scope", http.MethodGet, peerAwarenessHookTarget, hookNoScope, srv2},
		{"budget", http.MethodGet, peerAwarenessHookTarget + "&budget=100000", hook, srv},
		{"window", http.MethodGet, peerAwarenessHookTarget + "&window=720h", hook, srv},
		{"include_peers", http.MethodGet, peerAwarenessHookTarget + "&include_peers=true", hook, srv},
		{"no query", http.MethodGet, peerAwarenessPath, hook, srv},
		{"repeated sid", http.MethodGet, peerAwarenessHookTarget + "&sid=abc1", hook, srv},
		{"escaped sid", http.MethodGet, peerAwarenessPath + "?sid=%61bc1", hook, srv},
		{"upper-case sid", http.MethodGet, peerAwarenessPath + "?sid=ABC1", hook, srv},
		{"double hyphen sid", http.MethodGet, peerAwarenessPath + "?sid=ab--cd", hook, srv},
		{"one-character sid", http.MethodGet, peerAwarenessPath + "?sid=a", hook, srv},
		{"escaped path", http.MethodGet, "/v1/peer%2Dawareness?sid=" + peerAwarenessFakeSid, hook, srv},
		{"HEAD", http.MethodHead, peerAwarenessHookTarget, hook, srv},
		{"POST", http.MethodPost, peerAwarenessHookTarget, hook, srv},
	}
	for _, c := range cases {
		w := peerAwarenessHookRead(c.srv, c.method, c.target, c.tok)
		if got := gateRefusal(w); got != "insufficient_scope" {
			t.Errorf("%s: %s %s = %d %q; want 403 insufficient_scope", c.name, c.method, c.target, w.Code, got)
		}
	}
	// The peer-awareness allowance does not open the canary's bus or any
	// other bus read to an urllib-shaped request.
	w := peerAwarenessHookRead(srv, http.MethodGet, canaryTarget, hook)
	if got := gateRefusal(w); got != "insufficient_scope" {
		t.Errorf("canary read with urllib's User-Agent = %d %q; want 403 insufficient_scope", w.Code, got)
	}
}

func TestHookPeerAwarenessRead_Shape(t *testing.T) {
	t.Parallel()
	hook := &IdentityGrant{GrantID: "g-fake", Surface: hookGrantSurface, Scope: []string{ScopeHook}}
	base := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, peerAwarenessHookTarget, nil)
		r.Header.Set(GrantHeaderName, "fake-token")
		r.Header.Set("Accept-Encoding", "identity")
		r.Header.Set("User-Agent", "Python-urllib/3.13")
		r.Header.Set("Connection", "close")
		return r
	}
	if !hookPeerAwarenessRead(hook, base()) {
		t.Fatal("the hook's own request shape is refused")
	}
	for name, mutate := range map[string]func(r *http.Request){
		"no user-agent":         func(r *http.Request) { r.Header.Del("User-Agent") },
		"no connection":         func(r *http.Request) { r.Header.Del("Connection") },
		"keep-alive":            func(r *http.Request) { r.Header.Set("Connection", "keep-alive") },
		"only the grant header": func(r *http.Request) { r.Header = http.Header{GrantHeaderName: {"fake-token"}} },
	} {
		r := base()
		mutate(r)
		if !hookPeerAwarenessRead(hook, r) {
			t.Errorf("%s: refused; want allowed", name)
		}
	}
	cases := map[string]func(r *http.Request){
		"Authorization instead of the grant header": func(r *http.Request) {
			r.Header.Del(GrantHeaderName)
			r.Header.Set("Authorization", "Bearer fake-token")
		},
		"grant header twice":     func(r *http.Request) { r.Header.Add(GrantHeaderName, "fake-token-2") },
		"no grant header at all": func(r *http.Request) { r.Header.Del(GrantHeaderName) },
		"gzip":                   func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip") },
		"another user-agent":     func(r *http.Request) { r.Header.Set("User-Agent", "curl/8.0") },
		"padded user-agent":      func(r *http.Request) { r.Header.Set("User-Agent", "Python-urllib/3.13 x") },
		"user-agent twice":       func(r *http.Request) { r.Header.Add("User-Agent", "Python-urllib/3.12") },
		"connection upgrade":     func(r *http.Request) { r.Header.Set("Connection", "Upgrade") },
		"connection list":        func(r *http.Request) { r.Header.Set("Connection", "close, Upgrade") },
		"extra header":           func(r *http.Request) { r.Header.Set("Accept", "text/event-stream") },
		"a body":                 func(r *http.Request) { r.ContentLength = 3 },
		"chunked":                func(r *http.Request) { r.TransferEncoding = []string{"chunked"} },
		"extra parameter":        func(r *http.Request) { r.URL.RawQuery += "&budget=1" },
		"empty sid":              func(r *http.Request) { r.URL.RawQuery = "sid=" },
		"sid with slash":         func(r *http.Request) { r.URL.RawQuery = "sid=ab/cd" },
		"sid too long":           func(r *http.Request) { r.URL.RawQuery = "sid=" + strings.Repeat("a", 129) },
		"trailing hyphen":        func(r *http.Request) { r.URL.RawQuery = "sid=abc-" },
		"POST":                   func(r *http.Request) { r.Method = http.MethodPost },
		"escaped path":           func(r *http.Request) { r.URL.RawPath = "/v1/peer%2Dawareness" },
		"another path":           func(r *http.Request) { r.URL.Path = "/v1/bus/events" },
		"trailing slash":         func(r *http.Request) { r.URL.Path = peerAwarenessPath + "/" },
	}
	for name, mutate := range cases {
		r := base()
		mutate(r)
		if hookPeerAwarenessRead(hook, r) {
			t.Errorf("%s: allowed; want refused", name)
		}
	}
	for name, g := range map[string]*IdentityGrant{
		"nil":                    nil,
		"another surface":        {GrantID: "g-fake", Surface: "stage-studio", Scope: []string{ScopeHook}},
		"hook surface, no scope": {GrantID: "g-fake", Surface: hookGrantSurface, Scope: []string{ScopeRelaySend}},
		"hook-like surface":      {GrantID: "g-fake", Surface: hookGrantSurface + "-fake", Scope: []string{ScopeHook}},
	} {
		if hookPeerAwarenessRead(g, base()) {
			t.Errorf("grant %s: allowed; want refused (only the hook grant qualifies)", name)
		}
	}
}
