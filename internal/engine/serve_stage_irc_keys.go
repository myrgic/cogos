// serve_stage_irc_keys.go — issue and end IRC seat keys while the kernel owns
// the key store.
//
// Once group:stage-keys names the kernel, POST /v1/stage/keys/mint answers 409
// to every caller (stageKeysFenceOpen), so that a Python mirror holding the
// stage:keys scope cannot write the store. That fence is unchanged. These two
// routes are the kernel's own writer for one narrow kind of link: a guest's
// "connector" link on stage/irc/<account>, for an account the running kernel
// has a seat for. The caller chooses the account and how long the key lasts,
// and nothing else, so no other door, surface, role or scope can be issued.
//
// They sit on the main listener only and need an admin grant
// (classifyRequestScope), the credential-issuing authority: stage:keys is not
// enough. With the grant gate disabled they refuse every call. The key is in
// the answer once and is never logged or stored.
package engine

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
)

const (
	stageIRCKeysRoute       = "/v1/stage/irc-keys"
	stageIRCKeysRevokeRoute = stageIRCKeysRoute + "/revoke"
	stageIRCKeyScope        = "stage:irc"
	maxStageIRCKeyTTLHours  = 24 * 366
)

func (s *Server) registerStageIRCKeyRoutes(mux *http.ServeMux) {
	s.route(mux, "POST "+stageIRCKeysRoute, s.handleStageIRCKeyIssue)
	s.route(mux, "POST "+stageIRCKeysRevokeRoute, s.handleStageIRCKeyRevoke)
}

// stageIRCKeyWriter is the store, or nil after answering: it is open only when
// the kernel owns the key store. While Python does, the mint route is the way.
// With the write-route grant gate disabled no grant is checked, so the admin
// grant these routes rest on is not there: they refuse outright, as the Stage
// import routes do (loopback is not authentication).
func (s *Server) stageIRCKeyWriter(w http.ResponseWriter) *ShareLinkStore {
	if s.GrantAuthDisabled() {
		writeJSONError(w, http.StatusForbidden, "grant_gate_disabled",
			"the IRC key routes need the grant gate: this kernel runs with write_route_grant_auth_disabled, and loopback is not authentication; nothing was written")
		return nil
	}
	st := s.shareLinkStoreOr503(w)
	if st == nil {
		return nil
	}
	if !s.StageKernelMayWrite(StageKeysSubject) {
		writeJSONError(w, http.StatusConflict, "kernel_does_not_own_keys",
			"the kernel does not own the key store ("+StageKeysSubject+" is not kernel, or its record cannot be read); nothing was written")
		return nil
	}
	return st
}

func decodeStageIRCKeyBody(w http.ResponseWriter, r *http.Request, into any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil || d.Decode(&struct{}{}) != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "body must be one JSON object with only the documented fields")
		return false
	}
	return true
}

func writeStageIRCKeyStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrShareLinkNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", "that account has no live key")
	case errors.Is(err, ErrShareLinkStoreAtCapacity):
		writeJSONError(w, http.StatusTooManyRequests, "capacity_exceeded", err.Error())
	case errors.Is(err, ErrShareLinkLedgerAppendFailed):
		writeJSONError(w, http.StatusServiceUnavailable, "ledger_unavailable", "nothing was changed: "+err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}

// handleStageIRCKeyIssue serves POST /v1/stage/irc-keys {account, ttl_hours}.
// Issuing again for an account replaces its key. ttl_hours is required, so a
// key without an end is asked for (0), never a default.
func (s *Server) handleStageIRCKeyIssue(w http.ResponseWriter, r *http.Request) {
	st := s.stageIRCKeyWriter(w)
	if st == nil {
		return
	}
	var in struct {
		Account  string   `json:"account"`
		TTLHours *float64 `json:"ttl_hours"`
	}
	if !decodeStageIRCKeyBody(w, r, &in) {
		return
	}
	if in.TTLHours == nil || math.IsNaN(*in.TTLHours) || *in.TTLHours < 0 || *in.TTLHours > maxStageIRCKeyTTLHours {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "ttl_hours is required: 0 for a key that does not expire, or up to 8784")
		return
	}
	if s.mcpServer == nil || s.mcpServer.stageIRC == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "IRC is not configured on this kernel")
		return
	}
	if _, ok := s.mcpServer.stageIRC.links[in.Account]; !ok {
		writeJSONError(w, http.StatusNotFound, "not_found", "no such account under link_seats in the IRC config (names are case-sensitive)")
		return
	}
	imp := ShareLinkImport{Kind: ShareLinkKindConnector, Surface: stageIRCSurfacePrefix + in.Account,
		Actor: strings.ToLower(in.Account), Role: "guest", Scope: []string{stageIRCKeyScope}, TTLHours: *in.TTLHours}
	if !isStageIRCLink(&ShareLink{LinkID: "check", Kind: imp.Kind, Surface: imp.Surface, Actor: imp.Actor}) {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "that account cannot hold a key")
		return
	}
	parent := ""
	if g, ok := grantFromContext(r.Context()); ok {
		parent = g.GrantID
	}
	link, value, err := st.Mint(imp, parent)
	if err != nil {
		writeStageIRCKeyStoreError(w, err)
		return
	}
	slog.Info("stage: IRC key issued", "account", in.Account, "link_id", link.LinkID, "issuer", parent)
	w.Header().Set("Cache-Control", "no-store")
	writeJSONResp(w, http.StatusCreated, shareLinkMintResponse{Value: value, shareLinkView: viewOfShareLink(link)})
}

// handleStageIRCKeyRevoke serves POST /v1/stage/irc-keys/revoke {account}. It
// also ends the key of an account that has left the config.
func (s *Server) handleStageIRCKeyRevoke(w http.ResponseWriter, r *http.Request) {
	st := s.stageIRCKeyWriter(w)
	if st == nil {
		return
	}
	var in struct {
		Account string `json:"account"`
	}
	if !decodeStageIRCKeyBody(w, r, &in) {
		return
	}
	link, ok := st.LiveOnSurface(stageIRCSurfacePrefix + in.Account)
	if !stageIRCAccountRe.MatchString(in.Account) || !ok {
		writeStageIRCKeyStoreError(w, ErrShareLinkNotFound)
		return
	}
	if _, err := st.Revoke(link.LinkID); err != nil {
		writeStageIRCKeyStoreError(w, err)
		return
	}
	slog.Info("stage: IRC key revoked", "account", in.Account, "link_id", link.LinkID)
	writeJSONResp(w, http.StatusOK, map[string]any{"revoked": link.LinkID, "account": in.Account})
}
