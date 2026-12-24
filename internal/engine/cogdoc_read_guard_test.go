package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const guardSecretMarker = "FAKE-SECRET-GUARD-PROBE-7f3a"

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

// GET /v1/blocks/{hash} checked only the length, so a 64-byte value holding
// "../" named any file blobPath could join onto the store root.
func TestBlockGet_RefusesNonHexHash(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	root := srv.cfg.WorkspaceRoot
	writeProbeFile(t, filepath.Join(root, ".cog", "vault", "node-root-grant"), guardSecretMarker)
	if err := os.MkdirAll(filepath.Join(root, ".cog", "blobs"), 0o755); err != nil {
		t.Fatal(err)
	}
	tail := "/" + strings.Repeat("./", 20) + "vault/node-root-grant"
	hash := ".." + tail
	if len(hash) != 64 {
		t.Fatalf("probe hash is %d bytes", len(hash))
	}
	tok := mintScopedTestGrant(t, srv, "blocks", ScopeBlocksRead)
	got, body := doStateRead(t, ts, http.MethodGet, "/v1/blocks/"+strings.ReplaceAll(hash, "/", "%2F"), tok, "", "")
	if got == http.StatusOK || strings.Contains(body, guardSecretMarker) {
		t.Errorf("GET /v1/blocks/<path-shaped>: %d, secret %v", got, strings.Contains(body, guardSecretMarker))
	}
	// The store itself refuses it, whatever route reaches it.
	if f, err := NewBlobStore(root).Open(hash); err == nil {
		f.Close()
		t.Error("BlobStore.Open accepted a path-shaped hash")
	}
}
