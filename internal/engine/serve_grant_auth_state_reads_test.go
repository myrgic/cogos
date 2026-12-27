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
	// The same field through its other views, the transcript resolver, the
	// tool-call log and foveated assembly.
	{"constellation fovea", http.MethodGet, "/v1/constellation/fovea", ""},
	{"constellation adjacent", http.MethodGet, "/v1/constellation/adjacent?uri=cog:mem/semantic/probe", ""},
	{"hud state", http.MethodGet, "/v1/hud/state", ""},
	{"observer state", http.MethodGet, "/v1/observer/state", ""},
	{"uri resolve", http.MethodGet, "/v1/uri/resolve?uri=cog:conversations/claude-code", ScopeLedgerRead},
	{"tool calls", http.MethodGet, "/v1/tool-calls?include_args=true&include_output=true", ScopeLedgerRead},
	{"tool calls head", http.MethodHead, "/v1/tool-calls", ScopeLedgerRead},
	{"foveated context", http.MethodPost, "/v1/context/foveated", ScopeWrite},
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
	// A rebound Host is refused by the Host allowlist (421) before the grant
	// gate runs; either refusal keeps the content back.
	shapes := []struct {
		name, origin, host string
		want               int
	}{
		{"plain", "", "", http.StatusUnauthorized},
		{"loopback origin", "http://localhost:5173", "", http.StatusUnauthorized},
		{"rebound host", "", "rebind.example:6931", http.StatusMisdirectedRequest},
	}
	for _, c := range stateReadCases {
		for _, sh := range shapes {
			got, body := doStateRead(t, ts, c.method, c.path, "", sh.origin, sh.host)
			if got != sh.want {
				t.Errorf("%s (%s): %s %s with no grant = %d, want %d", c.name, sh.name, c.method, c.path, got, sh.want)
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

// The neighbours stay as they were: an exact match does not sweep in a
// string-prefixed sibling, the field-view prefixes match on a segment
// boundary, and the layout-only resolver stays exempt.
func TestGrantAuth_StateReads_Matchers(t *testing.T) {
	t.Parallel()
	for path, want := range map[string]bool{
		"/v1/cogdoc/read":   true,
		"/memory/read":      true,
		"/memory/search":    true,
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
	for path, want := range map[string]bool{
		"/v1/uri/resolve":   true,
		"/v1/tool-calls":    true,
		"/v1/uri/resolvex":  false,
		"/v1/tool-callsx":   false,
		"/v1/resolve":       false,
		"/v1/uri":           false,
		"/v1/tool-calls/x":  false,
		"/v1/conversations": false,
	} {
		if got := isLedgerClassRead(path); got != want {
			t.Errorf("%s: ledger-class read = %v, want %v", path, got, want)
		}
	}
	for path, want := range map[string]bool{
		"/v1/constellation/fovea":    true,
		"/v1/constellation/adjacent": true,
		"/v1/constellation":          true,
		"/v1/hud/state":              true,
		"/v1/observer/state":         true,
		"/v1/constellations":         false,
		"/v1/hudx":                   false,
		"/v1/observers":              false,
		"/v1/context/foveated":       false,
	} {
		if got := isFieldViewRead(path); got != want {
			t.Errorf("%s: field view = %v, want %v", path, got, want)
		}
	}
	// Still exempt with no key: the layout-only resolver. The memory search
	// is gated with the memory read.
	for _, path := range []string{"/v1/resolve?uri=cog:mem/x"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if !isGrantExemptRequest(req) {
			t.Errorf("GET %s: no longer exempt", path)
		}
	}
	if req := httptest.NewRequest(http.MethodGet, "/memory/search?query=x", nil); isGrantExemptRequest(req) {
		t.Error("GET /memory/search is still exempt")
	}
	// POST /v1/context/foveated was never exempt (it is a POST); it now needs
	// write rather than any live grant.
	req := httptest.NewRequest(http.MethodPost, foveatedContextPath, nil)
	if isGrantExemptRequest(req) {
		t.Errorf("POST %s: exempt; it must be gated", foveatedContextPath)
	}
	if got := requiredScopeForRequest(req); got != ScopeWrite {
		t.Errorf("POST %s: required scope = %q, want %q", foveatedContextPath, got, ScopeWrite)
	}
}
