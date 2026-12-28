// stage_front_approvals.go — the room says what became of a permission request
// Cog's turn made and did not get.
//
// ACP has one answer for "nobody was there" and "no": the agent is told
// cancelled or deny, and Hermes reports every edit it may not make as "Edit
// approval denied by ACP client". So Cog, and whoever reads its reply, took an
// unanswered request for a refusal and stopped. The kernel knows which it was
// (MSEventPermissionResolved), so the front turner writes one sys line as it
// happens, and the next turn's catch-up carries it to Cog. A request still
// open when the turn ends is one the agent gave up on, and gets its line then.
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
	stageFrontApprovalWithdrawn  = stageFrontApprovalMark + "a request from this turn was cancelled before it was allowed, so it did not run."
	stageFrontApprovalUnholdable = stageFrontApprovalMark + "a request from this turn could not be put to the owner, so it did not run. Nobody declined it."
)

// stageFrontApprovalNote tells a session, once, that "denied" from a tool is
// not always the owner's no. The line above reaches Cog only in its next turn's
// catch-up, and by then this turn's reply has told people the owner refused.
const stageFrontApprovalNote = "[approvals] When a tool says that a request was denied, the owner may have declined it, " +
	"or nobody may have answered in time: the tool says the same for both, and you can't tell which in the same turn. " +
	"Either way it did not run, so in that turn don't ask for it again and don't get the same thing done another way. " +
	"But don't call it the owner's no. Say that it was not approved, and go on with whatever doesn't need it. " +
	"Your next turn normally shows which it was, in a [Stage] line that starts \"" + stageFrontApprovalMark + "\". " +
	"If no line is there, you don't know which it was.\n\n"

// stageFrontApprovals follows one turn's permission requests.
type stageFrontApprovals struct {
	open map[string]stageFrontRequest // by request id
}

// stageFrontRequest is a request that has not ended.
type stageFrontRequest struct {
	held    bool            // the owner can be asked: it has a hold to answer
	rejects map[string]bool // the option ids that say no
}

// observe returns the line to write for ev, or "". The end of a request that
// an earlier turn made is not this turn's to tell.
func (a *stageFrontApprovals) observe(ev ManagedSessionEvent) string {
	switch ev.Kind {
	case MSEventPermissionRequest:
		var d struct {
			RequestID string `json:"request_id"`
			HoldID    string `json:"hold_id"`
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
		r := stageFrontRequest{held: d.HoldID != "", rejects: map[string]bool{}}
		for _, o := range d.Params.Options {
			if o.Kind == acp.PermissionOptionKindRejectOnce || o.Kind == acp.PermissionOptionKindRejectAlways {
				r.rejects[o.OptionID] = true
			}
		}
		if a.open == nil {
			a.open = map[string]stageFrontRequest{}
		}
		a.open[d.RequestID] = r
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
		r, ours := a.open[d.RequestID]
		if !ours {
			return ""
		}
		delete(a.open, d.RequestID)
		if d.Outcome == "selected" {
			if r.rejects[d.OptionID] {
				return stageFrontApprovalDeclined
			}
			return ""
		}
		switch d.By {
		case "timeout":
			return r.unanswered()
		case "unholdable":
			return stageFrontApprovalUnholdable
		}
		return stageFrontApprovalWithdrawn // by a client, or with its turn or session
	}
	return ""
}

// turnEnded returns the lines for the requests still open when the turn ends:
// the agent has its own time limit, and when that is the shorter one it gives
// up and says nothing to the kernel.
func (a *stageFrontApprovals) turnEnded() (lines []string) {
	for _, r := range a.open {
		lines = append(lines, r.unanswered())
	}
	a.open = nil
	return lines
}

// unanswered is the line for a request nobody answered. One with no hold
// (approval.native is off) could not have been allowed, then or later.
func (r stageFrontRequest) unanswered() string {
	if !r.held {
		return stageFrontApprovalUnholdable
	}
	return stageFrontApprovalTimedOut
}

// stageFrontIsApprovalLine reports whether a room line is one of the above.
func stageFrontIsApprovalLine(h StageFrontLine) bool {
	return h.Kind == "sys" && strings.HasPrefix(h.Text, stageFrontApprovalMark)
}
