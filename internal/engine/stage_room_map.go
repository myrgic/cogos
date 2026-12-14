// stage_room_map.go — the Python room id to kernel room map the Stage doors
// read (amendment two-tracks §5.5 "the kernel with no Stage rooms", §5.6 "the
// room map", §5.7).
//
// "Empty" is a state of this map, not a property of the room store. The
// importer writes each attempt's rooms under attempt-scoped aliases
// (<attempt>/<rid>) in the kernel's generic room store, and those rooms are
// visible to any native caller of that store (RoomBoardStore.List). The
// native stage tools must not follow them: a seat sees a room only when this
// map names it. Until the map has been written, no room is reachable
// through the stage tool set at all, whatever the generic store holds. That
// also keeps a failed import attempt inert: nothing routes to its rooms.
//
// Write once, per bucket. The map is written after import verification (G2)
// and before G3-P, by the importer's operator step, in-process: there is no
// HTTP route that writes it. A second Write is refused
// (ErrStageRoomMapAlreadyWritten), because a retry after a rollback is a
// fresh attempt with its own aliases and a restart of the kernel process, not
// an edit of a live map. "Once" is a property of the bucket, not of one
// StageRoomMap value: Write re-reads the bucket under a process-wide lock
// keyed by the bucket's path (stageRoomMapBucketLock) and refuses unless the
// bucket is absent or empty, so two instances on one workspace root cannot
// both write.
//
// Durability follows the other stores: the one write is an event in the
// reserved ledger bucket .cog/ledger/stage-room-map/events.jsonl, appended
// BEFORE memory changes, and OpenStageRoomMap replays it at boot. An
// unreadable bucket, or a bucket holding more than one write, leaves the map
// in the "no map yet" state (fail closed: the Stage is empty, never wrongly
// populated) and says so in the log.
//
// Candidate only: nothing in the importer calls Write yet.
package engine

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// StageRoomMapLedgerBucket is the reserved ledger bucket of the one write.
const StageRoomMapLedgerBucket = "stage-room-map"

// StageRoomMapEventType is the ledger event type of the write.
const StageRoomMapEventType = "stage.room_map.written"

// maxStageRoomMapRooms bounds the map. The live Stage holds well under a
// thousand rooms; the bound only stops a runaway caller.
const maxStageRoomMapRooms = 20000

var (
	// ErrStageRoomMapAlreadyWritten refuses a second write.
	ErrStageRoomMapAlreadyWritten = errors.New("stage room map: already written")
	// ErrStageRoomMapInvalid refuses an empty, oversized or malformed map.
	ErrStageRoomMapInvalid = errors.New("stage room map: invalid entries")
	// ErrStageRoomMapLedgerAppendFailed leaves the map unwritten.
	ErrStageRoomMapLedgerAppendFailed = errors.New("stage room map: ledger append failed")
)

// StageRoomMap holds the Python room id to kernel room id map, or the state
// "no map yet". The zero value is not usable; use NewStageRoomMap or
// OpenStageRoomMap. A nil *StageRoomMap reads as "no map yet".
type StageRoomMap struct {
	mu            sync.RWMutex
	written       bool
	entries       map[string]string // python room id -> kernel room id
	workspaceRoot string            // "" = in memory only
	writtenAt     time.Time
	writtenBy     string
	appendEvent   identityGrantAppendFunc
	now           func() time.Time
	// unusable is set by OpenStageRoomMap when the bucket could not be
	// trusted: Write is then refused, so a bad bucket is never appended to.
	unusable bool
}

// NewStageRoomMap returns an empty map in the "no map yet" state.
// workspaceRoot "" keeps the map in memory only.
func NewStageRoomMap(workspaceRoot string) *StageRoomMap {
	return &StageRoomMap{
		workspaceRoot: workspaceRoot,
		appendEvent:   appendReservedLedgerEvent,
		now:           func() time.Time { return time.Now().UTC() },
	}
}

// Written reports whether the map has been written. Until it has, the stage
// tool set serves no room.
func (m *StageRoomMap) Written() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.written
}

// Lookup returns the kernel room a Python room id maps to. It answers false
// for every id while no map has been written, and for an id the map does
// not name.
func (m *StageRoomMap) Lookup(pythonRoomID string) (kernelRoom string, ok bool) {
	if m == nil {
		return "", false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.written {
		return "", false
	}
	kernelRoom, ok = m.entries[pythonRoomID]
	return kernelRoom, ok
}

// PythonRoomIDs returns the Python room ids the map names, sorted. It is
// empty while no map has been written.
func (m *StageRoomMap) PythonRoomIDs() []string {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.written {
		return nil
	}
	ids := make([]string, 0, len(m.entries))
	for id := range m.entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Len is the number of rooms the map names (0 before the write).
func (m *StageRoomMap) Len() int {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.entries)
}

func validStageRoomMapID(id string) bool {
	if id == "" || len(id) > 256 || strings.TrimSpace(id) != id {
		return false
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func validateStageRoomMapEntries(entries map[string]string) error {
	if len(entries) == 0 {
		return fmt.Errorf("%w: no rooms", ErrStageRoomMapInvalid)
	}
	if len(entries) > maxStageRoomMapRooms {
		return fmt.Errorf("%w: more than %d rooms", ErrStageRoomMapInvalid, maxStageRoomMapRooms)
	}
	seen := make(map[string]string, len(entries))
	for py, k := range entries {
		if !validStageRoomMapID(py) || !validStageRoomMapID(k) {
			return fmt.Errorf("%w: a room id is empty, padded, too long or has a control character", ErrStageRoomMapInvalid)
		}
		if other, dup := seen[k]; dup {
			return fmt.Errorf("%w: kernel room named by two Python rooms (%s and %s)", ErrStageRoomMapInvalid, other, py)
		}
		seen[k] = py
	}
	return nil
}

// stageRoomMapBucketPath is the bucket file of the one write.
func stageRoomMapBucketPath(workspaceRoot string) string {
	return filepath.Join(workspaceRoot, ".cog", "ledger", StageRoomMapLedgerBucket, "events.jsonl")
}

// stageRoomMapBucketLocks holds one mutex per bucket path, for the life of
// the process. A process-wide mutex keyed by path, not an exclusive file lock
// (flock / LockFileEx), because the kernel is one process per workspace and
// the only racers are goroutines holding separate StageRoomMap values on the
// same root; a mutex is portable (the repository builds for Windows too),
// cannot be left held by a crashed process, and needs no new file in the
// ledger tree. It does not stop a second kernel process on the same root; a
// file lock would, and is the alternative if that ever becomes a supported
// deployment. The set of paths is tiny and never shrinks.
var stageRoomMapBucketLocks sync.Map // cleaned bucket path -> *sync.Mutex

func stageRoomMapBucketLock(path string) *sync.Mutex {
	mu, _ := stageRoomMapBucketLocks.LoadOrStore(filepath.Clean(path), new(sync.Mutex))
	return mu.(*sync.Mutex)
}

// Write records the map, once per bucket. entries maps each Python room id to
// the kernel room it was imported as. writtenBy is a short label for the
// ledger (the operator step's name). Under the bucket's lock it re-reads the
// bucket and refuses with ErrStageRoomMapAlreadyWritten unless the bucket is
// absent or empty, and with ErrStageRoomMapInvalid when the bucket holds
// anything that cannot be replayed. The ledger append happens first; on
// failure the map stays unwritten and the error wraps
// ErrStageRoomMapLedgerAppendFailed. Write does not publish the event to live
// subscribers: nothing subscribes to this bucket, and a reader learns of the
// map by replaying it at boot (OpenStageRoomMap).
func (m *StageRoomMap) Write(entries map[string]string, writtenBy string) error {
	if m == nil {
		return fmt.Errorf("%w: no store", ErrStageRoomMapInvalid)
	}
	if err := validateStageRoomMapEntries(entries); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.written {
		return ErrStageRoomMapAlreadyWritten
	}
	if m.unusable {
		return fmt.Errorf("%w: the ledger bucket could not be replayed; restart after repairing it", ErrStageRoomMapInvalid)
	}
	cp := make(map[string]string, len(entries))
	for k, v := range entries {
		cp[k] = v
	}
	now := m.now()
	if m.workspaceRoot != "" {
		bucket := stageRoomMapBucketLock(stageRoomMapBucketPath(m.workspaceRoot))
		bucket.Lock()
		defer bucket.Unlock()
		// The bucket decides, not this instance: another StageRoomMap on the
		// same root may have written since this one was opened.
		if cur, err := OpenStageRoomMap(m.workspaceRoot); err != nil {
			return fmt.Errorf("%w: the ledger bucket cannot be replayed: %v", ErrStageRoomMapInvalid, err)
		} else if cur.Written() {
			return ErrStageRoomMapAlreadyWritten
		}
		by := strings.TrimSpace(writtenBy)
		if len(by) > 200 {
			by = by[:200]
		}
		env := &EventEnvelope{
			HashedPayload: EventPayload{
				Type:      StageRoomMapEventType,
				Timestamp: now.Format(time.RFC3339),
				SessionID: StageRoomMapLedgerBucket,
				Data: map[string]interface{}{
					"entries":    cp,
					"count":      len(cp),
					"written_by": by,
				},
			},
			Metadata: EventMetadata{Source: "stage-room-map"},
		}
		if err := m.appendEvent(m.workspaceRoot, StageRoomMapLedgerBucket, env); err != nil {
			return fmt.Errorf("%w: %v", ErrStageRoomMapLedgerAppendFailed, err)
		}
	}
	m.entries, m.written, m.writtenAt, m.writtenBy = cp, true, now, strings.TrimSpace(writtenBy)
	return nil
}

// OpenStageRoomMap replays the bucket. No bucket is the "no map yet" state.
// A bucket that cannot be read, or that holds a malformed or a second write,
// also yields "no map yet", with the reason logged and returned as err: the
// Stage then serves no room rather than a map nobody can vouch for.
func OpenStageRoomMap(workspaceRoot string) (*StageRoomMap, error) {
	m := NewStageRoomMap(workspaceRoot)
	if workspaceRoot == "" {
		return m, nil
	}
	path := stageRoomMapBucketPath(workspaceRoot)
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return m, nil
		}
		slog.Error("stage-room-map: bucket unreadable; serving no rooms", "err", err)
		m.unusable = true
		return m, fmt.Errorf("open stage-room-map ledger: %w", err)
	}
	defer f.Close()
	var got map[string]string
	var at time.Time
	var by string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 64*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var env EventEnvelope
		if err := json.Unmarshal([]byte(line), &env); err != nil || env.HashedPayload.Type != StageRoomMapEventType {
			slog.Error("stage-room-map: unreadable line in bucket; serving no rooms")
			m.unusable = true
			return m, fmt.Errorf("stage-room-map ledger: unreadable line")
		}
		raw, _ := env.HashedPayload.Data["entries"].(map[string]interface{})
		entries := make(map[string]string, len(raw))
		for k, v := range raw {
			s, ok := v.(string)
			if !ok {
				slog.Error("stage-room-map: non-string entry in bucket; serving no rooms")
				m.unusable = true
				return m, fmt.Errorf("stage-room-map ledger: bad entry")
			}
			entries[k] = s
		}
		if validateStageRoomMapEntries(entries) != nil {
			slog.Error("stage-room-map: invalid map in bucket; serving no rooms")
			m.unusable = true
			return m, fmt.Errorf("stage-room-map ledger: invalid map")
		}
		if got != nil {
			slog.Error("stage-room-map: bucket holds more than one write; serving no rooms")
			m.unusable = true
			return m, fmt.Errorf("stage-room-map ledger: more than one write")
		}
		got = entries
		at, _ = time.Parse(time.RFC3339, env.HashedPayload.Timestamp)
		by, _ = env.HashedPayload.Data["written_by"].(string)
	}
	if err := sc.Err(); err != nil {
		slog.Error("stage-room-map: bucket scan failed; serving no rooms", "err", err)
		m.unusable = true
		return m, fmt.Errorf("scan stage-room-map ledger: %w", err)
	}
	if got != nil {
		m.entries, m.written, m.writtenAt, m.writtenBy = got, true, at, by
	}
	return m, nil
}
