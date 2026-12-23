// mcp_read_authority.go — what an MCP tool call may read beyond the path
// rules: ledger-class content (.cog/ledger, .cog/run) needs ledger:read, the
// scope GET /v1/ledger, /v1/uri/resolve and /v1/tool-calls take.
//
// /mcp takes a write-scoped grant (serve_grant_auth.go), and the SDK hands a
// tool handler the HTTP headers of the request that carried the call
// (RequestExtra.Header), not the request context. So serveByToolSet stamps
// the scopes of the grant grantAuthMiddleware verified onto the request in
// mcpCallerScopesHeader, after deleting any value the client sent, and a
// tool reads them back from the call's own headers. Every /mcp request goes
// through serveByToolSet (the operator handler and the scoped handlers are
// reached only from it), so a client cannot supply the header itself.
//
// Callers that arrive with no HTTP request:
//
//   - the stdio transport (`cogos mcp serve`, RunStdio): a process the
//     operator launched under their own account; it keeps full reads;
//   - in-process calls (the kernel tool loop, harness dispatches, the chat
//     path's kernel tools): they carry no caller grant, so they get no
//     ledger-class reads. A dispatch started by a write-only grant therefore
//     cannot read the ledger through an audit-scope agent either.
package engine

import (
	"context"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpCallerScopesHeader carries the verified grant's scopes from
// serveByToolSet to the tool handlers. Never trusted from a client: it is
// deleted from every request before the stamp.
const mcpCallerScopesHeader = "X-Cogos-Internal-Mcp-Caller-Scopes"

// mcpNoGrantScopes is the stamp for a request that carried no verified grant
// (the gate is off, or the request came through a listener that does not run
// it, such as the Stage UI's scoped tool sets).
const mcpNoGrantScopes = "-"

// stampMCPCallerScopes returns r with mcpCallerScopesHeader set from the
// grant in r's context and any client-sent value removed.
func stampMCPCallerScopes(r *http.Request) *http.Request {
	r2 := r.Clone(r.Context())
	r2.Header.Del(mcpCallerScopesHeader)
	if g, ok := grantFromContext(r.Context()); ok {
		r2.Header.Set(mcpCallerScopesHeader, strings.Join(append([]string{mcpNoGrantScopes}, g.Scope...), " "))
	} else {
		r2.Header.Set(mcpCallerScopesHeader, mcpNoGrantScopes)
	}
	return r2
}

// mcpLedgerReadAuthorized reports whether this tool call may read
// ledger-class content.
func (m *MCPServer) mcpLedgerReadAuthorized(_ context.Context, req *mcp.CallToolRequest) bool {
	if m == nil {
		return false
	}
	if m.stdioOperator.Load() {
		return true
	}
	if req == nil || req.Extra == nil || req.Extra.Header == nil {
		return false // in-process: no caller grant
	}
	stamp := req.Extra.Header.Get(mcpCallerScopesHeader)
	if stamp == "" {
		return false // not stamped: not a request serveByToolSet saw
	}
	if m.cfg != nil && m.cfg.WriteRouteGrantAuthDisabled {
		// The operator turned the grant gate off: the HTTP routes that need
		// ledger:read answer everyone, so the tools do too.
		return true
	}
	for _, s := range strings.Fields(stamp) {
		if s == ScopeLedgerRead || s == nodeRootScope {
			return true
		}
	}
	return false
}

// httpLedgerReadAuthorized is the same question for an HTTP handler: the
// presented grant carries ledger:read (node-root carries every scope), or
// the grant gate is off.
func (s *Server) httpLedgerReadAuthorized(r *http.Request) bool {
	if s.grantAuthDisabled() {
		return true
	}
	g, ok := grantFromContext(r.Context())
	return ok && grantHasScope(g, ScopeLedgerRead)
}
