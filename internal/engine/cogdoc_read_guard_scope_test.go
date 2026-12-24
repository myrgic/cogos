package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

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
