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
//	                           connector_actor. A key that does not is refused
//	                           with the Stage's own 403 body, and nothing else
//	                           about the request is looked at. A resolved key is
//	                           handed to the kernel MCP handler marked with the
//	                           stage tool set, chosen here from the resolved
//	                           principal and from nothing the caller sent
//	                           (WithMCPToolSet). Reads only: every write is fenced
//	                           while group:stage-writes is python.
//	/mcp                       REFUSED, NOT SERVED. No bearer or an invalid
//	                           cgat_ token answers the same 401 and
//	                           WWW-Authenticate challenge (RFC 9728 metadata URL)
//	                           the Stage sends, so a client can start discovery.
//	                           A valid token is NOT served: audience, scope,
//	                           actor and client checks, and a principal for the
//	                           tool set, are the OAuth door's work, which this
//	                           slice does not do. It answers the listener's 404.
//	/mcp-connector/guest/...   NOT SERVED (404). The guest's room allowlist, rate
//	                           cap and tool allowlist are Stage-local data the
//	                           kernel does not hold until the import carries them.
//	/mcp-connector/enroll/...  NOT SERVED (404). No kernel enroll door exists.
//
// Nothing here dials: no route builds a transport, and the upstream counter
// stays at zero.
package engine

import (
	"net/http"
	"strings"
)

// stageNativeDoors serves the native connector doors for one listener.
type stageNativeDoors struct {
	actor string // the principal the key door admits
	links func() *ShareLinkStore
	mcp   func() *MCPServer
	// challenge builds the /mcp 401. It is a connectorAuth used only for its
	// token verdict and challenge text, never for its shadow bookkeeping.
	challenge *connectorAuth
	tally     *stageUITally
}

func newStageNativeDoors(c StageUIConfig, tally *stageUITally) *stageNativeDoors {
	links := c.shareLinks
	if links == nil {
		links = func() *ShareLinkStore { return nil }
	}
	d := &stageNativeDoors{
		actor: strings.TrimSpace(c.ConnectorActor),
		links: links,
		mcp:   c.nativeMCP,
		tally: tally,
	}
	if d.actor == "" {
		d.actor = DefaultStageConnectorActor
	}
	d.challenge = newConnectorAuth(StageUIConnectorAuthEnforce, d.actor, links, c.oauth, c.oauthResource)
	return d
}

// stageNativeToolSetFor is the one place a door's principal becomes a tool
// set. The set is chosen by the kernel from a link it resolved itself: never
// from a header, query parameter or body the caller controls.
func stageNativeToolSetFor(l *ShareLink, actor string) (MCPToolSet, bool) {
	if l == nil || l.Kind != ShareLinkKindShare || !strings.HasPrefix(l.Surface, stageSurfacePrefix) || l.Actor != actor {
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
	switch seg {
	case "guest", "enroll":
		d.tally.noteNoUpstream("/mcp-connector/" + seg)
		writeStageKeyRefusal(w, false)
		return true
	case "":
		d.writeKeyRefusal(w, r)
		return true
	}
	st := d.links()
	if st == nil {
		d.writeKeyRefusal(w, r)
		return true
	}
	l, found := st.Resolve(seg)
	if !found {
		d.writeKeyRefusal(w, r)
		return true
	}
	set, admitted := stageNativeToolSetFor(l, d.actor)
	if !admitted {
		d.writeKeyRefusal(w, r)
		return true
	}
	var m *MCPServer
	if d.mcp != nil {
		m = d.mcp()
	}
	if m == nil {
		d.tally.noteNoUpstream("/mcp-connector/{key}")
		writeStageKeyRefusal(w, false)
		return true
	}
	d.tally.noteKernel("/mcp-connector/{key}")
	ctx := WithMCPToolSet(r.Context(), set)
	// The key door's principal is the claude-web surface, as on the Stage
	// (mcp_connector.py _attribution: no origin means legacy claude-web).
	ctx = withStageAttribution(ctx, StageAttribution{
		Legacy: true, Who: stageClaudeWeb, By: stageClaudeWeb, Source: stageClaudeWeb,
	})
	m.Handler().ServeHTTP(w, r.WithContext(ctx))
	return true
}

func (d *stageNativeDoors) writeKeyRefusal(w http.ResponseWriter, r *http.Request) {
	d.tally.noteKernel("/mcp-connector/{key}")
	d.challenge.writeRefusal(w, r, connectorVerdict{door: "key"})
}

// serveOAuthDoor answers /mcp: the Stage's 401 challenge when the request has
// no usable token, and the listener's 404 when it has one (see the file header).
func (d *stageNativeDoors) serveOAuthDoor(w http.ResponseWriter, r *http.Request) {
	v, decided := d.challenge.oauthVerdict(r)
	if decided && !v.known {
		v.challenge = d.challenge.challengeFor(r, v)
		d.tally.noteKernel("/mcp")
		d.challenge.writeRefusal(w, r, v)
		return
	}
	d.tally.noteNoUpstream("/mcp")
	writeStageKeyRefusal(w, false)
}
