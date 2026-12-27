// room_board_import.go - the two room-board writes the Stage importer needs
// (internal/engine/stageimport, amendment §5.6) that the existing API cannot
// express.
//
//  1. A room whose genesis raises the per-entry quota. CreateRoom always
//     signs the default genesis (genesisBody), whose spec carries no quota,
//     so every entry is capped at room.DefaultEntryBodyBytes (64 KiB). The
//     live Stage holds history lines up to 254,192 bytes. CreateImportRoom
//     signs a genesis whose spec sets quota.entryBodyBytes (a field the room
//     spec already defines, spec.go) on this node's log and appends it
//     through appendLocked: the same admission path, the same alias
//     registration and the same write-ahead ledger event CreateRoom uses.
//     No new kernel mechanism, and no way around admission: the fold still
//     decides the quota from the spec it accepted.
//
//  2. Many kernel-authored `line` entries in one fold. AppendLine signs and
//     folds one line; a room of 9,007 lines through it is 9,007 whole-room
//     folds. AppendLines signs every line on this node's log under one lock
//     and hands them to the AppendBatch path (room_board_batch.go,
//     appendBatchLocked), so the result is the same as AppendLine once per
//     body, in order, stopping at the first refusal.
//
// Candidate-only: the importer is the only caller, and nothing wires it to a
// route, tool or boot path.
package engine

import (
	"encoding/json"
	"fmt"

	"github.com/myrgic/cogos/internal/providers/room"
)

// CreateImportRoom is CreateRoom with a raised per-entry quota. owner is the
// room's owner (a person member id); entryBodyBytes is the spec's
// quota.entryBodyBytes (0 keeps the default). Idempotent by alias: when a
// live room already carries alias it is returned unchanged (created false),
// whatever quota it was created with.
func (st *RoomBoardStore) CreateImportRoom(alias, title, owner string, entryBodyBytes int64, caller RoomCaller) (roomID string, created bool, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.key == nil || st.key.priv == nil {
		return "", false, ErrRoomUnavailable
	}
	if alias == "" {
		return "", false, fmt.Errorf("%w: an import room needs an alias", ErrRoomInvalid)
	}
	if id, ok := st.aliases[alias]; ok {
		if _, live := st.rooms[id]; live {
			return id, false, nil
		}
	}
	if owner == "" || !validActorID(owner) {
		return "", false, fmt.Errorf("%w: owner %q is not a valid member id", ErrRoomInvalid, owner)
	}
	if entryBodyBytes < 0 {
		return "", false, fmt.Errorf("%w: negative entry quota", ErrRoomInvalid)
	}
	body := st.key.genesisBody(owner, title)
	if entryBodyBytes > 0 {
		body["quota"] = map[string]any{"entryBodyBytes": entryBodyBytes}
	}
	app := room.NewAppender("", st.key.deviceID, st.key.priv)
	g, err := app.Genesis(room.Actor{Person: owner}, body, st.hlc())
	if err != nil {
		return "", false, fmt.Errorf("%w: %v", ErrRoomInvalid, err)
	}
	id, err := g.ID()
	if err != nil {
		return "", false, fmt.Errorf("%w: %v", ErrRoomInvalid, err)
	}
	raw, err := json.Marshal(g)
	if err != nil {
		return "", false, fmt.Errorf("%w: %v", ErrRoomInvalid, err)
	}
	// The genesis must be written by the owner it names; the importer acts
	// for the node (Admin), which appendLocked admits as for CreateRoom.
	if _, err := st.appendLocked(id, raw, nil, caller, alias); err != nil {
		return "", false, err
	}
	return id, true, nil
}

// AppendLines signs one `line` entry per body on this node's log, as the
// room owner (AppendLine's attribution for the node's own authority), and
// appends them with AppendBatch's semantics: entries before the first
// refused one are stored; the error is a *RoomBatchError naming it. Each
// body must carry a string "text" and no "to".
func (st *RoomBoardStore) AppendLines(roomID string, bodies []map[string]any, caller RoomCaller) ([]RoomEntryView, error) {
	for i, b := range bodies {
		if _, ok := b["text"].(string); !ok {
			return nil, &RoomBatchError{Index: i, Err: fmt.Errorf("%w: a line needs a string text", ErrRoomInvalid)}
		}
		if _, ok := b["to"]; ok {
			return nil, &RoomBatchError{Index: i, Err: fmt.Errorf("%w: AppendLines does not write addressed lines", ErrRoomInvalid)}
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.key == nil || st.key.priv == nil {
		return nil, ErrRoomUnavailable
	}
	rec := st.rooms[roomID]
	if rec == nil {
		return nil, fmt.Errorf("%w: %s", ErrRoomNotFound, roomID)
	}
	st.ensureFoldedLocked(rec)
	if !caller.Admin && !rec.isMember(caller.Actor) {
		return nil, fmt.Errorf("%w: actor %q", ErrRoomNotMember, caller.Actor)
	}
	if rec.spec == nil {
		return nil, fmt.Errorf("%w: room %s has no spec", ErrRoomInvalid, roomID)
	}
	member := caller.Actor
	if caller.Admin && !rec.isMember(member) {
		member = rec.spec.Owner
	}
	actor, err := roomActorFor(rec, member)
	if err != nil {
		return nil, err
	}
	app := st.appenderLocked(rec)
	batch := make([]RoomBatchEntry, 0, len(bodies))
	for i, b := range bodies {
		own := make(map[string]any, len(b))
		for k, v := range b {
			own[k] = v
		}
		e, err := app.Next(room.KindLine, actor, rec.spec.ID, own, st.hlc())
		if err != nil {
			st.appenders[roomID] = nil
			return nil, &RoomBatchError{Index: i, Err: fmt.Errorf("%w: %v", ErrRoomInvalid, err)}
		}
		raw, err := json.Marshal(e)
		if err != nil {
			st.appenders[roomID] = nil
			return nil, &RoomBatchError{Index: i, Err: fmt.Errorf("%w: %v", ErrRoomInvalid, err)}
		}
		batch = append(batch, RoomBatchEntry{Raw: raw})
	}
	views, err := st.appendBatchLocked(roomID, batch, caller)
	if err != nil {
		// The appender signed past what landed; rebuild it from the stored
		// entries next time (AppendLine's recovery).
		st.appenders[roomID] = nil
	}
	return views, err
}
