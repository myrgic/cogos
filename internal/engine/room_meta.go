// room_meta.go - the room metadata store (stage-into-kernel campaign, the
// Stage migration's per-room state that is not a board entry).
//
// The room board (room_board.go) holds only signed, append-only board entries
// that the room provider admits and folds. Three things in a Stage room's
// snapshot are not board entries and had no home in the kernel:
//
//  1. Whether the room is archived. Archived is explicit state here, not the
//     absence of recent activity, and only an explicit SetArchived(false)
//     clears it: an import can archive a room but never un-archive one.
//  2. Legacy data (the Stage's work_queue and anything like it): an opaque
//     byte bag per room, keyed by name. The kernel stores and returns the
//     bytes and never parses, interprets or acts on them. They are kept as
//     []byte end to end (base64 in the ledger), so not even a generic JSON
//     walker over ledger events sees a task-shaped object.
//  3. A files index: which BlobStore blobs (by content hash) belong to the
//     room, with their original filename and metadata.
//
// Why a sibling store and not fields on RoomBoardStore: the board's state is
// a pure fold of signed entries, re-verified and re-folded on every rebuild,
// and its fold hash proves a restart folds equally. This metadata is
// kernel-authored, unsigned, mutable (archive/unarchive) and outside the
// fold; mixing it into roomRec would either change the fold hash or create a
// second, unhashed state machine inside the same lock and the same bucket.
// It is keyed by a room id string (a kernel room id or a Stage slug, the same
// shape the ownership record accepts), so an archived Stage room can be
// recorded before, or without, a kernel room existing for it.
//
// Durability follows the ownership record (stage_ownership.go): one event per
// change in a RESERVED ledger bucket (.cog/ledger/room-meta/events.jsonl, so
// no session and no /v1/ledger/append caller can splice into it), appended and
// fsynced BEFORE memory changes. A failed append or fsync breaks the store
// until a restart re-reads the log. Replay is strict and runs every line
// through the same validate/apply code the live path uses; a torn final
// fragment is cut off. Changes are not published to live event subscribers in
// this slice: nothing consumes them yet, and the legacy bag stays off the bus.
//
// Wiring. The Server opens one store at boot (openServerRoomMeta) and holds
// only its files index, read-only (RoomFilesReader, read by the Stage
// connector's list_files, mcp_stage_files.go). The in-process Stage import
// takes its view of the same instance (ServerStageImportMeta), so list_files
// sees an import at once, and so does the connector's upload_file, whose view
// (RoomFilesWriter) can only add a file. No route serves this store. Outside
// the Server, `cogos blobs gc` replays the log read-only for the blobs it
// names (roomFileHashes), and nothing else reads it.
package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// RoomMetaLedgerBucket is the reserved ledger bucket holding room metadata
// changes, at .cog/ledger/room-meta/events.jsonl.
const RoomMetaLedgerBucket = "room-meta"

// RoomMetaEventType is the ledger event type of one metadata change.
const RoomMetaEventType = "room.meta.changed"

// The change ops recorded in the ledger.
const (
	roomMetaOpArchive   = "archive"
	roomMetaOpUnarchive = "unarchive"
	roomMetaOpLegacy    = "legacy"
	roomMetaOpFile      = "file"
	roomMetaOpImport    = "import"
)

// Bounds. Generous for a migration (the live snapshot's biggest work_queue is
// three tasks), small enough that one room cannot bloat the log unboundedly.
const (
	maxRoomMetaLegacyBytes  = 1 << 20 // per legacy value
	maxRoomMetaLegacyKeys   = 64      // per room
	maxRoomMetaFiles        = 100000  // per room
	maxRoomFileNameBytes    = 1024
	maxRoomFileIDBytes      = 128
	maxRoomFileMetaBytes    = 64 << 10
	maxRoomMetaReasonBytes  = 500
	maxRoomMetaChangedBytes = 200
	// maxRoomFileSize is 2^53: the ledger event's data is a map[string]any,
	// so numbers pass through float64 and are exact only up to here.
	maxRoomFileSize = 1 << 53
)

var (
	// ErrRoomMetaInvalid maps to 400: a bad room, key, file record or reason.
	ErrRoomMetaInvalid = errors.New("room meta: invalid request")
	// ErrRoomMetaConflict maps to 409: the write would replace a value an
	// import (or AddFile) may not replace.
	ErrRoomMetaConflict = errors.New("room meta: conflict")
	// ErrRoomMetaBlobMissing maps to 409/422: a file record names a blob the
	// configured BlobStore does not hold.
	ErrRoomMetaBlobMissing = errors.New("room meta: blob not present")
	// ErrRoomMetaUnavailable maps to 503: an append or fsync failed, so the
	// store answers nothing until a restart re-reads the log.
	ErrRoomMetaUnavailable = errors.New("room meta: record unavailable")
)

var (
	roomMetaLegacyKeyRe = regexp.MustCompile(`^[a-z][a-z0-9_.-]{0,63}$`)
	roomFileKindRe      = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	roomBlobHashRe      = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// validRoomMetaRoom accepts the same room ids the ownership record does: the
// kernel's 64-hex ids and the Stage's short lowercase slugs.
func validRoomMetaRoom(roomID string) bool { return stageOwnershipRoomRe.MatchString(roomID) }

// RoomFile is one file or artifact record: a BlobStore blob that belongs to a
// room. BlobHash is the blob's sha256 (64 lowercase hex); Name is the
// original filename; ID is the legacy id it had in the Stage (optional, and
// the record's identity when set); Kind is a free label (upload, artifact,
// attachment, ...); Meta is opaque bytes the kernel stores and returns as is.
type RoomFile struct {
	ID          string `json:"id,omitempty"`
	BlobHash    string `json:"blob_hash"`
	Name        string `json:"name"`
	Kind        string `json:"kind,omitempty"`
	ContentType string `json:"content_type,omitempty"`
	Size        int64  `json:"size,omitempty"`
	Meta        []byte `json:"meta,omitempty"`
}

// key is the record's identity within a room: its legacy id when it has one,
// otherwise the (blob, name) pair, so the same content uploaded twice under
// two names is two records.
func (f RoomFile) key() string {
	if f.ID != "" {
		return "id:" + f.ID
	}
	return "blob:" + f.BlobHash + "\x00" + f.Name
}

func (f RoomFile) equal(g RoomFile) bool {
	return f.ID == g.ID && f.BlobHash == g.BlobHash && f.Name == g.Name && f.Kind == g.Kind &&
		f.ContentType == g.ContentType && f.Size == g.Size && bytes.Equal(f.Meta, g.Meta)
}

func (f RoomFile) clone() RoomFile {
	f.Meta = append([]byte(nil), f.Meta...)
	if len(f.Meta) == 0 {
		f.Meta = nil
	}
	return f
}

func validateRoomFile(f RoomFile) error {
	switch {
	case !roomBlobHashRe.MatchString(f.BlobHash):
		return fmt.Errorf("%w: blob_hash must be 64 lowercase hex characters", ErrRoomMetaInvalid)
	case f.Name == "" || len(f.Name) > maxRoomFileNameBytes || strings.ContainsRune(f.Name, 0):
		return fmt.Errorf("%w: name is required, at most %d bytes, no NUL", ErrRoomMetaInvalid, maxRoomFileNameBytes)
	case len(f.ID) > maxRoomFileIDBytes || strings.ContainsRune(f.ID, 0):
		return fmt.Errorf("%w: id is at most %d bytes, no NUL", ErrRoomMetaInvalid, maxRoomFileIDBytes)
	case f.Kind != "" && !roomFileKindRe.MatchString(f.Kind):
		return fmt.Errorf("%w: kind %q is not a plain lowercase label", ErrRoomMetaInvalid, f.Kind)
	case len(f.ContentType) > 255:
		return fmt.Errorf("%w: content_type is at most 255 bytes", ErrRoomMetaInvalid)
	case f.Size < 0 || f.Size > maxRoomFileSize:
		return fmt.Errorf("%w: size must be 0..%d", ErrRoomMetaInvalid, int64(maxRoomFileSize))
	case len(f.Meta) > maxRoomFileMetaBytes:
		return fmt.Errorf("%w: meta is at most %d bytes", ErrRoomMetaInvalid, maxRoomFileMetaBytes)
	}
	return nil
}

// RoomMetaImport is one room's metadata from a migration snapshot. Archived
// true archives the room; Archived false means "this snapshot does not
// archive it" and NEVER un-archives a room already archived. Legacy values
// and files are added; an import never replaces a legacy value or file record
// that is already present with different content (ErrRoomMetaConflict), and
// re-importing identical content writes nothing.
type RoomMetaImport struct {
	Archived bool
	Legacy   map[string][]byte
	Files    []RoomFile
}

// RoomMeta is the read view of one room's metadata.
type RoomMeta struct {
	Room          string     `json:"room"`
	Known         bool       `json:"known"` // any change was ever recorded
	Archived      bool       `json:"archived"`
	ArchivedBy    string     `json:"archived_by,omitempty"`
	ArchiveReason string     `json:"archive_reason,omitempty"`
	ArchivedAt    *time.Time `json:"archived_at,omitempty"`
	LegacyKeys    []string   `json:"legacy_keys,omitempty"`
	Files         []RoomFile `json:"files,omitempty"`
}

type roomMetaRec struct {
	archived      bool
	archivedBy    string
	archiveReason string
	archivedAt    time.Time
	legacy        map[string][]byte
	files         []RoomFile
	fileIdx       map[string]int
}

func newRoomMetaRec() *roomMetaRec {
	return &roomMetaRec{legacy: map[string][]byte{}, fileIdx: map[string]int{}}
}

// roomMetaChange is one change as validated, logged and applied. It is also
// the wire form under the event's "change" field: []byte fields marshal as
// base64, so the legacy bag is an opaque string in the ledger.
type roomMetaChange struct {
	Room      string            `json:"room"`
	Op        string            `json:"op"`
	ChangedBy string            `json:"changed_by"`
	Reason    string            `json:"reason"`
	At        time.Time         `json:"changed_at"`
	Archive   bool              `json:"archive,omitempty"` // import: archive the room
	LegacyKey string            `json:"legacy_key,omitempty"`
	Legacy    []byte            `json:"legacy,omitempty"`        // op legacy
	LegacyMap map[string][]byte `json:"legacy_import,omitempty"` // op import
	Files     []RoomFile        `json:"files,omitempty"`         // op file (one) or import
}

// RoomMetaStore is the in-memory, ledger-backed room metadata record.
type RoomMetaStore struct {
	mu            sync.RWMutex
	rooms         map[string]*roomMetaRec
	workspaceRoot string
	broken        bool
	blobExists    func(hash string) bool

	// Seams for tests.
	appendEvent identityGrantAppendFunc
	syncFile    func(path string) error
	now         func() time.Time
}

func newRoomMetaStore(workspaceRoot string) *RoomMetaStore {
	return &RoomMetaStore{
		rooms:         map[string]*roomMetaRec{},
		workspaceRoot: workspaceRoot,
		appendEvent:   appendReservedLedgerEvent,
		syncFile:      syncStageOwnershipFile, // a generic fsync of a bucket file
		now:           func() time.Time { return time.Now().UTC() },
	}
}

func roomMetaLogPath(workspaceRoot string) string {
	return filepath.Join(workspaceRoot, ".cog", "ledger", RoomMetaLedgerBucket, "events.jsonl")
}

// RequireBlobs makes AddFile and Import refuse a file record whose blob
// exists reports absent (typically (*BlobStore).Exists). Replay never checks:
// a blob collected later must not stop the record from loading.
func (st *RoomMetaStore) RequireBlobs(exists func(hash string) bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.blobExists = exists
}

// OpenRoomMetaStore replays the metadata log under workspaceRoot. "" means
// in-memory only. Any line that does not parse or is not a valid next change
// is an error and no store is returned; an unterminated final fragment that
// does not parse (a torn append) is logged and cut off.
func OpenRoomMetaStore(workspaceRoot string) (*RoomMetaStore, error) {
	return openRoomMetaStore(workspaceRoot, true)
}

// openRoomMetaStore is the replay; cutTorn false leaves a torn final
// fragment on disk (skipped in memory), so the open writes nothing.
func openRoomMetaStore(workspaceRoot string, cutTorn bool) (*RoomMetaStore, error) {
	st := newRoomMetaStore(workspaceRoot)
	if workspaceRoot == "" {
		return st, nil
	}
	path := roomMetaLogPath(workspaceRoot)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return nil, fmt.Errorf("read room meta log: %w", err)
	}
	body, tail := raw, []byte(nil)
	if i := bytes.LastIndexByte(raw, '\n'); i < len(raw)-1 {
		body, tail = raw[:i+1], raw[i+1:]
	}
	lineNo := 0
	for _, line := range bytes.Split(body, []byte("\n")) {
		lineNo++
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if err := st.replayLine(line); err != nil {
			return nil, fmt.Errorf("room meta log line %d: %w", lineNo, err)
		}
	}
	lineNo--
	if trimmed := bytes.TrimSpace(tail); len(trimmed) > 0 {
		lineNo++
		if json.Valid(trimmed) {
			if err := st.replayLine(trimmed); err != nil {
				return nil, fmt.Errorf("room meta log line %d: %w", lineNo, err)
			}
		} else if !cutTorn {
			slog.Warn("room meta: ignoring a torn final line (read-only open; not cut)", "path", path, "line", lineNo)
		} else {
			slog.Warn("room meta: ignoring a torn final line (no trailing newline, not JSON); cutting it off the log",
				"path", path, "line", lineNo, "bytes", len(tail))
			if err := os.Truncate(path, int64(len(body))); err != nil {
				return nil, fmt.Errorf("cut torn final line off room meta log: %w", err)
			}
			if err := st.syncFile(path); err != nil {
				return nil, fmt.Errorf("fsync room meta log after cutting a torn line: %w", err)
			}
		}
	}
	return st, nil
}

// replayLine applies one stored change through the live validate/apply path.
func (st *RoomMetaStore) replayLine(line []byte) error {
	var env EventEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		return fmt.Errorf("unparseable event: %w", err)
	}
	if env.HashedPayload.Type != RoomMetaEventType {
		return fmt.Errorf("unexpected event type %q", env.HashedPayload.Type)
	}
	rawChange, err := json.Marshal(env.HashedPayload.Data["change"])
	if err != nil {
		return fmt.Errorf("change: %w", err)
	}
	var ch roomMetaChange
	dec := json.NewDecoder(bytes.NewReader(rawChange))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ch); err != nil {
		return fmt.Errorf("change: %w", err)
	}
	if err := validateRoomMetaChange(ch, st.rooms[ch.Room]); err != nil {
		return err
	}
	st.applyLocked(ch)
	return nil
}

// validateRoomMetaChange checks that ch is well formed and a real transition
// from cur (nil when the room has no record). The live path strips no-ops
// before calling it, so replay refusing a no-op means the log is wrong.
func validateRoomMetaChange(ch roomMetaChange, cur *roomMetaRec) error {
	if !validRoomMetaRoom(ch.Room) {
		return fmt.Errorf("%w: room %q is not a valid room id", ErrRoomMetaInvalid, ch.Room)
	}
	if ch.ChangedBy == "" || len(ch.ChangedBy) > maxRoomMetaChangedBytes {
		return fmt.Errorf("%w: changed_by is required and at most %d bytes", ErrRoomMetaInvalid, maxRoomMetaChangedBytes)
	}
	if ch.Reason == "" || len(ch.Reason) > maxRoomMetaReasonBytes {
		return fmt.Errorf("%w: reason is required and at most %d bytes", ErrRoomMetaInvalid, maxRoomMetaReasonBytes)
	}
	if ch.At.IsZero() {
		return fmt.Errorf("%w: changed_at is required", ErrRoomMetaInvalid)
	}
	archived := cur != nil && cur.archived
	nLegacy, nFiles := 0, 0
	if cur != nil {
		nLegacy, nFiles = len(cur.legacy), len(cur.files)
	}
	legacyHas := func(k string) bool { return cur != nil && cur.legacy[k] != nil }
	fileHas := func(k string) bool {
		if cur == nil {
			return false
		}
		_, ok := cur.fileIdx[k]
		return ok
	}
	checkLegacy := func(k string, v []byte) error {
		if !roomMetaLegacyKeyRe.MatchString(k) {
			return fmt.Errorf("%w: legacy key %q is not a plain lowercase name", ErrRoomMetaInvalid, k)
		}
		if len(v) == 0 || len(v) > maxRoomMetaLegacyBytes {
			return fmt.Errorf("%w: legacy value for %q must be 1..%d bytes", ErrRoomMetaInvalid, k, maxRoomMetaLegacyBytes)
		}
		return nil
	}
	switch ch.Op {
	case roomMetaOpArchive:
		if archived {
			return fmt.Errorf("%w: room %s is already archived", ErrRoomMetaInvalid, ch.Room)
		}
	case roomMetaOpUnarchive:
		if !archived {
			return fmt.Errorf("%w: room %s is not archived", ErrRoomMetaInvalid, ch.Room)
		}
	case roomMetaOpLegacy:
		if err := checkLegacy(ch.LegacyKey, ch.Legacy); err != nil {
			return err
		}
		if cur != nil && bytes.Equal(cur.legacy[ch.LegacyKey], ch.Legacy) {
			return fmt.Errorf("%w: legacy %q is unchanged", ErrRoomMetaInvalid, ch.LegacyKey)
		}
		if !legacyHas(ch.LegacyKey) && nLegacy+1 > maxRoomMetaLegacyKeys {
			return fmt.Errorf("%w: at most %d legacy keys per room", ErrRoomMetaInvalid, maxRoomMetaLegacyKeys)
		}
	case roomMetaOpFile:
		if len(ch.Files) != 1 {
			return fmt.Errorf("%w: a file change carries exactly one file", ErrRoomMetaInvalid)
		}
		if err := validateRoomFile(ch.Files[0]); err != nil {
			return err
		}
		if fileHas(ch.Files[0].key()) {
			return fmt.Errorf("%w: file %q is already recorded", ErrRoomMetaConflict, ch.Files[0].Name)
		}
		if nFiles+1 > maxRoomMetaFiles {
			return fmt.Errorf("%w: at most %d files per room", ErrRoomMetaInvalid, maxRoomMetaFiles)
		}
	case roomMetaOpImport:
		if !ch.Archive && len(ch.LegacyMap) == 0 && len(ch.Files) == 0 {
			return fmt.Errorf("%w: an import records nothing", ErrRoomMetaInvalid)
		}
		if ch.Archive && archived {
			return fmt.Errorf("%w: room %s is already archived", ErrRoomMetaInvalid, ch.Room)
		}
		for k, v := range ch.LegacyMap {
			if err := checkLegacy(k, v); err != nil {
				return err
			}
			if legacyHas(k) {
				return fmt.Errorf("%w: legacy %q is already present", ErrRoomMetaConflict, k)
			}
		}
		if nLegacy+len(ch.LegacyMap) > maxRoomMetaLegacyKeys {
			return fmt.Errorf("%w: at most %d legacy keys per room", ErrRoomMetaInvalid, maxRoomMetaLegacyKeys)
		}
		seen := map[string]bool{}
		for _, f := range ch.Files {
			if err := validateRoomFile(f); err != nil {
				return err
			}
			if seen[f.key()] || fileHas(f.key()) {
				return fmt.Errorf("%w: file %q is already recorded", ErrRoomMetaConflict, f.Name)
			}
			seen[f.key()] = true
		}
		if nFiles+len(ch.Files) > maxRoomMetaFiles {
			return fmt.Errorf("%w: at most %d files per room", ErrRoomMetaInvalid, maxRoomMetaFiles)
		}
	default:
		return fmt.Errorf("%w: unknown op %q", ErrRoomMetaInvalid, ch.Op)
	}
	return nil
}

// applyLocked applies a validated change. The only writes to rec.archived
// are here: archive and import set it true, unarchive alone sets it false.
func (st *RoomMetaStore) applyLocked(ch roomMetaChange) {
	rec := st.rooms[ch.Room]
	if rec == nil {
		rec = newRoomMetaRec()
		st.rooms[ch.Room] = rec
	}
	archive := func() {
		rec.archived, rec.archivedBy, rec.archiveReason, rec.archivedAt = true, ch.ChangedBy, ch.Reason, ch.At
	}
	addFile := func(f RoomFile) {
		rec.fileIdx[f.key()] = len(rec.files)
		rec.files = append(rec.files, f.clone())
	}
	switch ch.Op {
	case roomMetaOpArchive:
		archive()
	case roomMetaOpUnarchive:
		rec.archived, rec.archivedBy, rec.archiveReason, rec.archivedAt = false, "", "", time.Time{}
	case roomMetaOpLegacy:
		rec.legacy[ch.LegacyKey] = append([]byte(nil), ch.Legacy...)
	case roomMetaOpFile:
		addFile(ch.Files[0])
	case roomMetaOpImport:
		if ch.Archive {
			archive()
		}
		for k, v := range ch.LegacyMap {
			rec.legacy[k] = append([]byte(nil), v...)
		}
		for _, f := range ch.Files {
			addFile(f)
		}
	}
}

func errRoomMetaBroken() error {
	return fmt.Errorf("%w: a write failed and the change may have been recorded; restart the kernel to re-read the log",
		ErrRoomMetaUnavailable)
}

// commitLocked validates ch against the current record, makes it durable
// (append then fsync) and only then applies it. Caller holds st.mu.
func (st *RoomMetaStore) commitLocked(ch roomMetaChange) error {
	if err := validateRoomMetaChange(ch, st.rooms[ch.Room]); err != nil {
		return err
	}
	if st.workspaceRoot != "" {
		var change map[string]any
		b, err := json.Marshal(ch)
		if err == nil {
			err = json.Unmarshal(b, &change)
		}
		if err != nil {
			return fmt.Errorf("%w: encode change: %v", ErrRoomMetaInvalid, err)
		}
		env := &EventEnvelope{
			HashedPayload: EventPayload{
				Type:      RoomMetaEventType,
				Timestamp: ch.At.Format(time.RFC3339),
				SessionID: RoomMetaLedgerBucket,
				Data:      map[string]any{"room": ch.Room, "op": ch.Op, "change": change},
			},
			Metadata: EventMetadata{Source: "room-meta"},
		}
		if err := st.appendEvent(st.workspaceRoot, RoomMetaLedgerBucket, env); err != nil {
			st.broken = true
			return fmt.Errorf("%w: append failed (%v); %v", ErrRoomMetaUnavailable, err, errRoomMetaBroken())
		}
		if err := st.syncFile(roomMetaLogPath(st.workspaceRoot)); err != nil {
			st.broken = true
			return fmt.Errorf("%w: fsync failed (%v); %v", ErrRoomMetaUnavailable, err, errRoomMetaBroken())
		}
	}
	st.applyLocked(ch)
	return nil
}

// begin checks the arguments every write shares and takes the write lock.
// On success the caller must st.mu.Unlock().
func (st *RoomMetaStore) begin(roomID, changedBy, reason string) (string, string, error) {
	if !validRoomMetaRoom(roomID) {
		return "", "", fmt.Errorf("%w: room %q is not a valid room id", ErrRoomMetaInvalid, roomID)
	}
	changedBy, reason = strings.TrimSpace(changedBy), strings.TrimSpace(reason)
	if changedBy == "" || len(changedBy) > maxRoomMetaChangedBytes {
		return "", "", fmt.Errorf("%w: changed_by is required and at most %d bytes", ErrRoomMetaInvalid, maxRoomMetaChangedBytes)
	}
	if reason == "" || len(reason) > maxRoomMetaReasonBytes {
		return "", "", fmt.Errorf("%w: reason is required and at most %d bytes", ErrRoomMetaInvalid, maxRoomMetaReasonBytes)
	}
	st.mu.Lock()
	if st.broken {
		st.mu.Unlock()
		return "", "", errRoomMetaBroken()
	}
	return changedBy, reason, nil
}

func (st *RoomMetaStore) checkBlobsLocked(files []RoomFile) error {
	if st.blobExists == nil {
		return nil
	}
	for _, f := range files {
		if roomBlobHashRe.MatchString(f.BlobHash) && !st.blobExists(f.BlobHash) {
			return fmt.Errorf("%w: %s (%s)", ErrRoomMetaBlobMissing, f.BlobHash, f.Name)
		}
	}
	return nil
}

// SetArchived is the explicit archive/unarchive. It is the ONLY path that can
// clear the archived flag. Setting the state a room already has writes
// nothing.
//
// Archiving is a flag and nothing else: it never removes or rewrites the
// room's legacy bag or files index here, and it never touches the room board
// (a separate, append-only store). That is why the kernel takes no export
// before archiving, where the Python Stage did (its archive bundled the room
// first because the archive could drop data). Any future verb that removes
// room data must take and verify an export before it writes.
// TestRoomMeta_ArchiveKeepsRoomContent pins this.
func (st *RoomMetaStore) SetArchived(roomID string, archived bool, changedBy, reason string) (RoomMeta, error) {
	changedBy, reason, err := st.begin(roomID, changedBy, reason)
	if err != nil {
		return RoomMeta{}, err
	}
	defer st.mu.Unlock()
	cur := st.rooms[roomID]
	if (cur != nil && cur.archived) == archived {
		return st.viewLocked(roomID), nil
	}
	op := roomMetaOpArchive
	if !archived {
		op = roomMetaOpUnarchive
	}
	if err := st.commitLocked(roomMetaChange{Room: roomID, Op: op, ChangedBy: changedBy, Reason: reason, At: st.now()}); err != nil {
		return RoomMeta{}, err
	}
	return st.viewLocked(roomID), nil
}

// SetLegacy stores value under key in the room's legacy bag, replacing what
// was there. The kernel never reads the bytes for any purpose but returning
// them from Legacy. An identical value writes nothing.
func (st *RoomMetaStore) SetLegacy(roomID, key string, value []byte, changedBy, reason string) error {
	changedBy, reason, err := st.begin(roomID, changedBy, reason)
	if err != nil {
		return err
	}
	defer st.mu.Unlock()
	if cur := st.rooms[roomID]; cur != nil && cur.legacy[key] != nil && bytes.Equal(cur.legacy[key], value) {
		return nil
	}
	return st.commitLocked(roomMetaChange{Room: roomID, Op: roomMetaOpLegacy, ChangedBy: changedBy, Reason: reason,
		At: st.now(), LegacyKey: key, Legacy: append([]byte(nil), value...)})
}

// AddFile records one file as belonging to the room. Recording an identical
// record again writes nothing; a different record with the same identity (ID,
// or blob+name) is ErrRoomMetaConflict.
func (st *RoomMetaStore) AddFile(roomID string, f RoomFile, changedBy, reason string) (RoomFile, error) {
	rec, _, err := st.AddFileOnce(roomID, f, changedBy, reason)
	if err != nil {
		return RoomFile{}, err
	}
	if !rec.equal(f) {
		return RoomFile{}, fmt.Errorf("%w: file %q is already recorded with different content", ErrRoomMetaConflict, f.Name)
	}
	return rec, nil
}

// AddFileOnce records f unless the room already has a record with its
// identity, and returns the record the room then has. added is true for the
// one call that recorded it, however many arrive at once.
func (st *RoomMetaStore) AddFileOnce(roomID string, f RoomFile, changedBy, reason string) (rec RoomFile, added bool, err error) {
	changedBy, reason, err = st.begin(roomID, changedBy, reason)
	if err != nil {
		return RoomFile{}, false, err
	}
	defer st.mu.Unlock()
	f = f.clone()
	if err := validateRoomFile(f); err != nil {
		return RoomFile{}, false, err
	}
	if cur := st.rooms[roomID]; cur != nil {
		if i, ok := cur.fileIdx[f.key()]; ok {
			return cur.files[i].clone(), false, nil
		}
	}
	if err := st.checkBlobsLocked([]RoomFile{f}); err != nil {
		return RoomFile{}, false, err
	}
	if err := st.commitLocked(roomMetaChange{Room: roomID, Op: roomMetaOpFile, ChangedBy: changedBy, Reason: reason,
		At: st.now(), Files: []RoomFile{f}}); err != nil {
		return RoomFile{}, false, err
	}
	return f.clone(), true, nil
}

// Import records one room's snapshot metadata as a single atomic change.
// Archived true archives the room; Archived false is ignored (an import never
// un-archives). Content already present and identical is skipped; content
// present and different is ErrRoomMetaConflict and nothing is written. An
// import that adds nothing writes nothing, so re-running an import is safe.
func (st *RoomMetaStore) Import(roomID string, imp RoomMetaImport, changedBy, reason string) (RoomMeta, error) {
	changedBy, reason, err := st.begin(roomID, changedBy, reason)
	if err != nil {
		return RoomMeta{}, err
	}
	defer st.mu.Unlock()
	cur := st.rooms[roomID]
	ch := roomMetaChange{Room: roomID, Op: roomMetaOpImport, ChangedBy: changedBy, Reason: reason, At: st.now()}
	ch.Archive = imp.Archived && !(cur != nil && cur.archived)
	for k, v := range imp.Legacy {
		if cur != nil && cur.legacy[k] != nil {
			if bytes.Equal(cur.legacy[k], v) {
				continue
			}
			return RoomMeta{}, fmt.Errorf("%w: legacy %q is already present with different content", ErrRoomMetaConflict, k)
		}
		if ch.LegacyMap == nil {
			ch.LegacyMap = map[string][]byte{}
		}
		ch.LegacyMap[k] = append([]byte(nil), v...)
	}
	pending := map[string]RoomFile{}
	for _, f := range imp.Files {
		f = f.clone()
		if err := validateRoomFile(f); err != nil {
			return RoomMeta{}, err
		}
		// The same record twice in one snapshot is skipped like a re-import;
		// two different records with one identity are a conflict.
		if prev, ok := pending[f.key()]; ok {
			if prev.equal(f) {
				continue
			}
			return RoomMeta{}, fmt.Errorf("%w: file %q appears twice in the import with different content", ErrRoomMetaConflict, f.Name)
		}
		pending[f.key()] = f
		if cur != nil {
			if i, ok := cur.fileIdx[f.key()]; ok {
				if cur.files[i].equal(f) {
					continue
				}
				return RoomMeta{}, fmt.Errorf("%w: file %q is already recorded with different content", ErrRoomMetaConflict, f.Name)
			}
		}
		ch.Files = append(ch.Files, f)
	}
	if !ch.Archive && len(ch.LegacyMap) == 0 && len(ch.Files) == 0 {
		return st.viewLocked(roomID), nil
	}
	if err := st.checkBlobsLocked(ch.Files); err != nil {
		return RoomMeta{}, err
	}
	if err := st.commitLocked(ch); err != nil {
		return RoomMeta{}, err
	}
	return st.viewLocked(roomID), nil
}

func (st *RoomMetaStore) viewLocked(roomID string) RoomMeta {
	m := RoomMeta{Room: roomID}
	rec := st.rooms[roomID]
	if rec == nil {
		return m
	}
	m.Known, m.Archived = true, rec.archived
	if rec.archived {
		at := rec.archivedAt
		m.ArchivedBy, m.ArchiveReason, m.ArchivedAt = rec.archivedBy, rec.archiveReason, &at
	}
	for k := range rec.legacy {
		m.LegacyKeys = append(m.LegacyKeys, k)
	}
	sort.Strings(m.LegacyKeys)
	for _, f := range rec.files {
		m.Files = append(m.Files, f.clone())
	}
	return m
}

func (st *RoomMetaStore) readLocked() error {
	if st.broken {
		return errRoomMetaBroken()
	}
	return nil
}

// Get returns a room's metadata (Known false for a room never written).
func (st *RoomMetaStore) Get(roomID string) (RoomMeta, error) {
	if !validRoomMetaRoom(roomID) {
		return RoomMeta{}, fmt.Errorf("%w: room %q is not a valid room id", ErrRoomMetaInvalid, roomID)
	}
	st.mu.RLock()
	defer st.mu.RUnlock()
	if err := st.readLocked(); err != nil {
		return RoomMeta{}, err
	}
	return st.viewLocked(roomID), nil
}

// IsArchived reports whether the room is archived. It answers an error, not
// false, when the store is broken, so a caller cannot mistake "unknown" for
// "open".
func (st *RoomMetaStore) IsArchived(roomID string) (bool, error) {
	m, err := st.Get(roomID)
	return m.Archived, err
}

// ArchivedRooms returns every archived room id, sorted.
func (st *RoomMetaStore) ArchivedRooms() ([]string, error) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	if err := st.readLocked(); err != nil {
		return nil, err
	}
	out := []string{}
	for id, rec := range st.rooms {
		if rec.archived {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Legacy returns a copy of the bytes stored under key. This is the only read
// of the legacy bag; it returns bytes and does nothing else with them.
func (st *RoomMetaStore) Legacy(roomID, key string) ([]byte, bool, error) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	if err := st.readLocked(); err != nil {
		return nil, false, err
	}
	rec := st.rooms[roomID]
	if rec == nil || rec.legacy[key] == nil {
		return nil, false, nil
	}
	return append([]byte(nil), rec.legacy[key]...), true, nil
}

// LegacyEqual reports whether the bytes stored under key are exactly want.
// It is a compare, not a read: the stored bytes never leave this file, and
// the caller learns only match (true), mismatch or absent (false), or a
// broken store (error).
func (st *RoomMetaStore) LegacyEqual(roomID, key string, want []byte) (bool, error) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	if err := st.readLocked(); err != nil {
		return false, err
	}
	rec := st.rooms[roomID]
	if rec == nil || rec.legacy[key] == nil {
		return false, nil
	}
	return bytes.Equal(rec.legacy[key], want), nil
}

// ImportStageRoom is Import for a caller that holds only StageImportMeta:
// same validation, same never-un-archive and add-only rules, same ledger
// write.
func (st *RoomMetaStore) ImportStageRoom(roomID string, archived bool, bag map[string][]byte, files []RoomFile, changedBy, reason string) error {
	_, err := st.Import(roomID, RoomMetaImport{Archived: archived, Legacy: bag, Files: files}, changedBy, reason)
	return err
}

// StageImportMeta is the Stage importer's view of the room metadata store
// (internal/engine/stageimport). It can write an import, read the archived
// flag and the files index, and COMPARE a legacy value against expected
// bytes. It has no method that returns legacy bytes: Legacy is not in this
// interface, and the importer cannot reach it, because naming the concrete
// store outside this file fails TestRoomMeta_LegacyBagHasNoReaders_Static.
type StageImportMeta interface {
	ImportStageRoom(roomID string, archived bool, bag map[string][]byte, files []RoomFile, changedBy, reason string) error
	IsArchived(roomID string) (bool, error)
	Files(roomID string) ([]RoomFile, error)
	LegacyEqual(roomID, key string, want []byte) (bool, error)
	RequireBlobs(exists func(hash string) bool)
}

// OpenStageImportMeta opens the store under workspaceRoot (as the metadata
// log replay does for the kernel) and returns only the importer's view. The
// view is a struct holding the store in an unexported field, so a type
// assertion on the interface value reaches only these five methods, never
// Legacy, SetLegacy or the rest of *RoomMetaStore.
func OpenStageImportMeta(workspaceRoot string) (StageImportMeta, error) {
	st, err := OpenRoomMetaStore(workspaceRoot)
	if err != nil {
		return nil, err
	}
	return stageImportMetaView{st: st}, nil
}

// ErrStageImportMetaReadOnly: an import through the read-only view.
var ErrStageImportMetaReadOnly = errors.New("room meta: the stage import view is read-only")

// OpenStageImportMetaReadOnly is OpenStageImportMeta for a dry run: the
// replay writes nothing (a torn final fragment is skipped, not cut off), and
// ImportStageRoom is refused.
func OpenStageImportMetaReadOnly(workspaceRoot string) (StageImportMeta, error) {
	st, err := openRoomMetaStore(workspaceRoot, false)
	if err != nil {
		return nil, err
	}
	return stageImportMetaView{st: st, readOnly: true}, nil
}

type stageImportMetaView struct {
	st       *RoomMetaStore
	readOnly bool
}

func (v stageImportMetaView) ImportStageRoom(roomID string, archived bool, bag map[string][]byte, files []RoomFile, changedBy, reason string) error {
	if v.readOnly {
		return ErrStageImportMetaReadOnly
	}
	return v.st.ImportStageRoom(roomID, archived, bag, files, changedBy, reason)
}
func (v stageImportMetaView) IsArchived(roomID string) (bool, error)     { return v.st.IsArchived(roomID) }
func (v stageImportMetaView) Files(roomID string) ([]RoomFile, error)    { return v.st.Files(roomID) }
func (v stageImportMetaView) RequireBlobs(exists func(hash string) bool) { v.st.RequireBlobs(exists) }
func (v stageImportMetaView) LegacyEqual(roomID, key string, want []byte) (bool, error) {
	return v.st.LegacyEqual(roomID, key, want)
}

// Files returns the room's file records in the order they were recorded.
func (st *RoomMetaStore) Files(roomID string) ([]RoomFile, error) {
	m, err := st.Get(roomID)
	return m.Files, err
}

// Broken reports whether an earlier append or fsync failed.
func (st *RoomMetaStore) Broken() bool {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.broken
}

// RoomFilesReader is the files index, read-only: the view of this store the
// Stage connector reads (StageBackend.Files, list_files). It has no method
// that writes, and none that reaches the archived flag's writers or the
// legacy bag.
type RoomFilesReader interface {
	Files(roomID string) ([]RoomFile, error)
}

// roomFilesView is RoomFilesReader over a store, holding it in an unexported
// field as stageImportMetaView does.
type roomFilesView struct{ st *RoomMetaStore }

func (v roomFilesView) Files(roomID string) ([]RoomFile, error) { return v.st.Files(roomID) }

// RoomFilesWriter adds a file to the index and does nothing else: the view
// the Stage connector's upload_file writes through
// (StageBackend.FilesWriter). It replaces and removes no record.
type RoomFilesWriter interface {
	AddFileOnce(roomID string, f RoomFile, changedBy, reason string) (rec RoomFile, added bool, err error)
}

// roomFilesWriterView is RoomFilesWriter over a store, held as roomFilesView
// holds it.
type roomFilesWriterView struct{ st *RoomMetaStore }

func (v roomFilesWriterView) AddFileOnce(roomID string, f RoomFile, changedBy, reason string) (RoomFile, bool, error) {
	return v.st.AddFileOnce(roomID, f, changedBy, reason)
}

// roomFileHashes is every blob a file record of any room names, hidden files
// and archived rooms included, read from the log under workspaceRoot (none
// when there is no log). It writes nothing. A log that does not replay is an
// error, never a shorter list: the caller deletes what is not listed.
func roomFileHashes(workspaceRoot string) ([]string, error) {
	st, err := openRoomMetaStore(workspaceRoot, false)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, rec := range st.rooms {
		for _, f := range rec.files {
			out = append(out, f.BlobHash)
		}
	}
	return out, nil
}

// serverRoomFilesWriter is RoomFilesWriter over the store s opened at boot,
// nil when s holds none.
func serverRoomFilesWriter(s *Server) RoomFilesWriter {
	files, ok := s.roomFiles.(roomFilesView)
	if !ok || files.st == nil {
		return nil
	}
	return roomFilesWriterView{st: files.st}
}

// openServerRoomMeta replays the metadata log under workspaceRoot for the
// Server (the only store a Server opens) and returns its read-only files
// index. The store itself is not returned; the importer reaches it only
// through ServerStageImportMeta.
func openServerRoomMeta(workspaceRoot string) (RoomFilesReader, error) {
	st, err := OpenRoomMetaStore(workspaceRoot)
	if err != nil {
		return nil, err
	}
	return roomFilesView{st: st}, nil
}

// ServerStageImportMeta is the Stage importer's view of the store s opened
// at boot (read-only when asked: it then refuses imports, as
// OpenStageImportMetaReadOnly's view does; it replays nothing), nil when s
// holds none (its log failed to replay, or s was not built by NewServer).
// The in-process import writes through it, so the files index list_files
// reads sees the import without a restart. It is here, not on Server,
// because kernel code outside this file and the stageimport package never
// names the importer's view (TestImportedTasksAreNeverDecodedOrRun's static
// half pins that).
func ServerStageImportMeta(s *Server, readOnly bool) StageImportMeta {
	if s == nil {
		return nil
	}
	files, ok := s.roomFiles.(roomFilesView)
	if !ok || files.st == nil {
		return nil
	}
	return stageImportMetaView{st: files.st, readOnly: readOnly}
}
