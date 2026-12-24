// serve_hook_bus_read.go — the hook grant's two bus reads.
//
// The bus event reads and the peer-awareness packet take ScopeBusRead
// (classifyRequestScope). The hook grant (surface "hook", scope ScopeHook)
// does not carry it. Two hook callers read with that grant, so this file lets
// it make exactly those two reads, in the exact shapes they are sent, and
// nothing else:
//
//	GET /v1/bus/bus_doc_activity_canary/events?after_seq=<N>
//	    the workspace's doc-activity canary (.cog/lib/doc_activity_canary.py)
//	    polling its probe bus to confirm a doc event it just sent landed;
//	    after_seq is a decimal with no sign or leading zero.
//	GET /v1/peer-awareness?sid=<sid>
//	    the UserPromptSubmit session-awareness hook
//	    (scripts/hooks/cogos_session_awareness.py) asking for its own
//	    session's packet; sid is the whole query, in the shape ValidateSid
//	    accepts, unescaped.
//
// Both with no body, an unescaped path, and no header but the grant header
// (X-Cogos-Grant, once), Accept-Encoding: identity, and Connection: close or
// keep-alive, each at most once; the peer-awareness read may also carry
// urllib's User-Agent (Python-urllib/3.<minor>). That is what the hooks'
// HTTP clients send: the canary's http.client sends the first two, and
// urllib adds User-Agent and Connection: close. Host is not a header here
// (net/http moves it to r.Host).
//
// Not allowed: another bus, the per-seq read (/events/{seq}), the SSE stream,
// stats, the cross-bus search, a peer-awareness query with budget, window,
// include_peers or any other parameter, and any write. Those fall through to
// the scope rule and are refused 403 insufficient_scope. The canary bus
// holds only the canary's own probe lines (serve_hook_scope.go: bus
// "bus_doc_activity_canary", sender "doc-activity-canary"). The packet is
// rendered for the sid named; the hook grant is one node-wide grant, so the
// sid cannot be bound to the caller that sent it (serve_hook_scope.go says
// the same of the hook's sends).

package engine

import (
	"net/http"
	"regexp"
	"strings"
)

// hookCanaryBus is the canary's probe bus, and hookCanaryEventsPath its
// events read.
const (
	hookCanaryBus        = "bus_doc_activity_canary"
	hookCanaryEventsPath = "/v1/bus/" + hookCanaryBus + "/events"
)

// hookCanaryEventsQueryRe is the whole query the canary sends: after_seq as
// urllib.parse.urlencode writes a non-negative int. 18 digits keep it inside
// the handler's strconv.Atoi on 64-bit.
var hookCanaryEventsQueryRe = regexp.MustCompile(`^after_seq=(0|[1-9][0-9]{0,17})$`)

// hookPeerAwarenessQueryRe is the whole query the session-awareness hook
// sends: sid=<sid>, interpolated unescaped, so only ValidateSid's charset
// (lowercase alphanumerics and inner hyphens) appears. ValidateSid is applied
// as well, for the rules a pattern does not carry (no "--").
var hookPeerAwarenessQueryRe = regexp.MustCompile(`^sid=([a-z0-9][a-z0-9-]{0,126}[a-z0-9])$`)

// hookUrllibUserAgentRe is the User-Agent Python's urllib.request sends.
var hookUrllibUserAgentRe = regexp.MustCompile(`^Python-urllib/3\.[0-9]{1,3}$`)

// hookCanaryEventsRead reports whether r, under grant g, is the canary's
// probe-bus read (see the file header). Only the hook grant qualifies.
func hookCanaryEventsRead(g *IdentityGrant, r *http.Request) bool {
	if !hookReadShape(g, r, hookCanaryEventsPath, false) {
		return false
	}
	return hookCanaryEventsQueryRe.MatchString(r.URL.RawQuery)
}

// hookPeerAwarenessRead reports whether r, under grant g, is the
// session-awareness hook's peer-awareness read (see the file header). Only
// the hook grant qualifies.
func hookPeerAwarenessRead(g *IdentityGrant, r *http.Request) bool {
	if !hookReadShape(g, r, peerAwarenessPath, true) {
		return false
	}
	m := hookPeerAwarenessQueryRe.FindStringSubmatch(r.URL.RawQuery)
	return m != nil && ValidateSid(m[1]) == nil
}

// hookReadShape is what both hook reads share: the hook grant, GET of
// exactly path (unescaped), no body, and only the headers the hooks' clients
// send (see the file header). urllibUA admits urllib's own User-Agent
// (Python-urllib/3.<minor>), which the session-awareness hook's client sends
// and the canary's does not. The query is each read's own check.
func hookReadShape(g *IdentityGrant, r *http.Request, path string, urllibUA bool) bool {
	if !isHookGrant(g) || r.Method != http.MethodGet {
		return false
	}
	if r.URL.RawPath != "" || r.URL.Path != path {
		return false
	}
	if r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
		return false
	}
	grantHeader := http.CanonicalHeaderKey(GrantHeaderName)
	seenGrant := false
	for name, vals := range r.Header {
		switch name {
		case grantHeader:
			if len(vals) != 1 {
				return false
			}
			seenGrant = true
		case "Accept-Encoding":
			if len(vals) != 1 || vals[0] != "identity" {
				return false
			}
		case "User-Agent":
			if !urllibUA || len(vals) != 1 || !hookUrllibUserAgentRe.MatchString(vals[0]) {
				return false
			}
		case "Connection":
			// One token, as the clients send it. A list ("close, Upgrade")
			// or any other token is refused.
			if len(vals) != 1 || (!strings.EqualFold(vals[0], "close") && !strings.EqualFold(vals[0], "keep-alive")) {
				return false
			}
		default:
			return false
		}
	}
	return seenGrant
}
