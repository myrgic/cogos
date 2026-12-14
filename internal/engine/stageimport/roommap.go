package stageimport

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/myrgic/cogos/internal/engine"
)

// D11 the Stage room map (#794) is reached only through the server's one
// instance, Server.StageRoomMap. AttachServer takes it from a Server opened on
// the same workspace root as the kernel; a second StageRoomMap opened beside
// it would not see the first one's changes (stage_room_map.go), so the
// importer never opens its own.
//
//   - PublishRoomMap writes the attempt's map (python id -> kernel room) once
//     G2 has passed, and never before: until then no Stage door routes to the
//     attempt's rooms.
//   - Rollback retires the attempt's map FIRST, before bindings and links, so
//     the Stage is empty again before anything else of the attempt goes. An
//     attempt that never wrote is retired too, which fences a late Write.
//     Another attempt's map being current refuses the rollback before any
//     binding or link is touched.
//   - NewImporter refuses a new attempt while another attempt's map is
//     current (stale_global_units), like a live binding of another attempt.

// ErrNoRoomMap: a step that needs the Stage room map ran on a Kernel with no
// server attached.
var ErrNoRoomMap = errors.New("stageimport: no stage room map attached (Kernel.AttachServer)")

// AttachServer points the kernel at s's Stage room map. s must be opened on
// the kernel's own workspace root (symlinks resolved): a map on another root
// would publish this attempt's rooms to a Stage that does not hold them.
func (k *Kernel) AttachServer(s *engine.Server) error {
	if s == nil {
		return fmt.Errorf("%w: nil server", ErrNoRoomMap)
	}
	root, err := filepath.EvalSymlinks(s.WorkspaceRoot())
	if err != nil {
		return fmt.Errorf("stageimport: server workspace root: %w", err)
	}
	if root != k.Root {
		return fmt.Errorf("stageimport: server root %s is not the kernel root %s", root, k.Root)
	}
	m := s.StageRoomMap()
	if m == nil {
		return fmt.Errorf("%w: the server has no room map", ErrNoRoomMap)
	}
	k.RoomMap = m
	return nil
}

// PublishRoomMap writes im's attempt map to the Stage room map, after G2.
// g must be im's own passing verification; a failed or missing G2 writes
// nothing. The map's own state machine refuses a second map while one is
// current and any map for a retired attempt.
func PublishRoomMap(k *Kernel, im *Importer, g *G2) error {
	if k.RoomMap == nil {
		return ErrNoRoomMap
	}
	if g == nil || !g.OK() {
		return errors.New("stageimport: G2 has not passed; the room map is not written")
	}
	if im == nil || im.Report == nil || len(im.Report.RoomMap) == 0 {
		return errors.New("stageimport: the attempt mapped no rooms")
	}
	if err := k.RoomMap.Write(im.J.Header.Attempt, im.Report.RoomMap, "stage-importer"); err != nil {
		return fmt.Errorf("stageimport: write room map of attempt %s: %w", im.J.Header.Attempt, err)
	}
	return nil
}

// staleRoomMap reports another attempt's current map (nil map: nothing to
// check, the import itself does not write the map).
func staleRoomMap(k *Kernel, attempt string) error {
	if k.RoomMap == nil {
		return nil
	}
	if cur := k.RoomMap.CurrentAttempt(); cur != "" && cur != attempt {
		return fmt.Errorf("%w: the stage room map of attempt %s is current; roll it back first", ErrStaleGlobalUnits, cur)
	}
	return nil
}
