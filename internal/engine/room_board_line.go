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
	"math"
	"time"

	"github.com/myrgic/cogos/internal/providers/room"
)

// AppendLine signs one `line` entry with body on this node's log for the
// room and appends it. body must carry "text" (a string). It may carry "to",
// a non-empty list of names: the fold does not arbitrate the floor for a line
// addressed that way (room/floor.go). It returns the stored entry.
func (st *RoomBoardStore) AppendLine(roomID string, body map[string]any, caller RoomCaller) (RoomEntryView, error) {
	if err := checkLineBody(body); err != nil {
		return RoomEntryView{}, err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.appendLineLocked(roomID, body, caller)
}

// AppendStageLine is AppendLine for a Stage room line the kernel itself
// writes (a connector post, a front reply). Like Python's Room.msg
// (rooms.py:803-814) it stamps the line with the room's next revision,
// "rev" = the highest rev any stored line carries, plus one, and with "ts"
// (whole seconds) when the body has none. The rev is chosen under the
// store's lock, so two concurrent lines never share one: a stage_sync
// cursor r<N> then misses nothing and repeats nothing. body is not modified.
func (st *RoomBoardStore) AppendStageLine(roomID string, body map[string]any, now time.Time, caller RoomCaller) (RoomEntryView, error) {
	if err := checkLineBody(body); err != nil {
		return RoomEntryView{}, err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.appendStageLineLocked(roomID, body, now, caller)
}

// AppendStageFileLine is AppendStageLine for the line about one file (its id
// in the room's files index, which body's `files` names), at most one per
// room: when a stored line already carries the file, nothing is written and
// that line's mid is returned. The look and the append are one step under the
// store's lock, so two callers at once leave one line.
func (st *RoomBoardStore) AppendStageFileLine(roomID, fileID string, body map[string]any, now time.Time, caller RoomCaller) (mid string, added bool, err error) {
	if err := checkLineBody(body); err != nil {
		return "", false, err
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if rec := st.rooms[roomID]; rec != nil {
		for _, e := range rec.entries {
			if e.Kind == room.KindLine && lineHasFile(e.Body, fileID) {
				mid, _ = e.Body["mid"].(string)
				return mid, false, nil
			}
		}
	}
	if _, err := st.appendStageLineLocked(roomID, body, now, caller); err != nil {
		return "", false, err
	}
	mid, _ = body["mid"].(string)
	return mid, true, nil
}

// lineHasFile reports whether a line's `files` names the file id.
func lineHasFile(body map[string]any, fileID string) bool {
	files, _ := body["files"].([]any)
	for _, x := range files {
		if f, ok := x.(map[string]any); ok && f["id"] == fileID {
			return true
		}
	}
	return false
}

func (st *RoomBoardStore) appendStageLineLocked(roomID string, body map[string]any, now time.Time, caller RoomCaller) (RoomEntryView, error) {
	own := make(map[string]any, len(body)+2)
	for k, v := range body {
		own[k] = v
	}
	var head int64
	if rec := st.rooms[roomID]; rec != nil {
		for _, e := range rec.entries {
			if e.Kind != room.KindLine {
				continue
			}
			if r, ok := stageLineRev(e.Body["rev"]); ok && r > head {
				head = r
			}
		}
	}
	own["rev"] = head + 1
	if _, ok := own["ts"]; !ok {
		own["ts"] = now.Unix()
	}
	return st.appendLineLocked(roomID, own, caller)
}

func checkLineBody(body map[string]any) error {
	if _, ok := body["text"].(string); !ok {
		return fmt.Errorf("%w: a line needs a string text", ErrRoomInvalid)
	}
	if to, ok := body["to"]; ok {
		l, isList := to.([]any)
		if !isList || len(l) == 0 {
			return fmt.Errorf("%w: a line's to is a non-empty list of names", ErrRoomInvalid)
		}
		for _, x := range l {
			if s, isStr := x.(string); !isStr || s == "" {
				return fmt.Errorf("%w: a line's to is a non-empty list of names", ErrRoomInvalid)
			}
		}
	}
	return nil
}

// stageLineRev reads a line's "rev" as an integer. Python's `h.get("rev") or
// 0`: a missing, null or non-numeric rev reads as absent.
func stageLineRev(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		if x != math.Trunc(x) || math.IsInf(x, 0) || math.IsNaN(x) {
			return 0, false
		}
		return int64(x), true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil && f == math.Trunc(f) {
			return int64(f), true
		}
	}
	return 0, false
}

func (st *RoomBoardStore) appendLineLocked(roomID string, body map[string]any, caller RoomCaller) (RoomEntryView, error) {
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

// LastLineTS is the newest "ts" (whole Unix seconds) any stored line of the
// room carries: the room's last activity, as list_rooms reports it. It reads
// in place, copying no body. ok is false for an unknown room and for one
// whose lines carry no usable ts.
func (st *RoomBoardStore) LastLineTS(roomID string) (ts int64, ok bool) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	rec := st.rooms[roomID]
	if rec == nil {
		return 0, false
	}
	for _, e := range rec.entries {
		if e.Kind != room.KindLine {
			continue
		}
		if t, good := stageLineTS(e.Body["ts"]); good && (!ok || t > ts) {
			ts, ok = t, true
		}
	}
	return ts, ok
}

// stageLineTS reads a line's ts as whole seconds. Python stamps
// int(time.time()), and an imported or replayed ts may arrive as a float or
// a json.Number. As stageLineRev reads a rev, a fractional, non-finite or
// non-numeric value is no ts.
func stageLineTS(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		if x != math.Trunc(x) || math.IsInf(x, 0) || math.IsNaN(x) || math.Abs(x) >= 1<<62 {
			return 0, false
		}
		return int64(x), true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil {
			return stageLineTS(f)
		}
	}
	return 0, false
}
