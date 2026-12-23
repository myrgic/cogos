// serve_approval_native.go — the owner's capture surface for typed approvals
// (approval.native, default OFF; candidate only).
//
// The owner's ruling (2026-12-14): approval is a type, not prose. An agent's
// ACP session/request_permission is held in an approval.Broker; the only thing
// that releases it with an allow is an approval.Response (hold id, content
// hash, option id, principal, source), and the only place the kernel builds
// one is the POST handler below, from the owner's own input on a paired
// device. Nothing here is an MCP tool, nothing reads chat text, and the
// principal and source are never fields of the request: the principal is the
// person the presented device credential belongs to, the source is this page.
//
// With approval.native false (the default) NONE of it exists: no route is
// registered and no gate exemption applies.
//
// When true:
//
//   - GET  /v1/approvals/{id}         the page: with Accept text/html, an HTML
//     page that shows the held request (canonical JSON), its options and its
//     content hash, with one button per option; otherwise the same card as
//     JSON. Either carries a short-lived CSRF token.
//   - GET  /v1/approvals/pending      the held requests, oldest first (JSON).
//   - POST /v1/approvals/{id}/answer  {"content_hash", "option_id", "csrf"},
//     sent by the page's own script.
//
// Authority. Like the native OAuth consent surface
// (serve_oauth_consent_native.go), these routes do not take a grant: agents
// hold grants. They take a PAIRED-DEVICE credential, verified live against the
// share-link store on every call: the paired screen's `stage_dev` cookie, or
// the same value in the headers every kernel credential travels in. The device
// must be approval-capable (approval_device_trust.go): an owner device of the
// owner, paired from the owner's own screen (its parent chain reaches a link
// in approval.root_devices), carrying stage:approval:answer or itself a root. A
// grant-minted or grant-imported device, another person's device, a share,
// connector or guest key, a grant, an OAuth token, or a missing, expired or
// revoked credential never reaches the broker. The principal handed to the
// broker is Principal{person, link actor, link role}, from the link, never the
// body.
//
// CSRF and same origin. The page's token is "<expiry>.<mac>": an HMAC
// (per-process key) over the hold id, the hold's content hash, the device link
// id and an expiry five minutes out. The answer must carry an unexpired token
// minted for this hold, this content hash and this device. It must also be
// sent as application/json with an Origin of this host or Sec-Fetch-Site
// same-origin (oauthConsentCrossSite, the rule the consent page uses), so a
// form or a fetch from another site is refused before the credential is read.
// The broker then checks the answer's own content hash against the hold, so a
// mismatch is refused as content_hash_mismatch and recorded.
//
// Where it listens. API mux only (:6932, loopback), like native consent.
//
// MCP. The kernel's MCP server does not implement elicitation, so there is no
// MCP answer path: a plain tool would be model-callable, which the ruling
// forbids. If elicitation lands, a path that carries the human's elicited
// input (never the model's arguments) can be added with its own Source.
package engine

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/myrgic/cogos/internal/approval"
)

const (
	approvalPendingPath  = "/v1/approvals/pending"
	approvalPrefix       = "/v1/approvals/"
	approvalAnswerSuffix = "/answer"

	// ApprovalLedgerBucket is the ledger bucket every approval event lands in.
	ApprovalLedgerBucket = "approvals"
	approvalEventType    = "approval.response"
)

var approvalHoldIDRe = regexp.MustCompile(`^ap-[0-9a-f]{6}$`)

// approvalNativeState is the Server's lazily built broker and CSRF key.
type approvalNativeState struct {
	once    sync.Once
	broker  *approval.Broker
	csrfKey []byte
	lim     *oauthConsentLimiter
	now     func() time.Time
	// autonomy is room autonomy (YOLO) and developer mode, in memory only
	// (serve_approval_autonomy.go).
	autonomy approvalAutonomy
}

// approvalCSRFTTL is how long a page's answer token stays good.
const approvalCSRFTTL = 5 * time.Minute

// approvalNativeOn reports whether the typed approval surface exists.
func (s *Server) approvalNativeOn() bool {
	return s.cfg != nil && s.cfg.ApprovalNative
}

func (s *Server) approvalState() *approvalNativeState {
	st := &s.approvals
	st.once.Do(func() {
		st.csrfKey = make([]byte, 32)
		if _, err := rand.Read(st.csrfKey); err != nil {
			panic("approval: no randomness for the CSRF key: " + err.Error())
		}
		st.now = time.Now
		st.autonomy.grants = map[string]*approvalGrant{}
		st.lim = newOAuthConsentLimiter(oauthConsentAnswerLimit, oauthConsentAnswerWindow)
		root := ""
		if s.cfg != nil {
			root = s.cfg.WorkspaceRoot
		}
		st.broker = approval.NewBroker(approval.Config{
			Owner: approval.Principal{Kind: approval.PrincipalPerson, ID: oauthActor, Role: "owner"},
			// The standing source answers only under a grant the owner set from
			// that page (serve_approval_autonomy.go), allow_once only.
			Allowed:  []approval.Source{approval.SourcePairedDevicePage, approval.SourceStandingYOLO},
			TTL:      s.approvalWait(),
			Recorder: approvalLedgerRecorder(root),
		})
		// Python Stage holds the importer left (approval.ImportedHoldsPath)
		// are loaded as tombstones: an answer naming one is refused with its
		// line ("died at the cutover ... Ask again"), never accepted.
		if root != "" {
			hs, err := approval.ReadImportedHolds(root)
			if err != nil {
				slog.Error("approval: imported holds not loaded", "err", err)
			} else if len(hs) > 0 {
				st.broker.LoadImported(hs)
				slog.Info("approval: imported Python holds loaded as tombstones", "count", len(hs))
			}
		}
	})
	return st
}

// ApprovalBroker is the broker ACP clients park permission requests in
// (approval.ACPHandler). Nil unless approval.native is on.
func (s *Server) ApprovalBroker() *approval.Broker {
	if !s.approvalNativeOn() {
		return nil
	}
	return s.approvalState().broker
}

// approvalLedgerRecorder appends every approval event to the hash-chained
// ledger, bucket ApprovalLedgerBucket. No workspace root: nothing to record
// to, so every acceptance is refused (record_failed), never silently allowed.
func approvalLedgerRecorder(root string) approval.Recorder {
	return approval.RecorderFunc(func(e approval.Event) error {
		if root == "" {
			return errors.New("no workspace root for the approval ledger")
		}
		data := map[string]interface{}{
			"hold_id":      string(e.HoldID),
			"content_hash": e.ContentHash,
			"option_id":    e.OptionID,
			"principal":    e.Principal,
			"source":       e.Source,
			"outcome":      e.Outcome,
		}
		if e.Standing != "" {
			data["standing"] = e.Standing
		}
		if e.Code != "" {
			data["code"] = string(e.Code)
		}
		if e.Reason != "" {
			data["reason"] = e.Reason
		}
		if e.SessionID != "" {
			data["acp_session_id"] = e.SessionID
		}
		if e.Released != nil {
			data["released"] = *e.Released
		}
		env := &EventEnvelope{
			HashedPayload: EventPayload{Type: approvalEventType, Timestamp: e.At.UTC().Format(time.RFC3339Nano),
				SessionID: ApprovalLedgerBucket, Data: data},
			Metadata: EventMetadata{Source: "kernel:approval"},
		}
		return AppendEvent(root, ApprovalLedgerBucket, env)
	})
}

// isApprovalNativeRequest reports whether r is one of the three routes AND
// the surface is on. The grant gate lets exactly these through; they
// authenticate inside their handlers.
func (s *Server) isApprovalNativeRequest(r *http.Request) bool {
	if !s.approvalNativeOn() {
		return false
	}
	p := r.URL.Path
	switch r.Method {
	case http.MethodGet:
		if p == approvalPendingPath {
			return true
		}
		id, ok := strings.CutPrefix(p, approvalPrefix)
		return ok && approvalHoldIDRe.MatchString(id)
	case http.MethodPost:
		if p == approvalNativeAutonomyPath {
			return true
		}
		rest, ok := strings.CutPrefix(p, approvalPrefix)
		if !ok {
			return false
		}
		id, ok := strings.CutSuffix(rest, approvalAnswerSuffix)
		return ok && approvalHoldIDRe.MatchString(id)
	}
	return false
}

func (s *Server) registerApprovalRoutes(mux *http.ServeMux) {
	if !s.approvalNativeOn() {
		return
	}
	s.route(mux, "GET "+approvalPendingPath, s.handleApprovalPending)
	s.route(mux, "GET "+approvalPrefix+"{id}", s.handleApprovalCard)
	s.route(mux, "POST "+approvalPrefix+"{id}"+approvalAnswerSuffix, s.handleApprovalAnswer)
	s.route(mux, "POST "+approvalNativeAutonomyPath, s.handleApprovalAutonomy)
}

// approvalDevice authenticates the caller as a live, approval-capable paired
// device and returns the link and the principal it resolves to.
func (s *Server) approvalDevice(w http.ResponseWriter, r *http.Request) (*ShareLink, approval.Principal, bool) {
	return s.approvalDeviceFor(w, oauthConsentPublicCredential(r)) // header credential, else the paired screen's cookie
}

// approvalDeviceFor is approvalDevice for a credential the caller already
// took from the request (the public page takes it its own, stricter way;
// serve_approval_public.go). The one device rule for both surfaces.
func (s *Server) approvalDeviceFor(w http.ResponseWriter, token string) (*ShareLink, approval.Principal, bool) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	if token == "" {
		writeJSONError(w, http.StatusUnauthorized, "missing_device_credential",
			GrantHeaderName+" (a paired-device credential) is required")
		return nil, approval.Principal{}, false
	}
	if s.shareLinks == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "device_store_unavailable", "the paired-device store is not available")
		return nil, approval.Principal{}, false
	}
	l, ok := s.shareLinks.Resolve(token)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "invalid_device_credential",
			"the credential is not a live paired device (missing, expired or revoked)")
		return nil, approval.Principal{}, false
	}
	if l.Kind != ShareLinkKindDevice {
		writeJSONError(w, http.StatusForbidden, "not_a_paired_device", "only the owner's paired device may answer an approval")
		return nil, approval.Principal{}, false
	}
	if !s.approvalCapableDevice(l) {
		slog.Warn("approval: refused, device not approval-capable", "device", l.LinkID, "actor", l.Actor, "role", l.Role)
		writeJSONError(w, http.StatusForbidden, "device_not_approval_capable",
			"this device is not the owner's approval screen: it must be the owner's device, paired from the owner's own screen "+
				"(approval.root_devices), with "+ScopeApprovalAnswer)
		return nil, approval.Principal{}, false
	}
	return l, approval.Principal{Kind: approval.PrincipalPerson, ID: l.Actor, Role: l.Role}, true
}

// approvalOwnerView reports whether p may SEE holds. Seeing is not answering
// (the broker decides that), but a card is only shown to the owner.
func (s *Server) approvalOwnerView(w http.ResponseWriter, b *approval.Broker, p approval.Principal) bool {
	o := b.Owner()
	if p.Kind != o.Kind || p.ID != o.ID || p.Role != o.Role {
		writeJSONError(w, http.StatusForbidden, string(approval.CodeNotOwner), "this device may not see approvals")
		return false
	}
	return true
}

// csrf mints the page's answer token for (hold, content hash, device), good
// until exp.
func (st *approvalNativeState) csrf(id approval.HoldID, contentHash, linkID string, exp time.Time) string {
	e := strconv.FormatInt(exp.Unix(), 10)
	return e + "." + st.csrfMAC(id, contentHash, linkID, e)
}

func (st *approvalNativeState) csrfMAC(id approval.HoldID, contentHash, linkID, exp string) string {
	m := hmac.New(sha256.New, st.csrfKey)
	m.Write([]byte("cogos-approval-csrf\x00" + string(id) + "\x00" + contentHash + "\x00" + linkID + "\x00" + exp))
	return hex.EncodeToString(m.Sum(nil))
}

// csrfOK checks a token against (hold, content hash, device) and the clock.
func (st *approvalNativeState) csrfOK(tok string, id approval.HoldID, contentHash, linkID string) bool {
	e, mac, ok := strings.Cut(tok, ".")
	if !ok || len(e) > 20 {
		return false
	}
	n, err := strconv.ParseInt(e, 10, 64)
	if err != nil || st.now().After(time.Unix(n, 0)) || time.Unix(n, 0).Sub(st.now()) > approvalCSRFTTL+time.Minute {
		return false
	}
	return hmac.Equal([]byte(mac), []byte(st.csrfMAC(id, contentHash, linkID, e)))
}

type approvalOptionView struct {
	OptionID string `json:"option_id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

type approvalCard struct {
	HoldID      string               `json:"hold_id"`
	SessionID   string               `json:"session_id"`
	Title       string               `json:"title"`
	Request     json.RawMessage      `json:"request"`
	ContentHash string               `json:"content_hash"`
	Options     []approvalOptionView `json:"options"`
	State       string               `json:"state"`
	CreatedAt   string               `json:"created_at"`
	ExpiresAt   string               `json:"expires_at"`
	// ExpiresUnix is ExpiresAt in Unix seconds, for the live page's countdown.
	ExpiresUnix int64 `json:"expires_unix"`
	// Asker is who is asking: the managed session's profile, room and class,
	// when the session is still known to the kernel. Display only.
	Asker *approvalAsker `json:"asker,omitempty"`
	// Summary is what is asked, read off the held request (tool kind, the
	// exact command, the files it touches, a short preview). Display only:
	// the answer is bound to ContentHash, never to the summary.
	Summary *approvalSummary `json:"summary,omitempty"`
	// YOLONote says why a room's standing grant left this request for the
	// owner (a protected path, no allow-once choice). Display only.
	YOLONote string `json:"yolo_note,omitempty"`
	CSRF     string `json:"csrf,omitempty"`
}

type approvalAsker struct {
	Profile string `json:"profile,omitempty"`
	Room    string `json:"room,omitempty"`
	Class   string `json:"class,omitempty"`
}

type approvalSummary struct {
	Kind    string   `json:"kind,omitempty"`
	Command string   `json:"command,omitempty"`
	Paths   []string `json:"paths,omitempty"`
	Preview string   `json:"preview,omitempty"`
}

// approvalSummaryOf reads the fields the owner decides on out of an ACP
// session/request_permission params object. Everything is clipped and
// cleaned; a request that does not parse gets no summary (the page still
// shows the request itself).
func approvalSummaryOf(req json.RawMessage) *approvalSummary {
	var p struct {
		ToolCall struct {
			Kind      string          `json:"kind"`
			RawInput  json.RawMessage `json:"rawInput"`
			Locations []struct {
				Path string `json:"path"`
			} `json:"locations"`
			Content []struct {
				Type    string `json:"type"`
				Path    string `json:"path"`
				NewText string `json:"newText"`
				Content struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"content"`
		} `json:"toolCall"`
	}
	if json.Unmarshal(req, &p) != nil {
		return nil
	}
	tc := p.ToolCall
	out := &approvalSummary{Kind: oauthCleanText(tc.Kind, 40)}
	var in map[string]any
	if json.Unmarshal(tc.RawInput, &in) == nil {
		for _, k := range []string{"command", "cmd", "script"} {
			if v, ok := in[k].(string); ok && v != "" {
				out.Command = approvalClip(v, 600)
				break
			}
		}
		for _, k := range []string{"path", "file_path", "filePath", "target"} {
			if v, ok := in[k].(string); ok && v != "" {
				out.Paths = append(out.Paths, approvalClip(v, 300))
				break
			}
		}
	}
	for _, l := range tc.Locations {
		if l.Path != "" && !slices.Contains(out.Paths, l.Path) && len(out.Paths) < 8 {
			out.Paths = append(out.Paths, approvalClip(l.Path, 300))
		}
	}
	for _, c := range tc.Content {
		switch {
		case c.Type == "diff" && c.Path != "":
			if !slices.Contains(out.Paths, c.Path) && len(out.Paths) < 8 {
				out.Paths = append(out.Paths, approvalClip(c.Path, 300))
			}
			if out.Preview == "" {
				out.Preview = approvalClip(c.NewText, 600)
			}
		case c.Type == "content" && c.Content.Type == "text" && out.Preview == "":
			out.Preview = approvalClip(c.Content.Text, 600)
		}
	}
	if out.Kind == "" && out.Command == "" && len(out.Paths) == 0 && out.Preview == "" {
		return nil
	}
	return out
}

// approvalClip keeps newlines (commands and diffs are multi-line) but drops
// other control characters, and cuts at n runes.
// approvalInvisible reports bidi controls and zero-width characters.
func approvalInvisible(r rune) bool {
	return (r >= 0x200B && r <= 0x200F) || (r >= 0x202A && r <= 0x202E) || (r >= 0x2060 && r <= 0x2069) || r == 0xFEFF || r == 0x061C
}

func approvalClip(v string, n int) string {
	var b strings.Builder
	i := 0
	for _, r := range v {
		if i >= n {
			b.WriteString("…")
			break
		}
		if approvalInvisible(r) {
			// Bidi overrides and zero-width marks can make the shown text
			// differ from the text that runs; show them as a visible mark.
			b.WriteRune('\uFFFD')
		} else if r == '\n' || r == '\t' || (r >= 0x20 && r != 0x7f && (r < 0x80 || r > 0x9f)) {
			b.WriteRune(r)
		}
		i++
	}
	return b.String()
}

// approvalCardFor is approvalCardOf plus who is asking, from the managed
// session the hold names.
func (s *Server) approvalCardFor(h approval.Hold) approvalCard {
	c := approvalCardOf(h)
	if s.managedSessions != nil && h.SessionID != "" {
		if ms := s.managedSessions.Get(h.SessionID); ms != nil {
			c.Asker = &approvalAsker{Profile: ms.profile, Room: ms.room, Class: ms.class}
		}
	}
	if h.State == approval.StateHeld {
		c.YOLONote = s.approvalSkipNote(h.ID)
	}
	return c
}

func approvalCardOf(h approval.Hold) approvalCard {
	c := approvalCard{HoldID: string(h.ID), SessionID: h.SessionID, Title: oauthCleanText(h.Title, 200), Request: h.Request,
		ContentHash: h.ContentHash, State: string(h.State), CreatedAt: h.CreatedAt.Format(time.RFC3339),
		ExpiresAt: h.ExpiresAt.Format(time.RFC3339), ExpiresUnix: h.ExpiresAt.Unix(), Options: []approvalOptionView{},
		Summary: approvalSummaryOf(h.Request)}
	for _, o := range h.Options {
		c.Options = append(c.Options, approvalOptionView{OptionID: string(o.OptionId), Name: oauthCleanText(o.Name, 80), Kind: string(o.Kind)})
	}
	return c
}

func (s *Server) handleApprovalPending(w http.ResponseWriter, r *http.Request) {
	l, p, ok := s.approvalDevice(w, r)
	if !ok {
		return
	}
	st := s.approvalState()
	if !s.approvalOwnerView(w, st.broker, p) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSONResp(w, http.StatusOK, s.approvalPendingBody(st, l))
}

// approvalPendingBody is the pending list as both surfaces serve it: each held
// request with who asks, what is asked and an answer token minted for this
// device (so the live page can answer inline), and the kernel's clock and the
// approval wait (so the page counts down against the kernel, not the phone).
func (s *Server) approvalPendingBody(st *approvalNativeState, l *ShareLink) map[string]any {
	now := st.now()
	cards := []approvalCard{}
	for _, h := range st.broker.Pending() {
		c := s.approvalCardFor(h)
		c.CSRF = st.csrf(h.ID, h.ContentHash, l.LinkID, now.Add(approvalCSRFTTL))
		cards = append(cards, c)
	}
	return map[string]any{"holds": cards, "now_unix": now.Unix(), "wait_seconds": int64(st.broker.TTL() / time.Second),
		"autonomy": s.approvalAutonomyViewFor(st, l)}
}

func (s *Server) handleApprovalCard(w http.ResponseWriter, r *http.Request) {
	l, p, ok := s.approvalDevice(w, r)
	if !ok {
		return
	}
	st := s.approvalState()
	if !s.approvalOwnerView(w, st.broker, p) {
		return
	}
	id := approval.HoldID(r.PathValue("id"))
	h, found := st.broker.Get(id)
	if !found || h.Imported {
		writeJSONError(w, http.StatusNotFound, string(approval.CodeUnknownHold), "no such request")
		return
	}
	c := s.approvalCardFor(h)
	if h.State == approval.StateHeld {
		c.CSRF = st.csrf(h.ID, h.ContentHash, l.LinkID, st.now().Add(approvalCSRFTTL))
	}
	if strings.Contains(r.Header.Get("Accept"), "text/html") {
		s.writeApprovalPage(w, c, approvalPrefix)
		return
	}
	writeJSONResp(w, http.StatusOK, c)
}

type approvalAnswerBody struct {
	ContentHash string `json:"content_hash"`
	OptionID    string `json:"option_id"`
	CSRF        string `json:"csrf"`
}

func (s *Server) handleApprovalAnswer(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if reason := oauthConsentCrossSite(r); reason != "" {
		// Refused before the credential is read: nothing is recorded.
		slog.Warn("approval: answer refused as cross-site", "path", r.URL.Path, "reason", reason)
		writeJSONError(w, http.StatusForbidden, "cross_site_refused", reason)
		return
	}
	l, p, ok := s.approvalDevice(w, r)
	if !ok {
		return
	}
	s.approvalAnswerAs(w, r, l, p)
}

// approvalAnswerAs is the one answer implementation, for an authenticated,
// approval-capable device l (principal p): the loopback route and the public
// page both end here. It rate-limits per device, decodes the body (no unknown
// fields), checks the CSRF token against the hold's own content hash and the
// device, re-checks the device, and calls Broker.Answer.
func (s *Server) approvalAnswerAs(w http.ResponseWriter, r *http.Request, l *ShareLink, p approval.Principal) {
	st := s.approvalState()
	if !st.lim.allow(l.IntegrityHash) {
		w.Header().Set("Retry-After", strconv.Itoa(int(oauthConsentAnswerWindow/time.Second)))
		writeJSONError(w, http.StatusTooManyRequests, "rate_limited", "too many answers from this device; try again shortly")
		return
	}
	var body approvalAnswerBody
	dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
	dec.DisallowUnknownFields() // a principal, source or anything else in the body is refused, never read
	if err := dec.Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", `body must be JSON {"content_hash": "...", "option_id": "...", "csrf": "..."}`)
		return
	}
	if dec.Decode(&struct{}{}) != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "body must be a single JSON object with nothing after it")
		return
	}
	id := approval.HoldID(r.PathValue("id"))
	// The token is checked against the hold's OWN content hash (the one the
	// page showed), not the body's; the broker compares the body's.
	held := ""
	if h, ok := st.broker.Get(id); ok {
		held = h.ContentHash
	}
	if !st.csrfOK(body.CSRF, id, held, l.LinkID) {
		slog.Warn("approval: refused, csrf mismatch or expired", "hold", string(id), "device", l.LinkID)
		writeJSONError(w, http.StatusForbidden, "csrf_mismatch",
			"the answer did not come from this device's page for this request, or the page is more than five minutes old: reload it")
		return
	}
	// Re-check the device right before answering: a revoke since the first
	// check must not let it answer.
	if cur, ok := s.shareLinks.ResolveHash(l.IntegrityHash); !ok || cur.LinkID != l.LinkID || !s.approvalCapableDevice(cur) {
		writeJSONError(w, http.StatusUnauthorized, "invalid_device_credential",
			"the credential is not a live paired device (missing, expired or revoked)")
		return
	}
	h, err := st.broker.Answer(approval.Response{
		HoldID:      id,
		ContentHash: body.ContentHash,
		OptionID:    acp.PermissionOptionId(body.OptionID),
		Principal:   p,                               // from the verified credential, never the body
		Source:      approval.SourcePairedDevicePage, // this surface
	})
	if err != nil {
		var re *approval.RefusalError
		if !errors.As(err, &re) {
			writeJSONError(w, http.StatusInternalServerError, "internal_error", "the answer could not be applied; nothing was approved")
			return
		}
		writeJSONError(w, approvalRefusalStatus(re.Code), string(re.Code), re.Reason)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "hold_id": string(h.ID), "option_id": body.OptionID,
		"outcome": approval.OutcomeSelected, "state": string(h.State)})
}

func approvalRefusalStatus(c approval.Code) int {
	switch c {
	case approval.CodeUnknownHold:
		return http.StatusNotFound
	case approval.CodeExpiredHold:
		return http.StatusGone
	case approval.CodeConsumedHold, approval.CodeHashMismatch:
		return http.StatusConflict
	case approval.CodeOptionNotOffered:
		return http.StatusBadRequest
	case approval.CodeNotOwner, approval.CodeSourceNotAllowed:
		return http.StatusForbidden
	case approval.CodeRecordFailed:
		return http.StatusServiceUnavailable
	}
	return http.StatusForbidden
}

// approvalConfigSection is the `approval:` block as written in kernel.yaml.
type approvalConfigSection struct {
	Native bool `yaml:"native"`
	// RootDevices are the share-link ids of the owner's own paired screens
	// (approval_device_trust.go). Also read by native OAuth consent.
	RootDevices []string `yaml:"root_devices"`
	// Wait is how long an approval waits for the owner ("5m"; default 5m).
	Wait string `yaml:"wait"`
	// YOLONever adds path or text fragments no standing grant (room
	// autonomy) ever answers for, to the built-in list.
	YOLONever []string `yaml:"yolo_never"`
	// ProjectionClients: see Config.ApprovalProjectionClients.
	ProjectionClients []string `yaml:"projection_clients"`
}

// applyApprovalSection overlays a kernel.yaml approval block onto cfg.
func applyApprovalSection(cfg *Config, s *approvalConfigSection) {
	if s == nil {
		return
	}
	cfg.ApprovalNative = s.Native
	cfg.ApprovalRootDevices = append([]string(nil), s.RootDevices...)
	cfg.ApprovalWait = parseApprovalWait(s.Wait)
	cfg.ApprovalYOLONever = append([]string(nil), s.YOLONever...)
	cfg.ApprovalProjectionClients = approvalProjectionClients(s.ProjectionClients)
}

// The bounds of approval.wait. Below the minimum the owner could not reach a
// screen in time; above the maximum a turn would sit wedged for a day.
const (
	ApprovalWaitMin = 30 * time.Second
	ApprovalWaitMax = 24 * time.Hour
)

// parseApprovalWait reads approval.wait. Empty is the default (zero, which
// means approval.DefaultTTL); a value that does not parse is logged and the
// default kept; a value outside the bounds is clamped and logged.
func parseApprovalWait(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		slog.Error("approval: approval.wait is not a positive duration; using the default", "value", v, "default", approval.DefaultTTL.String())
		return 0
	}
	if d < ApprovalWaitMin {
		slog.Warn("approval: approval.wait below the minimum; clamped", "value", v, "min", ApprovalWaitMin.String())
		return ApprovalWaitMin
	}
	if d > ApprovalWaitMax {
		slog.Warn("approval: approval.wait above the maximum; clamped", "value", v, "max", ApprovalWaitMax.String())
		return ApprovalWaitMax
	}
	return d
}

// approvalWait is the effective wait: approval.wait, or approval.DefaultTTL.
func (s *Server) approvalWait() time.Duration {
	if s.cfg != nil && s.cfg.ApprovalWait > 0 {
		return s.cfg.ApprovalWait
	}
	return approval.DefaultTTL
}

// ─── the page ────────────────────────────────────────────────────────────────

type approvalPageData struct {
	approvalCard
	RequestPretty string
}

// writeApprovalPage renders one hold for the owner. Every value is escaped by
// html/template; the script (nonce'd, the only one the CSP allows) reads the
// card from data attributes and posts the chosen option as JSON to
// answerBase + id + "/answer" (answerBase is the surface's own prefix:
// /v1/approvals/ on loopback, /approvals/ on the public page).
func (s *Server) writeApprovalPage(w http.ResponseWriter, c approvalCard, answerBase string) {
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, c.Request, "", "  "); err != nil {
		pretty.Write(c.Request)
	}
	nonce, _ := randomURLToken(12)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	oauthPageHeaders(w, nonce)
	var buf bytes.Buffer
	if err := approvalPageTmpl.Execute(&buf, struct {
		approvalPageData
		Nonce      string
		Style      template.HTML
		AnswerBase string
	}{approvalPageData{c, pretty.String()}, nonce, template.HTML(oauthPageStyle), answerBase}); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal_error", "the page could not be rendered")
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}

var approvalPageTmpl = template.Must(template.New("approval").Parse(`<!doctype html><meta charset="utf-8">` +
	`<meta name="viewport" content="width=device-width,initial-scale=1"><title>Approval {{.HoldID}}</title>{{.Style}}` +
	`<h1>An agent asks: {{.Title}}</h1>` +
	`<p class="dim">Request {{.HoldID}}, session {{.SessionID}}, state {{.State}}, expires {{.ExpiresAt}}.</p>` +
	`<p>Content hash (what you answer is bound to exactly this):</p><p><code>{{.ContentHash}}</code></p>` +
	`<details open><summary>The request, exactly as the agent sent it</summary><pre>{{.RequestPretty}}</pre></details>` +
	`<div id="hold" data-id="{{.HoldID}}" data-hash="{{.ContentHash}}" data-csrf="{{.CSRF}}" data-answer="{{.AnswerBase}}">` +
	`{{if .CSRF}}{{range .Options}}<p><button data-option="{{.OptionID}}">{{.Name}}</button> <span class="dim">{{.Kind}} ({{.OptionID}})</span></p>{{end}}` +
	`{{else}}<p>This request is no longer waiting; nothing can be answered here.</p>{{end}}</div>` +
	`<p id="line" class="dim"></p>` +
	`<script nonce="{{.Nonce}}">
const box=document.getElementById("hold"),line=document.getElementById("line");
for(const b of box.querySelectorAll("button[data-option]")){
  b.onclick=async()=>{
    line.textContent="Sending…";
    let r;
    try{ r=await fetch(box.dataset.answer+encodeURIComponent(box.dataset.id)+"/answer",{method:"POST",headers:{"Content-Type":"application/json"},credentials:"same-origin",cache:"no-store",
      body:JSON.stringify({content_hash:box.dataset.hash,option_id:b.dataset.option,csrf:box.dataset.csrf})}); }
    catch(e){ line.textContent="Could not reach the kernel. Try again."; return; }
    let j={}; try{ j=await r.json(); }catch(e){}
    line.textContent = r.status===200 ? "Answered: "+b.dataset.option+"." : ((j.error&&j.error.message)||("Refused ("+r.status+")."));
    if(r.status===200){ for(const x of box.querySelectorAll("button")) x.disabled=true; }
  };
}
</script>`))
