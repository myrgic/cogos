// serve_stage_ui_connector.go — the kernel checks connector credentials at the
// Stage edge (stage_ui.connector_auth).
//
// Two connector doors sit behind the Stage UI listener today, and the Python
// Stage is the only thing that checks the credential on either:
//
//   - the OAuth door, POST/GET /mcp, takes `Authorization: Bearer cgat_...`,
//     an access token THIS kernel's authorization server issued. The Stage
//     asks the kernel about it over HTTP (/v1/oauth/introspect) on every
//     uncached call.
//   - the key door, /mcp-connector/<key>/..., takes a Stage key in the path.
//     The Stage admits it only when the key resolves to the connector actor
//     (claude-web): its home key, a room it owns, or one of its member keys.
//     keys_sync.py mirrors those keys into the kernel's share-link store.
//
// The kernel holds both stores in-process, so it can give the same verdict at
// the edge for the price of a map lookup, before a request reaches Python.
//
// kernel.yaml (stage_ui.connector_auth):
//
//	off     (default) nothing changes
//	shadow  the kernel works out its verdict, lets the request through, and
//	        compares with the Stage's answer in the proxy's ModifyResponse.
//	        Disagreements are counted and logged (rate limited); the response
//	        is never altered.
//	enforce the kernel answers a credential it does not know itself, with the
//	        Stage's exact refusal, and never sends it upstream. Everything the
//	        kernel knows still goes to the Stage, which keeps deciding scope,
//	        actor and client (its 403 insufficient_scope stays its own).
//
// What the kernel decides, per door:
//
//	/mcp (exact)   no bearer                    401 "bearer token required"
//	               not cgat_                    401 "invalid token"
//	               unknown/expired/dead grant   401 "invalid token"
//	               approver device not live     401 "invalid token" (same as introspection's inactive)
//	               otherwise                    upstream (audience, scope, actor and client
//	                                            stay the Stage's: its resource is its own
//	                                            STAGE_OAUTH_RESOURCE, which the kernel does not read)
//	/mcp-connector/<key>/...
//	               key not a live "share" link on a stage/ surface,
//	               or its actor is not connector_actor   403 "key does not resolve to a principal"
//	               otherwise                    upstream
//	/mcp-connector/guest/..., /mcp-connector/enroll/...
//	               not decided (Stage-local credentials the kernel does not hold); counted as skipped
//
// The key segment is read the way the Stage reads it (leading slashes
// stripped, so /mcp-connector//KEY/ is KEY). The key door is left to the Stage
// whenever the mirror holds no live stage/ key for connector_actor at all:
// that is keys_sync off or not yet run, and refusing there would turn a sync
// outage into a connector outage. A key minted after the last sync is still
// refused under enforce until it reaches the mirror. keys_sync.py reconciles
// when the Stage's key set changes, so the gap is normally one sync pass; a
// failed pass is retried every RETRY_S (300 s), and that whole time a new
// claude-web key is refused at the edge. The mirror carries no freshness mark
// the kernel could check (keys_sync does not run on a timer when nothing
// changes), so the guard is operational: run shadow until
// disagree_stage_known_kernel_unknown and challenge_mismatch both read 0 over
// a period that includes a key being issued, and only then turn on enforce.
//
// WebSocket upgrades are not decided (the Stage refuses them on /mcp itself).
// A key-door refusal does not count toward the lockout, matching today, where
// the Stage's own 403 on that door is not counted either: a stale connector key
// retried by a shared client egress must not lock that egress out of /mcp.
//
// Shadow verdicts on the Stage side: the key door "admitted" means the Stage
// did not answer 403; the OAuth door "admitted" means it answered neither 401
// nor 503 (a 503 is the Stage failing to reach the kernel and is skipped). A
// token revoked within the Stage's 15 s positive introspection cache shows as
// a brief kernel-unknown/Stage-known disagreement; that is expected.
//
// Log line (WARN, at most 10 a minute, the next carries the count suppressed):
//
//	stage-ui: connector-disagree door=<key|oauth> stage=<known|unknown> kernel=<known|unknown> reason=<why> hash=<8 hex> suppressed=<n>
//
// The challenge's resource_metadata URL is built from the kernel's
// oauth.resource, which is the resource the kernel's own protected-resource
// metadata route describes. Shadow compares it with the Stage's own
// WWW-Authenticate whenever both refuse /mcp and counts any difference as
// challenge_mismatch, since a client follows that header to find where to
// sign in.
//
// The credential itself and its full hash are never logged.
package engine

import (
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// Stage UI connector_auth modes.
const (
	StageUIConnectorAuthOff     = "off"
	StageUIConnectorAuthShadow  = "shadow"
	StageUIConnectorAuthEnforce = "enforce"
)

// DefaultStageConnectorActor is the principal the key door admits
// (stage-python mcp_connector._key_path_allowed).
const DefaultStageConnectorActor = "claude-web"

const (
	stageConnectorKeyPrefix = "/mcp-connector/"
	stageConnectorOAuthPath = "/mcp"
	stageSurfacePrefix      = "stage/"
)

// The Stage's own refusal bodies, byte for byte.
var (
	// mcp_connector._UNAUTH (compact JSON).
	stageConnectorKeyRefusal = []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32001,"message":"unauthorized: key does not resolve to a principal"}}`)
)

// stageOAuthRefusalBody is oauth_gate._respond's body: Python json.dumps with
// its default separators (", " and ": ").
func stageOAuthRefusalBody(message string) []byte {
	return []byte(`{"jsonrpc": "2.0", "id": null, "error": {"code": -32001, "message": ` + strconv.Quote(message) + `}}`)
}

func normalizeStageUIConnectorAuthMode(v string) (mode string, ok bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", StageUIConnectorAuthOff:
		return StageUIConnectorAuthOff, true
	case StageUIConnectorAuthShadow:
		return StageUIConnectorAuthShadow, true
	case StageUIConnectorAuthEnforce:
		return StageUIConnectorAuthEnforce, true
	}
	return StageUIConnectorAuthOff, false
}

// connectorVerdict is the kernel's answer for one connector request.
type connectorVerdict struct {
	door    string // "key" | "oauth"
	known   bool   // the kernel would let it through
	reason  string // why not, when !known (log word)
	message string // the Stage's refusal message for the oauth door
	errCode string // "invalid_token" or "" (bearer missing: challenge without error)
	hash8   string // first 8 hex of the credential's sha256, for the log
	// challenge is the WWW-Authenticate value the kernel sends (enforce) or
	// expects from the Stage (shadow) when it refuses the oauth door. It is
	// built from the incoming request, before the proxy rewrites the host.
	challenge string
}

// connectorAuth holds the connector_auth state and counters.
type connectorAuth struct {
	mode  string
	actor string
	// closed: no connector_actor the key door may admit (unset with no
	// default, malformed, or the owner's own identity). Every key is refused.
	closed   bool
	native   bool // no upstream: the kernel's own key door answers
	links    func() *ShareLinkStore
	oauth    func() *OAuthStore
	resource func() string // the kernel's oauth.resource: where the challenge points for metadata
	now      func() time.Time

	agreeKnown         atomic.Int64
	agreeUnknown       atomic.Int64
	disagreeKernelMiss atomic.Int64 // Stage admitted, kernel would refuse
	disagreeKernelHit  atomic.Int64 // Stage refused, kernel would admit
	refused            atomic.Int64 // enforce: answered by the kernel
	skippedStageLocal  atomic.Int64 // guest / enroll doors
	skippedNoStore     atomic.Int64
	skippedUnavailable atomic.Int64 // Stage answered 503 on /mcp
	challengeMismatch  atomic.Int64 // both refused /mcp, but the WWW-Authenticate values differ

	mu         sync.Mutex
	winStart   time.Time
	winLogged  int
	suppressed int
}

// ConnectorAuthStats is the connector part of GET /v1/stage/keys/shadow.
type ConnectorAuthStats struct {
	Mode               string `json:"mode"`
	AgreeKnown         int64  `json:"agree_known"`
	AgreeUnknown       int64  `json:"agree_unknown"`
	DisagreeKernelMiss int64  `json:"disagree_stage_known_kernel_unknown"`
	DisagreeKernelHit  int64  `json:"disagree_stage_unknown_kernel_known"`
	Agreements         int64  `json:"agreements"`
	Disagreements      int64  `json:"disagreements"`
	Refused            int64  `json:"refused"`
	SkippedStageLocal  int64  `json:"skipped_stage_local"`
	SkippedNoStore     int64  `json:"skipped_no_store"`
	SkippedUnavailable int64  `json:"skipped_stage_unavailable"`
	// ChallengeMismatch counts /mcp requests both sides refused where the
	// Stage's WWW-Authenticate differed from the one the kernel would send.
	// It should stay 0 in shadow before enforce is turned on, because a
	// client follows that challenge to find where to sign in.
	ChallengeMismatch int64 `json:"challenge_mismatch"`
}

func (c *connectorAuth) stats() ConnectorAuthStats {
	s := ConnectorAuthStats{
		Mode:               c.mode,
		AgreeKnown:         c.agreeKnown.Load(),
		AgreeUnknown:       c.agreeUnknown.Load(),
		DisagreeKernelMiss: c.disagreeKernelMiss.Load(),
		DisagreeKernelHit:  c.disagreeKernelHit.Load(),
		Refused:            c.refused.Load(),
		SkippedStageLocal:  c.skippedStageLocal.Load(),
		SkippedNoStore:     c.skippedNoStore.Load(),
		SkippedUnavailable: c.skippedUnavailable.Load(),
		ChallengeMismatch:  c.challengeMismatch.Load(),
	}
	s.Agreements = s.AgreeKnown + s.AgreeUnknown
	s.Disagreements = s.DisagreeKernelMiss + s.DisagreeKernelHit
	return s
}

// newConnectorAuth builds the edge check. actor is connector_actor. With
// noDefault false (a listener that proxies to the Python Stage) an unset actor
// is the Stage's own DefaultStageConnectorActor, so the edge agrees with the
// Stage it fronts. With noDefault true (no upstream, the native key door's own
// rule) an unset or malformed actor closes the key door: every key is refused.
// An actor that names the owner (stageConnectorActorIsOwner) closes it in
// either case. native is true only where the listener has no upstream (the
// native key door's own rule): there, and only there, an IRC seat key is
// admitted whatever connector_actor says, because the door it reaches serves
// it natively. A listener that proxies never admits one past a closed check.
func newConnectorAuth(mode, actor string, noDefault, native bool, links func() *ShareLinkStore, oauth func() *OAuthStore, resource func() string) *connectorAuth {
	actor = strings.TrimSpace(actor)
	closed := false
	switch {
	case stageConnectorActorIsOwner(actor):
		closed, actor = true, ""
	case actor == "" && !noDefault:
		actor = DefaultStageConnectorActor
	case !validActorID(actor) && noDefault:
		closed, actor = true, ""
	}
	return &connectorAuth{mode: mode, actor: actor, closed: closed, native: native, links: links, oauth: oauth, resource: resource, now: time.Now}
}

// stageConnectorKeySegment returns the first segment under /mcp-connector/.
func stageConnectorKeySegment(p string) (seg string, ok bool) {
	if !strings.HasPrefix(p, stageConnectorKeyPrefix) {
		return "", false
	}
	// connector_asgi: raw.strip("/").split("/", 1)[0].
	rest := strings.TrimLeft(p[len(stageConnectorKeyPrefix):], "/")
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[:i]
	}
	return rest, true
}

// bearerToken mirrors oauth_gate._bearer: the first Authorization header,
// split once on any run of whitespace (Python's str.split(None, 1)), scheme
// "bearer" in any case, non-empty token.
func bearerToken(r *http.Request) (string, bool) {
	vals := r.Header.Values("Authorization")
	if len(vals) == 0 {
		return "", false
	}
	v := strings.TrimSpace(vals[0])
	i := strings.IndexFunc(v, unicode.IsSpace)
	if i < 0 {
		return "", false
	}
	scheme, tok := v[:i], strings.TrimSpace(v[i:])
	if strings.EqualFold(scheme, "bearer") && tok != "" {
		return tok, true
	}
	return "", false
}

// mirrorHoldsActor reports whether the share-link mirror holds at least one
// live stage/ share key for actor. Without one the mirror is not a basis for
// refusing anything on the key door.
func mirrorHoldsActor(st *ShareLinkStore, actor string) bool {
	now := time.Now().UTC()
	st.mu.RLock()
	defer st.mu.RUnlock()
	for _, l := range st.byHash {
		if l.Kind == ShareLinkKindShare && l.Actor == actor &&
			strings.HasPrefix(l.Surface, stageSurfacePrefix) && !l.expired(now) {
			return true
		}
	}
	return false
}

func hash8(s string) string {
	if s == "" {
		return ""
	}
	return sha256Hex(s)[:8]
}

// verdict decides one request. decided=false means the kernel does not judge
// it (not a connector door, a Stage-local door, a websocket, or no store);
// the skip counters are updated here.
func (c *connectorAuth) verdict(r *http.Request, info *stageReqInfo) (v connectorVerdict, decided bool) {
	if info == nil || info.ws {
		return v, false
	}
	p := info.path
	if p == stageConnectorOAuthPath {
		v, decided = c.oauthVerdict(r)
		if decided && !v.known {
			v.challenge = c.challengeFor(r, v)
		}
		return v, decided
	}
	seg, ok := stageConnectorKeySegment(p)
	if !ok {
		return v, false
	}
	switch seg {
	case "guest", "enroll":
		c.skippedStageLocal.Add(1)
		return v, false
	case "":
		// The Stage refuses an empty key too; nothing to look up.
		return connectorVerdict{door: "key", known: false, reason: "empty"}, true
	}
	if c.native {
		// An IRC seat key does not depend on connector_actor (stageNativeToolSetFor).
		if st := c.links(); st != nil {
			if l, found := st.Resolve(seg); found && isStageIRCLink(l) {
				return connectorVerdict{door: "key", known: true, hash8: hash8(seg)}, true
			}
		}
	}
	if c.closed {
		// Fail closed: there is no actor a key could resolve to.
		return connectorVerdict{door: "key", known: false, reason: "no-connector-actor", hash8: hash8(seg)}, true
	}
	st := c.links()
	if st == nil || !mirrorHoldsActor(st, c.actor) {
		c.skippedNoStore.Add(1)
		return v, false
	}
	v = connectorVerdict{door: "key", hash8: hash8(seg)}
	l, found := st.Resolve(seg)
	switch {
	case !found:
		v.reason = "unknown"
	case l.Kind != ShareLinkKindShare || !strings.HasPrefix(l.Surface, stageSurfacePrefix):
		v.reason = "not-stage-key"
	case l.Actor != c.actor:
		v.reason = "other-actor"
	default:
		v.known = true
	}
	return v, true
}

func (c *connectorAuth) oauthVerdict(r *http.Request) (connectorVerdict, bool) {
	v := connectorVerdict{door: "oauth"}
	tok, ok := bearerToken(r)
	if !ok {
		v.reason, v.message = "no-bearer", "unauthorized: bearer token required"
		return v, true
	}
	v.hash8 = hash8(tok)
	if !strings.HasPrefix(tok, OAuthAccessTokenPrefix) {
		v.reason, v.message, v.errCode = "not-access-token", "unauthorized: invalid token", "invalid_token"
		return v, true
	}
	var store *OAuthStore
	if c.oauth != nil {
		store = c.oauth()
	}
	if store == nil {
		c.skippedNoStore.Add(1)
		return v, false
	}
	info, found := store.Resolve(tok)
	if !found || !info.Grant.ApproverDeviceLive(c.links()) {
		v.reason, v.message, v.errCode = "inactive", "unauthorized: invalid token", "invalid_token"
		return v, true
	}
	v.known = true
	return v, true
}

func (c *connectorAuth) resourceURL() string {
	if c.resource == nil {
		return ""
	}
	return strings.TrimRight(strings.TrimSpace(c.resource()), "/")
}

// metadataURL mirrors oauth_gate.metadata_url: the RFC 9728 path-suffixed
// location of the resource's protected-resource metadata.
func (c *connectorAuth) metadataURL(r *http.Request) string {
	res := c.resourceURL()
	if u, err := url.Parse(res); err == nil && u.Scheme != "" && u.Host != "" {
		return u.Scheme + "://" + u.Host + "/.well-known/oauth-protected-resource" + u.Path
	}
	// No resource configured: fall back to the request's own host.
	return "https://" + r.Host + "/.well-known/oauth-protected-resource" + stageConnectorOAuthPath
}

// writeRefusal answers a refused request the way the Stage would have.
func (c *connectorAuth) writeRefusal(w http.ResponseWriter, r *http.Request, v connectorVerdict) {
	c.refused.Add(1)
	if v.door == "key" {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(stageConnectorKeyRefusal)))
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write(stageConnectorKeyRefusal)
		return
	}
	body := stageOAuthRefusalBody(v.message)
	www := v.challenge
	if www == "" {
		www = c.challengeFor(r, v)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("WWW-Authenticate", www)
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write(body)
}

// challengeFor is the WWW-Authenticate value the Stage sends when it refuses
// /mcp: the resource-metadata URL, plus error="invalid_token" when a token was
// presented.
func (c *connectorAuth) challengeFor(r *http.Request, v connectorVerdict) string {
	www := `Bearer resource_metadata="` + c.metadataURL(r) + `"`
	if v.errCode != "" {
		www += `, error="` + v.errCode + `"`
	}
	return www
}

// observe compares the kernel's verdict with the Stage's answer (shadow and,
// for what enforce lets through, enforce). stageChallenge is the Stage's
// WWW-Authenticate header, compared when both sides refuse /mcp. It only reads.
func (c *connectorAuth) observe(v connectorVerdict, status int, stageChallenge string) {
	var stageKnown bool
	switch v.door {
	case "key":
		stageKnown = status != http.StatusForbidden
	case "oauth":
		if status == http.StatusServiceUnavailable {
			c.skippedUnavailable.Add(1)
			return
		}
		stageKnown = status != http.StatusUnauthorized
		if !stageKnown && !v.known && v.challenge != "" && stageChallenge != v.challenge {
			c.challengeMismatch.Add(1)
		}
	default:
		return
	}
	switch {
	case stageKnown == v.known && v.known:
		c.agreeKnown.Add(1)
	case stageKnown == v.known:
		c.agreeUnknown.Add(1)
	default:
		if stageKnown {
			c.disagreeKernelMiss.Add(1)
		} else {
			c.disagreeKernelHit.Add(1)
		}
		c.logDisagree(v, stageKnown)
	}
}

func (c *connectorAuth) logDisagree(v connectorVerdict, stageKnown bool) {
	now := c.now()
	c.mu.Lock()
	if c.winStart.IsZero() || now.Sub(c.winStart) >= keyDisagreeLogWindow {
		c.winStart, c.winLogged = now, 0
	}
	if c.winLogged >= keyDisagreeLogMax {
		c.suppressed++
		c.mu.Unlock()
		return
	}
	c.winLogged++
	sup := c.suppressed
	c.suppressed = 0
	c.mu.Unlock()
	reason := v.reason
	if v.known {
		reason = "admitted"
	}
	slog.Warn("stage-ui: connector-disagree",
		"door", v.door, "stage", verdictWord(stageKnown), "kernel", verdictWord(v.known),
		"reason", reason, "hash", v.hash8, "suppressed", sup)
}
