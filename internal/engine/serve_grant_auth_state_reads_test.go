package engine

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Workspace memory and live pipeline state: GET /v1/cogdoc/read and
// GET /memory/read return raw workspace files (cog:mem/... is operator
// memory), GET /v1/debug/last and /v1/debug/context return the latest prompt
// and context-window previews, and GET /v1/context names the documents in
// the attentional field. All five used to fall under the blanket GET
// exemption, so any local process, or a page whose host name rebinds to
// loopback, read them with no credential.
//
// NEGATIVE CONTROL: on the pre-change code every "no grant" case below
// reached its handler (200, or 404 "no requests yet" for the debug pair) and
// the memory body came back; every "wrong scope" case reached it too.

const stateReadsProbeBody = "STATE-READS-PROBE-MEMORY"

var stateReadCases = []struct {
	name, method, path, scope string
}{
	{"cogdoc read", http.MethodGet, "/v1/cogdoc/read?uri=cog:mem/semantic/probe", ScopeWrite},
	{"cogdoc read head", http.MethodHead, "/v1/cogdoc/read?uri=cog:mem/semantic/probe", ScopeWrite},
	{"memory read", http.MethodGet, "/memory/read?path=semantic/probe.cog.md", ScopeWrite},
	{"debug last", http.MethodGet, "/v1/debug/last", ScopeLedgerRead},
	{"debug context", http.MethodGet, "/v1/debug/context", ScopeLedgerRead},
	{"context field", http.MethodGet, "/v1/context", ""},
}

func newStateReadsTestServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	srv := newGrantAuthTestServer(t)
	p := filepath.Join(srv.cfg.WorkspaceRoot, ".cog", "mem", "semantic", "probe.cog.md")
	if err := os.WriteFile(p, []byte(stateReadsProbeBody), 0o644); err != nil {
		t.Fatalf("write probe memory: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts
}

// doStateRead sends one request. origin and host, when set, stand in for a
// browser page: a loopback Origin (another local port, echoed by CORS) or a
// rebound Host with no Origin (a same-origin fetch after DNS rebinding).
func doStateRead(t *testing.T, ts *httptest.Server, method, path, token, origin, host string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, ts.URL+path, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if token != "" {
		req.Header.Set(GrantHeaderName, token)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestGrantAuth_StateReads_NoGrant_401(t *testing.T) {
	t.Parallel()
	_, ts := newStateReadsTestServer(t)
	shapes := []struct{ name, origin, host string }{
		{"plain", "", ""},
		{"loopback origin", "http://localhost:5173", ""},
		{"rebound host", "", "rebind.example:6931"},
	}
	for _, c := range stateReadCases {
		for _, sh := range shapes {
			got, body := doStateRead(t, ts, c.method, c.path, "", sh.origin, sh.host)
			if got != http.StatusUnauthorized {
				t.Errorf("%s (%s): %s %s with no grant = %d, want 401", c.name, sh.name, c.method, c.path, got)
			}
			if strings.Contains(body, stateReadsProbeBody) {
				t.Errorf("%s (%s): memory content returned with no grant", c.name, sh.name)
			}
		}
	}
}

func TestGrantAuth_StateReads_WrongScope_403(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	// write does not read the pipeline snapshot; ledger:read does not read
	// workspace files.
	writeOnly := mintScopedTestGrant(t, srv, "state-write-only", ScopeWrite)
	ledgerOnly := mintScopedTestGrant(t, srv, "state-ledger-only", ScopeLedgerRead)
	unrelated := mintScopedTestGrant(t, srv, "state-unrelated", ScopeRelaySend, ScopeBlocksRead)
	for _, c := range stateReadCases {
		if c.scope == "" {
			continue
		}
		other := ledgerOnly
		if c.scope == ScopeLedgerRead {
			other = writeOnly
		}
		for label, tok := range map[string]string{"other scope": other, "unrelated scopes": unrelated} {
			got, body := doStateRead(t, ts, c.method, c.path, tok, "", "")
			if got != http.StatusForbidden {
				t.Errorf("%s with %s = %d, want 403", c.name, label, got)
			}
			if strings.Contains(body, stateReadsProbeBody) {
				t.Errorf("%s with %s: memory content returned", c.name, label)
			}
		}
	}
}

func TestGrantAuth_StateReads_InferenceOnlyGrant_403(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	infer := mintScopedTestGrant(t, srv, "state-infer", ScopeInference)
	for _, c := range stateReadCases {
		if got, _ := doStateRead(t, ts, c.method, c.path, infer, "", ""); got != http.StatusForbidden {
			t.Errorf("%s with an inference-only grant = %d, want 403", c.name, got)
		}
	}
}

func TestGrantAuth_StateReads_RightScopeOrNodeRoot_Pass(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	write := mintScopedTestGrant(t, srv, "state-write", ScopeWrite)
	ledger := mintScopedTestGrant(t, srv, "state-ledger", ScopeLedgerRead)
	live := mintScopedTestGrant(t, srv, "state-live", "test")
	root := mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScope)
	for _, c := range stateReadCases {
		tok := live
		switch c.scope {
		case ScopeWrite:
			tok = write
		case ScopeLedgerRead:
			tok = ledger
		}
		for label, token := range map[string]string{"scoped": tok, "node-root": root} {
			got, body := doStateRead(t, ts, c.method, c.path, token, "", "")
			if got == http.StatusUnauthorized || got == http.StatusForbidden {
				t.Errorf("%s with %s grant = %d; the gate must let it through", c.name, label, got)
			}
			if c.method == http.MethodGet && c.scope == ScopeWrite && !strings.Contains(body, stateReadsProbeBody) {
				t.Errorf("%s with %s grant: memory content missing (status %d)", c.name, label, got)
			}
		}
	}
}

// The neighbours stay as they were: the context routes under /v1/context/
// are not swept in by the exact /v1/context match, and a /v1/debugger-shaped
// path is not in the /v1/debug family.
func TestGrantAuth_StateReads_Matchers(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]bool{
		"/v1/cogdoc/read":   true,
		"/memory/read":      true,
		"/memory/search":    false,
		"/v1/cogdoc":        false,
		"/v1/cogdoc/readx":  false,
		"/v1/debug/last":    true,
		"/v1/debug/context": true,
		"/v1/debug":         true,
		"/v1/debugger":      false,
	} {
		got := isMemoryContentRead(path) || isDebugSnapshotRead(path)
		if got != want {
			t.Errorf("%s: gated content read = %v, want %v", path, got, want)
		}
	}
	for _, path := range []string{"/v1/context/foveated", "/v1/context/build"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if !isGrantExemptRequest(req) {
			t.Errorf("GET %s: no longer exempt; only the exact /v1/context route was meant to move", path)
		}
	}
}
