// stage_room_map.go — the Python room id to kernel room map the Stage doors
// read (amendment two-tracks §5.5 "the kernel with no Stage rooms", §5.6 "the
// room map", §5.7 rollback).
//
// "Empty" is a state of this map, not a property of the room store. The
// importer writes each attempt's rooms under attempt-scoped aliases
// (<attempt>/<rid>) in the kernel's generic room store, and those rooms are
// visible to any native caller of that store (RoomBoardStore.List). The
// native stage tools must not follow them: a seat sees a room only when this
// map names it. Until a map has been written, and again after it is retired,
// no room is reachable through the stage tool set at all, whatever the
// generic store holds. That also keeps a failed import attempt inert: nothing
// routes to its rooms.
//
// Lifecycle: an append-only state machine per attempt. The bucket is the
// reserved ledger bucket .cog/ledger/stage-room-map/events.jsonl and holds two
// kinds of event, each carrying the importer attempt id (the same lowercase
// hex 8 to 64 characters as connector bindings, connectorBindingAttemptRe):
//
//	stage.room_map.written {attempt, entries, count, written_by, access?}
//
// access (WriteWithAccess) is each room's visibility record, StageRoomAccess:
// {archived, private, created_by}. A binary older than access ignores the
// field and serves every mapped room; this one hides a room with no record.
//
//	stage.room_map.retired {attempt}
//
// The state is "no current map" or "map of attempt A is current":
//
//	Write(A, map)   allowed only with no current map and A neither written nor
//	                retired before. With a map current it is refused with
//	                ErrStageRoomMapAlreadyWritten whatever the attempt; for a
//	                retired A it is refused with ErrStageRoomMapAttemptRetired.
//	Retire(A)       A is the current attempt: the Stage is empty again, every
//	                binding refuses exactly as before any map. A never wrote (and
//	                no map is current): A is marked retired so a Write still in
//	                flight for it is refused; this is how a rollback before the
//	                map step fences a late write. A already retired: nothing is
//	                appended, nil is returned. A is not the current attempt while
//	                a map is current: refused (ErrStageRoomMapNotCurrent),
//	                nothing changes.
//
// A retired attempt never writes again. A retry after a rollback is a fresh
// attempt with its own id and its own aliases, so it writes its own map; the
// rolled-back attempt's rooms stay in the room store, unreferenced (§5.7:
// rollback deletes nothing).
//
// Who calls what (candidate only: nothing in the importer calls either yet).
// The importer's operator step calls Write after G2 (import verified) and
// before G3-P, in-process; there is no HTTP route that writes it. The same
// step calls Retire(attempt) when it rolls an attempt back. The importer
// reaches the map through Server.StageRoomMap, which returns one cached
// instance: a Retire through it is visible to the Stage resolver on its next
// call (stage_empty_backend.go). A different StageRoomMap value opened on the
// same root learns of another instance's change only when it is reopened or
// when it writes itself; do not keep a second long-lived instance.
//
// Replay and fail closed. OpenStageRoomMap replays the whole bucket through
// the same state machine and serves the last written map whose attempt is not
// retired. Any sequence the state machine could not have produced leaves the
// map in the "no map yet" state with Write and Retire refused
// (ErrStageRoomMapInvalid) and the reason logged: two unretired writes, a
// written event for a retired attempt, a retire of an attempt that is neither
// current nor new while a map is current, a second retire of one attempt, an
// event with a missing or malformed attempt, an unknown event type, a line
// that does not parse, an invalid map. The Stage is then empty, never wrongly
// populated.
//
// The one thing spared is a torn final fragment: bytes after the last newline
// that are not JSON, the trace of an append cut short by a crash. Its Write or
// Retire never returned success and no reader ever saw it (the event is
// appended before memory changes), so replay logs it and serves the state of
// the whole lines before it. Replay does not touch the file: it holds no lock,
// and another process's append in flight looks the same. The next Write or
// Retire that has an event to append cuts the fragment off first, under the
// bucket's file lock, where no other writer can be mid-append; if it were
// left, the ledger would end it with a newline before appending, and the
// fragment would become an unreadable line in the middle of the bucket, fatal
// to every later replay. A call that is refused, or has nothing to append,
// leaves the fragment where it is. Nothing else unterminated is spared: a
// final line with no newline that is JSON is replayed like any other line
// (the ledger's newline then completes it), and an unreadable line that ends
// in a newline, wherever it is, still fails closed.
//
// Legacy events. The format merged before this one wrote stage.room_map.written
// with no attempt. No production bucket holds one (nothing called Write), so a
// written event with no attempt is treated as malformed and fails closed, like
// any other event the state machine cannot place. An operator who finds one
// must repair the bucket by hand rather than have the kernel guess an attempt
// for it.
//
// One-way format. A binary older than this change reads any event type but
// stage.room_map.written as an unreadable line, so against a bucket holding a
// retire event it serves no room and refuses every write: it fails closed but
// cannot follow a retry, and it knows nothing of attempts. Do not run an older
// binary against a bucket that holds these events; roll forward instead.
//
// Durability follows the other stores: each transition is an event appended
// BEFORE memory changes, so a failed append leaves memory, and the bucket,
// as they were.
//
// Cross-process safety. Write and Retire re-read the bucket and append under
// three layers: the instance's own writer mutex, a process-wide mutex keyed by the
// bucket path (two instances on one root in one process), and an exclusive
// advisory file lock (pkg/filelock: flock on Unix, LockFileEx on Windows) on
// events.jsonl.lock beside the events file (a second kernel process on the
// same root). The lock file is separate from events.jsonl, so replay never
// reads it; the reserved-bucket guard (ledger.go) keys on the bucket name, not
// its contents. Reads (replay) do not take the lock.
//
// Readers never wait on a writer. Lookup and the other readers take only the
// state lock (mu), which a transition holds just long enough to swap in the
// state it already appended. The wait for the bucket's locks (up to
// stageRoomMapLockTimeout when another process holds the file lock), the
// replay and the append all happen under the writer mutex alone, so a seat's
// lookup is answered from the current state while a Write or Retire waits.
//
// Rooms made in the kernel. create_room's rooms are not in this bucket: they
// live in a bucket of their own (stage_native_rooms.go), which this one never
// mentions, so its format is unchanged. Lookup, Access and PythonRoomIDs
// answer for both. A native room is served only while a map is current, and a
// room the map names always wins over a native one with the same id.
package engine

import (
	"bytes"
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

	"github.com/myrgic/cogos/pkg/filelock"
)

// StageRoomMapLedgerBucket is the reserved ledger bucket of the map.
const StageRoomMapLedgerBucket = "stage-room-map"

// StageRoomMapEventType is the ledger event type of a write.
const StageRoomMapEventType = "stage.room_map.written"

// StageRoomMapRetiredEventType is the ledger event type of a retire.
const StageRoomMapRetiredEventType = "stage.room_map.retired"

// maxStageRoomMapRooms bounds the map. The live Stage holds well under a
// thousand rooms; the bound only stops a runaway caller.
const maxStageRoomMapRooms = 20000

// stageRoomMapLockTimeout bounds the wait for the bucket's file lock (a var so
// a test can shorten it).
var stageRoomMapLockTimeout = 10 * time.Second

var (
	// ErrStageRoomMapAlreadyWritten refuses a write while a map is current.
	ErrStageRoomMapAlreadyWritten = errors.New("stage room map: already written")
	// ErrStageRoomMapInvalid refuses an empty, oversized or malformed map or
	// attempt id, and any call on a bucket that cannot be replayed.
	ErrStageRoomMapInvalid = errors.New("stage room map: invalid entries")
	// ErrStageRoomMapLedgerAppendFailed leaves the state unchanged.
	ErrStageRoomMapLedgerAppendFailed = errors.New("stage room map: ledger append failed")
	// ErrStageRoomMapAttemptRetired refuses a write under a retired attempt.
	ErrStageRoomMapAttemptRetired = errors.New("stage room map: attempt was retired")
	// ErrStageRoomMapNotCurrent refuses to retire an attempt other than the
	// current map's while a map is current.
	ErrStageRoomMapNotCurrent = errors.New("stage room map: attempt is not the current map's")
)

// StageRoomAccess is what the Python Stage decided a room's visibility by,
// carried with the map so the native tools apply the same rule
// (mcp_connector.py _attachable and _created_by_claude_web, rooms.py
// archive_room). The importer reads it from the stopped STATE at publish
// time: Archived is the room's archived flag, Private its prefs["private"]
// (Python truthiness) and CreatedBy its prefs["created_by"] mark, the hand-over
// of a private room to the connector that created it. The room metadata store
// keeps prefs only in its legacy bag, which by rule has no reader, so the map
// is where the kernel learns them.
//
// A room the map names with no access record is hidden: fail closed.
type StageRoomAccess struct {
	Archived  bool
	Private   bool
	CreatedBy string
}

// stageRoomMapState is the pure state machine. attempt "" is "no current map".
type stageRoomMapState struct {
	attempt   string
	entries   map[string]string // python room id -> kernel room id
	access    map[string]StageRoomAccess
	writtenAt time.Time
	writtenBy string
	wrote     map[string]bool // every attempt that has written
	retired   map[string]bool
	named     map[string]bool // every room id any map named, retired ones included
}

func newStageRoomMapState() stageRoomMapState {
	return stageRoomMapState{wrote: map[string]bool{}, retired: map[string]bool{}, named: map[string]bool{}}
}

// checkWrite says whether attempt may write now.
func (s *stageRoomMapState) checkWrite(attempt string) error {
	switch {
	case s.attempt != "":
		return ErrStageRoomMapAlreadyWritten
	case s.retired[attempt]:
		return ErrStageRoomMapAttemptRetired
	case s.wrote[attempt]:
		return fmt.Errorf("%w: attempt wrote before", ErrStageRoomMapInvalid)
	}
	return nil
}

func (s *stageRoomMapState) applyWrite(attempt string, entries map[string]string, access map[string]StageRoomAccess, at time.Time, by string) {
	s.attempt, s.entries, s.access, s.writtenAt, s.writtenBy = attempt, entries, access, at, by
	s.wrote[attempt] = true
	for id := range entries {
		s.named[id] = true
	}
}

// checkRetire says whether a retire event must be appended (noop false), is
// already satisfied (noop true), or is refused.
func (s *stageRoomMapState) checkRetire(attempt string) (noop bool, err error) {
	if s.retired[attempt] {
		return true, nil
	}
	if s.attempt != "" && s.attempt != attempt {
		return false, ErrStageRoomMapNotCurrent
	}
	return false, nil
}

func (s *stageRoomMapState) applyRetire(attempt string) {
	if s.attempt == attempt {
		s.attempt, s.entries, s.access, s.writtenAt, s.writtenBy = "", nil, nil, time.Time{}, ""
	}
	s.retired[attempt] = true
}

// StageRoomMap holds the Python room id to kernel room id map of the current
// attempt, or the state "no map yet". The zero value is not usable; use
// NewStageRoomMap or OpenStageRoomMap. A nil *StageRoomMap reads as "no map
// yet".
type StageRoomMap struct {
	// writeMu serialises Write and Retire on this instance. It is held for
	// the whole transition, the bucket lock wait included. It is taken before
	// mu and never while mu is held.
	writeMu sync.Mutex
	// mu guards st and native. Readers hold it for one read; a transition holds it only
	// to check and change an in-memory map, or to swap in a state whose event
	// is already in the bucket. It is never held across the bucket's locks.
	mu            sync.RWMutex
	st            stageRoomMapState
	native        *stageNativeRooms // rooms made in the kernel; replaced, never changed
	workspaceRoot string            // "" = in memory only
	appendEvent   identityGrantAppendFunc
	now           func() time.Time
	// unusable is set by OpenStageRoomMap when the bucket could not be
	// trusted: Write and Retire are then refused, so a bad bucket is never
	// appended to.
	unusable bool
}

// NewStageRoomMap returns an empty map in the "no map yet" state.
// workspaceRoot "" keeps the map in memory only.
func NewStageRoomMap(workspaceRoot string) *StageRoomMap {
	return &StageRoomMap{
		st:            newStageRoomMapState(),
		native:        newStageNativeRooms(),
		workspaceRoot: workspaceRoot,
		appendEvent:   appendReservedLedgerEvent,
		now:           func() time.Time { return time.Now().UTC() },
	}
}

// Written reports whether a map is current (written and not retired). While
// none is, the stage tool set serves no room.
func (m *StageRoomMap) Written() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.st.attempt != ""
}

// CurrentAttempt is the attempt id of the current map, "" when none is.
func (m *StageRoomMap) CurrentAttempt() string {
	if m == nil {
		return ""
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.st.attempt
}

// Lookup returns the kernel room a Python room id maps to. It answers false
// for every id while no map is current, and for an id that neither the map nor
// a finished native room carries.
func (m *StageRoomMap) Lookup(pythonRoomID string) (kernelRoom string, ok bool) {
	if m == nil {
		return "", false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.st.attempt == "" {
		return "", false
	}
	if kernelRoom, ok = m.st.entries[pythonRoomID]; ok {
		return kernelRoom, true
	}
	n, ok := m.native.made(pythonRoomID)
	return n.kernelRoom, ok
}

// Access returns the visibility record the current map carries for a Python
// room id. ok is false while no map is current and for a room written without
// one; such a room is hidden (fail closed).
func (m *StageRoomMap) Access(pythonRoomID string) (StageRoomAccess, bool) {
	if m == nil {
		return StageRoomAccess{}, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.st.attempt == "" {
		return StageRoomAccess{}, false
	}
	if _, mapped := m.st.entries[pythonRoomID]; mapped {
		a, ok := m.st.access[pythonRoomID]
		return a, ok
	}
	n, ok := m.native.made(pythonRoomID)
	return n.access, ok
}

// PythonRoomIDs returns the room ids the current map names and those of the
// native rooms, sorted. It is empty while no map is current.
func (m *StageRoomMap) PythonRoomIDs() []string {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.st.attempt == "" {
		return nil
	}
	ids := make([]string, 0, len(m.st.entries))
	for id := range m.st.entries {
		ids = append(ids, id)
	}
	for id := range m.native.rooms {
		_, mapped := m.st.entries[id]
		if _, ok := m.native.made(id); ok && !mapped {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// Len is the number of rooms the current map names (0 when none is current).
// Native rooms are not counted.
func (m *StageRoomMap) Len() int {
	if m == nil {
		return 0
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.st.entries)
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

func validateStageRoomMapAttempt(attempt string) error {
	if !connectorBindingAttemptRe.MatchString(attempt) {
		return fmt.Errorf("%w: attempt id must be 8 to 64 lowercase hex characters", ErrStageRoomMapInvalid)
	}
	return nil
}

// stageRoomMapBucketPath is the bucket file of the map.
func stageRoomMapBucketPath(workspaceRoot string) string {
	return filepath.Join(workspaceRoot, ".cog", "ledger", StageRoomMapLedgerBucket, "events.jsonl")
}

// stageRoomMapBucketLocks holds one mutex per bucket path, for the life of
// the process: the in-process layer of the bucket lock (two StageRoomMap
// values on one root). The cross-process layer is the file lock taken under
// it (lockStageRoomMapBucket). The set of paths is tiny and never shrinks.
var stageRoomMapBucketLocks sync.Map // cleaned bucket path -> *sync.Mutex

func stageRoomMapBucketLock(path string) *sync.Mutex {
	mu, _ := stageRoomMapBucketLocks.LoadOrStore(filepath.Clean(path), new(sync.Mutex))
	return mu.(*sync.Mutex)
}

// lockStageRoomMapBucket takes the bucket's exclusive file lock, on
// events.jsonl.lock beside the events file (the directory is created if
// absent, as the ledger append would). The caller already holds the
// process-wide bucket mutex and releases the returned lock.
func lockStageRoomMapBucket(workspaceRoot string) (*filelock.FileLock, error) {
	path := stageRoomMapBucketPath(workspaceRoot)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create bucket dir: %w", err)
	}
	return filelock.Acquire(path+".lock", stageRoomMapLockTimeout)
}

func stageRoomMapEnvelope(eventType string, now time.Time, data map[string]interface{}) *EventEnvelope {
	return &EventEnvelope{
		HashedPayload: EventPayload{
			Type:      eventType,
			Timestamp: now.Format(time.RFC3339),
			SessionID: StageRoomMapLedgerBucket,
			Data:      data,
		},
		Metadata: EventMetadata{Source: "stage-room-map"},
	}
}

// Write records the map of an import attempt. attempt is the importer's
// attempt id (lowercase hex, 8 to 64 characters); entries maps each Python
// room id to the kernel room it was imported as; writtenBy is a short label
// for the ledger (the operator step's name).
//
// Allowed only when no map is current and attempt has neither written nor
// been retired: with a map current it returns ErrStageRoomMapAlreadyWritten
// whatever the attempt, for a retired attempt ErrStageRoomMapAttemptRetired,
// and ErrStageRoomMapInvalid for a bad attempt or map or a bucket that
// cannot be replayed. With a workspace root, the bucket decides, not this
// instance: under the bucket's locks Write re-reads the bucket, so another
// StageRoomMap, or another kernel process, on the same root is seen. The
// ledger append happens first; on failure the state stays as it was and the
// error wraps ErrStageRoomMapLedgerAppendFailed. Write does not publish the
// event to live subscribers: nothing subscribes to this bucket.
//
// Write carries no visibility record, so every room it names is hidden from
// the native tools (fail closed); the importer publishes with WriteWithAccess.
func (m *StageRoomMap) Write(attempt string, entries map[string]string, writtenBy string) error {
	return m.WriteWithAccess(attempt, entries, nil, writtenBy)
}

// validateStageRoomMapAccess refuses a record for a room the map does not
// name, or an oversized mark.
func validateStageRoomMapAccess(entries map[string]string, access map[string]StageRoomAccess) error {
	for py, a := range access {
		if _, ok := entries[py]; !ok {
			return fmt.Errorf("%w: an access record names a room the map does not", ErrStageRoomMapInvalid)
		}
		if len(a.CreatedBy) > 512 {
			return fmt.Errorf("%w: a created_by mark is too long", ErrStageRoomMapInvalid)
		}
	}
	return nil
}

// WriteWithAccess is Write with each room's visibility record
// (StageRoomAccess). The records go into the same written event, under
// "access", and are replayed with the map. A room with no record is hidden.
func (m *StageRoomMap) WriteWithAccess(attempt string, entries map[string]string, access map[string]StageRoomAccess, writtenBy string) error {
	if m == nil {
		return fmt.Errorf("%w: no store", ErrStageRoomMapInvalid)
	}
	if err := validateStageRoomMapAttempt(attempt); err != nil {
		return err
	}
	if err := validateStageRoomMapEntries(entries); err != nil {
		return err
	}
	if err := validateStageRoomMapAccess(entries, access); err != nil {
		return err
	}
	cp := make(map[string]string, len(entries))
	for k, v := range entries {
		cp[k] = v
	}
	acc := make(map[string]StageRoomAccess, len(access))
	accData := make(map[string]interface{}, len(access))
	for k, v := range access {
		acc[k] = v
		accData[k] = map[string]interface{}{"archived": v.Archived, "private": v.Private, "created_by": v.CreatedBy}
	}
	by := strings.TrimSpace(writtenBy)
	if len(by) > 200 {
		by = by[:200]
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	now := m.now()
	return m.transition(func(cur *stageRoomMapState) (*EventEnvelope, bool, error) {
		if err := cur.checkWrite(attempt); err != nil {
			return nil, false, err
		}
		data := map[string]interface{}{
			"attempt":    attempt,
			"entries":    cp,
			"count":      len(cp),
			"written_by": by,
		}
		if len(accData) > 0 {
			data["access"] = accData
		}
		env := stageRoomMapEnvelope(StageRoomMapEventType, now, data)
		return env, false, nil
	}, func(cur *stageRoomMapState) { cur.applyWrite(attempt, cp, acc, now, by) })
}

// Retire ends an attempt: write-ahead event stage.room_map.retired
// {attempt}. If attempt is the current map's, the Stage is empty again
// (every binding refuses as before any map). If attempt never wrote and no
// map is current, it is marked retired so it can never write (a rollback
// before the map step still fences a late write). Retiring an attempt that
// is already retired appends nothing and returns nil. Retiring an attempt
// other than the current one while a map is current returns
// ErrStageRoomMapNotCurrent and changes nothing. A bad attempt id, or a
// bucket that cannot be replayed, is ErrStageRoomMapInvalid. A failed append
// leaves the state as it was (ErrStageRoomMapLedgerAppendFailed).
func (m *StageRoomMap) Retire(attempt string) error {
	if m == nil {
		return fmt.Errorf("%w: no store", ErrStageRoomMapInvalid)
	}
	if err := validateStageRoomMapAttempt(attempt); err != nil {
		return err
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	now := m.now()
	return m.transition(func(cur *stageRoomMapState) (*EventEnvelope, bool, error) {
		noop, err := cur.checkRetire(attempt)
		if err != nil || noop {
			return nil, noop, err
		}
		env := stageRoomMapEnvelope(StageRoomMapRetiredEventType, now, map[string]interface{}{"attempt": attempt})
		return env, false, nil
	}, func(cur *stageRoomMapState) { cur.applyRetire(attempt) })
}

// transition runs one transition. decide checks the state it is given
// and returns the event to append (or noop, or an error); apply moves the
// state after the append succeeded. With a workspace root, decide runs on a
// fresh replay of the bucket, taken under the bucket's locks, and a success
// replaces this instance's state with that replay plus the transition.
//
// The caller holds m.writeMu and not m.mu. m.mu is taken here only around the
// in-memory check-and-apply, or for the final swap, so a reader is never held
// behind the wait for the bucket's locks; until the swap, readers see the
// state from before the transition, which is the state the bucket held until
// the append returned.
func (m *StageRoomMap) transition(decide func(*stageRoomMapState) (*EventEnvelope, bool, error), apply func(*stageRoomMapState)) error {
	if m.workspaceRoot == "" {
		m.mu.Lock()
		defer m.mu.Unlock()
		if _, noop, err := decide(&m.st); err != nil || noop {
			return err
		}
		apply(&m.st)
		return nil
	}
	if m.unusable {
		return fmt.Errorf("%w: the ledger bucket could not be replayed; restart after repairing it", ErrStageRoomMapInvalid)
	}
	bucket := stageRoomMapBucketLock(stageRoomMapBucketPath(m.workspaceRoot))
	bucket.Lock()
	defer bucket.Unlock()
	fl, err := lockStageRoomMapBucket(m.workspaceRoot)
	if err != nil {
		return fmt.Errorf("%w: bucket lock: %v", ErrStageRoomMapLedgerAppendFailed, err)
	}
	defer fl.Release()
	cur, torn, err := replayStageRoomMapBucket(m.workspaceRoot)
	if err != nil {
		return fmt.Errorf("%w: the ledger bucket cannot be replayed: %v", ErrStageRoomMapInvalid, err)
	}
	env, noop, err := decide(&cur)
	if err != nil || noop {
		return err
	}
	if torn.bytes > 0 {
		// Under the file lock no other writer is mid-append, so the fragment
		// is dead; it goes before the ledger's newline can bury it mid-file.
		path := stageRoomMapBucketPath(m.workspaceRoot)
		if err := stageRoomMapCutTornTail(path, torn.bodyLen); err != nil {
			return fmt.Errorf("%w: cut torn final fragment off the bucket: %v", ErrStageRoomMapLedgerAppendFailed, err)
		}
		slog.Warn("stage-room-map: cut a torn final fragment off the bucket before appending",
			"path", path, "bytes", torn.bytes)
	}
	if err := m.appendEvent(m.workspaceRoot, StageRoomMapLedgerBucket, env); err != nil {
		return fmt.Errorf("%w: %v", ErrStageRoomMapLedgerAppendFailed, err)
	}
	apply(&cur)
	m.mu.Lock()
	m.st = cur
	m.mu.Unlock()
	return nil
}

// stageRoomMapTornTail describes a torn final fragment of the bucket: bodyLen
// is the length of the whole lines before it (where a cut truncates to) and
// bytes the fragment's length; bytes 0 means there is none.
type stageRoomMapTornTail struct {
	bodyLen int64
	bytes   int
}

// stageRoomMapCutTornTail truncates the bucket file to bodyLen and fsyncs it
// (a var so a test can make the cut fail). Called only under the bucket's
// file lock.
var stageRoomMapCutTornTail = func(path string, bodyLen int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	if err := f.Truncate(bodyLen); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// stageRoomMapLines splits a bucket into its lines and the torn final
// fragment, if there is one (see the file header).
func stageRoomMapLines(raw []byte) ([][]byte, stageRoomMapTornTail) {
	// body is every newline-terminated line; tail is what follows the last
	// newline (empty when the file ends in one).
	body, tail := raw, []byte(nil)
	if i := bytes.LastIndexByte(raw, '\n'); i < len(raw)-1 {
		body, tail = raw[:i+1], raw[i+1:]
	}
	lines := bytes.Split(body, []byte("\n"))
	if len(body) > 0 {
		lines = lines[:len(lines)-1] // Split yields one empty element after the final newline
	}
	trimmed := bytes.TrimSpace(tail)
	if len(trimmed) == 0 {
		return lines, stageRoomMapTornTail{}
	}
	if json.Valid(trimmed) {
		// A whole event still waiting for its newline: an ordinary line.
		return append(lines, trimmed), stageRoomMapTornTail{}
	}
	return lines, stageRoomMapTornTail{bodyLen: int64(len(body)), bytes: len(tail)}
}

// replayStageRoomMap folds the bucket through the state machine. No bucket is
// the empty state. Anything the machine could not have produced is an error
// (and is logged with its reason), except a torn final fragment, which is
// logged and ignored (see the file header).
func replayStageRoomMap(workspaceRoot string) (stageRoomMapState, error) {
	st, _, err := replayStageRoomMapBucket(workspaceRoot)
	return st, err
}

// replayStageRoomMapBucket is replayStageRoomMap that also reports the torn
// final fragment it ignored, for the writer that will cut it. It never
// changes the file.
func replayStageRoomMapBucket(workspaceRoot string) (stageRoomMapState, stageRoomMapTornTail, error) {
	st := newStageRoomMapState()
	none := stageRoomMapTornTail{}
	path := stageRoomMapBucketPath(workspaceRoot)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return st, none, nil
		}
		slog.Error("stage-room-map: bucket unreadable; serving no rooms", "err", err)
		return st, none, fmt.Errorf("read stage-room-map ledger: %w", err)
	}
	bad := func(line int, reason string) (stageRoomMapState, stageRoomMapTornTail, error) {
		slog.Error("stage-room-map: bucket cannot be replayed; serving no rooms", "line", line, "reason", reason)
		return newStageRoomMapState(), none, fmt.Errorf("stage-room-map ledger line %d: %s", line, reason)
	}
	lines, torn := stageRoomMapLines(raw)
	for n, rawLine := range lines {
		n++ // 1-based, as in the file
		line := bytes.TrimSpace(rawLine)
		if len(line) == 0 {
			continue
		}
		var env EventEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			return bad(n, "unreadable line")
		}
		data := env.HashedPayload.Data
		attempt, _ := data["attempt"].(string)
		if env.HashedPayload.Type != StageRoomMapEventType && env.HashedPayload.Type != StageRoomMapRetiredEventType {
			return bad(n, "unknown event type")
		}
		if !connectorBindingAttemptRe.MatchString(attempt) {
			return bad(n, "event with a missing or malformed attempt (a legacy write without one is not served)")
		}
		if env.HashedPayload.Type == StageRoomMapRetiredEventType {
			noop, err := st.checkRetire(attempt)
			if err != nil {
				return bad(n, "retire of an attempt that is not the current map's")
			}
			if noop {
				return bad(n, "second retire of one attempt")
			}
			st.applyRetire(attempt)
			continue
		}
		rawEntries, _ := data["entries"].(map[string]interface{})
		entries := make(map[string]string, len(rawEntries))
		for k, v := range rawEntries {
			s, ok := v.(string)
			if !ok {
				return bad(n, "non-string entry")
			}
			entries[k] = s
		}
		if validateStageRoomMapEntries(entries) != nil {
			return bad(n, "invalid map")
		}
		var access map[string]StageRoomAccess
		if rawAcc, present := data["access"]; present {
			obj, ok := rawAcc.(map[string]interface{})
			if !ok {
				return bad(n, "access is not an object")
			}
			access = make(map[string]StageRoomAccess, len(obj))
			for k, v := range obj {
				rec, ok := v.(map[string]interface{})
				arch, okA := rec["archived"].(bool)
				priv, okP := rec["private"].(bool)
				cb, okC := rec["created_by"].(string)
				if !ok || !okA || !okP || !okC {
					return bad(n, "malformed access record")
				}
				access[k] = StageRoomAccess{Archived: arch, Private: priv, CreatedBy: cb}
			}
			if validateStageRoomMapAccess(entries, access) != nil {
				return bad(n, "invalid access record")
			}
		}
		if err := st.checkWrite(attempt); err != nil {
			if errors.Is(err, ErrStageRoomMapAlreadyWritten) {
				return bad(n, "second write while a map is current")
			}
			return bad(n, "write for an attempt that was retired or wrote before")
		}
		at, _ := time.Parse(time.RFC3339, env.HashedPayload.Timestamp)
		by, _ := data["written_by"].(string)
		st.applyWrite(attempt, entries, access, at, by)
	}
	if torn.bytes > 0 {
		slog.Warn("stage-room-map: ignoring a torn final fragment (no trailing newline, not JSON); "+
			"the next write or retire cuts it off", "path", path, "line", len(lines)+1, "bytes", torn.bytes)
	}
	return st, torn, nil
}

// OpenStageRoomMap replays the bucket. No bucket is the "no map yet" state.
// A bucket that cannot be read, or that holds a sequence the state machine
// could not have produced, also yields "no map yet", with the reason logged
// and returned as err; Write and Retire are then refused, and the Stage
// serves no room rather than a map nobody can vouch for. A torn final
// fragment is not such a bucket: the map of the whole lines is served and
// usable, and the file is left as it is until the next append.
func OpenStageRoomMap(workspaceRoot string) (*StageRoomMap, error) {
	m := NewStageRoomMap(workspaceRoot)
	if workspaceRoot == "" {
		return m, nil
	}
	// A native bucket that cannot be replayed hides the native rooms alone
	// (the reason is logged) and refuses create_room; the map is served.
	if native, _, err := replayStageNativeRooms(workspaceRoot); err == nil {
		m.native = native
	}
	st, err := replayStageRoomMap(workspaceRoot)
	if err != nil {
		m.unusable = true
		return m, err
	}
	m.st = st
	return m, nil
}
