// mcp_tool_sets.go — per-caller scoping of the kernel MCP tool catalog.
//
// The kernel serves one MCP endpoint, but not every caller may see every
// tool. A caller's tool set is chosen from its request context:
//
//   - No set named: the caller is an operator and gets the full catalog
//     (every tool registered on m.server, eager and deferred, plus
//     extensions and resources). Every caller on the main listener is one,
//     so it keeps today's behaviour byte for byte. Operator is not a set
//     name: only the absence of a name makes a caller an operator.
//   - MCPToolSetStage: a named allow-list for external seats (the Stage
//     connector). It lists the Stage tools the kernel implements natively
//     (mcp_stage_tools.go); the rest are still only on the Python Stage.
//   - MCPToolSetStageApp: the stage set plus the one configured page and the
//     tool that opens it (mcp_stage_app.go). Only the OAuth door gives it, and
//     only to the clients stage_ui.app lists.
//   - MCPToolSetIRC: only the private-channel read and send tools. No
//     listener selects this set yet. A tool set never grants a channel.
//   - Any other name, "operator" included: no tools and no resources (fail
//     closed).
//
// Each named set gets its own *mcp.Server and its own streamable-HTTP
// handler, built once on first use and cached. A scoped server holds only
// the tools registered through addScopedTool whose names are on its
// allow-list; a tool registered the ordinary way (mcp.AddTool on m.server,
// trackToolDeferred, or an extension via Server()) exists only on the
// operator server, so naming an operator tool in an allow-list cannot leak
// it. Resources follow the same rule: a scoped server holds only those
// recorded for its set by recordResource, and one registered on
// m.server directly (registerResources) stays with the operator. Because each
// set has its own handler, it also has its own session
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
	"maps"
	"net/http"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// MCPToolSet names a slice of the kernel MCP catalog that a caller may list
// and call.
type MCPToolSet string

// MCPToolSetStage is the allow-listed catalog for external Stage seats.
//
// There is deliberately no operator set name: a caller is an operator only
// when its request context names no set at all, so no name a caller could
// supply or influence ever reaches the full catalog.
const MCPToolSetStage MCPToolSet = "stage"

// MCPToolSetStageApp is MCPToolSetStage with the page of stage_ui.app. Without
// a served page it is the same catalog as the stage set.
const MCPToolSetStageApp MCPToolSet = "stage-app"

// MCPToolSetIRC limits discovery and dispatch to IRC, independent of the
// authenticated client, channel grant, and delivery checks inside the handlers.
const MCPToolSetIRC MCPToolSet = "irc"

// defaultMCPToolSetAllow returns the allow-list of each named set.
// A name listed here is served only if it was registered through
// addScopedTool; an unrecognised set name is not a key here and gets no
// tools.
func defaultMCPToolSetAllow() map[MCPToolSet]map[string]bool {
	// The stage set lists exactly the Stage connector tools that have a
	// native implementation (stageToolNames, mcp_stage_tools.go). The rest
	// of the Python connector's tools land one by one.
	stage := make(map[string]bool, len(stageToolNames))
	for _, name := range stageToolNames {
		stage[name] = true
	}
	irc := make(map[string]bool, len(stageIRCToolNames))
	for _, name := range stageIRCToolNames {
		irc[name] = true
	}
	app := maps.Clone(stage)
	app[stageAppTool] = true // registered only when a page is served
	return map[MCPToolSet]map[string]bool{
		MCPToolSetStage:    stage,
		MCPToolSetStageApp: app,
		MCPToolSetIRC:      irc,
	}
}

type mcpToolSetCtxKey struct{}

// WithMCPToolSet returns a context that marks the caller as belonging to the
// given tool set. A listener route that serves external callers sets this
// before invoking MCPServer.Handler(); requests without it are operators.
// Any name, including an empty one, "operator" or an unrecognised one, is
// never the operator catalog: a name that is not a known set gets no tools.
//
// The set name must never be derived from caller input (a header, query
// parameter, token claim or other request field the caller controls). The
// listener route chooses it from its own configuration and the principal it
// has already authenticated; a caller must not be able to pick its own set.
func WithMCPToolSet(ctx context.Context, set MCPToolSet) context.Context {
	return context.WithValue(ctx, mcpToolSetCtxKey{}, set)
}

// MCPToolSetFromContext reports the tool set a request context names, and
// whether it names one at all.
func MCPToolSetFromContext(ctx context.Context) (MCPToolSet, bool) {
	set, ok := ctx.Value(mcpToolSetCtxKey{}).(MCPToolSet)
	return set, ok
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

	// resources holds each set's resource registrations: being listed under a
	// set is the allow-list. A set that is not a key of allow is never served
	// any, whatever is recorded for it here.
	resources map[MCPToolSet][]func(*mcp.Server)
}

func newMCPToolScopes() *mcpToolScopes {
	return &mcpToolScopes{
		allow:     defaultMCPToolSetAllow(),
		scoped:    make(map[string]func(*mcp.Server)),
		resources: make(map[MCPToolSet][]func(*mcp.Server)),
		servers:   make(map[MCPToolSet]*mcp.Server),
		handlers:  make(map[MCPToolSet]http.Handler),
	}
}

// addScopedTool registers a tool on the operator server, like mcp.AddTool
// with trackTool, and also records it so that any named set whose
// allow-list names it gets the same tool and handler. Use it for tools that
// external seats may be offered (the Stage tools, when they land).
//
// Call it only at wiring time, from registerTools or an extension hook,
// before the handler serves its first request. Like trackTool it appends to
// m.toolMeta without a lock, and a tool added after construction is missing
// from m.toolDefs and from backfillEagerSchemas, so it is not safe to call
// concurrently with serving. A scoped server that was already built (in
// practice only by a test) gets the tool too.
func addScopedTool[In, Out any](m *MCPServer, t *mcp.Tool, h mcp.ToolHandlerFor[In, Out]) {
	mcp.AddTool(m.server, m.trackTool(t), h)
	m.scopes.record(t.Name, func(s *mcp.Server) { mcp.AddTool(s, t, h) })
}

// addScopedRawTool is addScopedTool for an untyped handler: the SDK neither
// validates the arguments against t.InputSchema nor decodes them, so the
// handler reads req.Params.Arguments itself. Use it when a tool must
// advertise one schema but accept more than the SDK's validator would (the
// Stage tools match FastMCP, which coerces where JSON Schema refuses).
func addScopedRawTool(m *MCPServer, t *mcp.Tool, h mcp.ToolHandler) {
	m.server.AddTool(m.trackTool(t), h)
	m.scopes.record(t.Name, func(s *mcp.Server) { s.AddTool(t, h) })
}

// recordResource serves r to each named set and to nobody else, the operator
// included, and applies it to the servers already built. The sets are named
// here, not in an allow-list of URIs, because a URI may be known only at
// start. The same wiring-time rule as addScopedTool applies.
func (sc *mcpToolScopes) recordResource(sets []MCPToolSet, r *mcp.Resource, h mcp.ResourceHandler) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	reg := func(s *mcp.Server) { s.AddResource(r, h) }
	for _, set := range sets {
		sc.resources[set] = append(sc.resources[set], reg)
		if srv, ok := sc.servers[set]; ok {
			reg(srv)
		}
	}
}

// record keeps a scoped tool's registration and applies it to every
// already-built server whose allow-list names it.
func (sc *mcpToolScopes) record(name string, reg func(*mcp.Server)) {
	sc.mu.Lock()
	defer sc.mu.Unlock()
	sc.scoped[name] = reg
	for set, srv := range sc.servers {
		if sc.allow[set][name] {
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
		&mcp.StreamableHTTPOptions{
			SessionTimeout: mcpSessionTimeout(m.cfg),
			// A scoped handler is reached only by a listener route that marks
			// its callers with WithMCPToolSet, and such a route (the stage_ui
			// listener) has already admitted the request's Host (loopback or its
			// public_host) in its own guard. That guard checks Origin only for
			// WebSocket upgrades and /local, not for MCP calls: for those the
			// SDK's own cross-origin protection (CrossOriginProtection, left at
			// its default here) still checks Origin. What this option turns off
			// is only the SDK's loopback Host check, which would refuse every
			// call that arrives through the tunnel: the listener binds
			// 127.0.0.1 and the Host is the public name. The operator handler
			// keeps the SDK's protection.
			DisableLocalhostProtection: true,
		},
	)
}

// serverForToolSet returns the *mcp.Server that serves a named set: a
// cached allow-listed server for a known set, and a shared empty server for
// anything else. It never returns the operator server, which serves only
// callers that name no set. Callers must not register tools on a returned
// server directly; use addScopedTool.
func (m *MCPServer) serverForToolSet(set MCPToolSet) *mcp.Server {
	sc := m.scopes
	sc.mu.Lock()
	defer sc.mu.Unlock()
	srv, _ := m.scopedLocked(set)
	return srv
}

// handlerForToolSet returns the streamable-HTTP handler for a named set.
// Like serverForToolSet it never returns the operator handler.
func (m *MCPServer) handlerForToolSet(set MCPToolSet) http.Handler {
	sc := m.scopes
	sc.mu.Lock()
	defer sc.mu.Unlock()
	_, h := m.scopedLocked(set)
	return h
}

// scopedLocked builds (once) and returns the server and handler for a
// named set. sc.mu must be held.
func (m *MCPServer) scopedLocked(set MCPToolSet) (*mcp.Server, http.Handler) {
	sc := m.scopes
	allow, known := sc.allow[set]
	if !known {
		if sc.none == nil {
			sc.noneSrv = mcp.NewServer(&mcp.Implementation{Name: "cogos", Version: BuildTime}, m.scopedServerOptions())
			sc.noneSrv.AddReceivingMiddleware(stageKeyToolGate)
			sc.none = m.newScopedHandler(sc.noneSrv)
		}
		slog.Debug("mcp: unrecognised tool set; serving no tools", "tool_set", string(set))
		return sc.noneSrv, sc.none
	}
	if srv, ok := sc.servers[set]; ok {
		return srv, sc.handlers[set]
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "cogos", Version: BuildTime}, m.scopedServerOptions())
	// A share-key caller is refused every tool it may not run before the
	// tool's handler sees the call (stage_key_scope.go). It is a no-op for
	// every other caller.
	srv.AddReceivingMiddleware(stageKeyToolGate)
	for name := range allow {
		if reg, ok := sc.scoped[name]; ok {
			reg(srv)
		}
		// A listed name with no scoped registration is either not yet
		// registered (addScopedTool adds it later) or an operator-only tool;
		// either way it is not served here.
	}
	for _, reg := range sc.resources[set] {
		reg(srv)
	}
	h := m.newScopedHandler(srv)
	sc.servers[set] = srv
	sc.handlers[set] = h
	return srv, h
}

// serveByToolSet is the /mcp entry point. A request whose context names no
// set is an operator's and goes to the operator handler; a request that
// names any set, whatever the name, goes to that set's scoped handler.
func (m *MCPServer) serveByToolSet(w http.ResponseWriter, r *http.Request) {
	// The tools see the call's headers, not its context: carry the verified
	// grant's scopes there (mcp_read_authority.go).
	r = stampMCPCallerScopes(r)
	set, named := MCPToolSetFromContext(r.Context())
	if !named {
		m.operatorHandler.ServeHTTP(w, r)
		return
	}
	m.handlerForToolSet(set).ServeHTTP(w, r)
}
