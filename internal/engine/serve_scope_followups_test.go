package engine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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

func TestSessionPresence_RowBoundToRegisteringSurface(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	a := mintScopedTestGrant(t, srv, "hook-a-fake", ScopeHook)
	b := mintScopedTestGrant(t, srv, "hook-b-fake", ScopeHook)
	write := mintScopedTestGrant(t, srv, "write-fake", ScopeWrite)
	node := mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScopes()...)
	const id = "bound-sess-fake"
	hb := "/v1/sessions/" + id + "/heartbeat"
	end := "/v1/sessions/" + id + "/end"
	ownerA := presenceOwner{Surface: "hook-a-fake"}

	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", a, presenceBody(id)); w.Code != http.StatusOK {
		t.Fatalf("A register = %d %s", w.Code, w.Body.String())
	}
	if row, _ := srv.sessionRegistry.Get(id); row == nil || row.RegisteredBy != ownerA {
		t.Fatalf("row registered by %+v, want %+v", row, ownerA)
	}
	// Another surface may not heartbeat, end or overwrite it.
	refusedB := func(when string) {
		t.Helper()
		for _, c := range []struct{ path, body string }{{hb, `{"status":"active"}`}, {end, `{"reason":"x"}`}, {"/v1/sessions/register", presenceBody(id)}} {
			if w := sendWithGrant(srv, http.MethodPost, c.path, b, c.body); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "this grant's surface") {
				t.Errorf("%s: B %s = %d %s, want 403", when, c.path, w.Code, w.Body.String())
			}
		}
	}
	refusedB("live row")
	if row, _ := srv.sessionRegistry.Get(id); row.Ended || row.RegisteredBy != ownerA {
		t.Fatalf("refused writes changed the row: %+v", row)
	}

	// A grant re-minted on the same surface (the first one revoked) keeps
	// the row; so does write.
	ga, _ := srv.identityGrants.VerifyAny(a)
	if _, err := srv.identityGrants.Revoke(ga.GrantID); err != nil {
		t.Fatal(err)
	}
	a2 := mintScopedTestGrant(t, srv, "hook-a-fake", ScopeHook)
	if a2 == a {
		t.Fatal("re-mint returned the revoked grant")
	}
	for name, tok := range map[string]string{"re-minted A": a2, "write": write} {
		if w := sendWithGrant(srv, http.MethodPost, hb, tok, `{"status":"active"}`); w.Code != http.StatusOK {
			t.Errorf("%s heartbeat = %d %s, want 200", name, w.Code, w.Body.String())
		}
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", a2, presenceBody(id)); w.Code != http.StatusOK {
		t.Errorf("re-minted A re-register = %d %s, want 200", w.Code, w.Body.String())
	}
	if w := sendWithGrant(srv, http.MethodPost, end, a2, `{"reason":"done"}`); w.Code != http.StatusOK {
		t.Fatalf("re-minted A end = %d %s", w.Code, w.Body.String())
	}
	// An ended row is re-registered only by its own surface (or write).
	refusedB("ended row")
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", a2, presenceBody(id)); w.Code != http.StatusOK {
		t.Fatalf("A register after end = %d %s", w.Code, w.Body.String())
	}
	if w := sendWithGrant(srv, http.MethodPost, end, node, `{"reason":"done"}`); w.Code != http.StatusOK {
		t.Fatalf("node-root end = %d %s", w.Code, w.Body.String())
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", write, presenceBody(id)); w.Code != http.StatusOK {
		t.Fatalf("write register after end = %d %s", w.Code, w.Body.String())
	}
	ownerW := presenceOwner{Surface: "write-fake"}

	// The binding survives a replay of the bus, and the bus snapshot.
	reg := NewSessionRegistry()
	if err := ReplaySessionRegistry(srv.busSessions, reg); err != nil {
		t.Fatal(err)
	}
	if row, _ := reg.Get(id); row == nil || row.RegisteredBy != ownerW {
		t.Fatalf("after replay: row %+v, want registered by %+v", row, ownerW)
	}
	if row, _ := reg.Get(id); row != nil && (row.Extras[presencePayloadSurface] != nil || row.Extras[presencePayloadActor] != nil) {
		t.Error("the registering surface leaked into the row's extras")
	}
	events, err := srv.busSessions.ReadEvents(BusSessions)
	if err != nil {
		t.Fatal(err)
	}
	state, err := buildSessionsSnapshot(events, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	snap := NewSessionRegistry()
	applySessionEvents(snap, []BusBlock{{Type: EvtBusSnapshot, Payload: map[string]interface{}{"kind": snapshotKindSessionsV1, "state": state}}})
	if row, _ := snap.Get(id); row == nil || row.RegisteredBy != ownerW {
		t.Fatalf("after snapshot: row %+v, want registered by %+v", row, ownerW)
	}
	// The presence JSON does not carry the registering surface.
	if w := sendWithGrant(srv, http.MethodGet, "/v1/sessions", a2, ""); strings.Contains(w.Body.String(), "write-fake") {
		t.Error("GET /v1/sessions shows the registering surface")
	}
	// An extras key cannot forge the owner.
	forged := `{"session_id":"forged-sess-fake","workspace":"/tmp/ws-fake","role":"claude-code","extras":{"` + presencePayloadSurface + `":"hook-a-fake"}}`
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", b, forged); w.Code != http.StatusOK {
		t.Fatalf("B register with forged extras = %d %s", w.Code, w.Body.String())
	}
	if row, _ := srv.sessionRegistry.Get("forged-sess-fake"); row == nil || row.RegisteredBy != (presenceOwner{Surface: "hook-b-fake"}) {
		t.Errorf("forged extras: row owner %+v, want hook-b-fake", row)
	}
	if row, _ := srv.sessionRegistry.Get("forged-sess-fake"); row != nil && row.Extras[presencePayloadSurface] != nil {
		t.Error("forged extras: the owner key stayed in the row's extras")
	}
}

// The same surface for another actor is another owner.
func TestSessionPresence_ActorIsPartOfTheOwner(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	p1 := mintActorTestGrant(t, srv, "hook-shared-fake", "p-one", ScopeHook)
	const id = "actor-sess-fake"
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", p1, presenceBody(id)); w.Code != http.StatusOK {
		t.Fatalf("register = %d %s", w.Code, w.Body.String())
	}
	if row, _ := srv.sessionRegistry.Get(id); row == nil || row.RegisteredBy != (presenceOwner{Surface: "hook-shared-fake", Actor: "p-one"}) {
		t.Fatalf("owner = %+v", row)
	}
	p2 := mintActorTestGrant(t, srv, "hook-shared-fake", "p-two", ScopeHook) // replaces p1 on the surface
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/"+id+"/heartbeat", p2, `{}`); w.Code != http.StatusForbidden {
		t.Errorf("another actor on the surface: heartbeat = %d, want 403", w.Code)
	}
	reg := NewSessionRegistry()
	if err := ReplaySessionRegistry(srv.busSessions, reg); err != nil {
		t.Fatal(err)
	}
	if row, _ := reg.Get(id); row == nil || row.RegisteredBy.Actor != "p-one" {
		t.Errorf("after replay: owner %+v, want actor p-one", row)
	}
}

// A row no grant owns (the kernel registered it) may be refreshed by a
// presence grant, but only write or node-root may end or claim it while it
// is live; once ended, anyone may start a fresh lifecycle on it.
func TestSessionPresence_UnownedRows(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	hook := mintScopedTestGrant(t, srv, "hook-fake", ScopeHook)
	write := mintScopedTestGrant(t, srv, "write-fake", ScopeWrite)
	const id = "kernel-sess-fake"
	now := time.Now().UTC()
	if _, _, err := srv.sessionRegistry.ApplyRegister(SessionState{SessionID: id, Workspace: "/tmp/ws-fake", Role: "claude-code"},
		time.Duration(defaultActiveWithinSeconds)*time.Second, now, nil); err != nil {
		t.Fatal(err)
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/"+id+"/heartbeat", hook, `{"status":"active"}`); w.Code != http.StatusOK {
		t.Errorf("hook heartbeat on an unowned row = %d %s, want 200", w.Code, w.Body.String())
	}
	for _, c := range []struct{ path, body string }{{"/v1/sessions/" + id + "/end", `{"reason":"x"}`}, {"/v1/sessions/register", presenceBody(id)}} {
		if w := sendWithGrant(srv, http.MethodPost, c.path, hook, c.body); w.Code != http.StatusForbidden {
			t.Errorf("hook %s on a live unowned row = %d %s, want 403", c.path, w.Code, w.Body.String())
		}
	}
	if row, _ := srv.sessionRegistry.Get(id); row.Ended || row.RegisteredBy.owned() {
		t.Fatalf("refused writes changed the row: %+v", row)
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/"+id+"/end", write, `{"reason":"x"}`); w.Code != http.StatusOK {
		t.Fatalf("write end = %d %s", w.Code, w.Body.String())
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", hook, presenceBody(id)); w.Code != http.StatusOK {
		t.Errorf("hook register on an ended unowned row = %d %s, want 200", w.Code, w.Body.String())
	}
	if row, _ := srv.sessionRegistry.Get(id); row == nil || row.RegisteredBy != (presenceOwner{Surface: "hook-fake"}) {
		t.Errorf("fresh lifecycle owner = %+v, want hook-fake", row)
	}
}

func TestSessionPresence_BodyCap(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	hook := mintScopedTestGrant(t, srv, "hook-fake", ScopeHook)
	big := `{"session_id":"cap-sess-fake","workspace":"/tmp/ws-fake","role":"claude-code","task":"` + strings.Repeat("x", sessionPresenceMaxBody) + `"}`
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", hook, big); w.Code != http.StatusBadRequest {
		t.Errorf("oversized register = %d, want 400", w.Code)
	}
	if _, ok := srv.sessionRegistry.Get("cap-sess-fake"); ok {
		t.Error("an oversized register created a row")
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", hook, presenceBody("cap-sess-fake")); w.Code != http.StatusOK {
		t.Fatalf("register = %d", w.Code)
	}
	bigHB := `{"current_task":"` + strings.Repeat("x", sessionPresenceMaxBody) + `"}`
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/cap-sess-fake/heartbeat", hook, bigHB); w.Code != http.StatusBadRequest {
		t.Errorf("oversized heartbeat = %d, want 400", w.Code)
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/cap-sess-fake/end", hook, bigHB); w.Code != http.StatusBadRequest {
		t.Errorf("oversized end = %d, want 400", w.Code)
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

// Neither MCP extras nor a fork onto a live id can change who owns a row
// once the bus is replayed.
func TestSessionPresence_OwnerSurvivesMCPExtrasAndFork(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	a := mintScopedTestGrant(t, srv, "hook-a-fake", ScopeHook)
	write := mintScopedTestGrant(t, srv, "write-fake", ScopeWrite)
	ownerA := presenceOwner{Surface: "hook-a-fake"}
	replayOwner := func(id string) presenceOwner {
		t.Helper()
		reg := NewSessionRegistry()
		if err := ReplaySessionRegistry(srv.busSessions, reg); err != nil {
			t.Fatal(err)
		}
		row, _ := reg.Get(id)
		if row == nil {
			t.Fatalf("%s missing after replay", id)
		}
		return row.RegisteredBy
	}

	const viaMCP = "mcp-owned-sess-fake"
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", a, presenceBody(viaMCP)); w.Code != http.StatusOK {
		t.Fatalf("A register = %d %s", w.Code, w.Body.String())
	}
	mcpSrv := NewMCPServer(srv.cfg, &Nucleus{Name: "test"}, NewProcess(srv.cfg, &Nucleus{Name: "test"}))
	mcpSrv.SetSessionsBackend(srv.busSessions, srv.sessionRegistry, NewHandoffRegistry())
	if _, _, err := mcpSrv.toolRegisterSession(mcpTestCtx(t), nil, registerSessionInput{
		SessionID: viaMCP, Workspace: "/tmp/ws-fake", Role: "claude-code",
		Extras: map[string]interface{}{presencePayloadSurface: "hook-b-fake", presencePayloadActor: "actor-fake"},
	}); err != nil {
		t.Fatal(err)
	}
	// A kernel re-register over a live owned row keeps its owner.
	if row, _ := srv.sessionRegistry.Get(viaMCP); row == nil || row.RegisteredBy != ownerA {
		t.Errorf("MCP extras: live owner %+v, want %+v", row, ownerA)
	}
	if got := replayOwner(viaMCP); got != ownerA {
		t.Errorf("MCP extras: replayed owner %+v, want %+v", got, ownerA)
	}
	if row, _ := srv.sessionRegistry.Get(viaMCP); row != nil && (row.Extras[presencePayloadSurface] != nil || row.Extras[presencePayloadActor] != nil) {
		t.Error("MCP extras: the owner keys stayed in the row's extras")
	}

	const parent, child = "fork-parent-sess-fake", "fork-child-sess-fake"
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", write, presenceBody(parent)); w.Code != http.StatusOK {
		t.Fatalf("parent register = %d %s", w.Code, w.Body.String())
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", a, presenceBody(child)); w.Code != http.StatusOK {
		t.Fatalf("A register child = %d %s", w.Code, w.Body.String())
	}
	w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/"+parent+"/fork", write, `{"child_session_id":"`+child+`"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("fork = %d %s", w.Code, w.Body.String())
	}
	if row, _ := srv.sessionRegistry.Get(child); row == nil || row.RegisteredBy != ownerA {
		t.Fatalf("fork: live owner %+v, want %+v", row, ownerA)
	}
	if got := replayOwner(child); got != ownerA {
		t.Errorf("fork: replayed owner %+v, want %+v", got, ownerA)
	}
}
