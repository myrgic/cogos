package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const guardLedgerMarker = "FAKE-LEDGER-GUARD-PROBE-91c2"

func guardTestServer(t *testing.T, root string) *MCPServer {
	t.Helper()
	cfg := makeConfig(t, root)
	// makeConfig turns the grant gate off; with it off the ledger-class
	// rule follows the HTTP routes and answers everyone.
	cfg.WriteRouteGrantAuthDisabled = false
	return NewMCPServer(cfg, makeNucleus("Cog", "tester"), NewProcess(cfg, makeNucleus("Cog", "tester")))
}

// stampedRequest is a tool call as serveByToolSet hands it over for a
// verified grant with scopes.
func stampedRequest(scopes ...string) *mcp.CallToolRequest {
	h := http.Header{}
	h.Set(mcpCallerScopesHeader, strings.Join(append([]string{mcpNoGrantScopes}, scopes...), " "))
	return &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: h}}
}

// toolOut is a tool call's text; a handler error is reported as text, so a
// check for a marker or a refusal fails on it.
func toolOut(res *mcp.CallToolResult, _ any, err error) string {
	if err != nil {
		return "TOOL ERROR: " + err.Error()
	}
	return extractTextContent(res)
}

// The scopes header is the kernel's own: a client cannot send it.
func TestStampMCPCallerScopes_StripsClientValue(t *testing.T) {
	t.Parallel()
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set(mcpCallerScopesHeader, ScopeLedgerRead+" "+nodeRootScope)
	got := stampMCPCallerScopes(r).Header.Values(mcpCallerScopesHeader)
	if len(got) != 1 || got[0] != mcpNoGrantScopes {
		t.Fatalf("no grant: header %q, want only %q", got, mcpNoGrantScopes)
	}
	g := &IdentityGrant{GrantID: "g", Scope: []string{ScopeWrite}}
	r = r.WithContext(contextWithGrant(r.Context(), g))
	got = stampMCPCallerScopes(r).Header.Values(mcpCallerScopesHeader)
	if len(got) != 1 || strings.Contains(got[0], ScopeLedgerRead) || !strings.Contains(got[0], ScopeWrite) {
		t.Fatalf("write grant: header %q", got)
	}
	m := &MCPServer{cfg: &Config{}}
	h := http.Header{}
	h.Set(mcpCallerScopesHeader, got[0])
	if m.mcpLedgerReadAuthorized(context.Background(), &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: h}}) {
		t.Fatal("write-only stamp authorized ledger reads")
	}
}
