// serve_oauth_consent_elicit.go — the owner answers a pending OAuth consent
// request from his own connector session (oauth.elicitation_consent, default
// OFF; needs oauth.native_consent).
//
// Why. Until now a consent request could be answered only on the paired
// screen's consent page (serve_oauth_consent_public.go) or the loopback API.
// A UI that is itself signing in cannot be the page that approves it, so the
// connector needs an answer path of its own (Chaz, Dec 15 2026: "Approval must
// be able to pass through the connector"; ruling on Phase Zero Decision A:
// "Yes, with the code").
//
// How. The review_sign_ins tool (mcp_stage_signin.go) asks the connector
// client to show an MCP elicitation form (elicitation/create). The host shows
// it to the person and returns what he typed as the JSON-RPC response to the
// server's own request: the model never authors it, and no tool takes an
// answer in its arguments. That response reaches oauthConsentAnswerByGrant
// below, which applies the same rules as the paired page:
//
//   - The approval must carry the request's user code, typed by the person
//     from the screen of the device that is signing in. A wrong code is a deny
//     (F3). The code is never sent to the connector, the form or the model.
//   - The session's grant must be live, for the owner, from an admitted client
//     (oauthElicitationClientAdmitted: the claude.ai and ChatGPT connectors by
//     default; agent seats, stage-web and stage-android never), and itself approved on a
//     paired device. A grant approved by elicitation can never approve another
//     (no chaining), so trust always roots in a paired device.
//   - The new grant records ApprovedVia connector-elicitation, ApproverGrant
//     (the session's grant, audit) and, as ApproverDevice, the approving
//     grant's own device: revoking that device ends both grants at once
//     (ApproverDeviceLive).
//   - Answers are rate limited per approving grant, in the same limiter as the
//     paired page (keys cannot collide: a device hash is 64 hex, these keys
//     start with "grant:").
package engine

import (
	"errors"
	"log/slog"
	"strings"
)

// oauthElicitationDefaultClients is oauth.elicitation_clients when unset: the
// owner's two human connectors (Nov 22 2026: Claude web and ChatGPT "should
// both be using my principal under the same connector").
var oauthElicitationDefaultClients = []string{stageOAuthClaudeAIClient, stageOAuthDotClient}

// oauthElicitationNeverClients may never answer by elicitation, whatever the
// config says: agent seats, and the UIs that are the usual subjects of a sign-in.
var oauthElicitationNeverClients = map[string]bool{
	stageOAuthDuetClient:     true,
	stageOAuthCodexClient:    true,
	stageOAuthStageWebClient: true,
	stageOAuthAndroidClient:  true,
}

// elicitConsentOn reports oauth.elicitation_consent (with native consent on).
func (s *Server) elicitConsentOn() bool {
	return s.nativeConsentOn() && s.cfg.OAuth.ElicitationConsent
}

// oauthElicitationClientAdmitted reports whether clientID's sessions may show
// the consent form.
func (s *Server) oauthElicitationClientAdmitted(clientID string) bool {
	if clientID == "" || oauthElicitationNeverClients[clientID] || oauthGeminiOrigin(clientID, true) {
		return false
	}
	list := oauthElicitationDefaultClients
	if s.cfg != nil && len(s.cfg.OAuth.ElicitationClients) > 0 {
		list = s.cfg.OAuth.ElicitationClients
	}
	for _, c := range list {
		if c == clientID {
			return true
		}
	}
	return false
}

// oauthElicitationApprover returns the live grant behind a connector session
// when that session may answer consent by elicitation, or false. Every rule
// is read from the store and the share-link mirror, never from the caller.
func (s *Server) oauthElicitationApprover(grantID string) (*OAuthGrant, bool) {
	if !s.elicitConsentOn() || s.oauth == nil || !oauthGrantIDRe.MatchString(grantID) {
		return nil, false
	}
	g, ok := s.oauth.Grant(grantID)
	if !ok || g.Actor != oauthActor || !s.oauthElicitationClientAdmitted(g.ClientID) {
		return nil, false
	}
	if g.Consent.ApprovedVia != OAuthApprovedViaPairedDevice || !g.ApproverDeviceLive(s.shareLinks) {
		return nil, false // no chaining: the approving grant itself came from a live paired device
	}
	// The label alone proves nothing (a gated route can record paired-device
	// with any device hash), so hold the device to the paired page's own rule:
	// a live owner-role device whose pairing reaches approval.root_devices.
	if s.shareLinks == nil {
		return nil, false
	}
	dev, ok := s.shareLinks.ResolveHash(g.Consent.ApproverDevice)
	if !ok || !oauthConsentDeviceLive(dev) || !s.ownerDeviceTrusted(dev) {
		return nil, false
	}
	return g, true
}

// OAuthSignInCard is one pending request as the connector form may show it.
// It has no user code: the person reads that from the signing-in device.
type OAuthSignInCard struct {
	RequestID  string
	ClientHost string
	ClientName string // self-declared by the client; not verified
	Scope      []string
	ExpiresAt  string
}

// oauthSignInCards is oauthConsentCards without the user code.
func (s *Server) oauthSignInCards() []OAuthSignInCard {
	cards := s.oauthConsentCards()
	out := make([]OAuthSignInCard, 0, len(cards))
	for _, c := range cards {
		out = append(out, OAuthSignInCard{
			RequestID:  c.RequestID,
			ClientHost: c.ClientHost,
			ClientName: c.ClientNameClaim,
			Scope:      append([]string(nil), c.Scope...),
			ExpiresAt:  c.ExpiresAt,
		})
	}
	return out
}

// Outcomes of oauthConsentAnswerByGrant.
const (
	OAuthSignInApproved     = "approved"
	OAuthSignInDenied       = "denied"
	OAuthSignInCodeMismatch = "code_mismatch" // recorded as a deny
)

var (
	errOAuthElicitNotAllowed = errors.New("this connector session may not answer sign-ins")
	errOAuthElicitRateLimit  = errors.New("too many answers from this connector; try again shortly")
	errOAuthElicitGone       = errors.New("that sign-in is no longer pending")
)

// oauthConsentAnswerByGrant applies the person's elicited answer to request
// id. grantID is the grant the OAuth door bound the session to; decision is
// "approve" or "deny"; userCode is what he typed (approve only).
func (s *Server) oauthConsentAnswerByGrant(grantID, id, decision, userCode string) (string, error) {
	g, ok := s.oauthElicitationApprover(grantID)
	if !ok {
		return "", errOAuthElicitNotAllowed
	}
	if decision != oauthConsentDecisionApprove && decision != oauthConsentDecisionDeny {
		return "", errors.New(`decision must be "approve" or "deny"`)
	}
	st := s.asState()
	if !st.consentLimiter().allow("grant:" + g.GrantID) {
		return "", errOAuthElicitRateLimit
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	// Re-check under the lock: a revoke between the check above and here must
	// not let the grant change the request.
	g, ok = s.oauthElicitationApprover(grantID)
	if !ok {
		return "", errOAuthElicitNotAllowed
	}
	req, derr := s.oauthPendingLocked(st, id)
	if derr != nil {
		return "", errOAuthElicitGone
	}
	approver := "grant:" + g.GrantID
	if decision == oauthConsentDecisionDeny {
		s.oauthDenyLocked(st, req, approver)
		return OAuthSignInDenied, nil
	}
	if !oauthUserCodeMatches(req.userCode, userCode) {
		s.oauthDenyLocked(st, req, approver) // F3
		return OAuthSignInCodeMismatch, nil
	}
	if _, derr := s.oauthApproveLocked(st, req, OAuthApprovedViaConnectorElicitation, g.Consent.ApproverDevice, g.GrantID, approver); derr != nil {
		slog.Warn("oauth: elicited approval failed", "request_id", req.id, "error", derr.msg)
		return "", errors.New(strings.TrimSpace("approval failed: " + derr.kind))
	}
	return OAuthSignInApproved, nil
}
