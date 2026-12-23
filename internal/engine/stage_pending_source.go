// stage_pending_source.go — list_pending's production source
// (StagePendingSource, mcp_stage_pending.go): read-only views of the kernel's
// approval broker, its front turner's record of each room's front session,
// and the managed sessions' parked permission requests.
//
// It lives outside the mcp_ files on purpose: no MCP file imports the
// approval package (TestApprovalNative_NoModelCallableApprovalPath), and
// nothing here builds an approval.Response or calls Answer, Expire or Cancel.
// A hold is read with approval.Broker.Held, which changes nothing.
package engine

import (
	"encoding/json"
	"slices"
	"strings"

	acp "github.com/coder/acp-go-sdk"

	"github.com/myrgic/cogos/internal/approval"
)

// stageKernelPending is the production StagePendingSource.
type stageKernelPending struct {
	broker *approval.Broker // nil: approval.native off
	// frontSession is the kernel's record of a room's front session
	// (KernelStageFrontTurner.FrontSession); nil: no turner.
	frontSession func(kernelRoom string) (string, bool)
	// sessionHolds is the hold ids a managed session parked
	// (HermesACPDriver.heldApprovalIDs); nil: no driver.
	sessionHolds func(sessionID string) []approval.HoldID
	// pageBase is the approvals page's origin ("https://stage.myrgic.com"),
	// or "" for none (stageApprovalPageBase).
	pageBase string
	// sessionProfile is a managed session's profile, for a card's "who asks";
	// nil: unknown.
	sessionProfile func(sessionID string) string
	// projectTo is approval.projection_clients as honoured
	// (approvalProjectionClients); empty: no model seat sees an approval.
	projectTo []string
}

var _ StagePendingSource = (*stageKernelPending)(nil)

// ApprovalOwnerID is the broker owner's person id, by the broker's typed
// Principal: false when typed approvals are off or the owner is not a person.
func (p *stageKernelPending) ApprovalOwnerID() (string, bool) {
	if p == nil || p.broker == nil {
		return "", false
	}
	o := p.broker.Owner()
	if o.Kind != approval.PrincipalPerson || o.ID == "" {
		return "", false
	}
	return o.ID, true
}

// RoomApprovals is the answerable holds kernelRoom's front session parked:
// the front the turner recorded for the room, each hold id that session
// recorded when it parked a permission request, read with Broker.Held (still
// held, not past expiry, nothing changed) and kept only when the hold's own
// ACP session id is that session's.
func (p *stageKernelPending) RoomApprovals(kernelRoom string) []StagePendingApproval {
	if p == nil || p.broker == nil || p.frontSession == nil || p.sessionHolds == nil {
		return nil
	}
	sid, ok := p.frontSession(kernelRoom)
	if !ok || sid == "" {
		return nil
	}
	asker := ""
	if p.sessionProfile != nil {
		asker = p.sessionProfile(sid)
	}
	var out []StagePendingApproval
	for _, id := range p.sessionHolds(sid) {
		h, ok := p.broker.Held(id)
		if !ok || h.SessionID != sid || !approvalHoldIDRe.MatchString(string(h.ID)) {
			continue
		}
		out = append(out, StagePendingApproval{ID: string(h.ID), Title: h.Title, CreatedAt: h.CreatedAt, ExpiresAt: h.ExpiresAt,
			Asker: asker, Kind: approvalToolKind(h.Request), OneShot: approvalOneShot(h)})
	}
	return out
}

// ProjectsTo reports whether clientID is, exactly, on the owner's list.
func (p *stageKernelPending) ProjectsTo(clientID string) bool {
	return p != nil && clientID != "" && slices.Contains(p.projectTo, clientID)
}

// approvalToolKind is the held request's ACP tool kind, or "".
func approvalToolKind(req json.RawMessage) string {
	var p struct {
		ToolCall struct {
			Kind string `json:"kind"`
		} `json:"toolCall"`
	}
	if json.Unmarshal(req, &p) != nil {
		return ""
	}
	return p.ToolCall.Kind
}

// approvalOneShot reports whether a hold offers an allow-once choice: an
// answer that covers this request and nothing after it.
func approvalOneShot(h approval.Hold) bool {
	return slices.ContainsFunc(h.Options, func(o acp.PermissionOption) bool { return o.Kind == acp.PermissionOptionKindAllowOnce })
}

// ApprovalURL is <pageBase>/approvals/<id> (serve_approval_public.go), only
// for a hold id and a public base.
func (p *stageKernelPending) ApprovalURL(id string) string {
	if p == nil || p.pageBase == "" || !approvalHoldIDRe.MatchString(id) {
		return ""
	}
	return p.pageBase + approvalPublicPrefix + id
}

// stageApprovalPageBase is the approvals page's origin from the kernel's
// OAuth issuer (oauth.issuer, else https://<stage_ui.public_host>): the public
// listener that serves /approvals. The loopback fallback issuer
// (http://127.0.0.1:<port>) serves /v1/approvals, not /approvals, so it gives
// no link; neither does anything that is not a bare https origin.
func stageApprovalPageBase(issuer string) string {
	issuer = strings.TrimRight(strings.TrimSpace(issuer), "/")
	rest, ok := strings.CutPrefix(issuer, "https://")
	if !ok || rest == "" || strings.ContainsAny(rest, "/?#@ \t\r\n\\") {
		return ""
	}
	return issuer
}

// heldApprovalIDs is the broker hold ids of a managed session's parked
// permission requests, as the kernel recorded them when it parked each one
// (parkPermission). A read.
func (d *HermesACPDriver) heldApprovalIDs(sessionID string) []approval.HoldID {
	if d == nil {
		return nil
	}
	s := d.Get(sessionID)
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []approval.HoldID
	for _, pp := range s.perms {
		if pp != nil && pp.HoldID != "" {
			out = append(out, approval.HoldID(pp.HoldID))
		}
	}
	return out
}

// sessionProfile is a managed session's profile, or "". A read.
func (d *HermesACPDriver) sessionProfile(sessionID string) string {
	if d == nil {
		return ""
	}
	if s := d.Get(sessionID); s != nil {
		return s.profile
	}
	return ""
}

// newStageKernelPending wires list_pending to the server's broker, front
// turner and managed sessions.
func (s *Server) newStageKernelPending(turner *KernelStageFrontTurner) *stageKernelPending {
	p := &stageKernelPending{broker: s.ApprovalBroker(), pageBase: stageApprovalPageBase(s.oauthSettings().Issuer)}
	if s.cfg != nil {
		p.projectTo = s.cfg.ApprovalProjectionClients
	}
	if turner != nil {
		p.frontSession = turner.FrontSession
	}
	if s.managedSessions != nil {
		p.sessionHolds = s.managedSessions.heldApprovalIDs
		p.sessionProfile = s.managedSessions.sessionProfile
	}
	return p
}
