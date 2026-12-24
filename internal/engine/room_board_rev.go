// room_board_rev.go — a room board's revision, and a board op that lands only
// at the revision its caller read (optimistic concurrency for write_board,
// mcp_stage_board.go).
//
// The revision is the room's fold hash (room.FoldHash over the folded board,
// the same value FoldHash returns and a restart rebuilds). It covers every
// item, archived ones included, each field's values with their authors and
// entries, each item's history and the held item entries. Conversation lines
// are not items, so a post does not move it; every accepted item entry does.
//
// ApplyBoardOp checks the revision, resolves the target item and lets its
// caller build the op from the item as it stands, then writes through
// applyOpLocked, all under one hold of st.mu: no other write can land between
// the check and the write. The write itself is ApplyOp's: signed on this
// node's log, admitted by room.Evaluate, and recorded write-ahead as a
// board.entry ledger event (appendRoomEntryLocked).
package engine

import (
	"errors"
	"fmt"

	"github.com/myrgic/cogos/internal/providers/room"
)

var (
	// ErrRoomBoardRevStale: the caller's board revision is not the board's
	// current one. Nothing was written.
	ErrRoomBoardRevStale = errors.New("room board: board revision is stale")
	// ErrRoomItemNotFound: no live item has that id (or stage_id).
	ErrRoomItemNotFound = errors.New("room board: no such item")
	// ErrRoomItemAmbiguous: more than one live item carries that stage_id.
	ErrRoomItemAmbiguous = errors.New("room board: item id is ambiguous")
)

// BoardWithRev returns a room's folded board and its revision, read under one
// lock so the two agree. ok is false for an unknown room and for one whose
// fold has no hash (a refold that failed: no revision can be offered).
func (st *RoomBoardStore) BoardWithRev(roomID string) (*room.Board, string, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	rec := st.rooms[roomID]
	if rec == nil {
		return nil, "", false
	}
	st.ensureFoldedLocked(rec)
	if rec.hash == "" {
		return nil, "", false
	}
	return rec.board, rec.hash, true
}

// RoomBoardOpBuild builds one op from the target item as it stands (nil when
// ApplyBoardOp was given no item reference). It runs under the store's lock:
// it must not call back into the store. A non-nil error is returned as is and
// nothing is written.
type RoomBoardOpBuild func(it *room.Item) (op string, fields map[string]any, err error)

// ApplyBoardOp writes one board op only if the board is still at wantRev.
// itemRef names a live item by its kernel id or, failing that, by its
// stage_id field (the Stage's own b-xxxxxx id); "" means no item (a create).
// It returns the item the op touched, the board's revision after the write,
// and on ErrRoomBoardRevStale the current revision (cur), with nothing
// written.
func (st *RoomBoardStore) ApplyBoardOp(roomID, wantRev, itemRef string, build RoomBoardOpBuild, caller RoomCaller) (itemID, newRev, cur string, err error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.key == nil || st.key.priv == nil {
		return "", "", "", ErrRoomUnavailable
	}
	rec := st.rooms[roomID]
	if rec == nil {
		return "", "", "", fmt.Errorf("%w: %s", ErrRoomNotFound, roomID)
	}
	st.ensureFoldedLocked(rec)
	if !caller.Admin && !rec.isMember(caller.Actor) {
		return "", "", "", fmt.Errorf("%w: actor %q", ErrRoomNotMember, caller.Actor)
	}
	if rec.hash == "" {
		return "", "", "", fmt.Errorf("%w: room %s has no fold", ErrRoomInvalid, roomID)
	}
	if wantRev != rec.hash {
		return "", "", rec.hash, ErrRoomBoardRevStale
	}
	var it *room.Item
	if itemRef != "" {
		if it, err = liveBoardItem(rec.board, itemRef); err != nil {
			return "", "", rec.hash, err
		}
	}
	op, fields, err := build(it)
	if err != nil {
		return "", "", rec.hash, err
	}
	target := ""
	if it != nil {
		target = it.ID
	}
	_, after, err := st.applyOpLocked(roomID, op, target, fields, caller)
	if err != nil {
		return "", "", rec.hash, err
	}
	if after != nil {
		itemID = after.ID
	}
	return itemID, rec.hash, "", nil
}

// liveBoardItem finds a live (not archived) item of a folded board by kernel
// id, then by a unique stage_id. A folded board is never changed in place (a
// write folds a new one), so a board BoardWithRev returned may be read
// without the lock.
func liveBoardItem(b *room.Board, ref string) (*room.Item, error) {
	if b == nil {
		return nil, ErrRoomItemNotFound
	}
	if it := b.Items[ref]; it != nil && !it.Archived {
		return it, nil
	}
	var hit *room.Item
	for _, it := range b.Items {
		if it == nil || it.Archived {
			continue
		}
		f, ok := it.Fields[stageBoardStageIDField]
		if !ok || len(f.Values) == 0 {
			continue
		}
		if sid, _ := f.Values[0].Value.(string); sid == ref {
			if hit != nil {
				return nil, ErrRoomItemAmbiguous
			}
			hit = it
		}
	}
	if hit == nil {
		return nil, ErrRoomItemNotFound
	}
	return hit, nil
}
