// mcp_stage_rooms.go — native list_rooms on the scoped "stage" tool set.
//
// The Python connector served list_rooms (mcp_connector.py:2067 →
// _rooms_payload :1034, per docs/rfc-drafts/stage-connector-gap-list-
// 2026-12-12.md T1 #1); seats lost it at the Dec 14 cutover. Its FastMCP
// tools/list entry and result were not captured into testdata, so the
// arguments and result here are the kernel's own, in the same style as its
// twins: a str result (stageTextResult) holding Python json.dumps text
// (pyJSON), FastMCP-lax argument handling (pyLaxBool, pyLaxInt).
//
// Visibility is attach_room's, not a looser rule: a room is listed only when
// stageRoomVisible admits it for the caller (not a private room it was not
// handed, not a guest, not a room with no access record, not a caller the
// door did not attribute) and its kernel room exists. Archived rooms are
// left out, as Python's list_rooms left them out. include_archived adds an
// archived room only for a caller that already holds a live binding the
// kernel minted for its own seat on it (the caller stage_sync already tells
// "archived"), and only when the room passes the same check with the
// archived flag set aside: the binding is required in addition to
// visibility, never instead of it. A caller with no binding learns of no
// archived room, and none is ever a private, unrecorded or guest-hidden one.
//
// Pages. offset skips that many rooms of the sorted list. The order is newest
// activity first, ties by id, so it is the same on every call until a room's
// activity changes: a room that gets a line between two pages moves to the
// front, and the room before it on the page boundary is listed again. No other
// room is skipped by that. A room that leaves the list between two pages
// (archived, or no longer visible to the caller) moves every later room up one
// place, so the next page silently skips one; total is the caller's sign of
// it: when total changes between pages, start again from offset 0. (One room
// leaving and another joining between two pages leaves total as it was.)
//
// It is a read: no binding is minted, slid or digested, no line or ledger
// event is written.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stageListRoomsMax is list_rooms' cap on limit (pyLaxInt clamps to 1..50),
// and its default.
const stageListRoomsMax = 50

const stageListRoomsDescription = "List the stage rooms this connector may attach to, newest activity first. Read-only: it binds nothing\n" +
	"    and changes nothing. Shows exactly the rooms attach_room would accept for this caller (a private room appears\n" +
	"    only for the connector it was handed to). Archived rooms are left out. `include_archived` (default false)\n" +
	"    adds an archived room only when this connector already holds a live binding the kernel minted for it on that\n" +
	"    room (stage_sync on it answers archived) and the same rule admits the room; it cannot be attached until\n" +
	"    unarchived. `limit` (default 50) is capped at 50; `offset` (default 0) skips that many\n" +
	"    rooms: while `more` is true, call again with offset + count for the next page. A room that gets a line between\n" +
	"    two calls moves to the front, so a later page can repeat a room, and the one that moved is at offset 0.\n" +
	"    A room that leaves the list between two calls makes a later page skip one: when `total` changes between pages,\n" +
	"    start again from offset 0.\n" +
	"    Output JSON: {count, total, truncated, offset, more, rooms: [{id, title, archived, bound, last_activity_ts}, ...]}.\n" +
	"    `id` is what attach_room(room=...) takes; `bound` is true when this connector already holds a live binding\n" +
	"    the kernel minted for it on the room. The binding may be another chat's on the same sign-in and its id is not\n" +
	"    given here, so without an id of your own, attach_room: a second binding is fine. `last_activity_ts` is the newest\n" +
	"    line's time in Unix seconds, null when the room has none. `total` counts every room listed before `limit`\n" +
	"    and `offset`; `truncated` is true when this page is not all of them."

// StageRoomListing is one room list_rooms reports.
type StageRoomListing struct {
	StageRoomRef
	Archived bool
	// Bound: the caller holds a live KB- binding on the room.
	Bound bool
	// LastTS is the newest line's ts; HasLastTS is false when none has one.
	LastTS    int64
	HasLastTS bool
}

// StageRoomLister is the optional half of a StageBindingResolver that lists
// rooms for list_rooms (stageMappedBindings).
type StageRoomLister interface {
	ListStageRooms(ctx context.Context, includeArchived bool) []StageRoomListing
}

var _ StageRoomLister = (*stageMappedBindings)(nil)

// ListStageRooms implements StageRoomLister. It walks the same rooms as
// StageRooms and applies the same check, stageRoomVisible. An archived room
// is listed only with include_archived, only when the caller holds a live
// binding minted for its own seat on it (LiveMintedRooms), and only when it
// would be visible unarchived; every other part of the rule (private
// hand-over, guest, unattributed, no record) holds.
func (r *stageMappedBindings) ListStageRooms(ctx context.Context, includeArchived bool) []StageRoomListing {
	if r == nil || r.rooms == nil || !r.roomMap.Written() {
		return nil
	}
	var bound map[string]bool
	if tbl := r.table(); tbl != nil {
		bound = tbl.LiveMintedRooms(stageBindingCaller(ctx))
	}
	var out []StageRoomListing
	for _, py := range r.roomMap.PythonRoomIDs() {
		k, ok := r.roomMap.Lookup(py)
		if !ok {
			continue
		}
		acc, known := r.roomMap.Access(py)
		if !known {
			continue // no record: hidden (fail closed), as stageRoomVisible says
		}
		archived := acc.Archived
		if archived && (!includeArchived || !bound[py]) {
			continue // archived: only for a caller already bound to it
		}
		check := acc
		check.Archived = false
		if !stageRoomVisible(ctx, py, check, known) {
			continue
		}
		spec, ok := r.rooms.Spec(k)
		if !ok {
			continue
		}
		l := StageRoomListing{
			StageRoomRef: StageRoomRef{PythonID: py, KernelID: k, Title: spec.Name},
			Archived:     archived,
			Bound:        bound[py],
		}
		l.LastTS, l.HasLastTS = r.rooms.LastLineTS(k)
		out = append(out, l)
	}
	return out
}

// registerStageRoomTools adds list_rooms. Called from registerStageTools.
func (m *MCPServer) registerStageRoomTools() {
	addScopedRawTool(m, &mcp.Tool{
		Name:        "list_rooms",
		Title:       "List stage rooms",
		Description: stageListRoomsDescription,
		Annotations: &mcp.ToolAnnotations{Title: "List stage rooms", ReadOnlyHint: true, DestructiveHint: stageBool(false)},
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "list_roomsArguments",
			Properties: map[string]*jsonschema.Schema{
				"include_archived": {Type: "boolean", Title: "Include Archived", Default: json.RawMessage("false")},
				"limit":            {Type: "integer", Title: "Limit", Default: json.RawMessage(fmt.Sprint(stageListRoomsMax))},
				"offset":           {Type: "integer", Title: "Offset", Default: json.RawMessage("0")},
			},
		},
		OutputSchema: stageTextOutputSchema("list_rooms"),
	}, stageRawText(stageListRoomsArgs, m.stageListRoomsText))
}

type stageListRoomsIn struct {
	IncludeArchived bool
	Limit, Offset   int
}

// stageListRoomsArgs is FastMCP's handling of list_rooms(include_archived:
// bool = False, limit: int = 50, offset: int = 0), then `max(1, min(int(limit
// or 50), 50))`, the way stage_sync reads its limit, and offset as list_files
// reads it (stageLaxOffset).
func stageListRoomsArgs(raw json.RawMessage) (stageListRoomsIn, error) {
	in := stageListRoomsIn{Limit: stageListRoomsMax}
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	if v, ok := args["include_archived"]; ok {
		if in.IncludeArchived, err = pyLaxBool(v); err != nil {
			return in, fmt.Errorf("include_archived: %v", err)
		}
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
	in.Limit = max(1, min(in.Limit, stageListRoomsMax))
	if o, ok := args["offset"]; ok {
		if in.Offset, err = stageLaxOffset(o); err != nil {
			return in, fmt.Errorf("offset: %v", err)
		}
	}
	return in, nil
}

// stageListRoomsText is list_rooms' body.
func (m *MCPServer) stageListRoomsText(ctx context.Context, in stageListRoomsIn) string {
	w := m.stageReady()
	if w == nil {
		return stageErr(stageNotReady, true)
	}
	lister, ok := w.b.Bindings.(StageRoomLister)
	if !ok {
		return stageErr(stageNotReady, true)
	}
	rooms := lister.ListStageRooms(ctx, in.IncludeArchived)
	// Newest activity first; a room with no line last; ties by id.
	sort.SliceStable(rooms, func(i, j int) bool {
		a, b := rooms[i], rooms[j]
		if a.HasLastTS != b.HasLastTS {
			return a.HasLastTS
		}
		if a.HasLastTS && a.LastTS != b.LastTS {
			return a.LastTS > b.LastTS
		}
		return a.PythonID < b.PythonID
	})
	total := len(rooms)
	start := min(in.Offset, total)
	end := min(start+in.Limit, total)
	rooms = rooms[start:end]
	list := make([]pyObj, 0, len(rooms))
	for _, r := range rooms {
		var last any
		if r.HasLastTS {
			last = r.LastTS
		}
		list = append(list, pyObj{
			{"id", r.PythonID}, {"title", stageRoomTitle(r.StageRoomRef)}, {"archived", r.Archived},
			{"bound", r.Bound}, {"last_activity_ts", last},
		})
	}
	out := pyObj{{"count", len(list)}, {"total", total}, {"truncated", total > len(list)},
		{"offset", start}, {"more", end < total}, {"rooms", list}}
	if receipt, ok := stageIRCPairingReceipt(ctx); ok {
		out = append(out, pyKV{"irc_pairing_receipt", receipt})
	}
	return pyJSON(out)
}
