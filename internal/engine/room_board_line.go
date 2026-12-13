// room_board_line.go — kernel-authored conversation lines on a room board.
//
// A room's conversation is its `line` entries (internal/providers/room,
// KindLine). ApplyOp (room_board.go) writes board item ops; AppendLine is
// its sibling for one line: the kernel signs the entry on this node's log
// and appends it through the same admission path Append uses, so a line the
// fold refuses writes nothing.
//
// Authority and attribution are separate here, as they are on the Python
// Stage. The signed actor is the member the caller acts for (for the node's
// own admin authority, the room owner, exactly as ApplyOp does). Who SENT
// the line (claude-web, a connector client, a guest) is information the
// caller puts in the body (`by`, `source`, `origin`, `relay`), never an
// authority the fold reads.
package engine

import (
	"encoding/json"
	"fmt"

	"github.com/myrgic/cogos/internal/providers/room"
)

// AppendLine signs one `line` entry with body on this node's log for the
// room and appends it. body must carry "text" (a string); it must not carry
// "to" (a line addressed to named agents is arbitrated differently, and no
// kernel caller needs that yet). It returns the stored entry.
func (st *RoomBoardStore) AppendLine(roomID string, body map[string]any, caller RoomCaller) (RoomEntryView, error) {
	if _, ok := body["text"].(string); !ok {
		return RoomEntryView{}, fmt.Errorf("%w: a line needs a string text", ErrRoomInvalid)
	}
	if _, ok := body["to"]; ok {
		return RoomEntryView{}, fmt.Errorf("%w: AppendLine does not write addressed lines", ErrRoomInvalid)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.key == nil || st.key.priv == nil {
		return RoomEntryView{}, ErrRoomUnavailable
	}
	rec := st.rooms[roomID]
	if rec == nil {
		return RoomEntryView{}, fmt.Errorf("%w: %s", ErrRoomNotFound, roomID)
	}
	st.ensureFoldedLocked(rec)
	if !caller.Admin && !rec.isMember(caller.Actor) {
		return RoomEntryView{}, fmt.Errorf("%w: actor %q", ErrRoomNotMember, caller.Actor)
	}
	if rec.spec == nil {
		return RoomEntryView{}, fmt.Errorf("%w: room %s has no spec", ErrRoomInvalid, roomID)
	}
	member := caller.Actor
	if caller.Admin && !rec.isMember(member) {
		member = rec.spec.Owner
	}
	actor, err := roomActorFor(rec, member)
	if err != nil {
		return RoomEntryView{}, err
	}
	own := make(map[string]any, len(body))
	for k, v := range body {
		own[k] = v
	}
	app := st.appenderLocked(rec)
	e, err := app.Next(room.KindLine, actor, rec.spec.ID, own, st.hlc())
	if err != nil {
		st.appenders[roomID] = nil
		return RoomEntryView{}, fmt.Errorf("%w: %v", ErrRoomInvalid, err)
	}
	raw, err := json.Marshal(e)
	if err != nil {
		st.appenders[roomID] = nil
		return RoomEntryView{}, fmt.Errorf("%w: %v", ErrRoomInvalid, err)
	}
	view, err := st.appendLocked(roomID, raw, nil, caller, "")
	if err != nil {
		// Same recovery as ApplyOp: the appender advanced for an entry that
		// never landed, so it is rebuilt from the stored entries next time.
		st.appenders[roomID] = nil
		return RoomEntryView{}, err
	}
	return view, nil
}

// LineBodies returns the bodies of the room's stored `line` entries, in log
// order, with each entry's id. It is a read for callers (and tests) that
// need what a line recorded; the fold's own views do not carry bodies.
func (st *RoomBoardStore) LineBodies(roomID string) []RoomLine {
	st.mu.RLock()
	defer st.mu.RUnlock()
	rec := st.rooms[roomID]
	if rec == nil {
		return nil
	}
	var out []RoomLine
	for _, e := range rec.entries {
		if e.Kind != room.KindLine {
			continue
		}
		id, _ := e.ID()
		body := make(map[string]any, len(e.Body))
		for k, v := range e.Body {
			body[k] = v
		}
		out = append(out, RoomLine{ID: id, Actor: e.Actor.String(), Body: body})
	}
	return out
}

// RoomLine is one stored line: its entry id, signed actor and body.
type RoomLine struct {
	ID    string
	Actor string
	Body  map[string]any
}
