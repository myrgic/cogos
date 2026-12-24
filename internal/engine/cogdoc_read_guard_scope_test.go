package engine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A path in both ledger-class content and the block store needs both
// scopes: the classification keeps every class it sees.
func TestContentPathClass_KeepsEveryClass(t *testing.T) {
	t.Parallel()
	for rel, want := range map[string]contentClass{
		".cog/run/x/.cog/blobs/y":             contentLedger | contentBlocks,
		".cog/blobs/x/.cog/ledger/y":          contentLedger | contentBlocks,
		".cog/state/assets/x/.cog/run/y":      contentLedger | contentBlocks,
		".cog/state/conversations/_meta.json": contentLedger,
		".cog/state/assets/index.jsonl":       contentBlocks,
		".cog/observatory/ingest/a.jsonl":     contentLedger,
		".cog/state/eval-baselines.json":      contentOrdinary,
		".cog/reviews-shadow/x.json":          contentOrdinary,
		"state/conversations/x":               contentOrdinary,
		".cog/run/x/.cog/vault/y":             contentSecret,
	} {
		if got := contentPathClass(rel, false); got != want {
			t.Errorf("%s: class %v, want %v", rel, got, want)
		}
	}
	root := makeWorkspace(t)
	p := filepath.Join(root, ".cog", "run", "x", ".cog", "blobs", "y")
	writeProbeFile(t, p, guardBlobMarker)
	for _, c := range []struct {
		auth contentReadAuth
		want error
	}{
		{contentReadAuth{Ledger: true}, errContentReadNeedsBlocks},
		{contentReadAuth{Blocks: true}, errContentReadNeedsLedger},
		{contentReadAuth{}, errContentReadNeedsLedger},
		{contentReadAuth{Ledger: true, Blocks: true}, nil},
	} {
		f, err := openGuardedContent(root, p, c.auth)
		if f != nil {
			f.Close()
		}
		if !errors.Is(err, c.want) && !(c.want == nil && err == nil) {
			t.Errorf("auth %+v: err %v, want %v", c.auth, err, c.want)
		}
	}
}

// Scope names holding whitespace are refused at mint, and the MCP stamp
// cannot be split: a grant scoped "x ledger:read" (minted before the
// refusal) carries no ledger:read.
func TestGrantScopeNames_NoWhitespaceAndStampUnsplittable(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"x ledger:read", "ledger:read ", " ledger:read", "x\tledger:read", "x\nledger:read", "x\u00a0ledger:read", "x\u2003y", "x\x00y"} {
		if err := validateGrantScopeNames([]string{bad}); err == nil {
			t.Errorf("scope %q accepted", bad)
		}
	}
	for _, ok := range []string{ScopeLedgerRead, ScopeWrite, "custom:thing"} {
		if err := validateGrantScopeNames([]string{ok}); err != nil {
			t.Errorf("scope %q refused: %v", ok, err)
		}
	}
	m := guardTestServer(t, makeWorkspace(t))
	header := func(scopes ...string) *mcp.CallToolRequest {
		h := http.Header{}
		h.Set(mcpCallerScopesHeader, encodeMCPCallerScopes(scopes))
		return &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: h}}
	}
	for _, scopes := range [][]string{{"x " + ScopeLedgerRead}, {"x\t" + ScopeLedgerRead}, {ScopeLedgerRead + " x"}, {"%20" + ScopeLedgerRead}, {"x " + nodeRootScope}} {
		if m.mcpCallerHasScope(header(scopes...), ScopeLedgerRead) {
			t.Errorf("stamp of %q carries ledger:read", scopes)
		}
	}
	if !m.mcpCallerHasScope(header(ScopeWrite, ScopeLedgerRead), ScopeLedgerRead) || !m.mcpCallerHasScope(header(nodeRootScope), ScopeBlocksRead) {
		t.Error("exact scope names no longer match")
	}
}

// grantHeaderTransport adds the grant header to every request of an MCP client.
type grantHeaderTransport struct{ token string }

func (g grantHeaderTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(GrantHeaderName, g.token)
	return http.DefaultTransport.RoundTrip(r)
}

// End to end over HTTP /mcp with real grants: the scope gate on the ledger
// tools sees the grant through serveByToolSet's stamp, so a ledger:read
// grant reads and a write-only grant is refused. Without the stamp both
// would be refused.
func TestMCPOverHTTP_GrantScopesReachTools(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	appendTestEvent(t, srv.cfg.WorkspaceRoot, "sess-e2e", "insight.captured", map[string]interface{}{"summary": guardLedgerMarker}, "")
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	call := func(token, tool string, args map[string]any) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		client := mcp.NewClient(&mcp.Implementation{Name: "grant-e2e", Version: "0"}, nil)
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:             ts.URL + "/mcp",
			HTTPClient:           &http.Client{Transport: grantHeaderTransport{token}},
			DisableStandaloneSSE: true,
			MaxRetries:           -1,
		}, nil)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		defer session.Close()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		return extractTextContent(res)
	}
	reader := mintScopedTestGrant(t, srv, "e2e-ledger", ScopeWrite, ScopeLedgerRead)
	writer := mintScopedTestGrant(t, srv, "e2e-write", ScopeWrite)
	invoke := map[string]any{"name": "cog_read_events", "args": map[string]any{}}

	if text := call(reader, "cog_tool_invoke", invoke); !strings.Contains(text, guardLedgerMarker) {
		t.Errorf("ledger:read grant through /mcp: %.300q, want the event", text)
	}
	if text := call(writer, "cog_tool_invoke", invoke); strings.Contains(text, guardLedgerMarker) || !strings.Contains(text, ScopeLedgerRead) {
		t.Errorf("write-only grant through /mcp: %.300q, want a ledger:read refusal", text)
	}
}

// handleBlockGet's own hex check, apart from the store's: an upper-case hash
// passes the store (it lower-cases before checking) and names a different
// path, so only the handler's check refuses it.
func TestBlockGet_HandlerHexCheck(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	root := srv.cfg.WorkspaceRoot
	hash, err := NewBlobStore(root).Store([]byte("ordinary blob"), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	upper := strings.ToUpper(hash)
	// A file at the path the upper-case name joins to, which the store
	// would serve.
	writeProbeFile(t, filepath.Join(root, ".cog", "blobs", upper[:2], upper[2:]), guardBlobMarker)
	tok := mintScopedTestGrant(t, srv, "blocks-hex", ScopeBlocksRead)
	if got, body := doStateRead(t, ts, http.MethodGet, "/v1/blocks/"+upper, tok, "", ""); got != http.StatusBadRequest || strings.Contains(body, guardBlobMarker) {
		t.Errorf("GET /v1/blocks/<UPPER>: %d %.80q, want 400", got, body)
	}
	if got, body := doStateRead(t, ts, http.MethodGet, "/v1/blocks/"+hash, tok, "", ""); got != http.StatusOK || body != "ordinary blob" {
		t.Errorf("GET /v1/blocks/<hash>: %d %.80q, want the blob", got, body)
	}
}

// The whole-file readers refuse a file over contentReadMaxBytes with a clear
// error instead of reading it into memory.
func TestContentReads_SizeCap(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	root := srv.cfg.WorkspaceRoot
	big := filepath.Join(root, ".cog", "mem", "semantic", "big.cog.md")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(contentReadMaxBytes + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	at := filepath.Join(root, ".cog", "mem", "semantic", "at-cap.cog.md")
	if err := os.WriteFile(at, []byte("---\ntitle: at cap\n---\n"+strings.Repeat("a", contentReadMaxBytes-22)), 0o644); err != nil {
		t.Fatal(err)
	}
	tok := mintScopedTestGrant(t, srv, "size-cap", ScopeWrite)
	if got, body := doStateRead(t, ts, http.MethodGet, "/v1/cogdoc/read?uri="+url.QueryEscape("cog:mem/semantic/big"), tok, "", ""); got != http.StatusRequestEntityTooLarge || !strings.Contains(body, "8 MiB") {
		t.Errorf("/v1/cogdoc/read over the cap: %d %.120q, want 413", got, body)
	}
	if got, body := doStateRead(t, ts, http.MethodGet, "/memory/read?path=semantic/big.cog.md", tok, "", ""); got != http.StatusRequestEntityTooLarge || !strings.Contains(body, "8 MiB") {
		t.Errorf("/memory/read over the cap: %d %.120q, want 413", got, body)
	}
	m := NewMCPServer(srv.cfg, makeNucleus("Cog", "tester"), srv.process)
	if text := toolOut(m.toolReadCogdoc(context.Background(), stampedRequest(ScopeWrite), readCogdocInput{URI: "cog:mem/semantic/big"})); !strings.Contains(text, "8 MiB") {
		t.Errorf("cog_read_cogdoc over the cap: %.200q", text)
	}
	if _, err := MemoryTOC(root, "semantic/big.cog.md", false); err == nil || !strings.Contains(err.Error(), "8 MiB") {
		t.Errorf("cog_memory_toc over the cap: %v", err)
	}
	if got, _ := doStateRead(t, ts, http.MethodGet, "/v1/cogdoc/read?uri="+url.QueryEscape("cog:mem/semantic/at-cap"), tok, "", ""); got != http.StatusOK {
		t.Errorf("/v1/cogdoc/read at the cap: %d, want 200", got)
	}
}
