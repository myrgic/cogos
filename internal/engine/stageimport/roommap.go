package stageimport

import (
	"encoding/json"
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
	if err := k.RoomMap.WriteWithAccess(im.J.Header.Attempt, im.Report.RoomMap, RoomAccess(im.Src, im.Report.RoomMap), "stage-importer"); err != nil {
		return fmt.Errorf("stageimport: write room map of attempt %s: %w", im.J.Header.Attempt, err)
	}
	return nil
}

// RoomAccess is each mapped room's visibility record, read from the stopped
// STATE the way the Python Stage reads it (mcp_connector.py _attachable,
// _created_by_claude_web): the room's archived flag, bool(prefs["private"])
// and prefs["created_by"] when it is a string. A room whose prefs cannot be
// read is recorded private with no mark, so it stays hidden (fail closed).
func RoomAccess(src *Source, mapped map[string]string) map[string]engine.StageRoomAccess {
	out := make(map[string]engine.StageRoomAccess, len(mapped))
	if src == nil {
		return out
	}
	for _, r := range src.Rooms {
		if _, ok := mapped[r.ID]; !ok {
			continue
		}
		a := engine.StageRoomAccess{Archived: r.Archived}
		if raw, ok := r.Raw["prefs"]; ok && string(raw) != "null" {
			var prefs map[string]any
			if err := json.Unmarshal(raw, &prefs); err != nil {
				a.Private = true
			} else {
				a.Private = pyTruthy(prefs["private"])
				a.CreatedBy, _ = prefs["created_by"].(string)
			}
		}
		out[r.ID] = a
	}
	return out
}

// pyTruthy is Python's bool() on a decoded JSON value.
func pyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case json.Number:
		f, err := x.Float64()
		return err != nil || f != 0
	case map[string]any:
		return len(x) > 0
	case []any:
		return len(x) > 0
	}
	return true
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
