// stage_front_backend.go — the live wiring of KernelStageFrontTurner into the
// native Stage backend (amendment A4 part 3, #788 follow-through).
//
// The native backend (stage_empty_backend.go) is built for a stage_ui listener
// with native_doors on and upstream: none. Its Turner is the server's one
// KernelStageFrontTurner, built here on the server's own HermesACPDriver
// (s.managedSessions), so a post_message(turn="reply") the backend accepts is
// answered in the same kernel room by a managed front session.
//
// Wired is not live. A real room's turn still cannot reach the turner on this
// node until three gates the backend already enforces open, in this order: the
// connector binding table (nil until its HMAC key is loaded, so every binding
// is unknown), the room map (unwritten until the importer's operator step) and
// the group:stage-writes fence (python until cutover step 6). The proxying
// listener (stage.myrgic.com) never builds this backend at all.
//
// What the adapters map, and what they choose:
//
//   - History is the room's stored `line` bodies. An imported line carries
//     Python's own id/kind/by; a line post_message wrote carries "mid" and no
//     kind, and reads as id=mid, kind="me". Replies and sys lines this file
//     writes carry Python's shape (id "m-xxxxxxxx", kind, text, ts).
//   - The board is the folded board in insertion order (stageBoardItems, the
//     same decode the board.json route serves).
//   - Turn state (acp_session, primed, caps, ...) is held IN MEMORY, the
//     choice #784 made for the front-run table: a restart forgets it, so each
//     room's first turn after a restart opens a fresh front session and
//     re-sends the onboarding notes. A persistent store is its own reviewed
//     change before cutover step 6.
//   - An imported room's acp_session is NOT read: it lives in the room
//     metadata legacy bag, which has no readers by rule
//     (TestRoomMeta_LegacyBagHasNoReaders_Static).
//   - Every room reads as private: the kernel mirrors nothing to Discord, so
//     Python's "mirrored to Discord" preamble line would be false here.
//   - The front session runs on Hermes profile "cog", stage-python's default
//     (kernel_session.PROFILE), with cwd the workspace root, and is labelled
//     owner "stage:room:<room>" with no client lease (the driver's idle
//     timeout is its end of life; ensure reopens a reaped one).
package engine

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"
)

// stageFrontProfile is stage-python's kernel_session.PROFILE default.
const stageFrontProfile = "cog"

// stageFrontRoomSource is StageFrontRoomSource over the room board store.
type stageFrontRoomSource struct {
	rooms *RoomBoardStore
	now   func() time.Time
}

func (r *stageFrontRoomSource) exists(roomID string) error {
	if r.rooms == nil {
		return ErrRoomUnavailable
	}
	if _, ok := r.rooms.Heads(roomID); !ok {
		return fmt.Errorf("%w: %s", ErrRoomNotFound, roomID)
	}
	return nil
}

func stageFrontBodyStr(b map[string]any, k string) string {
	s, _ := b[k].(string)
	return s
}

// FrontHistory implements StageFrontRoomSource.
func (r *stageFrontRoomSource) FrontHistory(roomID string) ([]StageFrontLine, error) {
	if err := r.exists(roomID); err != nil {
		return nil, err
	}
	lines := r.rooms.LineBodies(roomID)
	out := make([]StageFrontLine, 0, len(lines))
	for _, l := range lines {
		b := l.Body
		h := StageFrontLine{
			ID:   stageFrontFirst(stageFrontBodyStr(b, "id"), stageFrontBodyStr(b, "mid")),
			Kind: stageFrontBodyStr(b, "kind"),
			Text: stageFrontBodyStr(b, "text"),
			By:   stageFrontBodyStr(b, "by"),
			Who:  stageFrontBodyStr(b, "who"),
		}
		if h.Kind == "" {
			h.Kind = "me" // a post_message line: a person's (or connector's) words
		}
		if o, ok := b["origin"].(map[string]any); ok {
			h.Origin = o
		}
		h.Callsign = stageStampCallsign(b["stamp"])
		out = append(out, h)
	}
	return out, nil
}

// FrontBoard implements StageFrontRoomSource.
func (r *stageFrontRoomSource) FrontBoard(roomID string) ([]StageFrontBoardItem, error) {
	if err := r.exists(roomID); err != nil {
		return nil, err
	}
	b, _ := r.rooms.Board(roomID)
	items := stageBoardItems(b)
	out := make([]StageFrontBoardItem, 0, len(items))
	for _, it := range items {
		out = append(out, StageFrontBoardItem{
			ID:      stageFrontBodyStr(it, "id"),
			Section: stageFrontBodyStr(it, "section"),
			State:   stageFrontBodyStr(it, "state"),
			Text:    stageFrontBodyStr(it, "text"),
			Author:  stageFrontBodyStr(it, "author"),
		})
	}
	return out, nil
}

// FrontPrivate implements StageFrontRoomSource: every room (see the header).
func (r *stageFrontRoomSource) FrontPrivate(string) bool { return true }

func (r *stageFrontRoomSource) appendKind(roomID, kind, text string) error {
	if err := r.exists(roomID); err != nil {
		return err
	}
	body := map[string]any{"id": "m-" + stageRandHex(4), "kind": kind, "text": text, "ts": r.now().Unix()}
	// The room's next rev, as Python's Room.msg stamps it (stage_sync reads it).
	_, err := r.rooms.AppendStageLine(roomID, body, r.now(), RoomCaller{Admin: true})
	return err
}

// AppendFrontReply implements StageFrontRoomSource. The trigger is not
// recorded: Python's cog line has no field for it.
func (r *stageFrontRoomSource) AppendFrontReply(_ context.Context, roomID, text, _ string) error {
	return r.appendKind(roomID, "cog", text)
}

// AppendFrontSys implements StageFrontRoomSource.
func (r *stageFrontRoomSource) AppendFrontSys(_ context.Context, roomID, text string) error {
	return r.appendKind(roomID, "sys", text)
}

// stageFrontMemState is the in-memory StageFrontStateStore.
type stageFrontMemState struct {
	mu sync.Mutex
	m  map[string]StageFrontTurnState
}

func (s *stageFrontMemState) LoadFrontState(roomID string) (StageFrontTurnState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[roomID], nil
}

func (s *stageFrontMemState) SaveFrontState(roomID string, st StageFrontTurnState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]StageFrontTurnState{}
	}
	s.m[roomID] = st
	return nil
}

// stageFrontHere is stage-python's HERE as the front's notes name it: the
// checkout <workspace>/apps/stage links to, or that path when it is no link.
func stageFrontHere(workspace string) string {
	p := filepath.Join(workspace, "apps", "stage")
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	return p
}

// stageFrontTurnerFor returns the server's front turner, building it on first
// use. Every native backend shares the one turner, so two native listeners
// cannot run two front sessions for one room. It returns nil (and the backend
// keeps refusing turn="reply") when the server has no session driver or no
// room store.
func (s *Server) stageFrontTurnerFor() *KernelStageFrontTurner {
	s.stageFrontMu.Lock()
	defer s.stageFrontMu.Unlock()
	if s.stageFront != nil {
		return s.stageFront
	}
	if s.managedSessions == nil || s.roomBoard == nil {
		return nil
	}
	ws := s.cfg.WorkspaceRoot
	t, err := NewKernelStageFrontTurner(StageFrontTurnerConfig{
		Driver:    s.managedSessions,
		Rooms:     &stageFrontRoomSource{rooms: s.roomBoard, now: time.Now},
		State:     &stageFrontMemState{},
		Here:      stageFrontHere(ws),
		Workspace: ws,
		Profile:   stageFrontProfile,
		OnReply:   s.stageMCPEventsFor().OnReply,
	})
	if err != nil {
		return nil
	}
	s.stageFront = t
	return t
}

// closeStageFrontTurner stops the front turner (Shutdown, before the session
// driver closes) and forgets it, so a later Serve builds a fresh one.
func (s *Server) closeStageFrontTurner() {
	s.stageFrontMu.Lock()
	t := s.stageFront
	s.stageFront = nil
	s.stageFrontMu.Unlock()
	if t != nil {
		t.Close()
	}
}
