// serve_gateway.go — the lossless inference gateway's HTTP surface (RFC-0010).
//
//	POST /v1/responses        — OpenAI Responses-compatible inference (always lossless)
//	GET  /v1/responses/{id}   — a stored response (the hub keeps Responses state)
//
// /v1/messages and /v1/chat/completions hand a request to the gateway when the
// caller sends "X-Cogos-Gateway: lossless", or when gateway_lossless is set and the
// request takes the clean-transport path, and the routed provider implements
// GatewayRouter. Everything else keeps its existing path unchanged.
//
// Every gateway call writes a read receipt: the ordered hashes of the window the
// model saw, with the pieces stored once by hash under .cog/run/gateway/. Receipts
// are also announced as inference.receipt ledger events (metadata only, no content).

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	"github.com/myrgic/cogos/internal/gateway"
)

// GatewayHeader selects the gateway on the Messages and Chat routes.
const GatewayHeader = "X-Cogos-Gateway"

// gatewayStoreKeyEnv optionally names a key that seals stored window blocks.
const gatewayStoreKeyEnv = "COGOS_GATEWAY_STORE_KEY"

// gatewayInstance opens the gateway on first use. It returns nil if the store cannot open.
func (s *Server) gatewayInstance() *gateway.Gateway {
	s.gwOnce.Do(func() {
		dir := filepath.Join(s.cfg.WorkspaceRoot, ".cog", "run", "gateway")
		store, err := gateway.OpenStore(dir, os.Getenv(gatewayStoreKeyEnv))
		if err != nil {
			slog.Warn("gateway: store did not open; lossless path disabled", "err", err)
			return
		}
		s.gw = &gateway.Gateway{Store: store, OnReceipt: s.recordReceipt}
	})
	return s.gw
}

// recordReceipt announces a receipt on the ledger. Receipts never carry content
// and never advance any content revision.
func (s *Server) recordReceipt(r gateway.Receipt) {
	if s.process == nil {
		return
	}
	data := map[string]interface{}{
		"receipt_id":   r.ID,
		"agent":        r.Agent,
		"inbound":      string(r.Inbound),
		"route":        r.Route,
		"provider":     string(r.Provider),
		"model":        r.Model,
		"window":       len(r.Window),
		"reply":        len(r.Reply),
		"new_blocks":   r.NewBlocks,
		"stop":         r.Stop,
		"conversation": r.Conversation,
	}
	if len(r.Degraded) > 0 {
		var feats []string
		for _, d := range r.Degraded {
			feats = append(feats, d.Feature+"="+d.Action)
		}
		data["degraded"] = strings.Join(feats, ",")
	}
	if r.Error != "" {
		data["error"] = sanitizeErrorMessage(r.Error)
	}
	if err := s.process.EmitEvent("inference.receipt", data, "gateway"); err != nil {
		slog.Debug("gateway: receipt event not recorded", "err", err)
	}
}

// gatewayAgent names the caller for receipts: the bound identity, else the grant.
func gatewayAgent(r *http.Request, bound BoundIdentity) string {
	if bound.Bound && bound.Subject != "" {
		return bound.Subject
	}
	if g, ok := grantFromContext(r.Context()); ok && g != nil {
		if g.Actor != "" {
			return g.Surface + ":" + g.Actor
		}
		return g.Surface
	}
	return ""
}

func wantsLossless(r *http.Request) bool {
	return strings.EqualFold(strings.TrimSpace(r.Header.Get(GatewayHeader)), "lossless")
}

// serveLossless serves a Messages or Chat request through the gateway when it
// applies. It reports whether it wrote the response.
func (s *Server) serveLossless(w http.ResponseWriter, r *http.Request, format gateway.Format, body []byte,
	provider Provider, model string, bound BoundIdentity, cleanTransport bool) bool {
	asked := wantsLossless(r)
	if !asked && !(cleanTransport && s.cfg.GatewayLossless) {
		return false
	}
	gr, ok := provider.(GatewayRouter)
	if !ok {
		if asked {
			w.Header().Set(GatewayHeader, "legacy; provider "+provider.Name()+" has no wire route")
		}
		return false
	}
	g := s.gatewayInstance()
	if g == nil {
		return false
	}
	route, err := gr.GatewayRoute(r.Context(), model)
	if err != nil {
		slog.Warn("gateway: no route; using the legacy path", "provider", provider.Name(), "err", err)
		return false
	}
	in := gateway.Inbounds[format]
	req, err := in.Parse(body, r.Header)
	if err != nil {
		return false // the legacy path already accepted this body; let it answer
	}
	s.serveGateway(w, r, g, in, req, route, bound)
	return true
}

func (s *Server) serveGateway(w http.ResponseWriter, r *http.Request, g *gateway.Gateway, in gateway.Inbound,
	req *gateway.Request, route gateway.Route, bound BoundIdentity) {
	if v := strings.ToLower(r.Header.Get("X-Cogos-Strict")); v == "1" || v == "true" {
		req.Meta.Strict = true
	}
	req.Meta.Agent = gatewayAgent(r, bound)
	call := *g
	call.Resolve = func(context.Context, *gateway.Request) (gateway.Route, error) { return route, nil }
	w.Header().Set(GatewayHeader, "lossless")
	call.Serve(r.Context(), w, in, req)
}

// handleResponses is POST /v1/responses.
func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	in := gateway.Inbounds[gateway.FormatResponses]
	fail := func(status int, code, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(in.ErrorBody(&gateway.Error{Status: status, Code: code, Message: msg}))
	}
	if s.router == nil {
		fail(http.StatusNotImplemented, "not_implemented", "no inference router configured; run with a providers.yaml")
		return
	}
	g := s.gatewayInstance()
	if g == nil {
		fail(http.StatusServiceUnavailable, "gateway_unavailable", "the gateway store could not open")
		return
	}
	body, err := readLimitedBody(w, r, maxInferenceRequestBodyBytes)
	if err != nil {
		if errors.Is(err, errRequestBodyTooLarge) {
			fail(http.StatusRequestEntityTooLarge, "request_too_large", err.Error())
			return
		}
		fail(http.StatusBadRequest, "invalid_request", "read body: "+err.Error())
		return
	}
	req, err := in.Parse(body, r.Header)
	if err != nil {
		var ge *gateway.Error
		if errors.As(err, &ge) {
			fail(ge.Status, ge.Code, ge.Message)
		} else {
			fail(http.StatusBadRequest, "invalid_request", err.Error())
		}
		return
	}
	requestID := uuid.NewString()
	if reason, denied := deniedModelProvider(req.Model); denied {
		fail(http.StatusForbidden, "policy_denied", fmt.Sprintf("model %q is denied: %s", req.Model, reason))
		return
	}
	mres := ResolveModelRequest(s.router, req.Model, requestID)
	if reason, denied := DeniedByPolicy(mres.PreferProvider, mres.ModelOverride); denied {
		fail(http.StatusForbidden, "policy_denied", fmt.Sprintf("model %q is denied on provider %q: %s", req.Model, mres.PreferProvider, reason))
		return
	}
	creq := &CompletionRequest{ModelOverride: mres.ModelOverride, Metadata: RequestMetadata{RequestID: requestID, PreferProvider: mres.PreferProvider, Source: "responses"}}
	provider, _, err := s.router.Route(r.Context(), creq)
	if err != nil {
		fail(http.StatusServiceUnavailable, "no_provider", sanitizeErrorMessage(err.Error()))
		return
	}
	gr, ok := provider.(GatewayRouter)
	if !ok {
		fail(http.StatusNotImplemented, "no_wire_route", fmt.Sprintf("the routed provider %q is not reachable over a public wire format, so /v1/responses cannot serve it; use /v1/chat/completions or /v1/messages", provider.Name()))
		return
	}
	route, err := gr.GatewayRoute(r.Context(), creq.ModelOverride)
	if err != nil {
		fail(http.StatusInternalServerError, "route_config", err.Error())
		return
	}
	s.serveGateway(w, r, g, in, req, route, s.resolveBoundIdentity(r, ""))
}

// handleGetResponse is GET /v1/responses/{id}.
func (s *Server) handleGetResponse(w http.ResponseWriter, r *http.Request) {
	g := s.gatewayInstance()
	if g == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "gateway_unavailable", "message": "the gateway store could not open"}})
		return
	}
	g.HandleGetResponse(w, r.PathValue("id"), gatewayAgent(r, s.resolveBoundIdentity(r, "")))
}
