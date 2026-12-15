// mcp_stage_pending.go — native list_pending (the inbox) on the scoped
// "stage" tool set.
//
// Each item is something waiting on the caller's principal in a room the
// caller can see. Today the kernel tracks one such thing: a typed approval
// (internal/approval), a managed session's ACP session/request_permission
// parked in the kernel's approval.Broker (approval.native) and answerable only
// by the owner's typed approval.Response on the owner's paired device. The
// Python connector's other source (waiting_on_you.in_scope, gap list row 22)
// has no kernel store, so nothing else is listed (RFC question 5 is open).
//
// Lists, and that is all. The owner's ruling (2026-12-14): approval is a type,
// not prose. There is no answer, approve, deny, claim or option argument, and
// nothing here reaches Broker.Answer, Expire or Cancel: an item carries a link
// to the owner's approvals page (stage.myrgic.com/approvals/<id>,
// serve_approval_public.go), the one place an approval is answered.
//
// Who sees an approval. Only the stage-web seat acting for the broker's
// owner, by the door's own typed record, never by any text. The inbox is for
// the human UI (myrgic/stage-web), and an approval is answered only on the
// owner's approvals page, so no model seat is shown one at all. The caller must
// be the OAuth seat stageOAuthStageWebClient, registered in stageOAuthSeats,
// whose grant's actor (stageOAuthAttribution records it as the origin's
// principal) is the owner person, and which the door marked as
// owner-attributed (Who empty, not Legacy, not a guest). Dot, Duet and Codex
// act for the owner too, but they are model seats and see no approval. The
// legacy claude-web attribution (the key door and the claude.ai client)
// carries Who "claude-web", the kernel's mark of a non-owner principal whose
// lines are relayed text, so it sees none either; nor does a guest, an
// unattributed caller, or a client the door did not register. A caller that
// may not see approvals is answered exactly as a caller with nothing pending.
//
// Which room. Only rooms list_rooms lists for the caller (ListStageRooms with
// include_archived false: the same stageRoomVisible rule as attach_room, the
// kernel room must exist, archived rooms are left out). An approval belongs to
// a room when the kernel's front turner opened that room's front session
// (KernelStageFrontTurner.FrontSession) and the hold is one that session
// parked (its pending permission's HoldID) with the same ACP session id. A
// session's declared room or owner label is never read for this, and a hold no
// room's front session parked (a managed session started over HTTP) is not
// listed here: it stays on the owner's approvals page.
//
// What an item says. Only typed fields: the hold id, the room's id, the
// hold's created and expiry times, and its title (the ACP tool call's title,
// cleaned, bounded and with URLs cut to their host and long token-like runs
// elided). Never the held request body, its content hash, the options, the
// ACP session id or any credential.
//
// It is a read: no binding is minted, slid or digested, no line or ledger
// event is written, and a hold found past its expiry is left for the broker to
// expire (approval.Broker.Held), not expired here.
//
// This file does not import the approval package (no MCP file does,
// TestApprovalNative_NoModelCallableApprovalPath). Its production source,
// stageKernelPending, is in stage_pending_source.go.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stageListPendingMax is list_pending's cap on limit, and its default: the
// same as list_rooms.
const stageListPendingMax = stageListRoomsMax

// stagePendingKindApproval is the kind of a typed approval item.
const stagePendingKindApproval = "approval"

// stagePendingTitleMax bounds an item's title, in runes.
const stagePendingTitleMax = 120

const stageListPendingDescription = "List what is waiting on you in the stage rooms this connector may attach to, newest first.\n" +
	"    Read-only: it lists and changes nothing, and it cannot answer anything. Today every item is a typed\n" +
	"    approval (kind \"approval\"): an agent's permission request the kernel holds for the owner. It is listed\n" +
	"    only to the owner's Stage Web seat, and only in rooms list_rooms shows it; every other connector,\n" +
	"    model seats included, is answered with an empty list. An approval is answered only by the owner on the\n" +
	"    approvals page (`approval_url`, on the owner's paired screen), never by a tool call or a message.\n" +
	"    `limit` (default 50) is capped at 50.\n" +
	"    Output JSON: {count, total, truncated, items: [{id, kind, room, title, created_ts, expires_ts,\n" +
	"    approval_id, approval_url}, ...]}. `room` is what attach_room(room=...) takes; times are Unix seconds;\n" +
	"    `approval_url` is null when the kernel has no public address. `total` counts every item before `limit`."

// StagePendingApproval is one answerable typed approval as list_pending may
// show it: only the hold's typed fields, never its request body, content
// hash, options or ACP session (stage_pending_source.go builds it).
type StagePendingApproval struct {
	ID        string // the hold id, "ap-" and six hex digits
	Title     string // the ACP tool call's title, raw (stagePendingTitle cleans it)
	CreatedAt time.Time
	ExpiresAt time.Time
}

// StagePendingSource is what list_pending reads (StageBackend.Pending). Every
// method is a read. The production source (stageKernelPending,
// stage_pending_source.go) is the only code on this path that touches the
// approval package: MCP files do not import it.
type StagePendingSource interface {
	// ApprovalOwnerID is the person whose answer releases a hold, or false
	// when typed approvals are off or the broker has no person owner.
	ApprovalOwnerID() (string, bool)
	// RoomApprovals is the answerable holds parked by kernelRoom's front
	// session.
	RoomApprovals(kernelRoom string) []StagePendingApproval
	// ApprovalURL is the owner's approvals page for one hold, or "" when the
	// kernel has no public address.
	ApprovalURL(id string) string
}

// stageCallerIsApprovalOwner reports whether the caller is the stage-web seat
// and the door attributed it to owner (see the file header). Every other
// caller, a model seat acting for the owner included, is false. Only the
// door's own record is read.
func stageCallerIsApprovalOwner(ctx context.Context, ownerID string) bool {
	if ownerID == "" {
		return false
	}
	a, ok := stageAttributionFromContext(ctx)
	if !ok || a.Guest != "" || a.Legacy || a.Who != "" {
		return false
	}
	if a.ClientID != stageOAuthStageWebClient {
		return false
	}
	if _, registered := stageOAuthSeats[a.ClientID]; !registered {
		return false
	}
	principal, _ := a.Origin["principal"].(string)
	return principal == ownerID
}

// registerStagePendingTools adds list_pending. Called from registerStageTools.
func (m *MCPServer) registerStagePendingTools() {
	addScopedRawTool(m, &mcp.Tool{
		Name:        "list_pending",
		Title:       "List pending items",
		Description: stageListPendingDescription,
		Annotations: &mcp.ToolAnnotations{Title: "List pending items", ReadOnlyHint: true, DestructiveHint: stageBool(false)},
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "list_pendingArguments",
			Properties: map[string]*jsonschema.Schema{
				"limit": {Type: "integer", Title: "Limit", Default: json.RawMessage(fmt.Sprint(stageListPendingMax))},
			},
		},
		OutputSchema: stageTextOutputSchema("list_pending"),
	}, stageRawText(stageListPendingArgs, m.stageListPendingText))
}

type stageListPendingIn struct {
	Limit int
}

// stageListPendingArgs reads limit as list_rooms does (stageListRoomsArgs):
// FastMCP-lax, default 50, clamped to 1..50. Any other argument is ignored,
// as FastMCP ignores it; none of them does anything.
func stageListPendingArgs(raw json.RawMessage) (stageListPendingIn, error) {
	in := stageListPendingIn{Limit: stageListPendingMax}
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	if l, ok := args["limit"]; ok {
		n, err := pyLaxInt(l)
		if err != nil {
			return in, fmt.Errorf("limit: %v", err)
		}
		if !stagePyIntIsZero(l) {
			in.Limit = n
		}
	}
	in.Limit = max(1, min(in.Limit, stageListPendingMax))
	return in, nil
}

// stagePendingItem is one listed item.
type stagePendingItem struct {
	room string // Python room id
	hold StagePendingApproval
}

// stageListPendingText is list_pending's body.
func (m *MCPServer) stageListPendingText(ctx context.Context, in stageListPendingIn) string {
	w := m.stageReady()
	if w == nil {
		return stageErr(stageNotReady, true)
	}
	lister, ok := w.b.Bindings.(StageRoomLister)
	if !ok {
		return stageErr(stageNotReady, true)
	}
	var items []stagePendingItem
	if src := w.b.Pending; src != nil {
		if owner, on := src.ApprovalOwnerID(); on && stageCallerIsApprovalOwner(ctx, owner) {
			seen := map[string]bool{}
			for _, r := range lister.ListStageRooms(ctx, false) {
				for _, h := range src.RoomApprovals(r.KernelID) {
					if seen[h.ID] {
						continue
					}
					seen[h.ID] = true
					items = append(items, stagePendingItem{room: r.PythonID, hold: h})
				}
			}
		}
	}
	// Newest first; ties by id.
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i].hold, items[j].hold
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.After(b.CreatedAt)
		}
		return a.ID < b.ID
	})
	total := len(items)
	if len(items) > in.Limit {
		items = items[:in.Limit]
	}
	list := make([]pyObj, 0, len(items))
	for _, it := range items {
		var link any
		if u := w.b.Pending.ApprovalURL(it.hold.ID); u != "" {
			link = u
		}
		list = append(list, pyObj{
			{"id", stagePendingKindApproval + ":" + it.hold.ID}, {"kind", stagePendingKindApproval},
			{"room", it.room}, {"title", stagePendingTitle(it.hold.Title)},
			{"created_ts", it.hold.CreatedAt.Unix()}, {"expires_ts", it.hold.ExpiresAt.Unix()},
			{"approval_id", it.hold.ID}, {"approval_url", link},
		})
	}
	return pyJSON(pyObj{{"count", len(list)}, {"total", total}, {"truncated", total > len(list)}, {"items", list}})
}

var (
	// stagePendingURLRe is a URL in a title: kept only to its scheme and host,
	// so a path, query or fragment (a sign-in code, a token) is not shown.
	stagePendingURLRe = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)([^/\s?#]*)[^\s]*`)
	// stagePendingTokenRe is a long unbroken run that reads as a key or token.
	stagePendingTokenRe = regexp.MustCompile(`[A-Za-z0-9_\-+/=.~]{32,}`)
)

// stagePendingTitle is a hold's title as list_pending shows it: whitespace
// folded to single spaces, control and quote characters dropped (oauthCleanText), URLs cut
// to scheme and host, long token-like runs elided, at most
// stagePendingTitleMax runes; "permission request" when nothing is left.
func stagePendingTitle(raw string) string {
	spaced := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return ' '
		}
		return r
	}, raw)
	t := oauthCleanText(spaced, 4*stagePendingTitleMax)
	t = stagePendingURLRe.ReplaceAllStringFunc(t, func(u string) string {
		m := stagePendingURLRe.FindStringSubmatch(u)
		host := m[2]
		if i := strings.LastIndexByte(host, '@'); i >= 0 {
			host = host[i+1:] // never a userinfo
		}
		if host == "" || len(m[0]) == len(m[1])+len(m[2]) && !strings.Contains(m[2], "@") {
			return m[1] + host
		}
		return m[1] + host + "/…"
	})
	t = stagePendingTokenRe.ReplaceAllString(t, "…")
	if rs := []rune(t); len(rs) > stagePendingTitleMax {
		t = string(rs[:stagePendingTitleMax-1]) + "…"
	}
	if strings.TrimSpace(t) == "" {
		return "permission request"
	}
	return t
}
