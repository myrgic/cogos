package engine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Everything here is in-process and synthetic: grants minted on the test
// server's own registry, a fake ACP agent (the test binary), loopback only.

// ─── session presence ────────────────────────────────────────────────────────

func presenceBody(id string) string {
	return `{"session_id":"` + id + `","workspace":"/tmp/ws-fake","role":"claude-code"}`
}

func TestSessionPresence_NeedsHookOrWrite(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	for name, tc := range map[string]struct {
		tok  string
		pass bool
	}{
		"hook":       {mintScopedTestGrant(t, srv, "hook-fake", ScopeHook), true},
		"write":      {mintScopedTestGrant(t, srv, "write-fake", ScopeWrite), true},
		"node-root":  {mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScopes()...), true},
		"relay:send": {mintScopedTestGrant(t, srv, "relay-fake", ScopeRelaySend), false},
		"runs:write": {mintScopedTestGrant(t, srv, "runs-fake", ScopeRunsWrite), false},
	} {
		id := "pres-" + strings.ReplaceAll(strings.ReplaceAll(name, ":", "-"), " ", "-") + "-fake"
		w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", tc.tok, presenceBody(id))
		if tc.pass && w.Code != http.StatusOK {
			t.Errorf("%s: register = %d %s, want 200", name, w.Code, w.Body.String())
		}
		if !tc.pass && gateRefusal(w) != "insufficient_scope" {
			t.Errorf("%s: register = %d %s, want 403 insufficient_scope", name, w.Code, w.Body.String())
		}
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", "", presenceBody("pres-none")); gateRefusal(w) != "missing_grant" {
		t.Errorf("no grant: register = %d, want 401 missing_grant", w.Code)
	}
}

// ─── block PUT size cap ──────────────────────────────────────────────────────

func TestBlockPut_SizeCap(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	srv.cfg.BlockPutMaxBytes = 1024
	srv.cfg.BlockPutLargeMaxBytes = 4096
	anyTok := mintScopedTestGrant(t, srv, "blocks-fake", ScopeBlocksRead)
	blocksWrite := mintScopedTestGrant(t, srv, "blocks-write-fake", ScopeBlocksWrite)
	write := mintScopedTestGrant(t, srv, "write-fake", ScopeWrite)
	put := func(tok string, body []byte, chunked bool, hash string) *httptest.ResponseRecorder {
		if hash == "" {
			sum := sha256.Sum256(body)
			hash = hex.EncodeToString(sum[:])
		}
		var rdr io.Reader = bytes.NewReader(body)
		if chunked {
			rdr = io.MultiReader(rdr) // hides the length: ContentLength -1
		}
		req := httptest.NewRequest(http.MethodPut, "/v1/blocks/"+hash, rdr)
		if chunked {
			req.ContentLength = -1
		}
		req.Header.Set(GrantHeaderName, tok)
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		return w
	}
	bs := NewBlobStore(srv.cfg.WorkspaceRoot)
	noTemp := func(when string) {
		t.Helper()
		entries, _ := os.ReadDir(filepath.Join(bs.root, ".tmp"))
		if len(entries) != 0 {
			t.Errorf("%s: %d temp file(s) left under .tmp", when, len(entries))
		}
	}
	over := bytes.Repeat([]byte("a"), 2048)
	for _, chunked := range []bool{false, true} {
		if w := put(anyTok, over, chunked, ""); w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("over the cap (chunked=%v) = %d %s, want 413", chunked, w.Code, w.Body.String())
		}
		noTemp("over the cap")
	}
	sum := sha256.Sum256(over)
	if bs.Exists(hex.EncodeToString(sum[:])) {
		t.Error("an oversized block was stored")
	}
	if w := put(anyTok, bytes.Repeat([]byte("b"), 1024), true, ""); w.Code != http.StatusCreated {
		t.Errorf("at the cap = %d %s, want 201", w.Code, w.Body.String())
	}
	// A mismatched body leaves nothing behind either.
	if w := put(anyTok, []byte("bytes that do not match"), true, strings.Repeat("0", 64)); w.Code != http.StatusConflict {
		t.Errorf("mismatch = %d, want 409", w.Code)
	}
	noTemp("hash mismatch")

	// blocks:write (or write) lifts the cap to the large one, and no further.
	for name, tok := range map[string]string{"blocks:write": blocksWrite, "write": write} {
		body := bytes.Repeat([]byte(name[:1]), 4096)
		if w := put(tok, body, true, ""); w.Code != http.StatusCreated {
			t.Errorf("%s at the large cap = %d %s, want 201", name, w.Code, w.Body.String())
		}
		if w := put(tok, bytes.Repeat([]byte("z"), 4097), false, ""); w.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s over the large cap = %d, want 413", name, w.Code)
		}
		noTemp(name + " over the large cap")
	}
	if got := (&Config{}).BlockPutMax(); got != 64<<20 {
		t.Errorf("default cap = %d, want 64 MiB", got)
	}
	if got := (&Config{}).BlockPutLargeMax(); got != DefaultBlockPutLargeMaxBytes {
		t.Errorf("default large cap = %d, want %d", got, DefaultBlockPutLargeMaxBytes)
	}
	if got := (&Config{BlockPutMaxBytes: 8 << 30, BlockPutLargeMaxBytes: 1 << 30}).BlockPutLargeMax(); got != 8<<30 {
		t.Errorf("large cap below the cap = %d, want the cap", got)
	}
}

// A declared body that would not fit on the store's disk is refused before
// anything is written.
func TestBlockPut_DiskHeadroom(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	srv.cfg.BlockPutLargeMaxBytes = 1 << 62
	bs := NewBlobStore(srv.cfg.WorkspaceRoot)
	if err := bs.Init(); err != nil {
		t.Fatal(err)
	}
	free, err := diskFreeBytes(bs.root)
	if err != nil {
		t.Skip("free space is not readable on this platform")
	}
	tok := mintScopedTestGrant(t, srv, "blocks-write-fake", ScopeBlocksWrite)
	req := httptest.NewRequest(http.MethodPut, "/v1/blocks/"+strings.Repeat("0", 64), strings.NewReader("x"))
	req.ContentLength = int64(free) // declared larger than what is left after the reserve
	req.Header.Set(GrantHeaderName, tok)
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusInsufficientStorage {
		t.Errorf("PUT declaring the whole free space = %d %s, want 507", w.Code, w.Body.String())
	}
}

// ─── read scopes for formerly exempt GETs ────────────────────────────────────

func TestGrantGate_FormerlyExemptReads(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	hook := mintScopedTestGrant(t, srv, "hook-fake", ScopeHook)
	busRead := mintScopedTestGrant(t, srv, "bus-read-fake", ScopeBusRead)
	write := mintScopedTestGrant(t, srv, "write-fake", ScopeWrite)
	admin := mintScopedTestGrant(t, srv, "admin-fake", ScopeAdmin)
	node := mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScopes()...)

	cases := []struct {
		path   string
		passes []string // grant shapes that get past the gate
	}{
		{"/v1/bus/events?bus_id=x", []string{"bus:read", "write", "node-root"}},
		{"/v1/bus/bus-fake/events", []string{"bus:read", "write", "node-root"}},
		{"/v1/bus/bus-fake/events/1", []string{"bus:read", "write", "node-root"}},
		{"/v1/bus/bus-fake/events/", []string{"bus:read", "write", "node-root"}},
		{"/v1/config?include_raw_yaml=1", []string{"admin", "node-root"}},
		{"/v1/config?include_raw_yaml=true", []string{"admin", "node-root"}},
		{"/memory/search?query=x", []string{"write", "node-root"}},
		{"/memory/read?path=x", []string{"write", "node-root"}},
		{"/v1/kernel-log", []string{"admin", "node-root"}},
		{"/v1/peer-awareness?sid=x", []string{"bus:read", "write", "node-root"}},
		{"/v1/bus/bus-fake/stats", []string{"bus:read", "write", "node-root"}},
	}
	shapes := map[string]string{"hook": hook, "bus:read": busRead, "write": write, "admin": admin, "node-root": node}
	for _, c := range cases {
		if w := sendWithGrant(srv, http.MethodGet, c.path, "", ""); gateRefusal(w) != "missing_grant" {
			t.Errorf("GET %s with no grant = %d, want 401 missing_grant", c.path, w.Code)
		}
		for name, tok := range shapes {
			want := false
			for _, p := range c.passes {
				want = want || p == name
			}
			got := gateRefusal(sendWithGrant(srv, http.MethodGet, c.path, tok, ""))
			if want && got != "" {
				t.Errorf("GET %s as %s refused (%s); want it through", c.path, name, got)
			}
			if !want && got != "insufficient_scope" {
				t.Errorf("GET %s as %s = %q; want 403 insufficient_scope", c.path, name, got)
			}
		}
	}
	// Still exempt: the bus list and the config without the raw file.
	for _, path := range []string{"/v1/bus/list", "/v1/config", "/v1/config?include_raw_yaml=0"} {
		if !isGrantExemptRequest(httptest.NewRequest(http.MethodGet, path, nil)) {
			t.Errorf("GET %s is no longer exempt", path)
		}
	}
}

// A stream's consumer_id replaces an earlier stream of the same consumer only
// under the same grant.
func TestBusStream_ConsumerIDScopedToGrant(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	a := mintScopedTestGrant(t, srv, "bus-a-fake", ScopeBusRead)
	b := mintScopedTestGrant(t, srv, "bus-b-fake", ScopeBusRead)
	const bus = "bus_stream_fake"

	open := func(tok string) (*bufio.Reader, func()) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/bus/"+bus+"/stream?no_replay=1&consumer_id=c-fake", nil)
		req.Header.Set(GrantHeaderName, tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK {
			cancel()
			t.Fatalf("stream = %d", resp.StatusCode)
		}
		rd := bufio.NewReader(resp.Body)
		waitLine(t, rd, "event: connected")
		return rd, func() { cancel(); resp.Body.Close() }
	}
	first, closeFirst := open(a)
	defer closeFirst()
	_, closeOther := open(b) // another grant, same consumer_id
	defer closeOther()
	srv.busBroker.Publish(bus, &BusBlock{BusID: bus, Seq: 1, Type: "fake.event", Hash: "h-fake-1"})
	waitLine(t, first, "h-fake-1") // the first stream is still open

	_, closeSame := open(a) // the same grant replaces its own stream
	defer closeSame()
	if !streamEnds(first) {
		t.Error("a second stream under the same grant and consumer_id did not replace the first")
	}
}

func waitLine(t *testing.T, rd *bufio.Reader, want string) {
	t.Helper()
	for {
		line, err := rd.ReadString('\n')
		if strings.Contains(line, want) {
			return
		}
		if err != nil {
			t.Fatalf("stream ended before %q: %v", want, err)
		}
	}
}

// streamEnds reports whether rd reaches EOF (the broker closed the stream)
// before any further event line.
func streamEnds(rd *bufio.Reader) bool {
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			return true
		}
		if strings.HasPrefix(line, "data:") {
			return false
		}
	}
}

// ─── admin re-mint ───────────────────────────────────────────────────────────

func TestGrantMint_SelfRemintBoundedByOwnExpiry(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	orig, err := srv.identityGrants.MintOrReuse("admin-remint-fake", []string{ScopeAdmin, ScopeInference}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	mint := func(tok, body string) (*httptest.ResponseRecorder, identityGrantMintResponse) {
		w := sendWithGrant(srv, http.MethodPost, "/v1/identity/grants", tok, body)
		var out identityGrantMintResponse
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w, out
	}
	w, out := mint(orig.Token, `{"surface":"admin-remint-fake","scope":["admin"],"ttl_hours":1000}`)
	if w.Code != http.StatusOK {
		t.Fatalf("self re-mint = %d %s", w.Code, w.Body.String())
	}
	exp, err := time.Parse(time.RFC3339, out.ExpiresAt)
	if err != nil {
		t.Fatal(err)
	}
	if exp.After(orig.ExpiresAt) {
		t.Errorf("re-minted grant expires %s, after the original's %s", exp, orig.ExpiresAt)
	}
	g, ok := srv.identityGrants.VerifyAny(out.Token)
	if !ok || g.ExpiresAt.After(orig.ExpiresAt) {
		t.Errorf("stored re-minted grant expires %v, after the original's %s", g, orig.ExpiresAt)
	}
	// ttl_hours over the cap is refused, for node-root too.
	node := mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScopes()...)
	over := `{"surface":"other-fake","scope":["write"],"ttl_hours":` + jsonNumber(maxGrantMintTTL.Hours()+1) + `}`
	if w, _ := mint(node, over); w.Code != http.StatusBadRequest {
		t.Errorf("ttl_hours over the cap = %d, want 400", w.Code)
	}
	if w, _ := mint(node, `{"surface":"other-fake","scope":["write"],"ttl_hours":1e300}`); w.Code != http.StatusBadRequest {
		t.Errorf("huge ttl_hours = %d, want 400", w.Code)
	}
	// Node-root is not bounded by its own expiry.
	w, out = mint(node, `{"surface":"other-fake","scope":["write"],"ttl_hours":1000}`)
	if w.Code != http.StatusOK {
		t.Fatalf("node-root mint = %d %s", w.Code, w.Body.String())
	}
	if exp, _ := time.Parse(time.RFC3339, out.ExpiresAt); time.Until(exp) < 999*time.Hour {
		t.Errorf("node-root mint expires %s, want about 1000h out", out.ExpiresAt)
	}
}

// A bounded re-mint goes on only while the presented grant is still the live
// grant on its surface. The gate checks the token before the body is read, so
// a caller can hold a request open across a revoke and a re-mint; the handler
// must then refuse rather than hand over (or supersede) the replacement.
func TestGrantMint_SupersededPresentedGrantRefused(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	old, err := srv.identityGrants.MintOrReuse("admin-race-fake", []string{ScopeAdmin}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.identityGrants.Revoke(old.GrantID); err != nil {
		t.Fatal(err)
	}
	repl, err := srv.identityGrants.MintOrReuse("admin-race-fake", []string{ScopeAdmin}, 1000*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{
		`{"surface":"admin-race-fake","scope":["admin"]}`,               // would reuse the replacement
		`{"surface":"admin-race-fake","scope":["admin"],"ttl_hours":1}`, // same scope, explicit ttl
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/identity/grants", strings.NewReader(body))
		req = req.WithContext(contextWithGrant(req.Context(), old))
		w := httptest.NewRecorder()
		srv.handleIdentityGrantMint(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s with a superseded grant = %d %s, want 401", body, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), repl.Token) {
			t.Errorf("%s: the replacement token was handed to the superseded grant", body)
		}
	}
	if g, ok := srv.identityGrants.VerifyAny(repl.Token); !ok || g.GrantID != repl.GrantID {
		t.Errorf("the replacement grant was superseded by a call on the old grant")
	}
	// A negative ttl_hours is refused, not silently treated as the default.
	if w := sendWithGrant(srv, http.MethodPost, "/v1/identity/grants", repl.Token,
		`{"surface":"admin-race-fake","scope":["admin"],"ttl_hours":-5}`); w.Code != http.StatusBadRequest {
		t.Errorf("negative ttl_hours = %d, want 400", w.Code)
	}
}

func jsonNumber(f float64) string {
	b, _ := json.Marshal(f)
	return string(b)
}

// ─── route audit: variant spellings ──────────────────────────────────────────

// The reviewed list of exempt GETs lives in cmd/cogos's route walk
// (z_grant_route_walk_test.go), which sees the extension routes too.

// For method, escape and slash variants of mutating routes, mux.Handler
// names the pattern the request reaches; with a hook grant, the gate must
// refuse every variant that would reach a mutating handler other than the
// session-presence calls and the block PUT.
func TestGrantGate_VariantProbe(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	hook := mintScopedTestGrant(t, srv, "hook-fake", ScopeHook)
	bases := []string{
		"/v1/claude-code/spawn", "/v1/agents/x/dispatch", "/v1/agent/trigger", "/v1/skills/x/exec",
		"/v1/bus/send", "/v1/attention", "/v1/sessions/x/fork", "/v1/config", "/v1/identity/grants",
		"/v1/handoffs/offer", "/mcp", "/v1/managed-sessions",
	}
	variants := func(p string) []string {
		i := strings.LastIndex(p, "/")
		out := []string{
			p, p + "/", "/" + p, strings.Replace(p, "/", "//", 2),
			p[:i] + "/." + p[i:], "/x/.." + p, strings.ToUpper(p),
			p[:i+1] + "%" + strings.ToUpper(hex.EncodeToString([]byte{p[i+1]})) + p[i+2:],
		}
		if i > 0 {
			out = append(out, p[:i]+"%2F"+p[i+1:], p[:i]+"%2f"+p[i+1:])
		}
		return out
	}
	allowed := map[string]bool{}
	for _, p := range sessionPresenceRoutes {
		allowed[p] = true
	}
	allowed["PUT /v1/blocks/{hash}"] = true
	for _, base := range bases {
		for _, path := range variants(base) {
			for _, method := range []string{"POST", "PUT", "PATCH", "DELETE", "post", "Post", "GET"} {
				req := httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader("{"))
				_, pattern := srv.mux.Handler(req)
				req = httptest.NewRequest(method, "http://127.0.0.1"+path, strings.NewReader("{"))
				req.Header.Set(GrantHeaderName, hook)
				w := httptest.NewRecorder()
				srv.Handler().ServeHTTP(w, req)
				refusal := gateRefusal(w)
				t.Logf("%-6s %-36s -> pattern %-40q status %d gate %q", method, path, pattern, w.Code, refusal)
				pm, _ := splitRoutePattern(pattern)
				reachesMutating := pattern != "" && !isReadMethod(pm) && (w.Code < 300 || w.Code >= 400)
				if reachesMutating && refusal == "" && !allowed[pattern] {
					t.Errorf("%s %s reaches %q with a hook grant and the gate let it through (status %d)", method, path, pattern, w.Code)
				}
			}
		}
	}
}
