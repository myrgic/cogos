// ledger.go — CogOS v3 hash-chained event ledger
//
// Ported from apps/cogos/ledger_core.go (v2.4.0).
// CLI command functions removed; EventEnvelope, hash chain, and append logic preserved.
//
// Every significant cognitive event is recorded as an append-only JSONL entry.
// Entries are hash-chained (RFC 8785 canonical JSON + SHA-256) to provide
// tamper-evidence and causal ordering.
package engine

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	stdhash "hash"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/myrgic/cogos/pkg/pathsafe"
)

// appendMu serializes concurrent AppendEvent calls to the same session.
// A per-session mutex would be more granular but a global one is safe for stage 1.
var appendMu sync.Mutex

// lastEventCache caches the last event per session to avoid re-scanning the
// entire ledger file on every append. Populated on first access and updated
// after each successful append.
var lastEventCache = struct {
	mu        sync.RWMutex
	bySession map[string]*EventEnvelope
}{bySession: make(map[string]*EventEnvelope)}

// EventEnvelope is the canonical on-disk event shape.
type EventEnvelope struct {
	HashedPayload EventPayload  `json:"hashed_payload"`
	Metadata      EventMetadata `json:"metadata,omitempty"`
}

// EventPayload is the content that gets canonicalized and hashed.
type EventPayload struct {
	Type      string                 `json:"type"`
	Timestamp string                 `json:"timestamp"`
	SessionID string                 `json:"session_id"`
	PriorHash string                 `json:"prior_hash,omitempty"`
	Data      map[string]interface{} `json:"data,omitempty"`
}

// EventMetadata is NOT included in the hash (for extensibility).
type EventMetadata struct {
	Hash   string `json:"hash,omitempty"`
	Seq    int64  `json:"seq,omitempty"`
	Source string `json:"source,omitempty"`
}

// nowISO returns the current time as an RFC3339 string.
func nowISO() string {
	return time.Now().UTC().Format(time.RFC3339)
}

// CanonicalizeEvent produces RFC 8785 canonical JSON for an event payload.
// Same logical content always produces the same bytes.
func CanonicalizeEvent(payload *EventPayload) ([]byte, error) {
	data := map[string]interface{}{
		"type":       payload.Type,
		"timestamp":  payload.Timestamp,
		"session_id": payload.SessionID,
	}
	if payload.PriorHash != "" {
		data["prior_hash"] = payload.PriorHash
	}
	if len(payload.Data) > 0 {
		data["data"] = payload.Data
	}
	return canonicalJSON(data)
}

// canonicalJSON is a minimal RFC 8785 implementation (sorted keys, no whitespace).
func canonicalJSON(v interface{}) ([]byte, error) {
	switch value := v.(type) {
	case map[string]interface{}:
		keys := make([]string, 0, len(value))
		for k := range value {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			kj, err := json.Marshal(k)
			if err != nil {
				return nil, err
			}
			vj, err := canonicalJSON(value[k])
			if err != nil {
				return nil, err
			}
			parts = append(parts, string(kj)+":"+string(vj))
		}
		return []byte("{" + strings.Join(parts, ",") + "}"), nil
	case []interface{}:
		var parts []string
		for _, item := range value {
			ij, err := canonicalJSON(item)
			if err != nil {
				return nil, err
			}
			parts = append(parts, string(ij))
		}
		return []byte("[" + strings.Join(parts, ",") + "]"), nil
	case string, bool, float64, nil:
		// The only leaf types the read path produces (json.Unmarshal into
		// interface{}), so the read side never leaves this branch.
		return json.Marshal(v)
	default:
		// Anything else exists only on the write side: json.RawMessage (tool
		// call arguments, verbatim), structs, typed maps and slices, ints.
		// On read the same value decodes to the generic types above, so
		// round-trip it through JSON first and canonicalize what the reader
		// will see. Otherwise the write-time hash (verbatim/field-ordered
		// bytes) differs from the read-time hash (sorted keys) and a valid
		// chain link fails verification (cogos#614).
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		var decoded interface{}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			return nil, err
		}
		return canonicalJSON(decoded)
	}
}

// HashEvent computes the hash of canonical bytes using the given algorithm.
// Supported: "sha256" (default), "sha512".
func HashEvent(canonicalBytes []byte, algorithm string) (string, error) {
	var h stdhash.Hash
	switch algorithm {
	case "", "sha256":
		h = sha256.New()
	case "sha512":
		h = sha512.New()
	default:
		return "", fmt.Errorf("unsupported hash algorithm: %s", algorithm)
	}
	h.Write(canonicalBytes)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ErrLedgerBucketReserved is returned by AppendEvent for a bucket that one
// kernel store owns (reservedLedgerBuckets).
var ErrLedgerBucketReserved = errors.New("ledger: bucket is reserved")

// reservedLedgerBuckets names buckets that exactly one kernel store writes.
// The bucket namespace is shared with session ids, and several AppendEvent
// callers pass ids that are not validated (CLI emit, process and tool events,
// consolidation), so a session that happened to be named like one of these
// would splice its events into that store's log and break its replay.
// AppendEvent refuses them; only the owning store's own path
// (appendReservedLedgerEvent) writes there. Names are compared after
// sanitising and case-folded, since a case-insensitive filesystem maps
// "Stage-Ownership" onto the same directory.
var reservedLedgerBuckets = map[string]bool{
	StageOwnershipLedgerBucket:     true,
	connectorBindingsLedgerSession: true,
	RoomMetaLedgerBucket:           true,
	StageRoomMapLedgerBucket:       true,
	StageNativeRoomsLedgerBucket:   true,
}

// isReservedLedgerBucket reports whether sessionID resolves to a reserved
// bucket directory.
func isReservedLedgerBucket(sessionID string) bool {
	// EqualFold rather than ToLower: it also folds characters such as U+017F
	// (long s) that a case-insensitive filesystem may treat as the same name.
	name := pathsafe.SanitizeComponent(sessionID)
	if isLedgerStreamBucket(name) {
		return true
	}
	for reserved := range reservedLedgerBuckets {
		if strings.EqualFold(name, reserved) {
			return true
		}
	}
	return false
}

// AppendEvent appends an event to the process ledger with hash chaining.
// The ledger lives at .cog/ledger/{sessionID}/events.jsonl.
// Safe for concurrent callers (serialized via appendMu).
//
// Uses an in-memory cache for the last event per session, turning the previous
// O(N) file scan per append into O(1) after the first access.
//
// The event is published to live subscribers once it is written (not
// fsynced). A reserved bucket (reservedLedgerBuckets) is refused.
func AppendEvent(workspaceRoot, sessionID string, envelope *EventEnvelope) error {
	if isReservedLedgerBucket(sessionID) {
		return fmt.Errorf("%w: %q", ErrLedgerBucketReserved, sessionID)
	}
	appendMu.Lock()
	defer appendMu.Unlock()
	if err := appendEventLocked(workspaceRoot, sessionID, envelope); err != nil {
		return err
	}
	publishLedgerEvent(envelope)
	return nil
}

// appendReservedLedgerEvent appends like AppendEvent but neither refuses a
// reserved bucket nor publishes: it is the write path of the store that owns
// the bucket, which makes the line durable first and then publishes it itself
// with publishLedgerEvent, so no subscriber sees a change the disk may lose.
func appendReservedLedgerEvent(workspaceRoot, sessionID string, envelope *EventEnvelope) error {
	appendMu.Lock()
	defer appendMu.Unlock()
	return appendEventLocked(workspaceRoot, sessionID, envelope)
}

// publishLedgerEvent fans envelope out to every registered broker so live
// subscribers see it without tailing the JSONL. Publish is fire-and-forget: a
// slow consumer cannot hold up the ledger (source of truth). When no broker
// is installed (unit tests), the snapshot is nil and this is a no-op.
func publishLedgerEvent(envelope *EventEnvelope) {
	for _, broker := range brokerSnapshot() {
		broker.Publish(envelope)
	}
}

// appendEventLocked writes one hash-chained line. Callers hold appendMu.
func appendEventLocked(workspaceRoot, sessionID string, envelope *EventEnvelope) error {
	ledgerDir := filepath.Join(workspaceRoot, ".cog", "ledger", pathsafe.SanitizeComponent(sessionID))
	eventsFile := filepath.Join(ledgerDir, "events.jsonl")

	if err := os.MkdirAll(ledgerDir, 0755); err != nil {
		return fmt.Errorf("create ledger dir: %w", err)
	}

	hashAlg := GetHashAlgorithm(workspaceRoot)

	// Try cache first, fall back to file scan only on first access.
	lastEvent := getCachedLastEvent(sessionID)
	if lastEvent == nil {
		var err error
		lastEvent, err = GetLastEvent(workspaceRoot, sessionID)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("get last event: %w", err)
		}
	}

	if lastEvent != nil {
		envelope.Metadata.Seq = lastEvent.Metadata.Seq + 1
		envelope.HashedPayload.PriorHash = lastEvent.Metadata.Hash
	} else {
		envelope.Metadata.Seq = 1
		if prior, _ := GetLastGlobalEvent(workspaceRoot, sessionID); prior != nil {
			envelope.HashedPayload.PriorHash = prior.Metadata.Hash
		}
	}

	canonical, err := CanonicalizeEvent(&envelope.HashedPayload)
	if err != nil {
		return fmt.Errorf("canonicalize: %w", err)
	}

	eventHash, err := HashEvent(canonical, hashAlg)
	if err != nil {
		return fmt.Errorf("hash: %w", err)
	}
	envelope.Metadata.Hash = eventHash

	line, err := json.Marshal(envelope)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}

	f, err := os.OpenFile(eventsFile, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return fmt.Errorf("open ledger: %w", err)
	}
	defer f.Close()

	// k4-followups-review B1: a short write (disk full, quota, etc.) followed by an I/O error can leave a
	// line fragment on disk with no trailing newline -- the NEXT successful append then glues onto it,
	// producing one malformed line that boot replay silently skips (GetLastEvent / replay scanners expect
	// one JSON object per line). Two parts close this:
	//  1. On a write error below, truncate back to the size we had before this write, so a failed append
	//     never leaves a partial line for the next append to corrupt.
	//  2. Before writing, if the file already ends in a torn (non-newline-terminated) tail from an EARLIER
	//     failure that predates this fix (or from any other writer), heal it by writing a newline first --
	//     a bare newline on its own line is harmless to append-only JSONL readers, and it isolates our new,
	//     complete line from whatever partial fragment preceded it.
	if info, statErr := f.Stat(); statErr == nil && info.Size() > 0 {
		buf := make([]byte, 1)
		if _, readErr := f.ReadAt(buf, info.Size()-1); readErr == nil && buf[0] != '\n' {
			if _, werr := f.Write([]byte("\n")); werr != nil {
				return fmt.Errorf("heal torn ledger tail: %w", werr)
			}
		}
	}
	// k4-delta-review: if Stat fails here, preSize must NOT default to 0 -- a later truncate to a bogus 0
	// would wipe the entire hash-chained ledger on a write failure, not just the new line. Skip the
	// truncate-on-error entirely in that (rare: the file was just opened successfully) case.
	preSize, statOK := int64(0), false
	if info, statErr := f.Stat(); statErr == nil {
		preSize, statOK = info.Size(), true
	}
	if _, err = fmt.Fprintf(f, "%s\n", line); err != nil {
		if !statOK {
			slog.Error("ledger: append failed and the pre-write size could not be read; skipping truncate "+
				"to avoid wiping the ledger on a bogus size -- a torn line fragment may remain on disk",
				"session", sessionID, "write_err", err)
		} else if truncErr := f.Truncate(preSize); truncErr != nil {
			slog.Error("ledger: append failed AND truncate-back-to-known-good-size also failed; "+
				"a torn line fragment may remain on disk", "session", sessionID, "write_err", err, "truncate_err", truncErr)
		}
		return err
	}

	// Update cache after successful write.
	setCachedLastEvent(sessionID, envelope)
	return nil
}

func getCachedLastEvent(sessionID string) *EventEnvelope {
	lastEventCache.mu.RLock()
	defer lastEventCache.mu.RUnlock()
	return lastEventCache.bySession[sessionID]
}

// resetLedgerCacheForTest clears the package-level lastEventCache. Only intended
// for tests: when -count>=2 reuses the same sessionID across fresh workspace
// roots, the cache from the prior iteration's root leaks into the new one and
// computes a wrong prior_hash (breaking chain-integrity assertions). Callers
// should invoke this via t.Cleanup at the start of any test that pins a
// sessionID literal.
func resetLedgerCacheForTest() {
	lastEventCache.mu.Lock()
	defer lastEventCache.mu.Unlock()
	lastEventCache.bySession = make(map[string]*EventEnvelope)
}

func setCachedLastEvent(sessionID string, env *EventEnvelope) {
	lastEventCache.mu.Lock()
	defer lastEventCache.mu.Unlock()
	// Store a copy to prevent mutation.
	cp := *env
	lastEventCache.bySession[sessionID] = &cp
}

// ledgerLineMaxBytes caps one events.jsonl line for the bufio.Scanner readers
// of a ledger bucket. bufio.Scanner's default is 64 KiB and ledger lines run
// far longer (a Stage import room entry ~250 KiB, room-meta ~1 MiB,
// room-archive ~4 MiB); a scanner that meets a longer line stops with
// "bufio.Scanner: token too long". The buffer grows on demand from its
// initial size, so ordinary files pay nothing for the high ceiling.
const ledgerLineMaxBytes = 256 << 20

// GetLastEvent returns the last event in a session ledger, or nil if empty.
//
// It reads the file backwards from the end and returns the last line that
// parses as an EventEnvelope, skipping blank and unparseable lines, so a torn
// final fragment falls back to the previous complete event. Lines may be of
// any length: this was a default bufio.Scanner (64 KiB per line), and after a
// restart (empty lastEventCache) the first append to a bucket holding a longer
// line failed with "bufio.Scanner: token too long" and wrote nothing.
func GetLastEvent(workspaceRoot, sessionID string) (*EventEnvelope, error) {
	eventsFile := filepath.Join(workspaceRoot, ".cog", "ledger", pathsafe.SanitizeComponent(sessionID), "events.jsonl")

	f, err := os.Open(eventsFile)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return lastEnvelopeInFile(f)
}

// lastEventReadChunk is how many bytes lastEnvelopeInFile reads per step back
// from the end of the file.
const lastEventReadChunk = 64 << 10

// lastEnvelopeInFile returns the last line of f that parses as an
// EventEnvelope, or nil when there is none. It reads backwards in chunks, so
// the cost follows the length of the tail it looks at, not the size of the
// file; a line longer than a chunk is read whole once its start is found.
func lastEnvelopeInFile(f *os.File) (*EventEnvelope, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	end := info.Size() // exclusive end of the line being looked at
	pos := end         // file offset of chunk
	buf := make([]byte, min(end, lastEventReadChunk))
	var chunk []byte
	for pos > 0 {
		n := min(pos, int64(len(buf)))
		pos -= n
		chunk = buf[:n]
		if _, err := f.ReadAt(chunk, pos); err != nil {
			return nil, err
		}
		for i := bytes.LastIndexByte(chunk, '\n'); i >= 0; i = bytes.LastIndexByte(chunk[:i], '\n') {
			nl := pos + int64(i)
			if env, err := envelopeInRange(f, chunk, pos, nl+1, end); env != nil || err != nil {
				return env, err
			}
			end = nl
		}
	}
	// The first line of the file, which has no newline before it.
	return envelopeInRange(f, chunk, pos, 0, end)
}

// envelopeInRange parses the file bytes [start, end) as one ledger line,
// taking them from chunk (the file bytes at offset chunkOff) when it holds
// them all and reading them otherwise. A blank or unparseable line yields
// nil, nil: the caller skips it, as the forward scanner did.
func envelopeInRange(f *os.File, chunk []byte, chunkOff, start, end int64) (*EventEnvelope, error) {
	var line []byte
	if start >= chunkOff && end <= chunkOff+int64(len(chunk)) {
		line = chunk[start-chunkOff : end-chunkOff]
	} else {
		line = make([]byte, end-start)
		if _, err := f.ReadAt(line, start); err != nil {
			return nil, err
		}
	}
	line = bytes.TrimSuffix(line, []byte{'\r'}) // bufio.ScanLines dropped a trailing CR too
	if len(line) == 0 {
		return nil, nil
	}
	var env EventEnvelope
	if json.Unmarshal(line, &env) != nil {
		return nil, nil
	}
	return &env, nil
}

// GetLastGlobalEvent returns the last event from the most-recently-modified
// session in .cog/ledger/ that is NOT currentSessionID.
// Used on process startup to chain the new session's genesis event to the
// previous session's final event, maintaining a continuous cross-session ledger.
// Returns nil (without error) if there is no prior session.
func GetLastGlobalEvent(workspaceRoot, currentSessionID string) (*EventEnvelope, error) {
	ledgerBase := filepath.Join(workspaceRoot, ".cog", "ledger")

	entries, err := os.ReadDir(ledgerBase)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	// Directory entries are always the sanitized (on-disk) form of a session
	// ID; sanitize currentSessionID the same way before comparing so the
	// current session's own ledger dir isn't mistaken for a "prior session"
	// when currentSessionID contains characters SanitizeComponent rewrites.
	currentSanitized := pathsafe.SanitizeComponent(currentSessionID)

	var newestTime int64
	var newestSession string

	for _, e := range entries {
		if !e.IsDir() || e.Name() == currentSanitized {
			continue
		}
		eventsPath := filepath.Join(ledgerBase, e.Name(), "events.jsonl")
		info, err := os.Stat(eventsPath)
		if err != nil {
			continue
		}
		if mt := info.ModTime().UnixNano(); mt > newestTime {
			newestTime = mt
			newestSession = e.Name()
		}
	}

	if newestSession == "" {
		return nil, nil
	}
	return GetLastEvent(workspaceRoot, newestSession)
}

// GetHashAlgorithm returns the hash algorithm configured for the workspace.
// Defaults to "sha256" if no genesis event is found.
func GetHashAlgorithm(workspaceRoot string) string {
	genesisFile := filepath.Join(workspaceRoot, ".cog", "ledger", "genesis", "events.jsonl")
	f, err := os.Open(genesisFile)
	if err != nil {
		return "sha256"
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), ledgerLineMaxBytes)
	if scanner.Scan() {
		var env EventEnvelope
		if err := json.Unmarshal(scanner.Bytes(), &env); err == nil {
			if alg, ok := env.HashedPayload.Data["hash_algorithm"].(string); ok && alg != "" {
				return alg
			}
		}
	}
	return "sha256"
}
