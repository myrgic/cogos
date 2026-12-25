// mcp_read_authority.go — what an MCP tool call may read beyond the path
// rules: ledger-class content (.cog/ledger, .cog/run, and the tools that
// return the ledger, events, tool calls, conversations, run logs and traces)
// needs ledger:read, the scope GET /v1/ledger, /v1/uri/resolve and
// /v1/tool-calls take; the block store (.cog/blobs, and the asset listing)
// needs blocks:read, the scope GET /v1/blobs, /v1/blocks and /v1/assets take.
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
	"fmt"
	"net/http"
	"net/url"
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
	var scopes []string
	if g, ok := grantFromContext(r.Context()); ok {
		scopes = g.Scope
	}
	r2.Header.Set(mcpCallerScopesHeader, encodeMCPCallerScopes(scopes))
	return r2
}

// encodeMCPCallerScopes is the stamp for scopes: mcpNoGrantScopes, then each
// scope path-escaped, space-separated. Escaping keeps every name one field:
// a name holding whitespace (mint refuses those now, validateGrantScopeNames,
// but a grant minted before may carry one) cannot split into two scopes, so
// "x ledger:read" is never read back as ledger:read.
func encodeMCPCallerScopes(scopes []string) string {
	var b strings.Builder
	b.WriteString(mcpNoGrantScopes)
	for _, s := range scopes {
		b.WriteByte(' ')
		b.WriteString(url.PathEscape(s))
	}
	return b.String()
}

// stampHasScope reports whether a stamp carries scope (or node-root), by
// exact name after decoding each field.
func stampHasScope(stamp, scope string) bool {
	fields := strings.Split(stamp, " ")
	if len(fields) == 0 || fields[0] != mcpNoGrantScopes {
		return false
	}
	for _, f := range fields[1:] {
		name, err := url.PathUnescape(f)
		if err != nil {
			continue
		}
		if name == scope || name == nodeRootScope {
			return true
		}
	}
	return false
}

// mcpCallerHasScope reports whether this tool call carries scope: the
// stdio operator and a gate turned off carry every scope; an in-process or
// unstamped call carries none; otherwise the verified grant's own scopes
// (node-root carries every scope).
func (m *MCPServer) mcpCallerHasScope(req *mcp.CallToolRequest, scope string) bool {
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
		// these scopes answer everyone, so the tools do too.
		return true
	}
	return stampHasScope(stamp, scope)
}

// mcpLedgerReadAuthorized reports whether this tool call may read
// ledger-class content: the ledger, events, tool calls, conversations, run
// logs and traces.
func (m *MCPServer) mcpLedgerReadAuthorized(_ context.Context, req *mcp.CallToolRequest) bool {
	return m.mcpCallerHasScope(req, ScopeLedgerRead)
}

// mcpBlocksReadAuthorized reports whether this tool call may read the block
// store or list what it holds.
func (m *MCPServer) mcpBlocksReadAuthorized(_ context.Context, req *mcp.CallToolRequest) bool {
	return m.mcpCallerHasScope(req, ScopeBlocksRead)
}

// mcpContentReadAuth is what a raw content read in this tool call may reach.
func (m *MCPServer) mcpContentReadAuth(ctx context.Context, req *mcp.CallToolRequest) contentReadAuth {
	return contentReadAuth{Ledger: m.mcpLedgerReadAuthorized(ctx, req), Blocks: m.mcpBlocksReadAuthorized(ctx, req),
		Admin: m.mcpCallerHasScope(req, ScopeAdmin)}
}

// requireToolScope wraps a tool handler so a call whose grant lacks scope is
// refused before the handler runs. It gates the tools that return the same
// content an HTTP route gates behind that scope: ledger:read for the ledger,
// events, tool calls, conversations, the kernel log and the run traces;
// blocks:read for the asset listing. It is applied where the tool is
// registered, so a direct call and a cog_tool_invoke dispatch are both
// gated.
func requireToolScope[In any](m *MCPServer, tool, scope string, h mcp.ToolHandlerFor[In, any]) mcp.ToolHandlerFor[In, any] {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		if !m.mcpCallerHasScope(req, scope) {
			return mcpScopeRefusal(tool, scope)
		}
		return h(ctx, req, in)
	}
}

// mcpScopeRefusal is the tool text for a call refused for want of scope.
func mcpScopeRefusal(tool, scope string) (*mcp.CallToolResult, any, error) {
	return textResult(fmt.Sprintf("%s refused: it returns %s content; the calling grant needs %s", tool, scopeContentKind(scope), scope))
}

func scopeContentKind(scope string) string {
	switch scope {
	case ScopeBlocksRead:
		return "block-store"
	case ScopeAdmin:
		return "operator-only"
	}
	return "ledger-class"
}

// httpContentReadAuth is the same question for an HTTP handler: what the
// presented grant's scopes reach (node-root carries every scope), or
// everything when the grant gate is off.
func (s *Server) httpContentReadAuth(r *http.Request) contentReadAuth {
	if s.grantAuthDisabled() {
		return contentReadAuth{Ledger: true, Blocks: true, Admin: true}
	}
	g, ok := grantFromContext(r.Context())
	return contentReadAuth{
		Ledger: ok && grantHasScope(g, ScopeLedgerRead),
		Blocks: ok && grantHasScope(g, ScopeBlocksRead),
		Admin:  ok && grantHasScope(g, ScopeAdmin),
	}
}
