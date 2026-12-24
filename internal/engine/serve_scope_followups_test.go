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

	"github.com/myrgic/cogos/internal/acprpc/acpfake"
)

// Everything here is in-process and synthetic: grants minted on the test
// server's own registry, a fake ACP agent (the test binary), loopback only.

// ─── managed sessions: request shape for callers without write ──────────────

// msShapeServer is a grant-gated server whose driver allows cwds under root
// for a caller without write, and declares one class "open" that accepts the
// request's MCP servers and cwd (the widest class policy).
func msShapeServer(t *testing.T) (srv *Server, ts *httptest.Server, root, declared string) {
	t.Helper()
	root, declared = t.TempDir(), t.TempDir()
	var open RuntimeClass
	open.Argv = []string{os.Args[0], "-test.run=^$"}
	open.Env.Inherit = []string{"PATH", acpfake.EnvVar}
	open.McpServers = RuntimeClassMcpRequest
	open.CwdPolicy = "request"
	open.Cwd = declared
	reg, err := NewRuntimeClassRegistry(&ManagedSessionsConfig{RuntimeClasses: map[string]RuntimeClass{"open": open}})
	if err != nil {
		t.Fatal(err)
	}
	srv = newGrantAuthTestServer(t)
	srv.managedSessions = fakeHermesDriver(t, func(c *HermesACPDriverConfig) {
		c.CwdRoots = []string{root}
		c.Classes = reg
	})
	ts = httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts, root, declared
}

var fakeMcpServers = []map[string]any{{"name": "fake", "command": "/bin/true", "args": []string{}, "env": []any{}}}

func TestManagedSessionShape_DefaultClassNeedsWriteToChoose(t *testing.T) {
	srv, ts, root, _ := msShapeServer(t)
	outside := t.TempDir()
	inside := filepath.Join(root, "sub")
	if err := os.Mkdir(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link-out")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	// root/link-deep/.. cleans to root lexically, but the link points at
	// outside/deep, so the path names outside itself.
	deep := filepath.Join(outside, "deep")
	if err := os.Mkdir(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDeep := filepath.Join(root, "link-deep")
	if err := os.Symlink(deep, linkDeep); err != nil {
		t.Fatal(err)
	}
	// A link that stays inside the root is fine, and the session runs in
	// the resolved directory.
	linkIn := filepath.Join(root, "link-in")
	if err := os.Symlink(inside, linkIn); err != nil {
		t.Fatal(err)
	}
	bare := mintActorTestGrant(t, srv, "ms-fake", "p-fake", ScopeManagedSessions)
	write := mintScopedTestGrant(t, srv, "studio-fake", ScopeWrite)
	node := mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScopes()...)

	cases := []struct {
		name string
		body map[string]any
		want int // for the managed-sessions grant
	}{
		{"no choices", map[string]any{}, http.StatusCreated},
		{"cwd at root", map[string]any{"cwd": root}, http.StatusCreated},
		{"cwd under root", map[string]any{"cwd": inside}, http.StatusCreated},
		{"mcp_servers", map[string]any{"mcp_servers": fakeMcpServers}, http.StatusForbidden},
		{"profile", map[string]any{"profile": "cog"}, http.StatusForbidden},
		{"cwd outside", map[string]any{"cwd": outside}, http.StatusForbidden},
		{"cwd dot-dot", map[string]any{"cwd": root + "/../" + filepath.Base(outside)}, http.StatusForbidden},
		{"cwd via link", map[string]any{"cwd": link}, http.StatusForbidden},
		{"cwd via link then dot-dot", map[string]any{"cwd": linkDeep + "/.."}, http.StatusForbidden},
		{"cwd under a link out", map[string]any{"cwd": linkDeep}, http.StatusForbidden},
		{"cwd that does not exist", map[string]any{"cwd": filepath.Join(root, "missing")}, http.StatusForbidden},
		{"relative cwd", map[string]any{"cwd": "sub"}, http.StatusForbidden},
	}
	for _, c := range cases {
		if got := g0Do(t, ts, bare, "POST", "/v1/managed-sessions", c.body, nil); got != c.want {
			t.Errorf("managed-sessions grant, %s: create = %d, want %d", c.name, got, c.want)
		}
	}
	// A link inside the root is accepted, and the session is launched in
	// the resolved directory, not the spelled one.
	var viaLink ManagedSessionInfo
	if got := g0Do(t, ts, bare, "POST", "/v1/managed-sessions", map[string]any{"cwd": linkIn}, &viaLink); got != http.StatusCreated {
		t.Fatalf("managed-sessions grant, cwd via an inside link: create = %d", got)
	}
	if real, _ := filepath.EvalSymlinks(inside); viaLink.Cwd != real {
		t.Errorf("session cwd = %q, want the resolved %q", viaLink.Cwd, real)
	}
	// Write and node-root may choose all three.
	full := map[string]any{"mcp_servers": fakeMcpServers, "profile": "cog", "cwd": outside}
	for name, tok := range map[string]string{"write": write, "node-root": node} {
		var info ManagedSessionInfo
		if got := g0Do(t, ts, tok, "POST", "/v1/managed-sessions", full, &info); got != http.StatusCreated || info.Profile != "cog" || info.Cwd != outside {
			t.Errorf("%s grant: create with servers, profile and cwd = %d %+v, want 201", name, got, info)
		}
	}
}

func TestManagedSessionShape_ResumeAndForkHeldToo(t *testing.T) {
	srv, ts, root, _ := msShapeServer(t)
	bare := mintActorTestGrant(t, srv, "ms-fake", "p-fake", ScopeManagedSessions)
	// Resume (session/load of an on-disk id) is a create with load set.
	if got := g0Do(t, ts, bare, "POST", "/v1/managed-sessions/disk-fake-1/resume", map[string]any{"mcp_servers": fakeMcpServers}, nil); got != http.StatusForbidden {
		t.Errorf("resume with mcp_servers = %d, want 403", got)
	}
	if got := g0Do(t, ts, bare, "POST", "/v1/managed-sessions/disk-fake-2/resume", map[string]any{"cwd": t.TempDir()}, nil); got != http.StatusForbidden {
		t.Errorf("resume with an outside cwd = %d, want 403", got)
	}
	if got := g0Do(t, ts, bare, "POST", "/v1/managed-sessions/disk-fake-3/resume", map[string]any{"cwd": root}, nil); got != http.StatusOK {
		t.Errorf("resume with a cwd at the root = %d, want 200", got)
	}
	// Fork: the parent's own cwd only.
	var parent ManagedSessionInfo
	if got := g0Do(t, ts, bare, "POST", "/v1/managed-sessions", map[string]any{"cwd": root}, &parent); got != http.StatusCreated {
		t.Fatalf("parent create = %d", got)
	}
	if got := g0Do(t, ts, bare, "POST", "/v1/managed-sessions", map[string]any{"fork_of": parent.SessionID, "cwd": t.TempDir()}, nil); got != http.StatusForbidden {
		t.Errorf("fork into another cwd = %d, want 403", got)
	}
	if got := g0Do(t, ts, bare, "POST", "/v1/managed-sessions", map[string]any{"fork_of": parent.SessionID}, nil); got != http.StatusCreated {
		t.Errorf("fork with the parent's shape = %d, want 201", got)
	}
}

// A runtime class's own policy decides a classed session's shape, whoever
// the caller: the class here accepts request servers and any cwd, so a grant
// without write may send both.
func TestManagedSessionShape_ClassPolicyDecidesForClassedSessions(t *testing.T) {
	srv, ts, _, declared := msShapeServer(t)
	classTok := mintScopedTestGrant(t, srv, "open-fake", ScopeManagedSessionsClassPrefix+"open")
	bare := mintActorTestGrant(t, srv, "ms-fake", "p-fake", ScopeManagedSessions)
	write := mintScopedTestGrant(t, srv, "studio-fake", ScopeWrite)
	other := t.TempDir()

	for name, tok := range map[string]string{"class-scoped": classTok, "managed-sessions": bare, "write": write} {
		var info ManagedSessionInfo
		if got := g0Do(t, ts, tok, "POST", "/v1/managed-sessions", map[string]any{"class": "open"}, &info); got != http.StatusCreated || info.Cwd != declared {
			t.Errorf("%s: class create = %d cwd %q, want 201 in %q", name, got, info.Cwd, declared)
		}
		info = ManagedSessionInfo{}
		if got := g0Do(t, ts, tok, "POST", "/v1/managed-sessions", map[string]any{"class": "open", "cwd": other, "mcp_servers": fakeMcpServers}, &info); got != http.StatusCreated || info.Cwd != other {
			t.Errorf("%s: class create with servers and cwd = %d %+v, want 201 in %q", name, got, info, other)
		}
		// The class still owns the profile.
		if got := g0Do(t, ts, tok, "POST", "/v1/managed-sessions", map[string]any{"class": "open", "profile": "cog"}, nil); got != http.StatusBadRequest {
			t.Errorf("%s: class create with a profile = %d, want 400", name, got)
		}
	}
}

func TestPathUnderRoots(t *testing.T) {
	t.Parallel()
	root, outside := t.TempDir(), t.TempDir()
	for _, d := range []string{filepath.Join(root, "a", "b"), filepath.Join(outside, "deep")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "deep"), filepath.Join(root, "deep")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "a"), filepath.Join(root, "in")); err != nil {
		t.Fatal(err)
	}
	realRoot, _ := filepath.EvalSymlinks(root)
	for p, want := range map[string]string{
		root:                      realRoot,
		root + "/a/b":             filepath.Join(realRoot, "a", "b"),
		root + "/./a":             filepath.Join(realRoot, "a"),
		root + "/in/b":            filepath.Join(realRoot, "a", "b"),
		root + "x":                "",
		root + "/../x":            "",
		root + "/a/..":            "", // ".." is refused however it resolves
		root + "/out":             "", // symlink escape
		root + "/out/deep":        "",
		root + "/deep/..":         "", // cleans to root, resolves to outside
		"relative":                "",
		filepath.Dir(root):        "",
		root + "/not-yet/created": "", // a cwd must exist
	} {
		got, ok := pathUnderRoots(p, []string{root})
		if ok != (want != "") || got != want {
			t.Errorf("pathUnderRoots(%q) = %q, %v; want %q", p, got, ok, want)
		}
	}
	if _, ok := pathUnderRoots(root, nil); ok {
		t.Error("no roots admits a path")
	}
	if _, ok := pathUnderRoots(root, []string{filepath.Join(root, "missing-root")}); ok {
		t.Error("a root that does not exist admits a path")
	}
}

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
