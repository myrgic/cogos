// mcp_stage_events.go — native room_events on the scoped "stage" tool set:
// replay a room from its recorded log, then follow it, from any point.
//
// stage_sync's cursor is one number, the room's line revision. A room is the
// union of per-node append-only logs (internal/providers/room), and one
// number cannot say how far a caller has read in each of them. room_events'
// cursor is a position per log. The caller keeps it: it is tied to the room,
// not to a binding or a process, so it is good after a re-attach or a
// restart.
//
// Cursor. "e1." and the base64url JSON of {r: a tag of the kernel room, h:
// {log: seq}}. It moves only past entries that were returned, and pageAfter
// (room_board.go) returns each log as one contiguous run, so no entry is
// passed over and none comes twice, whatever limit cuts and however logs
// interleave. A cursor that does not parse, names another room or is ahead
// of the room's logs is refused, never answered with an empty page.
//
// Visibility is stage_sync's, exactly: the binding must resolve for the
// caller, with the same refusal texts byte for byte, and it is resolved again
// after every wait, so a room archived or a binding expired meanwhile answers
// its refusal and no content. Within a visible room:
//   - line: stage_sync (kinds=all) hides no line, at any revision, and shows
//     a fixed set of keys. The message here is built by the same function
//     (stageInboxItem), so a key it does not show is not shown here.
//   - item.*: read_board shows the live items as they stand now, the first
//     value of each field, and no list field. So an entry carries its item
//     only while that item is live, and of what it wrote only the values
//     read_board shows today; superseded marks that something was left out.
//     A replaced text is therefore not readable here, and an entry of an
//     archived item is withheld. A list field's value (item.append) is never
//     shown.
//   - every other kind: withheld. No stage tool shows those bodies.
//
// A withheld entry is still returned, as its position and withheld:true and
// nothing else: a follower needs to know that the board or the room moved,
// but not what kind of entry it was, who wrote it or when.
//
// An event is named by its position, (log, seq). The entry's own id is left
// out on purpose: it is an unsalted hash of the whole entry, so beside
// content that was left out it would let a caller confirm a guess at it.
//
// A log that lost an entry (a damaged ledger) can be read only up to the
// loss. Every page then says so in `gaps`, rather than look complete.
//
// It is a read, as read_board: it does not slide the binding, and writes no
// line, item or ledger event.
package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/room"
)

const (
	stageEventsLimit    = 50   // default limit
	stageEventsLimitMax = 200  // cap on limit
	stageEventsWaitMaxS = 25.0 // cap on wait_s, under the clients' own call timeouts

	stageEventsNow          = "now"
	stageEventsCursorPrefix = "e1."
	// stageEventsCursorMax bounds a cursor before it is decoded, in bytes. One
	// log takes about 100.
	stageEventsCursorMax = 64 << 10
	stageEventsRoomTag   = 16 // characters of the kernel room id in a cursor

	stageEventsResync = `pass cursor "" to replay the room from the start, or "now" to follow it from here`
)

const stageRoomEventsDescription = "Replay the bound room from its recorded log, then follow it: every recorded event in order, from any point.\n" +
	"    Pass the `cursor` from your last room_events call to get exactly what came after it, no gap and no repeat;\n" +
	"    omit it to start at the room's first event, or pass \"now\" to skip history and get a cursor at the newest\n" +
	"    one. Keep the cursor as is: it is not stage_sync's r<N>, and it stays good after a re-attach or a restart.\n" +
	"    `limit` (default 50) is capped at 200; `more` true means call again at once. `wait_s` (default 0) is capped\n" +
	"    at 25: with nothing new, the call holds until an event lands or the time is up, then returns either way\n" +
	"    with a cursor to pass on. Read-only: it changes nothing (it does not even refresh the binding).\n" +
	"    Output JSON: {room_id, cursor, events: [{log, seq, kind, actor, hlc, message?, item?}, ...], more, gaps?}.\n" +
	"    `log` and `seq` together name an event for good. `actor` signed it; a message's `from` is who spoke. kind\n" +
	"    \"line\" has `message`, as stage_sync shows it ({id, rev, from, text, ts, thread, ...}; an edit is a new event\n" +
	"    with the same message id; a cut text has `cut`, how to read on, and truncated:true). An item.* kind has `item`:\n" +
	"    {id, op, fields?, superseded?, truncated?}, the fields it wrote that the board still shows (null: cleared;\n" +
	"    superseded: some have changed since; truncated: read_board has the item in full). An event that is only\n" +
	"    {log, seq, withheld:true} is one no stage tool shows, such as one about an item that has left the board: if\n" +
	"    you keep a copy of the board, read it again. `gaps` {log: seq} is there only when a log's record is damaged:\n" +
	"    nothing from that seq on can be read."

// registerStageEventsTools adds room_events. Called from registerStageTools.
func (m *MCPServer) registerStageEventsTools() {
	addScopedRawTool(m, &mcp.Tool{
		Name:        "room_events",
		Title:       "Replay and follow a room",
		Description: stageRoomEventsDescription,
		Annotations: &mcp.ToolAnnotations{Title: "Replay and follow a room", ReadOnlyHint: true, DestructiveHint: stageBool(false)},
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "room_eventsArguments",
			Properties: map[string]*jsonschema.Schema{
				"binding_id": {Type: "string", Title: "Binding Id"},
				"cursor":     {Type: "string", Title: "Cursor", Default: json.RawMessage(`""`)},
				"limit":      {Type: "integer", Title: "Limit", Default: json.RawMessage(fmt.Sprint(stageEventsLimit))},
				"wait_s":     {Type: "number", Title: "Wait S", Default: json.RawMessage("0")},
			},
			Required: []string{"binding_id"},
		},
		OutputSchema: stageTextOutputSchema("room_events"),
	}, stageRawText(stageRoomEventsArgs, m.stageRoomEventsText))
}

type stageRoomEventsIn struct {
	BindingID, Cursor string
	Limit             int
	Wait              time.Duration
}

// stageRoomEventsArgs is FastMCP's handling of room_events(binding_id: str,
// cursor: str = "", limit: int = 50, wait_s: float = 0), then limit clamped
// to 1..200 (0 is the default, as `limit or 50`) and wait_s to 0..25 (NaN
// is 0).
func stageRoomEventsArgs(raw json.RawMessage) (stageRoomEventsIn, error) {
	in := stageRoomEventsIn{Limit: stageEventsLimit}
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	if in.BindingID, err = stageStrArg(args, "binding_id", nil); err != nil {
		return in, err
	}
	empty := ""
	if in.Cursor, err = stageStrArg(args, "cursor", &empty); err != nil {
		return in, err
	}
	if l, ok := args["limit"]; ok {
		n, err := stageLaxOffset(l) // not pyLaxInt, which clamps to 50
		if err != nil {
			return in, fmt.Errorf("limit: %v", err)
		}
		if !stagePyIntIsZero(l) {
			in.Limit = max(1, min(n, stageEventsLimitMax))
		}
	}
	if v, ok := args["wait_s"]; ok {
		s, err := pyLaxFloat(v)
		if err != nil {
			return in, fmt.Errorf("wait_s: %v", err)
		}
		if s > 0 { // false for NaN
			in.Wait = time.Duration(math.Min(s, stageEventsWaitMaxS) * float64(time.Second))
		}
	}
	return in, nil
}

// stageEventsCursor is a decoded cursor (see the file header).
type stageEventsCursor struct {
	Room  string            `json:"r"`
	Heads map[string]uint64 `json:"h"`
}

func stageEventsCursorText(roomID string, heads map[string]uint64) string {
	// Two strings and a map of integers always encode, keys sorted.
	b, _ := json.Marshal(stageEventsCursor{Room: clipRunes(roomID, stageEventsRoomTag), Heads: heads})
	return stageEventsCursorPrefix + base64.RawURLEncoding.EncodeToString(b)
}

// stageEventsCursorHeads is the position a cursor names in roomID's logs, or
// the refusal text. "" is the start: an empty position.
func stageEventsCursorHeads(cursor, roomID string) (map[string]uint64, string) {
	const bad = "cursor is not one room_events returned (a stage_sync cursor does not work here); " + stageEventsResync
	if cursor == "" {
		return map[string]uint64{}, ""
	}
	enc, ok := strings.CutPrefix(cursor, stageEventsCursorPrefix)
	if !ok || len(cursor) > stageEventsCursorMax {
		return nil, bad
	}
	b, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return nil, bad
	}
	var c stageEventsCursor
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if dec.Decode(&c) != nil || c.Room == "" || c.Heads == nil {
		return nil, bad
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, bad
	}
	if c.Room != clipRunes(roomID, stageEventsRoomTag) {
		return nil, "cursor is from another room; " + stageEventsResync
	}
	return c.Heads, ""
}

// stageRoomEventsText is room_events' body.
func (m *MCPServer) stageRoomEventsText(ctx context.Context, in stageRoomEventsIn) string {
	w := m.stageReady()
	if w == nil {
		return stageErr(stageNotReady, true)
	}
	cursor := strings.TrimFunc(in.Cursor, pyIsSpace)
	deadline := time.Now().Add(in.Wait)
	for {
		// Resolved on every round: nothing below runs on a binding that was
		// only good before a wait. No touch (see the file header).
		binding, errText := w.b.Bindings.ResolveStageBinding(ctx, in.BindingID)
		if errText != "" {
			return stageErr(errText, false)
		}
		entries, landed, ok := w.b.Rooms.entryLog(binding.RoomID)
		if !ok {
			return stageErr("room "+binding.PythonRoom+" is gone; re-attach", false)
		}
		if cursor == stageEventsNow {
			// Fixed on the first round, so a wait follows from the call itself.
			_, heads, _, _ := pageAfter(entries, nil, 0)
			cursor = stageEventsCursorText(binding.RoomID, heads)
		}
		after, errText := stageEventsCursorHeads(cursor, binding.RoomID)
		if errText != "" {
			return stageErr(errText, false)
		}
		page, heads, gaps, more := pageAfter(entries, after, in.Limit)
		for log, seq := range after {
			if seq > heads[log] {
				return stageErr("cursor is ahead of this room's log; "+stageEventsResync, false)
			}
		}
		left := time.Until(deadline)
		if len(page) > 0 || left <= 0 || ctx.Err() != nil {
			return stageEventsPage(w.b.Rooms, binding, page, after, gaps, more)
		}
		t := time.NewTimer(left)
		select {
		case <-landed:
		case <-t.C:
		case <-ctx.Done():
		}
		t.Stop()
	}
}

// stageEventsPage renders the entries of one page and the cursor after them.
func stageEventsPage(rooms *RoomBoardStore, binding StageBinding, page []*room.Entry, after, gaps map[string]uint64, more bool) string {
	owner := ""
	if spec, ok := rooms.Spec(binding.RoomID); ok {
		owner = spec.Owner
	}
	// Read after the page was, so the board has folded every entry on it.
	var board *room.Board
	if slices.ContainsFunc(page, stageIsItemEntry) {
		var ok bool
		if board, _, ok = rooms.BoardWithRev(binding.RoomID); !ok {
			return stageErr("the room's board cannot be read right now", true)
		}
	}
	next := maps.Clone(after)
	events := make([]pyObj, 0, len(page))
	for _, e := range page {
		next[e.Log] = e.Seq
		shown, ok := stageEventShown(owner, board, stageItemHas, e)
		if !ok {
			shown = pyObj{{"log", e.Log}, {"seq", int64(e.Seq)}, {"withheld", true}}
		}
		events = append(events, shown)
	}
	out := pyObj{{"room_id", binding.PythonRoom}, {"cursor", stageEventsCursorText(binding.RoomID, next)},
		{"events", events}, {"more", more}}
	if len(gaps) > 0 {
		at := pyObj{}
		for _, log := range slices.Sorted(maps.Keys(gaps)) {
			at = append(at, pyKV{log, int64(gaps[log])})
		}
		out = append(out, pyKV{"gaps", at})
	}
	return pyJSON(out)
}

// stageEventShown is an entry as a caller who may see its room sees it, or
// false when it is withheld (see the file header). board is needed for an
// item entry only, and must have been read after the entry was; has is
// stageItemHas or the same answer from an index.
func stageEventShown(owner string, board *room.Board, has func(*room.Item, string) bool, e *room.Entry) (pyObj, bool) {
	var content pyKV
	switch {
	case e.Kind == room.KindLine:
		content = pyKV{"message", stageInboxItem(owner, stageHistLineOf(e.Body))}
	case stageIsItemEntry(e):
		item := stageEventItem(board, has, e)
		if item == nil {
			return nil, false
		}
		content = pyKV{"item", item}
	default:
		return nil, false
	}
	return pyObj{{"log", e.Log}, {"seq", int64(e.Seq)}, {"kind", string(e.Kind)}, {"actor", e.Actor.String()},
		{"hlc", e.HLC}, content}, true
}

// stageItemHas reports whether the entry of that id is part of it.
func stageItemHas(it *room.Item, entryID string) bool { return slices.Contains(it.History, entryID) }

func stageIsItemEntry(e *room.Entry) bool {
	switch e.Kind {
	case room.KindItemCreate, room.KindItemSet, room.KindItemAppend, room.KindItemArchive:
		return true
	}
	return false
}

// stageEventItem is what an item.* entry shows: the live item it is about, as
// read_board names it, and those of its values read_board shows now (see the
// file header). nil when the entry is not part of a live item.
func stageEventItem(board *room.Board, has func(*room.Item, string) bool, e *room.Entry) pyObj {
	key := "item"
	if e.Kind == room.KindItemCreate {
		key = "id"
	}
	ref, _ := e.Body[key].(string)
	it := board.Items[ref]
	if it == nil || it.Archived {
		return nil
	}
	entryID, _ := e.ID() // canonical JSON and a hash: only for a live item
	if !has(it, entryID) {
		return nil
	}
	out := pyObj{{"id", stageBoardItemPublicID(it)}, {"op", strings.TrimPrefix(string(e.Kind), "item.")}}
	var wrote []string
	switch e.Kind {
	case room.KindItemCreate:
		for name := range e.Body {
			if name != "id" && name != "author" { // the fold keeps neither as a field
				wrote = append(wrote, name)
			}
		}
	case room.KindItemSet:
		name, _ := e.Body["field"].(string)
		wrote = []string{name}
	default:
		return out
	}
	slices.Sort(wrote)
	fields := pyObj{}
	superseded, truncated := false, false
	for _, name := range wrote {
		if vals := it.Fields[name].Values; len(vals) == 0 || vals[0].Entry != entryID {
			superseded = true
			continue
		}
		// read_board's decoding, one field at a time.
		one := stageBoardItem(&room.Item{Fields: map[string]room.Field{name: it.Fields[name]}})
		delete(one, "id")
		if name == stageBoardStageIDField || name == "id" {
			continue // read_board shows only the item's one id
		}
		if len(one) == 0 {
			if e.Kind == room.KindItemSet {
				fields = append(fields, pyKV{stageEventFieldName(name), nil}) // cleared
			}
			continue
		}
		v := pyValue(one[stageEventFieldName(name)])
		if s, ok := v.(string); ok {
			if len([]rune(s)) > stageInboxTextCap {
				v, truncated = clipRunes(s, stageInboxTextCap), true
			}
		} else if len(pyJSON(v)) > stageInboxTextCap {
			truncated = true // not a text to cut: left to read_board whole
			continue
		}
		fields = append(fields, pyKV{stageEventFieldName(name), v})
	}
	out = append(out, pyKV{"fields", fields})
	if superseded {
		out = append(out, pyKV{"superseded", true})
	}
	if truncated {
		out = append(out, pyKV{"truncated", true})
	}
	return out
}

// stageEventFieldName is the name read_board gives a stored field.
func stageEventFieldName(name string) string {
	if name == stageBoardAuthorField {
		return "author"
	}
	return name
}
