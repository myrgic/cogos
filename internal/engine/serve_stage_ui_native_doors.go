// serve_stage_ui_native_doors.go — the kernel's own Stage connector doors on a
// stage_ui listener that has no upstream (amendment two-tracks §4.2 phase 1,
// §5.5 "the kernel with no Stage rooms", §5.11 the second hostname).
//
// Off unless stage_ui.native_doors is true AND stage_ui.upstream is "none".
// A listener that proxies to the Python Stage never serves these routes, even
// with the flag set: the handler turns the flag off for it (and says so in the
// log), so stage.myrgic.com's behaviour cannot change by this file.
//
// What is served natively, and what is not:
//
//	/mcp-connector/<key>/...   SERVED. The key resolves in the share-link store
//	                           by the same rule the edge check uses
//	                           (serve_stage_ui_connector.go): a live "share" link on
//	                           a stage/ surface whose actor is the listener's
//	                           connector_actor. With no connector_actor set (or one
//	                           that is not an actor id, or one that names the
//	                           owner: oauthActor or stageRelayPerson) the door
//	                           admits no key at all: there is no default here, and
//	                           a share key never acts as the owner. The link must also
//	                           carry a scope, a room key's room or a home key's
//	                           home (stage_key_scope.go). A key that fails any of
//	                           this is refused with the Stage's own 403 body, and
//	                           nothing else about the request is looked at. A
//	                           resolved key is handed to the kernel MCP handler
//	                           marked with the stage tool set, chosen here from
//	                           the resolved principal and from nothing the caller
//	                           sent (WithMCPToolSet), and attributed to its own
//	                           link and scope: it sees only its scope's rooms, and
//	                           every tool a share key is refused (run-starting,
//	                           owner-only, node-wide reads, unclassified) is left
//	                           out of its tools/list and refused on tools/call
//	                           before the handler runs (stageKeyToolGate). Every
//	                           line it writes carries its link id in origin.link.
//	                           An IRC seat key (a "connector" link on
//	                           stage/irc/<account>, any actor but the owner)
//	                           opens here too, with the IRC tool set only, and
//	                           whatever connector_actor is: its own switch is
//	                           link_seats in the IRC configuration.
//	                           Every write is fenced while group:stage-writes is
//	                           python.
//	/mcp                       SERVED: the OAuth sign-in door
//	                           (serve_stage_ui_oauth_door.go). A bearer access
//	                           token this kernel's authorization server issued,
//	                           live, for oauth.resource, carrying mcp:connector,
//	                           acting for chaz through a registered client,
//	                           opens the stage tool set; anything else answers
//	                           the Stage's own 401/403 and WWW-Authenticate
//	                           challenge, byte for byte.
//	/mcp-connector/guest/...   NOT SERVED (404). The guest's room allowlist, rate
//	                           cap and tool allowlist are Stage-local data the
//	                           kernel does not hold until the import carries them.
//	/mcp-connector/enroll/...  NOT SERVED (404). No kernel enroll door exists.
//
// Paths. The door reads the key from the cleaned path. A request whose raw
// path and cleaned path name different key segments (dot-dot segments, a
// door prefix reached only after cleaning) is refused with the Stage's 403,
// so the key resolved here is always the one the edge check read. Doubled
// slashes after the prefix, %2F-encoded slashes (decoded before the path is
// seen), trailing segments and any method are left to the Stage's own rules
// (stageConnectorKeySegment) and the SDK's; the prefix match is case
// sensitive, as the Stage's is.
//
// Sessions. An MCP session is bound to the key AND the link that opened it,
// and a key holds a bounded number of them
// (serve_stage_ui_native_doors_sessions.go). With no MCP server behind the
// door, every key, valid or not, gets the same 404, before any key lookup.
//
// Nothing here dials: no route builds a transport, and the upstream counter
// stays at zero.
package engine

import (
	"log/slog"
	"net/http"
	"strings"
)

// stageNativeDoors serves the native connector doors for one listener.
type stageNativeDoors struct {
	actor  string // the principal the key door admits
	links  func() *ShareLinkStore
	mcp    func() *MCPServer
	gemini func() OAuthGeminiConfig
	// events answers MCP Events on the OAuth door (nil: none).
	events func() *stageMCPEvents
	// challenge builds the /mcp 401. It is a connectorAuth used only for its
	// token verdict and challenge text, never for its shadow bookkeeping.
	challenge *connectorAuth
	tally     *stageUITally
	// sessions binds MCP session ids to the key that opened them
	// (serve_stage_ui_native_doors_sessions.go).
	sessions *stageSessionTable
}

// stageNativeDoorsTestHook, when set by a test, is handed each door set as it
// is built, so a test can read the door's session table. Never set in
// production.
var stageNativeDoorsTestHook func(*stageNativeDoors)

func newStageNativeDoors(c StageUIConfig, tally *stageUITally) *stageNativeDoors {
	links := c.shareLinks
	if links == nil {
		links = func() *ShareLinkStore { return nil }
	}
	d := &stageNativeDoors{
		actor:    strings.TrimSpace(c.ConnectorActor),
		links:    links,
		mcp:      c.nativeMCP,
		gemini:   c.oauthGemini,
		events:   c.mcpEvents,
		tally:    tally,
		sessions: newStageSessionTable(stageDoorSessionCap),
	}
	switch {
	case stageConnectorActorIsOwner(d.actor):
		// A share key never acts as the owner: a connector_actor that names
		// the owner admits no key (fail closed).
		slog.Error("stage-ui: the native key door admits no key: stage_ui.connector_actor names the owner, and a share key never acts as the owner")
		d.actor = ""
	case !validActorID(d.actor):
		// No default: an unset, empty or malformed connector_actor admits no
		// key, rather than a whole class of them.
		if c.NativeDoors {
			slog.Warn("stage-ui: the native key door admits no key: stage_ui.connector_actor is not set to an actor id")
		}
		d.actor = ""
	}
	d.challenge = newConnectorAuth(StageUIConnectorAuthEnforce, d.actor, true, true, links, c.oauth, c.oauthResource)
	if stageNativeDoorsTestHook != nil {
		stageNativeDoorsTestHook(d)
	}
	return d
}

// stageConnectorActorIsOwner reports whether actor names the owner: the OAuth
// door's actor (oauthActor) or the person the Python Stage relays for
// (stageRelayPerson). A connector_actor that does is refused by the native key
// door, the edge check and the stage_ui_listeners builder, so a share key is
// never attributed as the owner.
func stageConnectorActorIsOwner(actor string) bool {
	a := strings.TrimSpace(actor)
	return a != "" && (strings.EqualFold(a, oauthActor) || strings.EqualFold(a, stageRelayPerson))
}

// stageNativeToolSetFor is the one place a door's principal becomes a tool
// set. The set is chosen by the kernel from a link it resolved itself: never
// from a header, query parameter or body the caller controls.
func stageNativeToolSetFor(l *ShareLink, actor string) (MCPToolSet, bool) {
	if isStageIRCLink(l) {
		return MCPToolSetIRC, true
	}
	if !validActorID(actor) || l == nil || l.Kind != ShareLinkKindShare || !strings.HasPrefix(l.Surface, stageSurfacePrefix) || l.Actor != actor {
		return "", false
	}
	return MCPToolSetStage, true
}

// serve handles r when it is one of the doors, and reports whether it did.
// clean is the cleaned request path. The caller has already passed the
// listener's guard.
func (d *stageNativeDoors) serve(w http.ResponseWriter, r *http.Request, clean string) bool {
	if clean == stageConnectorOAuthPath {
		d.serveOAuthDoor(w, r)
		return true
	}
	seg, ok := stageConnectorKeySegment(clean)
	if !ok {
		return false
	}
	// The edge check (serve_stage_ui_connector.go) reads the key from the raw
	// request path, this door from the cleaned one. A path where the two
	// disagree ("/mcp-connector/A/../B/mcp", "/x/../mcp-connector/B/mcp") is
	// refused, so the key this door resolves is always the key the edge saw.
	if rawSeg, rawOK := stageConnectorKeySegment(r.URL.Path); !rawOK || rawSeg != seg {
		d.writeKeyRefusal(w, r)
		return true
	}
	sid := r.Header.Get(stageMCPSessionHeader)
	var m *MCPServer
	if d.mcp != nil {
		m = d.mcp()
	}
	switch seg {
	case "guest", "enroll":
		d.tally.noteNoUpstream("/mcp-connector/" + seg)
		writeStageKeyRefusal(w, false)
		return true
	case "":
		d.writeKeyRefusal(w, r)
		return true
	}
	// No MCP server: answer before the key is looked at, the same for a valid
	// key as for an invalid one, so the status cannot tell a caller which keys
	// are live.
	if m == nil {
		d.tally.noteNoUpstream("/mcp-connector/{key}")
		writeStageKeyRefusal(w, false)
		return true
	}
	// gone: the key does not (or no longer does) open this door. A session
	// bound to exactly that key ends with it.
	gone := func() {
		if sid != "" && d.sessions.boundTo(sid, sha256Hex(seg)) {
			d.sessions.drop(sid)
			closeStageSession(m, sid)
		}
		d.writeKeyRefusal(w, r)
	}
	st := d.links()
	if st == nil {
		gone()
		return true
	}
	l, found := st.Resolve(seg)
	if !found {
		gone()
		return true
	}
	set, admitted := stageNativeToolSetFor(l, d.actor)
	if !admitted {
		gone()
		return true
	}
	// A link with no room or home scope opens nothing (fail closed).
	scope, scoped := stageKeyScopeOf(l, st)
	if !scoped {
		gone()
		return true
	}
	if sid != "" {
		switch d.sessions.checkLinkID(sid, l.IntegrityHash, l.LinkID) {
		case stageSessionMismatch:
			d.writeKeyRefusal(w, r)
			return true
		case stageSessionStaleLink:
			// The same token, now under another link (the key was revoked and
			// imported again): the session was opened under the old link and
			// ends here.
			d.sessions.drop(sid)
			closeStageSession(m, sid)
			d.writeKeyRefusal(w, r)
			return true
		case stageSessionUnknown:
			d.tally.noteKernel("/mcp-connector/{key}")
			writeStageUnknownSession(w)
			return true
		}
	}
	d.tally.noteKernel("/mcp-connector/{key}")
	ctx := WithMCPToolSet(r.Context(), set)
	// The caller is attributed to the link that admitted it: its id, actor
	// and scope (stage_key_scope.go), not a surface name every key shares.
	ctx = withStageAttribution(ctx, stageKeyAttribution(scope))
	// The link that admitted this request. The SDK runs a session's tool
	// handlers with the context of the request that carried initialize, so the
	// value a backend reads from a tool call is the link the session was OPENED
	// under, not the link of the call's own request. They are the same link
	// because the session binding refuses any request whose resolved link id
	// differs from the one recorded at initialize (sessions.checkLinkID above).
	ctx = withStageKeyLink(ctx, l.LinkID)
	if sid == "" && r.Method == http.MethodPost {
		w = &stageSessionBinder{ResponseWriter: w, bind: func(newSID string) {
			if evicted := d.sessions.bindLink(newSID, l.IntegrityHash, l.LinkID); evicted != "" {
				closeStageSession(m, evicted)
			}
			d.watchStageSession(m, newSID)
		}}
	}
	m.Handler().ServeHTTP(w, r.WithContext(ctx))
	if sid != "" && r.Method == http.MethodDelete {
		d.sessions.drop(sid)
	}
	return true
}

func (d *stageNativeDoors) writeKeyRefusal(w http.ResponseWriter, r *http.Request) {
	d.tally.noteKernel("/mcp-connector/{key}")
	d.challenge.writeRefusal(w, r, connectorVerdict{door: "key"})
}
