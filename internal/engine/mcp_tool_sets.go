// mcp_tool_sets.go — per-caller scoping of the kernel MCP tool catalog.
//
// The kernel serves one MCP endpoint, but not every caller may see every
// tool. A caller's tool set is chosen from its request context:
//
//   - MCPToolSetOperator: the full catalog (every tool registered on
//     m.server, eager and deferred, plus extensions and resources). This is
//     the default when the request context names no set, so every caller on
//     the main listener keeps today's behaviour byte for byte.
//   - MCPToolSetStage: a named allow-list for external seats (the Stage
//     connector). Empty for now: the Stage tools are not in the kernel yet.
//   - Any other name: no tools and no resources (fail closed).
//
// Each non-operator set gets its own *mcp.Server and its own streamable-HTTP
// handler, built once on first use and cached. A scoped server holds only
// the tools registered through addScopedTool whose names are on its
// allow-list; a tool registered the ordinary way (mcp.AddTool on m.server,
// trackToolDeferred, or an extension via Server()) exists only on the
// operator server, so naming an operator tool in an allow-list cannot leak
// it. Because each set has its own handler, it also has its own session
// table: a session opened as an operator cannot be reused by a caller whose
// context names another set (the handler answers 404 for the unknown ID).
//
// A future public-listener route marks its callers with WithMCPToolSet
// before handing the request to MCPServer.Handler(). See
// docs/rfc-drafts/stage-into-the-kernel.md, "One endpoint, scoped by caller".
package engine

import (
	"context"
	"log/slog"
	"net/http"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCPToolSet names a slice of the kernel MCP catalog that a caller may list
// and call.
type MCPToolSet string

const (
	// MCPToolSetOperator is the full catalog. Default for callers whose
	// request context names no set (the kernel's main listener).
	MCPToolSetOperator MCPToolSet = "operator"
	// MCPToolSetStage is the allow-listed catalog for external Stage seats.
	MCPToolSetStage MCPToolSet = "stage"
)

// defaultMCPToolSetAllow returns the allow-list of each non-operator set.
// A name listed here is served only if it was registered through
// addScopedTool; an unrecognised set name is not a key here and gets no
// tools.
func defaultMCPToolSetAllow() map[MCPToolSet]map[string]bool {
	return map[MCPToolSet]map[string]bool{
		// Stage tools are not in the kernel yet; the set exists so the
		// public listener can name it, and it lists nothing until they land.
		MCPToolSetStage: {},
	}
}

type mcpToolSetCtxKey struct{}

// WithMCPToolSet returns a context that marks the caller as belonging to the
// given tool set. A listener route that serves external callers sets this
// before invoking MCPServer.Handler(); requests without it are operators.
// An empty or unrecognised name gets no tools.
func WithMCPToolSet(ctx context.Context, set MCPToolSet) context.Context {
	return context.WithValue(ctx, mcpToolSetCtxKey{}, set)
}

// MCPToolSetFromContext reports the tool set a request context names, and
// whether it names one at all.
func MCPToolSetFromContext(ctx context.Context) (MCPToolSet, bool) {
	set, ok := ctx.Value(mcpToolSetCtxKey{}).(MCPToolSet)
	return set, ok
}

// mcpToolSetForRequest resolves the caller's tool set: the context's set if
// it names one, otherwise operator.
func mcpToolSetForRequest(r *http.Request) MCPToolSet {
	if set, ok := MCPToolSetFromContext(r.Context()); ok {
		return set
	}
	return MCPToolSetOperator
}

// mcpToolScopes holds the per-set servers and handlers. The zero value is
// not usable; newMCPToolScopes builds it.
type mcpToolScopes struct {
	mu       sync.Mutex
	allow    map[MCPToolSet]map[string]bool
	scoped   map[string]func(*mcp.Server) // registrations portable to scoped servers
	servers  map[MCPToolSet]*mcp.Server
	handlers map[MCPToolSet]http.Handler
	none     http.Handler // shared empty handler for unrecognised sets
	noneSrv  *mcp.Server
}

func newMCPToolScopes() *mcpToolScopes {
	return &mcpToolScopes{
		allow:    defaultMCPToolSetAllow(),
		scoped:   make(map[string]func(*mcp.Server)),
		servers:  make(map[MCPToolSet]*mcp.Server),
		handlers: make(map[MCPToolSet]http.Handler),
	}
}

// addScopedTool registers a tool on the operator server, like mcp.AddTool
// with trackTool, and also records it so that any non-operator set whose
// allow-list names it gets the same tool and handler. Use it for tools that
// external seats may be offered (the Stage tools, when they land). Safe to
// call after a scoped server was built: the tool is added to it too.
func addScopedTool[In, Out any](m *MCPServer, t *mcp.Tool, h mcp.ToolHandlerFor[In, Out]) {
	mcp.AddTool(m.server, m.trackTool(t), h)
	reg := func(s *mcp.Server) { mcp.AddTool(s, t, h) }

	sc := m.scopes
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.scoped[t.Name] = reg
	for set, srv := range sc.servers {
		if sc.allow[set][t.Name] {
			reg(srv)
		}
	}
}

// scopedServerOptions are the options of every non-operator server: the
// same session-close cleanup as the operator server, and the tools
// capability advertised even when the set lists nothing, so tools/list
// answers with an empty list rather than an unsupported method.
func (m *MCPServer) scopedServerOptions() *mcp.ServerOptions {
	return &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{
			Logging: &mcp.LoggingCapabilities{},
			Tools:   &mcp.ToolCapabilities{ListChanged: true},
		},
		InitializedHandler: func(_ context.Context, req *mcp.InitializedRequest) {
			if req == nil || req.Session == nil {
				return
			}
			ss := req.Session
			go func() {
				_ = ss.Wait()
				m.correlation.forget(ss.ID())
			}()
		},
	}
}

func (m *MCPServer) newScopedHandler(srv *mcp.Server) http.Handler {
	return mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{SessionTimeout: mcpSessionTimeout(m.cfg)},
	)
}

// serverForToolSet returns the *mcp.Server that serves the given set:
// m.server for operator, a cached allow-listed server for a known set, and
// a shared empty server for anything else. Callers must not register tools
// on a returned scoped server directly; use addScopedTool.
func (m *MCPServer) serverForToolSet(set MCPToolSet) *mcp.Server {
	if set == MCPToolSetOperator {
		return m.server
	}
	sc := m.scopes
	sc.mu.Lock()
	defer sc.mu.Unlock()
	srv, _ := m.scopedLocked(set)
	return srv
}

// handlerForToolSet returns the streamable-HTTP handler for the given set.
func (m *MCPServer) handlerForToolSet(set MCPToolSet) http.Handler {
	if set == MCPToolSetOperator {
		return m.operatorHandler
	}
	sc := m.scopes
	sc.mu.Lock()
	defer sc.mu.Unlock()
	_, h := m.scopedLocked(set)
	return h
}

// scopedLocked builds (once) and returns the server and handler for a
// non-operator set. sc.mu must be held.
func (m *MCPServer) scopedLocked(set MCPToolSet) (*mcp.Server, http.Handler) {
	sc := m.scopes
	allow, known := sc.allow[set]
	if !known {
		if sc.none == nil {
			sc.noneSrv = mcp.NewServer(&mcp.Implementation{Name: "cogos", Version: BuildTime}, m.scopedServerOptions())
			sc.none = m.newScopedHandler(sc.noneSrv)
		}
		slog.Debug("mcp: unrecognised tool set; serving no tools", "tool_set", string(set))
		return sc.noneSrv, sc.none
	}
	if srv, ok := sc.servers[set]; ok {
		return srv, sc.handlers[set]
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "cogos", Version: BuildTime}, m.scopedServerOptions())
	for name := range allow {
		if reg, ok := sc.scoped[name]; ok {
			reg(srv)
		}
		// A listed name with no scoped registration is either not yet
		// registered (addScopedTool adds it later) or an operator-only tool;
		// either way it is not served here.
	}
	h := m.newScopedHandler(srv)
	sc.servers[set] = srv
	sc.handlers[set] = h
	return srv, h
}

// serveByToolSet is the /mcp entry point: it picks the caller's tool set
// from the request context and hands the request to that set's handler.
func (m *MCPServer) serveByToolSet(w http.ResponseWriter, r *http.Request) {
	m.handlerForToolSet(mcpToolSetForRequest(r)).ServeHTTP(w, r)
}
