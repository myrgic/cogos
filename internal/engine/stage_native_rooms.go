// stage_native_rooms.go — the rooms create_room made in the kernel, beside
// the imported map (stage_room_map.go).
//
// Why a bucket of its own. The map's bucket is one written event per import
// attempt, and a binary that meets an event type it does not know there serves
// no room at all. A room added to it would therefore need either a new event
// type, which empties the Stage of a kernel rolled back to the previous build,
// or a retire and a rewrite under an attempt the importer never made. So a
// native room is written to .cog/ledger/stage-native-rooms/events.jsonl, which
// an older binary never replays: after a rollback the map is byte for byte
// what the importer wrote, every imported room is served, and the native rooms
// are merely absent until the kernel is rolled forward again.
//
// Two events, so a crash leaves nothing in the way:
//
//	stage.native_room.reserved {room, request, private, created_by}
//	stage.native_room.created  {room, kernel_room}
//
// room is the id a seat knows (6 hex characters, as an imported room's). The
// reservation comes first, then the kernel room, through CreateRoom with room
// as its alias (the genesis is recorded in the rooms bucket as for any other
// room), then the created event, and only then is the room served. request is
// a hash of the seat and its request_id, "" when it gave none. A repeat of a
// request that stopped part-way takes up its reservation, and the alias finds
// a kernel room the first try already made; a reservation nobody repeats
// stays unserved. The last reservation of a request is the one that counts.
//
// The state is served through StageRoomMap, only while a map is current:
// "no map" stays the empty Stage. Replay fails closed for the native rooms
// alone, with the map's rules on a torn final fragment, and writes take the
// map's locks and re-read the map under them.
package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/myrgic/cogos/internal/providers/room"
)

// StageNativeRoomsLedgerBucket is the reserved ledger bucket of the native
// rooms.
const StageNativeRoomsLedgerBucket = "stage-native-rooms"

const (
	stageNativeRoomReservedEventType = "stage.native_room.reserved"
	stageNativeRoomCreatedEventType  = "stage.native_room.created"
)

var (
	errStageNativeRoomNoMap = errors.New("stage native rooms: no room map is current")
	errStageNativeRoomCap   = errors.New("stage native rooms: the seat is at its creation cap")
	// errStageNativeRoomsFull: maxStageRoomMapRooms rooms are finished.
	errStageNativeRoomsFull = errors.New("stage native rooms: the most rooms there may be are made")
	// errStageNativeRoomGone: the request's room was finished, but the board
	// does not hold it, as after a boot that read the rooms ledger in part.
	errStageNativeRoomGone  = errors.New("stage native rooms: the request's kernel room is not on the board")
	errStageNativeRoomTitle = errors.New("stage native rooms: the request made a room with another title")
	// errStageNativeRoomsDamaged: a bucket cannot be replayed; only a repair
	// by hand changes that.
	errStageNativeRoomsDamaged = errors.New("stage native rooms: a ledger bucket cannot be replayed")
)

var stageNativeRoomIDRe = regexp.MustCompile(`^[0-9a-f]{6}$`)

// newStageRoomID draws a room id (a var so a test can force a collision).
var newStageRoomID = func() string { return stageRandHex(3) }

type stageNativeRoom struct {
	kernelRoom string // "" while only reserved
	access     StageRoomAccess
}

// stageNativeRooms is the replayed bucket. A published value is never
// changed; a writer works on its own copy.
type stageNativeRooms struct {
	rooms     map[string]stageNativeRoom // room id -> room
	byRequest map[string]string          // request hash -> its last reservation
}

func newStageNativeRooms() *stageNativeRooms {
	return &stageNativeRooms{rooms: map[string]stageNativeRoom{}, byRequest: map[string]string{}}
}

// made returns a room whose creation finished.
func (s *stageNativeRooms) made(id string) (stageNativeRoom, bool) {
	n, ok := s.rooms[id]
	if !ok || n.kernelRoom == "" {
		return stageNativeRoom{}, false
	}
	return n, true
}

// finished counts the rooms whose creation finished.
func (s *stageNativeRooms) finished() int {
	n := 0
	for id := range s.rooms {
		if _, ok := s.made(id); ok {
			n++
		}
	}
	return n
}

// apply folds one event, or says why it cannot follow the ones before it.
func (s *stageNativeRooms) apply(eventType string, data map[string]interface{}) error {
	id, _ := data["room"].(string)
	if !stageNativeRoomIDRe.MatchString(id) {
		return errors.New("missing or malformed room id")
	}
	n, known := s.rooms[id]
	switch eventType {
	case stageNativeRoomReservedEventType:
		request, okR := data["request"].(string)
		private, okP := data["private"].(bool)
		by, okB := data["created_by"].(string)
		if known || !okR || !okP || !okB {
			return errors.New("malformed or repeated reservation")
		}
		s.rooms[id] = stageNativeRoom{access: StageRoomAccess{Private: private, CreatedBy: by}}
		if request != "" {
			s.byRequest[request] = id
		}
	case stageNativeRoomCreatedEventType:
		kernelRoom, _ := data["kernel_room"].(string)
		if !known || n.kernelRoom != "" || !validStageRoomMapID(kernelRoom) {
			return errors.New("created event that no reservation is waiting for")
		}
		n.kernelRoom = kernelRoom
		s.rooms[id] = n
	default:
		return errors.New("unknown event type")
	}
	return nil
}

func stageNativeRoomsBucketPath(workspaceRoot string) string {
	return filepath.Join(workspaceRoot, ".cog", "ledger", StageNativeRoomsLedgerBucket, "events.jsonl")
}

// replayStageNativeRooms folds the bucket. No bucket is no native room; a
// line that cannot be placed is an error, logged, except a torn final
// fragment, which is returned for the writer that will cut it.
func replayStageNativeRooms(workspaceRoot string) (*stageNativeRooms, stageRoomMapTornTail, error) {
	s := newStageNativeRooms()
	path := stageNativeRoomsBucketPath(workspaceRoot)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return s, stageRoomMapTornTail{}, nil
		}
		slog.Error("stage-native-rooms: bucket unreadable; serving no native room", "err", err)
		return nil, stageRoomMapTornTail{}, fmt.Errorf("read stage-native-rooms ledger: %w", err)
	}
	lines, torn := stageRoomMapLines(raw)
	for i, line := range lines {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var env EventEnvelope
		err := json.Unmarshal(line, &env)
		if err == nil {
			err = s.apply(env.HashedPayload.Type, env.HashedPayload.Data)
		}
		if err != nil {
			slog.Error("stage-native-rooms: bucket cannot be replayed; serving no native room", "line", i+1, "err", err)
			return nil, stageRoomMapTornTail{}, fmt.Errorf("stage-native-rooms ledger line %d: %w", i+1, err)
		}
	}
	if torn.bytes > 0 {
		slog.Warn("stage-native-rooms: ignoring a torn final fragment; the next create cuts it off", "path", path, "bytes", torn.bytes)
	}
	return s, torn, nil
}

// openNative returns the map, a private copy of the native rooms to work on
// and an append that records an event and folds it in. With a workspace root
// both are fresh replays, taken under the map bucket's locks, which release
// gives back, so what another instance wrote is seen. The caller holds
// m.writeMu.
func (m *StageRoomMap) openNative() (st stageRoomMapState, cur *stageNativeRooms, record func(string, map[string]interface{}) error, release func(), err error) {
	if m.workspaceRoot == "" {
		cur = &stageNativeRooms{rooms: maps.Clone(m.native.rooms), byRequest: maps.Clone(m.native.byRequest)}
		return m.st, cur, cur.apply, func() {}, nil
	}
	bucket := stageRoomMapBucketLock(stageRoomMapBucketPath(m.workspaceRoot))
	bucket.Lock()
	fl, err := lockStageRoomMapBucket(m.workspaceRoot)
	if err != nil {
		bucket.Unlock()
		return st, nil, nil, nil, fmt.Errorf("bucket lock: %w", err)
	}
	release = func() { fl.Release(); bucket.Unlock() }
	st, err = replayStageRoomMap(m.workspaceRoot)
	var torn stageRoomMapTornTail
	if err == nil {
		cur, torn, err = replayStageNativeRooms(m.workspaceRoot)
	}
	if err != nil {
		release()
		return st, nil, nil, nil, fmt.Errorf("%w: %v", errStageNativeRoomsDamaged, err)
	}
	record = func(eventType string, data map[string]interface{}) error {
		if torn.bytes > 0 {
			if err := stageRoomMapCutTornTail(stageNativeRoomsBucketPath(m.workspaceRoot), torn.bodyLen); err != nil {
				return fmt.Errorf("cut torn final fragment: %w", err)
			}
			torn = stageRoomMapTornTail{}
		}
		env := &EventEnvelope{
			HashedPayload: EventPayload{Type: eventType, Timestamp: m.now().Format(time.RFC3339),
				SessionID: StageNativeRoomsLedgerBucket, Data: data},
			Metadata: EventMetadata{Source: "stage-native-rooms"},
		}
		if err := m.appendEvent(m.workspaceRoot, StageNativeRoomsLedgerBucket, env); err != nil {
			return err
		}
		return cur.apply(eventType, data)
	}
	return st, cur, record, release, nil
}

// CreateNative makes a room titled title on board, owned as an imported room
// is and private to the creator mark, and serves it. request (a hash, ""
// for none) makes it idempotent: the room an earlier call finished under it
// is returned with created false, and errStageNativeRoomTitle refuses it to a
// repeat with another title. admit is asked just before a room is made; false
// is errStageNativeRoomCap. created is true once the kernel room exists, also
// beside an error. The whole call holds the writer mutex, so two calls with
// one request make one room.
func (m *StageRoomMap) CreateNative(board *RoomBoardStore, title, request, mark string, admit func() bool) (ref StageRoomRef, created bool, err error) {
	if m == nil || board == nil {
		return ref, false, errStageNativeRoomNoMap
	}
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	// Only a holder of writeMu changes m.st and m.native, so both are read
	// here without mu.
	if m.st.attempt == "" {
		return ref, false, errStageNativeRoomNoMap
	}
	st, cur, record, release, err := m.openNative()
	if err != nil {
		return ref, false, err
	}
	defer release()
	if st.attempt == "" { // retired since, through another instance
		return ref, false, errStageNativeRoomNoMap
	}
	defer func() { // whatever was recorded is the state, a reservation included
		m.mu.Lock()
		m.st, m.native = st, cur
		m.mu.Unlock()
	}()

	id := cur.byRequest[request]
	if _, mapped := st.entries[id]; mapped {
		id = "" // a later import took the id; the request gets a new room
	}
	if n, ok := cur.made(id); ok {
		switch name, live := board.genesisTitle(n.kernelRoom); {
		case !live:
			return ref, false, errStageNativeRoomGone
		case name != title:
			return ref, false, errStageNativeRoomTitle
		}
		return StageRoomRef{PythonID: id, KernelID: n.kernelRoom, Title: title}, false, nil
	}
	// What would fail after the reservation is refused before it.
	if !board.canAuthor() {
		return ref, false, ErrRoomUnavailable
	}
	if cur.finished() >= maxStageRoomMapRooms {
		return ref, false, errStageNativeRoomsFull
	}
	if !admit() {
		return ref, false, errStageNativeRoomCap
	}
	// A reservation to take up: its alias is free, or on the room the first
	// try made. Any other holder of the alias is not this seat's to be given.
	owner, entries, held := board.aliasHolder(id)
	if held && (owner != stageRelayPerson || entries != 1) {
		id, held = "", false
	}
	if id == "" {
		if id, err = freeStageRoomID(st, cur, board); err != nil {
			return ref, false, err
		}
		if err := record(stageNativeRoomReservedEventType, map[string]interface{}{
			"room": id, "request": request, "private": true, "created_by": mark}); err != nil {
			return ref, false, fmt.Errorf("reserve: %w", err)
		}
	}
	kernelRoom, made, err := board.CreateRoom(id, title, RoomCaller{Actor: stageRelayPerson})
	if err != nil {
		return ref, false, err
	}
	if !made {
		if !held {
			return ref, false, errors.New("the alias was claimed by another caller")
		}
		if name, _ := board.genesisTitle(kernelRoom); name != title {
			return ref, false, errStageNativeRoomTitle // the first try's title
		}
	}
	if err := record(stageNativeRoomCreatedEventType, map[string]interface{}{"room": id, "kernel_room": kernelRoom}); err != nil {
		return ref, true, fmt.Errorf("record: %w", err)
	}
	return StageRoomRef{PythonID: id, KernelID: kernelRoom, Title: title}, true, nil
}

// freeStageRoomID draws an id no room has or had: not in any map ever
// written, the native rooms, or the board's aliases, and not Home's.
func freeStageRoomID(st stageRoomMapState, cur *stageNativeRooms, board *RoomBoardStore) (string, error) {
	for range 100 {
		id := newStageRoomID()
		_, native := cur.rooms[id]
		_, _, aliased := board.aliasHolder(id)
		if !native && !aliased && !st.named[id] && id != stageEventsHomeRoom {
			return id, nil
		}
	}
	return "", errors.New("no free room id")
}

// canAuthor reports whether this node has the key a new room is signed with.
func (st *RoomBoardStore) canAuthor() bool {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.key != nil && st.key.priv != nil
}

// genesisTitle returns the title a live room was made with: a later spec
// carries none.
func (st *RoomBoardStore) genesisTitle(roomID string) (title string, live bool) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	rec := st.rooms[roomID]
	if rec == nil || rec.spec == nil {
		return "", false
	}
	for _, e := range rec.entries {
		if e.Kind == room.KindGenesis {
			title, _ = e.Body["name"].(string)
			break
		}
	}
	return title, true
}

// aliasHolder returns the owner and entry count of the live room that carries
// alias.
func (st *RoomBoardStore) aliasHolder(alias string) (owner string, entries int, ok bool) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	rec := st.rooms[st.aliases[alias]]
	if rec == nil {
		return "", 0, false
	}
	if rec.spec != nil {
		owner = rec.spec.Owner
	}
	return owner, len(rec.entries), true
}
