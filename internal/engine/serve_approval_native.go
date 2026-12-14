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
//   - GET  /v1/approvals/pending      the held requests, oldest first.
//   - GET  /v1/approvals/{id}         one hold as the owner sees it: the held
//     request (canonical JSON), its options, its content hash, and a CSRF
//     token bound to (hold, device, content hash).
//   - POST /v1/approvals/{id}/answer  {"content_hash", "option_id", "csrf"}.
//
// Authority. Like the native OAuth consent surface
// (serve_oauth_consent_native.go), these routes do not take a grant: agents
// hold grants. They take a PAIRED-DEVICE credential, verified live against the
// share-link store on every call (X-Cogos-Grant / Authorization: Bearer /
// x-api-key). It must be a "device" link; the principal handed to the broker
// is Principal{person, link actor, link role}, and the broker accepts only the
// owner (oauthActor, role owner). A share, connector or guest key, a grant, an
// OAuth token, a missing, expired or revoked credential never reaches the
// broker.
//
// CSRF. The card's csrf value is an HMAC (per-process key) over the hold id
// and the device link id. The answer must carry it, so a POST that did not
// come from a card this device fetched for this hold is refused before the
// broker sees it. The content hash is checked by the broker itself, so a card
// answered after the request changed is refused as a hash mismatch (and
// recorded), not as a CSRF failure.
//
// Where it listens. API mux only (:6932, loopback), like native consent.
//
// MCP. The kernel's MCP server does not implement elicitation, so there is no
// MCP answer path: a plain tool would be model-callable, which the ruling
// forbids. If elicitation lands, a path that carries the human's elicited
// input (never the model's arguments) can be added with its own Source.
package engine

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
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
}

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
		st.lim = newOAuthConsentLimiter(oauthConsentAnswerLimit, oauthConsentAnswerWindow)
		root := ""
		if s.cfg != nil {
			root = s.cfg.WorkspaceRoot
		}
		st.broker = approval.NewBroker(approval.Config{
			Owner:    approval.Principal{Kind: approval.PrincipalPerson, ID: oauthActor, Role: "owner"},
			Allowed:  []approval.Source{approval.SourcePairedDevicePage},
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
		if e.Code != "" {
			data["code"] = string(e.Code)
		}
		if e.Reason != "" {
			data["reason"] = e.Reason
		}
		if e.SessionID != "" {
			data["acp_session_id"] = e.SessionID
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
}

// approvalDevice authenticates the caller as a live paired device and returns
// the link and the principal it resolves to.
func (s *Server) approvalDevice(w http.ResponseWriter, r *http.Request) (*ShareLink, approval.Principal, bool) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
	token := grantTokenFromRequest(r)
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

func (st *approvalNativeState) csrf(id approval.HoldID, linkID string) string {
	m := hmac.New(sha256.New, st.csrfKey)
	m.Write([]byte("cogos-approval-csrf\x00" + string(id) + "\x00" + linkID))
	return hex.EncodeToString(m.Sum(nil))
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
	CSRF        string               `json:"csrf,omitempty"`
}

func approvalCardOf(h approval.Hold) approvalCard {
	c := approvalCard{HoldID: string(h.ID), SessionID: h.SessionID, Title: oauthCleanText(h.Title, 200), Request: h.Request,
		ContentHash: h.ContentHash, State: string(h.State), CreatedAt: h.CreatedAt.Format(time.RFC3339),
		ExpiresAt: h.ExpiresAt.Format(time.RFC3339), Options: []approvalOptionView{}}
	for _, o := range h.Options {
		c.Options = append(c.Options, approvalOptionView{OptionID: string(o.OptionId), Name: oauthCleanText(o.Name, 80), Kind: string(o.Kind)})
	}
	return c
}

func (s *Server) handleApprovalPending(w http.ResponseWriter, r *http.Request) {
	_, p, ok := s.approvalDevice(w, r)
	if !ok {
		return
	}
	st := s.approvalState()
	if !s.approvalOwnerView(w, st.broker, p) {
		return
	}
	cards := []approvalCard{}
	for _, h := range st.broker.Pending() {
		cards = append(cards, approvalCardOf(h))
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"holds": cards})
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
	c := approvalCardOf(h)
	if h.State == approval.StateHeld {
		c.CSRF = st.csrf(h.ID, l.LinkID)
	}
	writeJSONResp(w, http.StatusOK, c)
}

type approvalAnswerBody struct {
	ContentHash string `json:"content_hash"`
	OptionID    string `json:"option_id"`
	CSRF        string `json:"csrf"`
}

func (s *Server) handleApprovalAnswer(w http.ResponseWriter, r *http.Request) {
	l, p, ok := s.approvalDevice(w, r)
	if !ok {
		return
	}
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
	want := st.csrf(id, l.LinkID)
	if !hmac.Equal([]byte(want), []byte(body.CSRF)) {
		slog.Warn("approval: refused, csrf mismatch", "hold", string(id), "device", l.LinkID)
		writeJSONError(w, http.StatusForbidden, "csrf_mismatch", "the answer did not come from this device's card for this request")
		return
	}
	// Re-check the device right before answering: a revoke since the first
	// check must not let it answer.
	if cur, ok := s.shareLinks.ResolveHash(l.IntegrityHash); !ok || cur.LinkID != l.LinkID || cur.Kind != ShareLinkKindDevice {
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
}

// applyApprovalSection overlays a kernel.yaml approval block onto cfg.
func applyApprovalSection(cfg *Config, s *approvalConfigSection) {
	if s == nil {
		return
	}
	cfg.ApprovalNative = s.Native
}
