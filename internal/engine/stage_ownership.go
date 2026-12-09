// stage_ownership.go — the Stage ownership record (RFC draft
// stage-into-the-kernel, section 8 "An ownership record").
//
// During the overlap between the Python Stage and the kernel, each room and
// each stateful group (approvals, push, boards) has exactly one writer. This
// store is the one record of which side that is. A subject is either
// "room:<id>" or "group:<name>"; its owner is "python" or "kernel". A subject
// that was never written is owned by python, because python is where all of
// that state lives before the cutover.
//
// Every change carries a fencing number that rises by one, so a writer that
// read the record earlier can tell its view is stale, and a flip is a
// compare-and-set on that number: the caller names the fence it saw, and a
// stale fence is refused (ErrStageOwnershipConflict). Every change also
// records who made it, why and when.
//
// Durability follows the other kernel stores (share links, rooms, runs): each
// change is one event appended to a ledger bucket under the workspace,
// .cog/ledger/stage-ownership/events.jsonl, BEFORE memory changes. Unlike
// those stores the file is also fsynced before memory changes, because a flip
// that memory reports but the disk lost would let both sides write after a
// restart, and the event is published to live subscribers only after the
// fsync. The bucket is reserved in the ledger (reservedLedgerBuckets), so no
// session can append to it. Replay is strict: a line that does not parse,
// names a bad subject or owner, does not follow the subject's current owner,
// or skips a fence number makes OpenStageOwnershipStore fail rather than
// quietly default subjects back to python. The caller then runs with no
// store, which answers "the kernel owns nothing" (fail closed). The one
// exception is an unterminated final fragment that does not parse, the trace
// of an append torn by a crash: it is logged, cut off the file and ignored.
//
// If an append or its fsync fails, the change may or may not have been
// recorded: the line can be on disk, and a restart would replay it. The store
// then answers nothing at all: writes and reads (Get, List, the routes) fail
// with ErrStageOwnershipUnavailable and KernelMayWrite answers false for every
// subject, until a restart re-reads the log. That keeps the uncertain case on
// the side where nobody writes and nobody reads a record that may be stale.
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

// StageOwnershipLedgerBucket is the ledger bucket holding ownership changes,
// at .cog/ledger/stage-ownership/events.jsonl.
const StageOwnershipLedgerBucket = "stage-ownership"

// StageOwnershipEventType is the ledger event type of one ownership change.
const StageOwnershipEventType = "stage.ownership.changed"

// The two owners. StageOwnerPython is the default for any subject never
// written.
const (
	StageOwnerPython = "python"
	StageOwnerKernel = "kernel"
)

// maxStageOwnershipReason bounds the free-text reason on a change.
const maxStageOwnershipReason = 500

// maxStageOwnershipChangedBy bounds the recorded name of who made a change.
const maxStageOwnershipChangedBy = 200

var (
	// ErrStageOwnershipInvalid maps to 400: a bad subject, owner or reason.
	ErrStageOwnershipInvalid = errors.New("stage ownership: invalid request")
	// ErrStageOwnershipConflict maps to 409: the expected fence is stale.
	ErrStageOwnershipConflict = errors.New("stage ownership: fence conflict")
	// ErrStageOwnershipUnavailable maps to 503: the append or its fsync
	// failed, or an earlier one did. Memory is untouched, but the change may
	// have been recorded on disk, so the store answers no reads or writes
	// until a restart re-reads the log.
	ErrStageOwnershipUnavailable = errors.New("stage ownership: record unavailable")
)

var (
	// A room id: the kernel's own ids are 64 lowercase hex characters, the
	// Python Stage's are short slugs. Lowercase only, so "room:ABC" and
	// "room:abc" cannot be two subjects with two owners; an id with capitals
	// is refused on every path (Get, Set, KernelMayWrite, replay) rather than
	// folded. No leading dot, so "." and ".." never parse.
	stageOwnershipRoomRe = regexp.MustCompile(`^[a-z0-9_-][a-z0-9._-]{0,127}$`)
	// A group name: lowercase, starting with a letter (approvals, push, boards).
	stageOwnershipGroupRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,63}$`)
)

// ValidStageOwnershipSubject reports whether subject is "room:<id>" or
// "group:<name>" with a well-formed id or name.
func ValidStageOwnershipSubject(subject string) bool {
	if id, ok := strings.CutPrefix(subject, "room:"); ok {
		return stageOwnershipRoomRe.MatchString(id)
	}
	if name, ok := strings.CutPrefix(subject, "group:"); ok {
		return stageOwnershipGroupRe.MatchString(name)
	}
	return false
}

func validStageOwner(owner string) bool {
	return owner == StageOwnerPython || owner == StageOwnerKernel
}

// StageOwnership is the record of one subject. Fence is 0 and Default is true
// for a subject never written; ChangedAt is then zero and omitted.
type StageOwnership struct {
	Subject   string     `json:"subject"`
	Owner     string     `json:"owner"`
	Fence     uint64     `json:"fence"`
	ChangedBy string     `json:"changed_by,omitempty"`
	Reason    string     `json:"reason,omitempty"`
	ChangedAt *time.Time `json:"changed_at,omitempty"`
	Default   bool       `json:"default,omitempty"`
}

// StageOwnershipStore is the in-memory, ledger-backed ownership record.
type StageOwnershipStore struct {
	mu            sync.RWMutex
	subjects      map[string]StageOwnership
	workspaceRoot string
	// broken is set when an append or its fsync failed: the change may have
	// been recorded, so reads and writes stop and the kernel owns nothing
	// until a restart re-reads the log.
	broken bool

	// Seams for tests. Production values append through the ledger's
	// reserved-bucket path (which does not publish), fsync the bucket file,
	// and publish to live subscribers afterwards.
	appendEvent identityGrantAppendFunc
	syncFile    func(path string) error
	publish     func(env *EventEnvelope)
	now         func() time.Time
}

func newStageOwnershipStore(workspaceRoot string) *StageOwnershipStore {
	return &StageOwnershipStore{
		subjects:      make(map[string]StageOwnership),
		workspaceRoot: workspaceRoot,
		appendEvent:   appendReservedLedgerEvent,
		syncFile:      syncStageOwnershipFile,
		publish:       publishLedgerEvent,
		now:           func() time.Time { return time.Now().UTC() },
	}
}

// stageOwnershipLogPath is the bucket file under workspaceRoot.
func stageOwnershipLogPath(workspaceRoot string) string {
	return filepath.Join(workspaceRoot, ".cog", "ledger", StageOwnershipLedgerBucket, "events.jsonl")
}

// syncStageOwnershipFile fsyncs the bucket file and, best effort, its
// directory (so a newly created file's entry is durable too). fsync acts on
// the file, not the descriptor, so syncing through a fresh descriptor makes
// the bytes AppendEvent just wrote durable.
func syncStageOwnershipFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync() // some platforms cannot fsync a directory
		d.Close()
	}
	return nil
}

// OpenStageOwnershipStore replays the ownership log under workspaceRoot and
// returns the store. workspaceRoot "" means in-memory only. Any line that does
// not parse, or that is not a valid next change for its subject, is an error:
// the store is not returned, so no subject can silently fall back to python.
//
// The one line spared is a final fragment with no trailing newline that does
// not parse: an append torn by a crash, whose Set never returned success. It
// is logged and cut off the file (then fsynced) before the store opens.
// Cutting it matters: the ledger heals a torn tail by writing a newline before
// the next append, which would turn the fragment into a malformed line in the
// middle of the log and make the next replay fatal. A final line with no
// newline that does parse is replayed like any other, since that next append
// would make it a whole line too.
func OpenStageOwnershipStore(workspaceRoot string) (*StageOwnershipStore, error) {
	st := newStageOwnershipStore(workspaceRoot)
	if workspaceRoot == "" {
		return st, nil
	}
	path := stageOwnershipLogPath(workspaceRoot)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return nil, fmt.Errorf("read stage ownership log: %w", err)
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
			return nil, fmt.Errorf("stage ownership log line %d: %w", lineNo, err)
		}
	}
	// bytes.Split yields one empty element after the final newline.
	lineNo--
	if trimmed := bytes.TrimSpace(tail); len(trimmed) > 0 {
		lineNo++
		if json.Valid(trimmed) {
			if err := st.replayLine(trimmed); err != nil {
				return nil, fmt.Errorf("stage ownership log line %d: %w", lineNo, err)
			}
		} else {
			// Only one kernel may use a workspace: the read above and this
			// truncate are not locked against a second process appending.
			slog.Warn("stage ownership: ignoring a torn final line (no trailing newline, not JSON); "+
				"cutting it off the log", "path", path, "line", lineNo, "bytes", len(tail))
			if err := os.Truncate(path, int64(len(body))); err != nil {
				return nil, fmt.Errorf("cut torn final line off stage ownership log: %w", err)
			}
			if err := st.syncFile(path); err != nil {
				return nil, fmt.Errorf("fsync stage ownership log after cutting a torn line: %w", err)
			}
		}
	}
	return st, nil
}

// replayLine applies one stored change. It runs only before the store is
// published, so it takes no lock.
func (st *StageOwnershipStore) replayLine(line []byte) error {
	var env EventEnvelope
	if err := json.Unmarshal(line, &env); err != nil {
		return fmt.Errorf("unparseable event: %w", err)
	}
	if env.HashedPayload.Type != StageOwnershipEventType {
		return fmt.Errorf("unexpected event type %q", env.HashedPayload.Type)
	}
	d := env.HashedPayload.Data
	str := func(k string) string { s, _ := d[k].(string); return s }
	subject, owner := str("subject"), str("owner")
	if !ValidStageOwnershipSubject(subject) {
		return fmt.Errorf("invalid subject %q", subject)
	}
	if !validStageOwner(owner) {
		return fmt.Errorf("invalid owner %q for %s", owner, subject)
	}
	fenceF, ok := d["fence"].(float64)
	if !ok || fenceF < 1 || fenceF != float64(uint64(fenceF)) {
		return fmt.Errorf("invalid fence for %s", subject)
	}
	fence := uint64(fenceF)
	cur := st.getLocked(subject)
	if fence != cur.Fence+1 {
		return fmt.Errorf("fence %d for %s does not follow %d", fence, subject, cur.Fence)
	}
	// A change moves the subject from its current owner to the other one:
	// Set never records a no-op, so kernel->kernel, python->python or a
	// previous_owner that is not the current owner means the log is wrong.
	if prev := str("previous_owner"); prev != cur.Owner {
		return fmt.Errorf("previous_owner %q for %s at fence %d is not the current owner %q", prev, subject, fence, cur.Owner)
	}
	if owner == cur.Owner {
		return fmt.Errorf("change at fence %d for %s keeps owner %q", fence, subject, owner)
	}
	at, err := time.Parse(time.RFC3339Nano, str("changed_at"))
	if err != nil {
		return fmt.Errorf("invalid changed_at for %s: %w", subject, err)
	}
	st.subjects[subject] = StageOwnership{
		Subject:   subject,
		Owner:     owner,
		Fence:     fence,
		ChangedBy: str("changed_by"),
		Reason:    str("reason"),
		ChangedAt: &at,
	}
	return nil
}

// getLocked returns subject's record, or the python default. Callers hold mu
// (or own the store exclusively, as replay does).
func (st *StageOwnershipStore) getLocked(subject string) StageOwnership {
	if rec, ok := st.subjects[subject]; ok {
		return rec
	}
	return StageOwnership{Subject: subject, Owner: StageOwnerPython, Default: true}
}

// errStageOwnershipBroken is the error every call answers once an append or
// fsync has failed.
func errStageOwnershipBroken() error {
	return fmt.Errorf("%w: a write failed and the change may have been recorded; "+
		"restart the kernel to re-read the log", ErrStageOwnershipUnavailable)
}

// Get returns subject's record, including the python default for a subject
// never written. It refuses a malformed subject, and answers
// ErrStageOwnershipUnavailable once a write has failed, because memory may
// then disagree with the log.
func (st *StageOwnershipStore) Get(subject string) (StageOwnership, error) {
	if !ValidStageOwnershipSubject(subject) {
		return StageOwnership{}, fmt.Errorf("%w: subject must be room:<id> or group:<name>", ErrStageOwnershipInvalid)
	}
	st.mu.RLock()
	defer st.mu.RUnlock()
	if st.broken {
		return StageOwnership{}, errStageOwnershipBroken()
	}
	return st.getLocked(subject), nil
}

// List returns every subject that has been written, sorted by subject.
// Subjects never written are python's and are not listed. Like Get, it
// answers ErrStageOwnershipUnavailable once a write has failed.
func (st *StageOwnershipStore) List() ([]StageOwnership, error) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	if st.broken {
		return nil, errStageOwnershipBroken()
	}
	out := make([]StageOwnership, 0, len(st.subjects))
	for _, rec := range st.subjects {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Subject < out[j].Subject })
	return out, nil
}

// Broken reports whether an earlier append or fsync failed, in which case the
// store answers no reads or writes and the kernel owns nothing until a
// restart re-reads the log.
func (st *StageOwnershipStore) Broken() bool {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.broken
}

// KernelMayWrite answers the kernel's own question "may I write subject?":
// true only when the record names the kernel as the subject's owner. A nil
// store, a malformed subject or a store whose last write failed all answer
// false, so every uncertain case leaves the kernel a reader.
func (st *StageOwnershipStore) KernelMayWrite(subject string) bool {
	if st == nil || !ValidStageOwnershipSubject(subject) {
		return false
	}
	st.mu.RLock()
	defer st.mu.RUnlock()
	if st.broken {
		return false
	}
	return st.getLocked(subject).Owner == StageOwnerKernel
}

// Set changes subject's owner, as a compare-and-set on its fence:
// expectedFence must equal the current fence (0 for a subject never written),
// or the change is refused with ErrStageOwnershipConflict. A successful change
// raises the fence by one and is appended and fsynced before memory changes.
// Setting the owner a subject already has, with the current fence, changes
// nothing and returns the current record without writing (so the fence rises
// only on a real change). changedBy and reason are required.
func (st *StageOwnershipStore) Set(subject, owner string, expectedFence uint64, changedBy, reason string) (StageOwnership, error) {
	if !ValidStageOwnershipSubject(subject) {
		return StageOwnership{}, fmt.Errorf("%w: subject must be room:<id> or group:<name>", ErrStageOwnershipInvalid)
	}
	if !validStageOwner(owner) {
		return StageOwnership{}, fmt.Errorf("%w: owner must be %q or %q", ErrStageOwnershipInvalid, StageOwnerPython, StageOwnerKernel)
	}
	reason = strings.TrimSpace(reason)
	if reason == "" || len(reason) > maxStageOwnershipReason {
		return StageOwnership{}, fmt.Errorf("%w: reason is required and at most %d bytes", ErrStageOwnershipInvalid, maxStageOwnershipReason)
	}
	changedBy = strings.TrimSpace(changedBy)
	if changedBy == "" || len(changedBy) > maxStageOwnershipChangedBy {
		return StageOwnership{}, fmt.Errorf("%w: changed_by is required and at most %d bytes", ErrStageOwnershipInvalid, maxStageOwnershipChangedBy)
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.broken {
		return StageOwnership{}, errStageOwnershipBroken()
	}
	cur := st.getLocked(subject)
	if cur.Fence != expectedFence {
		return cur, fmt.Errorf("%w: %s is at fence %d, not %d", ErrStageOwnershipConflict, subject, cur.Fence, expectedFence)
	}
	if cur.Owner == owner {
		return cur, nil
	}
	at := st.now()
	next := StageOwnership{
		Subject:   subject,
		Owner:     owner,
		Fence:     cur.Fence + 1,
		ChangedBy: changedBy,
		Reason:    reason,
		ChangedAt: &at,
	}
	if st.workspaceRoot != "" {
		env := &EventEnvelope{
			HashedPayload: EventPayload{
				Type:      StageOwnershipEventType,
				Timestamp: at.Format(time.RFC3339),
				SessionID: StageOwnershipLedgerBucket,
				Data: map[string]any{
					"subject":        subject,
					"owner":          owner,
					"previous_owner": cur.Owner,
					"fence":          next.Fence,
					"changed_by":     changedBy,
					"reason":         reason,
					"changed_at":     at.Format(time.RFC3339Nano),
				},
			},
			Metadata: EventMetadata{Source: "stage-ownership"},
		}
		// From here on a failure leaves the change possibly recorded (the
		// line may be on disk and a restart would replay it), so the store
		// stops answering at all and returns no record.
		if err := st.appendEvent(st.workspaceRoot, StageOwnershipLedgerBucket, env); err != nil {
			st.broken = true
			return StageOwnership{}, fmt.Errorf("%w: append failed (%v); the change may have been recorded; "+
				"restart the kernel to re-read the log", ErrStageOwnershipUnavailable, err)
		}
		if err := st.syncFile(stageOwnershipLogPath(st.workspaceRoot)); err != nil {
			st.broken = true
			return StageOwnership{}, fmt.Errorf("%w: fsync failed (%v); the change may have been recorded; "+
				"restart the kernel to re-read the log", ErrStageOwnershipUnavailable, err)
		}
		// Only now, with the line durable, may subscribers hear of it.
		st.publish(env)
	}
	st.subjects[subject] = next
	return next, nil
}
