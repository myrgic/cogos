// serve_hook_bus_read.go — the hook grant's one bus read.
//
// The bus event reads take ScopeBusRead (classifyRequestScope). The hook
// grant (surface "hook", scope ScopeHook) does not carry it. The workspace's
// doc-activity canary (.cog/lib/doc_activity_canary.py) sends that grant when
// it polls its probe bus to confirm a doc event it just sent landed, so this
// file lets the grant make that one read, in the exact shape the canary sends
// it, and nothing else:
//
//	GET /v1/bus/bus_doc_activity_canary/events?after_seq=<N>
//
// with no body, an unescaped path, after_seq as the whole query (a decimal
// with no sign or leading zero), and no header but the grant header
// (X-Cogos-Grant, once) and Accept-Encoding: identity, which is what the
// canary's client (kernel_grant.request over http.client) sends. Host is not
// a header here (net/http moves it to r.Host).
//
// Not allowed: another bus, the per-seq read (/events/{seq}), the SSE stream,
// stats, the cross-bus search, the peer-awareness packet, any other query
// parameter, and any write. Those fall through to the scope rule and are
// refused 403 insufficient_scope. The bus holds only the canary's own probe
// lines (serve_hook_scope.go: bus "bus_doc_activity_canary", sender
// "doc-activity-canary").

package engine

import (
	"net/http"
	"regexp"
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

// hookCanaryEventsRead reports whether r, under grant g, is the canary's
// probe-bus read (see the file header). Only the hook grant qualifies.
func hookCanaryEventsRead(g *IdentityGrant, r *http.Request) bool {
	if !isHookGrant(g) || r.Method != http.MethodGet {
		return false
	}
	if r.URL.RawPath != "" || r.URL.Path != hookCanaryEventsPath {
		return false
	}
	if !hookCanaryEventsQueryRe.MatchString(r.URL.RawQuery) {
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
		default:
			return false
		}
	}
	return seenGrant
}
