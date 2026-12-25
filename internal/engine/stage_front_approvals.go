// stage_front_approvals.go — the room says what became of a permission request
// Cog's turn made and did not get.
//
// ACP has one answer for "nobody was there" and "no": the agent is told
// cancelled or deny, and Hermes reports every edit it may not make as "Edit
// approval denied by ACP client". So Cog, and whoever reads its reply, took an
// unanswered request for a refusal and stopped. The kernel knows which it was
// (MSEventPermissionResolved), so the front turner writes one sys line as it
// happens, and the next turn's catch-up carries it to Cog.
//
// The line says that a request ended and how. It never says what was asked, or
// the hold's id: a room has readers list_pending shows no approval to
// (mcp_stage_pending.go). Nothing here answers a request.
package engine

import (
	"encoding/json"
	"strings"

	acp "github.com/coder/acp-go-sdk"
)

// stageFrontApprovalMark begins each of these lines. The warning sign keeps
// them in stage_sync's kinds="final" (stageSysKeep).
const stageFrontApprovalMark = "\u26a0 approval: "

const (
	stageFrontApprovalTimedOut = stageFrontApprovalMark + "a request from this turn got no answer in time, so it did not run. " +
		"Nobody declined it. It can be asked again when the owner is there to answer."
	stageFrontApprovalDeclined   = stageFrontApprovalMark + "the owner declined a request from this turn, so it did not run."
	stageFrontApprovalWithdrawn  = stageFrontApprovalMark + "a request from this turn was cancelled before the owner answered it, so it did not run."
	stageFrontApprovalUnholdable = stageFrontApprovalMark + "a request from this turn could not be put to the owner, so it did not run. Nobody declined it."
)

// stageFrontApprovals follows one turn's permission requests.
type stageFrontApprovals struct {
	rejects map[string]map[string]bool // request id -> the option ids that say no
}

// observe returns the line to write for ev, or "". A request that ended with
// its turn or its session has none: the turn's own outcome says that.
func (a *stageFrontApprovals) observe(ev ManagedSessionEvent) string {
	switch ev.Kind {
	case MSEventPermissionRequest:
		var d struct {
			RequestID string `json:"request_id"`
			Params    struct {
				Options []struct {
					OptionID string                   `json:"optionId"`
					Kind     acp.PermissionOptionKind `json:"kind"`
				} `json:"options"`
			} `json:"params"`
		}
		if json.Unmarshal(ev.Data, &d) != nil {
			return ""
		}
		no := map[string]bool{}
		for _, o := range d.Params.Options {
			if o.Kind == acp.PermissionOptionKindRejectOnce || o.Kind == acp.PermissionOptionKindRejectAlways {
				no[o.OptionID] = true
			}
		}
		if a.rejects == nil {
			a.rejects = map[string]map[string]bool{}
		}
		a.rejects[d.RequestID] = no
	case MSEventPermissionResolved:
		var d struct {
			RequestID string `json:"request_id"`
			Outcome   string `json:"outcome"`
			OptionID  string `json:"option_id"`
			By        string `json:"by"`
		}
		if json.Unmarshal(ev.Data, &d) != nil {
			return ""
		}
		if d.Outcome == "selected" {
			if a.rejects[d.RequestID][d.OptionID] {
				return stageFrontApprovalDeclined
			}
			return ""
		}
		switch d.By {
		case "timeout":
			return stageFrontApprovalTimedOut
		case "client":
			return stageFrontApprovalWithdrawn
		case "unholdable":
			return stageFrontApprovalUnholdable
		}
	}
	return ""
}

// stageFrontIsApprovalLine reports whether a room line is one of the above.
func stageFrontIsApprovalLine(h StageFrontLine) bool {
	return h.Kind == "sys" && strings.HasPrefix(h.Text, stageFrontApprovalMark)
}
