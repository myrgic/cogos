// stage_front_state.go: each room's front-turn state, kept across kernel
// restarts.
//
// One small JSON file per room under .cog/var/stage/front_state, written when a
// front session is opened and after every turn. It holds the front session's
// id, which onboarding notes that session has had, and the id of the last line
// it saw: ids and flags, never anything said in the room (stageFrontTurner
// builds a fresh session's seed from the room itself).
//
// The state only decides whether Cog carries on or starts over, so no fault
// here fails a turn. A file that is missing or cannot be read is a room with no
// state: its next turn opens a fresh session told the room's last lines. A
// write that fails is logged by the turner and the state stays right in memory
// until the kernel stops.
package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
)

// stageFrontFileState is the StageFrontStateStore on disk. The one turner is
// its only user; the map is what the files say, read once per room.
type stageFrontFileState struct {
	dir string // "" = memory only (a server with no workspace)
	mu  sync.Mutex
	m   map[string]StageFrontTurnState
}

// stageFrontStateDoc is one room's file.
type stageFrontStateDoc struct {
	Room  string              `json:"room"`
	State StageFrontTurnState `json:"state"`
}

func newStageFrontFileState(workspace string) *stageFrontFileState {
	s := &stageFrontFileState{m: map[string]StageFrontTurnState{}}
	if workspace != "" {
		s.dir = filepath.Join(workspace, ".cog", "var", "stage", "front_state")
	}
	return s
}

// path names a room's file by a hash of its id, as managed session records do:
// a room id is never a path component.
func (s *stageFrontFileState) path(roomID string) string {
	sum := sha256.Sum256([]byte(roomID))
	return filepath.Join(s.dir, hex.EncodeToString(sum[:])+".json")
}

// LoadFrontState implements StageFrontStateStore. It never fails.
func (s *stageFrontFileState) LoadFrontState(roomID string) (StageFrontTurnState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.m[roomID]
	if !ok && s.dir != "" {
		st = s.read(roomID)
		s.m[roomID] = st
	}
	return st, nil
}

func (s *stageFrontFileState) read(roomID string) StageFrontTurnState {
	b, err := os.ReadFile(s.path(roomID))
	if errors.Is(err, os.ErrNotExist) {
		return StageFrontTurnState{}
	}
	var doc stageFrontStateDoc
	if err == nil {
		err = json.Unmarshal(b, &doc)
	}
	if err == nil && doc.Room != roomID {
		err = errors.New("the file is another room's")
	}
	if err != nil {
		slog.Warn("stage front state: unreadable, the room starts a fresh session", "room", roomID, "err", err)
		return StageFrontTurnState{}
	}
	return doc.State
}

// SaveFrontState implements StageFrontStateStore. The memory copy is updated
// even when the write fails.
func (s *stageFrontFileState) SaveFrontState(roomID string, st StageFrontTurnState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[roomID] = st
	if s.dir == "" {
		return nil
	}
	b, err := json.Marshal(stageFrontStateDoc{Room: roomID, State: st})
	if err != nil {
		return err
	}
	return writeFileAtomic(s.path(roomID), b)
}
