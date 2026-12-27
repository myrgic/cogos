// serve_oauth_consent_native.go — the kernel-native consent answer surface
// (oauth.native_consent, default OFF; candidate only, shadow only).
//
// Today the human step of an OAuth sign-in lives in the Python Stage
// (oauth_consent.py): the kernel POSTs a notice to oauth.stage_notify_url, the
// Stage shows a card on a paired screen, and the answer comes back to
// POST /v1/oauth/requests/{id}/approve|deny under the Stage's oauth:consent
// grant. When the Stage is migrated into the kernel and Python is stopped,
// that dependency (counted as oauth_notify, serve_stage_ui_upstream_counter.go)
// would fail every new or renewed authorization. This file is the in-kernel
// replacement for that one step. With oauth.native_consent false (the default)
// NONE of it exists: no route is registered, no gate exemption applies, the
// notice is POSTed exactly as before.
//
// When true:
//
//   - The consent notice is delivered in-process (handleOAuthAuthorize skips
//     the HTTP POST; the pending request in oauthASState.reqs IS the delivery).
//   - GET  /v1/oauth/consent/pending       lists pending requests for a card.
//   - POST /v1/oauth/consent/{id}/answer   {"user_code", "decision"} answers one.
//
// Authority. These routes do NOT take an oauth:consent grant. The authority is
// a PAIRED-DEVICE CREDENTIAL that the kernel verifies itself, live, on every
// call: the raw value (X-Cogos-Grant / Authorization: Bearer / x-api-key, the
// same places every kernel credential travels) is resolved in the share-link
// store (ShareLinkStore.Resolve), which holds exactly the devices the pairing
// flow minted or the Stage mirrored in, minus expired and revoked ones. It must
// be a "device" link, of the grant's actor (oauthActor), with the owner role:
// the same conditions OAuthGrant.ApproverDeviceLive re-checks at every token
// exchange, refresh and introspection, so a grant we mint here can never be
// born dead. A share, connector or guest key, an identity grant, an OAuth
// token, a missing or revoked or expired credential is refused. The device
// hash recorded on the grant is the hash of the credential PRESENTED (the
// resolved link's IntegrityHash); a device_hash in the request body is not a
// field of the API (unknown fields are a 400).
//
// The F3 rule (K5 review, the same rule oauth_consent.py enforces): the card
// must make the operator match the user code. The kernel approves only when
// decision is "approve" AND user_code equals the request's code (constant-time;
// whitespace removed and case folded, as the Python card does: the code is
// drawn from an upper-case alphabet and shown upper-case). "approve" with a
// wrong or missing code is recorded as a DENY of that request, as Python
// treats every non-matching answer as a decline, and the response says so.
//
// What this does and does not prove (stated so a reviewer can attack it, and
// the same limit as Python's docstring): it proves the answer came from a
// device the kernel holds as live and owner-held, and that whoever answered
// supplied the code of THIS request. It cannot prove that person compared the
// code with the screen of the client that started the flow: the list shows the
// code, so a caller holding the device credential can read it and answer. Only
// a challenge in which the card does not reveal the answer (decoy codes) would
// prove comparison. The device credential, not the code, is the authority.
//
// Where it listens. These two /v1/oauth/consent/* routes are on the API mux
// only (:6932, loopback), never on the public stage_ui listener, whose exact
// allowlist (serve_oauth_public.go) still sends every /v1/oauth/* path to the
// proxy (or 404 under upstream: none). A paired SCREEN answers through the
// public consent page instead, /oauth/consent on a listener that serves the
// OAuth door natively (serve_oauth_consent_public.go). Both front doors run
// the same device check and the same answer logic (oauthConsentDeviceFor,
// oauthConsentAnswerAs).
package engine

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	oauthConsentPendingPath  = oauthInternalPrefix + "/consent/pending"
	oauthConsentAnswerPrefix = oauthInternalPrefix + "/consent/"
	oauthConsentAnswerSuffix = "/answer"

	// oauthConsentTextMax caps every client-supplied string shown on a card
	// (the client name and the client_id host), as oauth_consent.py does (40).
	oauthConsentTextMax = 40

	// Answers allowed per device per window. A person answers a handful of
	// cards a day; this is far above that and far below a guessing loop.
	oauthConsentAnswerLimit  = 10
	oauthConsentAnswerWindow = time.Minute
	// oauthConsentMaxDevices bounds the limiter's table.
	oauthConsentMaxDevices = 256

	oauthConsentDecisionApprove = "approve"
	oauthConsentDecisionDeny    = "deny"
)

// nativeConsentOn is the single answer to "is native consent on": OAuth enabled
// AND oauth.native_consent true. Route registration, the grant-gate exemption
// and the authorize branch that skips the stage notice all ask this, so they
// cannot disagree about whether the surface exists.
func (s *Server) nativeConsentOn() bool {
	return s.cfg != nil && s.cfg.OAuth.Enabled && s.cfg.OAuth.NativeConsent
}

// isOAuthNativeConsentRequest reports whether r is one of the two native
// consent routes AND native consent is switched on. The grant gate lets exactly
// these through (they authenticate inside their handlers, with a device
// credential a grant gate would refuse by name). With the switch off this is
// always false, so the gate treats /v1/oauth/consent/* exactly as it always
// has: gated, and 404 behind the gate. The {id} segment must match the request
// id pattern, so "..", ".", percent-encoded forms, an empty or over-long id
// never earn the exemption.
func (s *Server) isOAuthNativeConsentRequest(r *http.Request) bool {
	if !s.nativeConsentOn() {
		return false
	}
	p := r.URL.Path
	switch r.Method {
	case http.MethodGet:
		return p == oauthConsentPendingPath
	case http.MethodPost:
		// CutPrefix then CutSuffix on the remainder, never index arithmetic: the
		// prefix and the suffix may share a slash ("/v1/oauth/consent/answer"
		// matches both), and slicing on their summed lengths panicked here, before
		// any auth check.
		rest, ok := strings.CutPrefix(p, oauthConsentAnswerPrefix)
		if !ok {
			return false
		}
		id, ok := strings.CutSuffix(rest, oauthConsentAnswerSuffix)
		if !ok {
			return false
		}
		return id != "" && oauthRequestIDRe.MatchString(id)
	}
	return false
}

// registerOAuthNativeConsentRoutes registers the two routes. No-op unless
// nativeConsentOn.
func (s *Server) registerOAuthNativeConsentRoutes(mux *http.ServeMux) {
	if !s.nativeConsentOn() {
		return
	}
	s.route(mux, "GET "+oauthConsentPendingPath, s.handleOAuthConsentPending)
	s.route(mux, "POST "+oauthConsentAnswerPrefix+"{id}"+oauthConsentAnswerSuffix, s.handleOAuthConsentAnswer)
}

// oauthConsentDevice authenticates the caller as a paired device, or writes the
// refusal. The verification happens here, against the live share-link store,
// on every call.
func (s *Server) oauthConsentDevice(w http.ResponseWriter, r *http.Request) (*ShareLink, bool) {
	return s.oauthConsentDeviceFor(w, grantTokenFromRequest(r))
}

// oauthConsentDeviceFor is oauthConsentDevice for a credential the caller has
// already taken from the request (the public consent page reads the paired
// screen's device cookie as well; serve_oauth_consent_public.go).
func (s *Server) oauthConsentDeviceFor(w http.ResponseWriter, token string) (*ShareLink, bool) {
	w.Header().Set("Cache-Control", "no-store")
	if token == "" {
		writeJSONError(w, http.StatusUnauthorized, "missing_device_credential",
			GrantHeaderName+" (a paired-device credential) is required")
		return nil, false
	}
	if s.shareLinks == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "device_store_unavailable", "the paired-device store is not available")
		return nil, false
	}
	l, ok := s.shareLinks.Resolve(token)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "invalid_device_credential",
			"the credential is not a live paired device (missing, expired or revoked)")
		return nil, false
	}
	if l.Kind != ShareLinkKindDevice {
		// A share, connector or guest key: a leaf credential of another door.
		writeJSONError(w, http.StatusForbidden, "not_a_paired_device", "only a paired device may answer a sign-in request")
		return nil, false
	}
	if l.Actor != oauthActor || l.Role != "owner" {
		// The grant we would mint acts for oauthActor and its approver device
		// must be that actor's live device (ApproverDeviceLive); a device of
		// anyone else, or a lesser role, is not the person this consent is for.
		writeJSONError(w, http.StatusForbidden, "not_the_owner_device", "this device may not approve sign-ins")
		return nil, false
	}
	if !s.ownerDeviceTrusted(l) {
		// Owner-shaped, but not paired from the owner's own screen
		// (approval_device_trust.go): a grant-minted or grant-imported owner
		// device is not the owner, whatever its fields say.
		slog.Warn("oauth: consent refused, untrusted owner device", "link", l.LinkID)
		writeJSONError(w, http.StatusForbidden, "untrusted_owner_device",
			"this device was not paired from the owner's own screen (approval.root_devices); it may not approve sign-ins")
		return nil, false
	}
	return l, true
}

// oauthConsentDeviceLive is the device condition the answer path needs, as a
// predicate so the first check and the re-check under the lock are one rule:
// a live device link of the grant's actor, with the owner role.
func oauthConsentDeviceLive(l *ShareLink) bool {
	return l != nil && l.Kind == ShareLinkKindDevice && l.Actor == oauthActor && l.Role == "owner"
}

// oauthConsentDeviceRecheck resolves dev again by its link hash, under the
// authorization state lock, and reports whether it is still the same live owner
// device. Lock order: the caller holds oauthASState.mu, then this takes the
// share-link store's RLock (ResolveHash). The share-link store never calls back
// into oauth state, so no path takes the two in the opposite order.
func (s *Server) oauthConsentDeviceRecheck(dev *ShareLink) bool {
	cur, ok := s.shareLinks.ResolveHash(dev.IntegrityHash)
	return ok && cur.LinkID == dev.LinkID && oauthConsentDeviceLive(cur) && s.ownerDeviceTrusted(cur)
}

// ─── text sanitising ─────────────────────────────────────────────────────────

// oauthQuoteLike are the quote-like marks oauth_consent.clean_text drops, so a
// client-controlled name cannot close its own quoting on a card. Same curated
// list as Python's _QUOTE_LIKE (and, like it, deliberately not exhaustive: the
// decision hinges on the code, not the name).
const oauthQuoteLike = "\"'‘’“”«»‹›" +
	"„‚‛‟" +
	"＂＇" +
	"′″‶" +
	"❝❞" +
	"〝〞〟" +
	"ʺʼˮ" +
	"`´" +
	"「」"

// oauthCleanText ports oauth_consent.clean_text: printable, single-spaced,
// clipped. Control, format (bidi overrides, zero-width), unassigned, surrogate
// and separator characters are dropped (only the ASCII space survives, and runs
// of it collapse), quote-like marks are dropped, and the result is clipped to
// limit characters.
func oauthCleanText(s string, limit int) string {
	var b strings.Builder
	for _, r := range s {
		if r == ' ' || unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S) {
			if strings.ContainsRune(oauthQuoteLike, r) {
				continue
			}
			b.WriteRune(r)
		}
	}
	out := strings.Join(strings.Fields(b.String()), " ")
	if rs := []rune(out); len(rs) > limit {
		out = string(rs[:limit])
	}
	return out
}

// ─── GET /v1/oauth/consent/pending ───────────────────────────────────────────

// oauthConsentCard is one pending request as a paired device sees it. Nothing
// here can complete the flow: no poll secret, no authorization code. The client
// name is the CLIENT'S OWN CLAIM (its CIMD document, attacker-controlled: a
// rogue client can call itself "Claude") and is labelled as one; the host is
// derived from client_id, which the kernel fetched under the SSRF guard.
type oauthConsentCard struct {
	RequestID       string   `json:"request_id"`
	UserCode        string   `json:"user_code"`
	ClientHost      string   `json:"client_host"`
	ClientNameClaim string   `json:"client_name_claim"`
	ClientNameNote  string   `json:"client_name_note"`
	Resource        string   `json:"resource"`
	Scope           []string `json:"scope"`
	ExpiresAt       string   `json:"expires_at"`
}

func (s *Server) handleOAuthConsentPending(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.oauthConsentDevice(w, r); !ok {
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"requests": s.oauthConsentCards()})
}

// oauthConsentCards lists the pending requests as cards, oldest first. The
// caller has authenticated a paired device.
func (s *Server) oauthConsentCards() []oauthConsentCard {
	st := s.asState()
	st.mu.Lock()
	st.pruneLocked(s.oauthRevokeUnredeemed)
	type timed struct {
		card    oauthConsentCard
		created time.Time
	}
	var rows []timed
	for _, req := range st.reqs {
		if req.status != oauthReqPending {
			continue
		}
		host := ""
		if u, err := url.Parse(req.clientID); err == nil {
			host = oauthCleanText(u.Hostname(), oauthConsentTextMax)
		}
		name := req.clientName
		if name == req.clientID { // authorize falls back to client_id when the document names nothing
			name = ""
		}
		name = oauthCleanText(name, oauthConsentTextMax)
		if name == "" {
			name = "an unnamed client"
		}
		rows = append(rows, timed{created: req.created, card: oauthConsentCard{
			RequestID:       req.id,
			UserCode:        req.userCode,
			ClientHost:      host,
			ClientNameClaim: name,
			ClientNameNote:  "self-declared by the client; not verified",
			Resource:        req.resource,
			Scope:           append([]string(nil), req.scope...),
			ExpiresAt:       req.expires.Format(time.RFC3339),
		}})
	}
	st.mu.Unlock()
	sort.Slice(rows, func(i, j int) bool { return rows[i].created.Before(rows[j].created) })
	cards := make([]oauthConsentCard, 0, len(rows))
	for _, row := range rows {
		cards = append(cards, row.card)
	}
	return cards
}

// ─── POST /v1/oauth/consent/{id}/answer ──────────────────────────────────────

type oauthConsentAnswerBody struct {
	UserCode string `json:"user_code"`
	Decision string `json:"decision"`
}

// oauthUserCodeMatches is the F3 comparison: the typed code against the
// request's, constant-time, whitespace removed and case folded (Python:
// "".join(t.split()).upper()). An empty stored or typed code never matches.
func oauthUserCodeMatches(want, got string) bool {
	got = strings.ToUpper(strings.Join(strings.Fields(got), ""))
	if want == "" || got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(want), []byte(got)) == 1
}

func (s *Server) handleOAuthConsentAnswer(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.oauthConsentDevice(w, r)
	if !ok {
		return
	}
	s.oauthConsentAnswerAs(w, r, dev, r.PathValue("id"))
}

// oauthConsentAnswerAs answers request id as the authenticated device dev:
// the rate limit, the body rules, the re-check under the lock and the F3 code
// rule. One body for the API-mux route and the public consent page.
func (s *Server) oauthConsentAnswerAs(w http.ResponseWriter, r *http.Request, dev *ShareLink, id string) {
	st := s.asState()
	if !st.consentLimiter().allow(dev.IntegrityHash) {
		w.Header().Set("Retry-After", strconv.Itoa(int(oauthConsentAnswerWindow/time.Second)))
		writeJSONError(w, http.StatusTooManyRequests, "rate_limited", "too many answers from this device; try again shortly")
		return
	}
	if s.oauth == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "oauth_unavailable", "oauth store is not available")
		return
	}
	var body oauthConsentAnswerBody
	dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
	dec.DisallowUnknownFields() // a device_hash (or anything else) in the body is refused, never read
	if err := dec.Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", `body must be JSON {"user_code": "...", "decision": "approve"|"deny"}`)
		return
	}
	// Exactly one JSON value: anything after the object (a second object, stray
	// bytes) is refused. Only whitespace may follow, which reads as io.EOF.
	if dec.Decode(&struct{}{}) != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "body must be a single JSON object with nothing after it")
		return
	}
	if body.Decision != oauthConsentDecisionApprove && body.Decision != oauthConsentDecisionDeny {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", `decision must be "approve" or "deny"`)
		return
	}

	if st.consentAfterCheck != nil { // test seam only; nil in production
		st.consentAfterCheck()
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	// Re-check the device under the lock, before any state change (an approve
	// or a deny). The credential was verified a moment ago, outside the lock; a
	// revoke or expiry in between must not let it change the request. A failed
	// re-check answers like an unknown credential and leaves the request pending.
	// A revocation landing after this check and before the grant is created is
	// closed at token time by ApproverDeviceLive.
	if !s.oauthConsentDeviceRecheck(dev) {
		writeJSONError(w, http.StatusUnauthorized, "invalid_device_credential",
			"the credential is not a live paired device (missing, expired or revoked)")
		return
	}
	req, derr := s.oauthPendingLocked(st, id)
	if derr != nil {
		derr.write(w)
		return
	}
	approver := "device:" + dev.LinkID

	if body.Decision == oauthConsentDecisionDeny {
		out := s.oauthDenyLocked(st, req, approver)
		out["decision"] = oauthConsentDecisionDeny
		writeJSONResp(w, http.StatusOK, out)
		return
	}
	if !oauthUserCodeMatches(req.userCode, body.UserCode) {
		// F3: an approval that does not carry this request's code is a decline.
		out := s.oauthDenyLocked(st, req, approver)
		out["decision"] = oauthConsentDecisionApprove
		out["reason"] = "code_mismatch"
		out["message"] = "approve without this request's user_code is recorded as a deny; nothing was approved"
		writeJSONResp(w, http.StatusOK, out)
		return
	}
	// The device hash is the hash of the credential presented, resolved live a
	// moment ago: never a value from the request.
	out, derr := s.oauthApproveLocked(st, req, OAuthApprovedViaPairedDevice, dev.IntegrityHash, "", approver)
	if derr != nil {
		derr.write(w)
		return
	}
	delete(out, "approver_device") // a link's hash is never serialized to a response
	out["decision"] = oauthConsentDecisionApprove
	writeJSONResp(w, http.StatusOK, out)
}

// ─── per-device answer limiter ───────────────────────────────────────────────

type oauthConsentLimiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	now    func() time.Time
	hits   map[string][]time.Time
}

func newOAuthConsentLimiter(limit int, window time.Duration) *oauthConsentLimiter {
	return &oauthConsentLimiter{limit: limit, window: window, now: time.Now, hits: make(map[string][]time.Time)}
}

// allow records one answer for key and reports whether it is within the limit.
// A refused call is not recorded, so a caller at the limit recovers as soon as
// its oldest answer leaves the window.
func (l *oauthConsentLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	cut := now.Add(-l.window)
	if len(l.hits) >= oauthConsentMaxDevices {
		for k, ts := range l.hits {
			if len(ts) == 0 || !ts[len(ts)-1].After(cut) {
				delete(l.hits, k)
			}
		}
	}
	ts := l.hits[key]
	keep := ts[:0]
	for _, t := range ts {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	if len(keep) >= l.limit {
		l.hits[key] = keep
		return false
	}
	l.hits[key] = append(keep, now)
	return true
}

// consentLimiter returns the per-device answer limiter, built on first use.
func (st *oauthASState) consentLimiter() *oauthConsentLimiter {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.consentLim == nil {
		st.consentLim = newOAuthConsentLimiter(oauthConsentAnswerLimit, oauthConsentAnswerWindow)
	}
	return st.consentLim
}
