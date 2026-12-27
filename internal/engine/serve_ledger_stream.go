// serve_ledger_stream.go - named log streams on the kernel ledger, for a
// harness that keeps its own log (RFC-kernel-event-ledger-as-observation-point
// D1, D2 and D5).
//
//	POST /v1/ledger/append   with "stream" and "entry_id" set
//	GET  /v1/ledger/entries  ?stream=…&after_seq=…&limit=…&verify_chain=…
//
// Both take ScopeLedgerAppend. What a stream adds to the plain append:
//
//   - The writer is the verified grant, never a request field. It is part of
//     the bucket name, so two writers using one stream name have two logs, and
//     no caller can write into or read back another's.
//   - entry_id is the entry's own id at its source. Sending an entry again
//     returns the first append, so a client may resend whatever it is unsure
//     of; sending different content under a used id is refused.
//   - The content is withheld from the kernel-wide event readers that a write
//     grant reaches (the cog_read_ledger family, /v1/events, the live stream):
//     a harness log holds full tool results. GET /v1/ledger (ledger:read) and
//     the writer's own GET /v1/ledger/entries return it.
//
// A connector seat reaches the same streams through the append_log and
// read_log tools (mcp_stage_log.go).
package engine

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

const (
	// LedgerStreamEventType is the ledger event type of a stream entry.
	LedgerStreamEventType = "ledger.stream.entry"

	// ledgerStreamBucketPrefix starts every stream's bucket name. AppendEvent
	// refuses the prefix (isReservedLedgerBucket), so an unvalidated session
	// id cannot splice events into a stream.
	ledgerStreamBucketPrefix = "log-stream-"

	maxLedgerEntryIDLen = 512

	// maxLedgerEntriesPage bounds the content bytes of one page. A page
	// always holds at least one entry, whatever its size.
	maxLedgerEntriesPage = 8 << 20
)

// ErrLedgerEntryConflict is returned when an entry_id is already held with
// different content.
var ErrLedgerEntryConflict = errors.New("ledger append: entry_id is already used for different content")

// Lowercase only: a case-insensitive filesystem maps "Log" and "log" onto one
// directory.
var ledgerStreamName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}[a-z0-9]$|^[a-z0-9]$`)

// ledgerStreamWriter is the sign-in an entry arrived through ("recorded_by").
// It is not the entry's author: an author id and signature can be added to the
// event data as fields of their own, and entries without them still verify.
type ledgerStreamWriter struct {
	Surface string `json:"surface"`
	Actor   string `json:"actor,omitempty"`
	GrantID string `json:"grant_id"`
}

// ledgerStreamWriterFrom returns the verified caller, or the zero writer when
// the grant gate is disabled. That one means "unidentified" and has streams of
// its own.
func ledgerStreamWriterFrom(r *http.Request) ledgerStreamWriter {
	g, ok := grantFromContext(r.Context())
	if !ok {
		return ledgerStreamWriter{}
	}
	return ledgerStreamWriter{Surface: g.Surface, Actor: g.Actor, GrantID: g.GrantID}
}

// ledgerStreamBucket names the bucket of writer's stream. The grant id is left
// out: grants are renewed, and the log must outlive them.
func ledgerStreamBucket(w ledgerStreamWriter, stream string) (string, error) {
	if !ledgerStreamName.MatchString(stream) {
		return "", fmt.Errorf("%w: stream %q must be 1-64 of a-z 0-9 . _ - and start and end with a letter or digit", ErrLedgerAppendInvalid, stream)
	}
	sum := sha256.Sum256([]byte(w.Surface + "\x00" + w.Actor))
	return ledgerStreamBucketPrefix + hex.EncodeToString(sum[:8]) + "-" + stream, nil
}

func isLedgerStreamBucket(bucket string) bool {
	return len(bucket) >= len(ledgerStreamBucketPrefix) &&
		strings.EqualFold(bucket[:len(ledgerStreamBucketPrefix)], ledgerStreamBucketPrefix)
}

// withholdStreamContent returns data without a stream entry's content. The
// content_hash stays, so a reader can still tell which content it was.
func withholdStreamContent(eventType string, data map[string]interface{}) map[string]interface{} {
	if _, held := data["content"]; eventType != LedgerStreamEventType || !held {
		return data
	}
	out := make(map[string]interface{}, len(data))
	for k, v := range data {
		if k != "content" {
			out[k] = v
		}
	}
	out["content_withheld"] = true
	return out
}

// ledgerStreamStore serialises stream appends and remembers which entry ids
// each stream holds. The zero value is ready to use.
type ledgerStreamStore struct {
	mu      sync.Mutex
	entries map[string]map[string]*ledgerStreamHeld // bucket -> entry_id
}

type ledgerStreamHeld struct {
	seq         int64
	eventHash   string
	contentHash string
	synced      bool
}

func ledgerBucketFile(workspaceRoot, bucket string) string {
	return filepath.Join(workspaceRoot, ".cog", "ledger", bucket, "events.jsonl")
}

// heldLocked returns bucket's entry ids, reading the bucket on first use.
func (st *ledgerStreamStore) heldLocked(workspaceRoot, bucket string) (map[string]*ledgerStreamHeld, error) {
	if held, ok := st.entries[bucket]; ok {
		return held, nil
	}
	held := map[string]*ledgerStreamHeld{}
	err := scanLedgerBucket(workspaceRoot, bucket, func(env *EventEnvelope, _ error) bool {
		if env != nil {
			d := env.HashedPayload.Data
			held[dataString(d, "entry_id")] = &ledgerStreamHeld{
				seq: env.Metadata.Seq, eventHash: env.Metadata.Hash,
				contentHash: dataString(d, "content_hash"),
			}
		}
		return true
	})
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if st.entries == nil {
		st.entries = map[string]map[string]*ledgerStreamHeld{}
	}
	st.entries[bucket] = held
	return held, nil
}

// append adds one entry to writer's stream (see appendAll).
func (st *ledgerStreamStore) append(workspaceRoot string, writer ledgerStreamWriter, req LedgerAppendRequest) (*LedgerAppendResult, error) {
	if req.Bucket != "" {
		return nil, fmt.Errorf("%w: give stream or bucket, not both", ErrLedgerAppendInvalid)
	}
	res, err := st.appendAll(workspaceRoot, writer, req.Stream, []LedgerAppendRequest{req})
	if err != nil {
		return nil, err
	}
	if res[0] == nil {
		return nil, fmt.Errorf("%w: %q", ErrLedgerEntryConflict, req.EntryID)
	}
	return res[0], nil
}

// appendAll adds entries to writer's stream in order. An entry the stream
// already holds yields its first append; one whose entry_id holds different
// content yields nil and does not stop the others. An invalid entry refuses
// the whole call before anything is written. It returns only once every line is
// on disk: a client may drop its own copy on the strength of the answer.
func (st *ledgerStreamStore) appendAll(workspaceRoot string, writer ledgerStreamWriter, stream string, reqs []LedgerAppendRequest) ([]*LedgerAppendResult, error) {
	bucket, err := ledgerStreamBucket(writer, stream)
	if err != nil {
		return nil, err
	}
	datas := make([]map[string]interface{}, len(reqs))
	for i, req := range reqs {
		if req.EntryID == "" || len(req.EntryID) > maxLedgerEntryIDLen {
			return nil, fmt.Errorf("%w: entry_id is required with stream, up to %d bytes", ErrLedgerAppendInvalid, maxLedgerEntryIDLen)
		}
		data, err := ledgerAppendData(req)
		if err != nil {
			return nil, err
		}
		data["stream"] = stream
		data["entry_id"] = req.EntryID
		data["recorded_by"] = writer
		datas[i] = data
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	held, err := st.heldLocked(workspaceRoot, bucket)
	if err != nil {
		return nil, fmt.Errorf("ledger append: %w", err)
	}
	results := make([]*LedgerAppendResult, len(reqs))
	var unsynced []*ledgerStreamHeld
	for i, data := range datas {
		id, contentHash := reqs[i].EntryID, dataString(data, "content_hash")
		entry, duplicate := held[id]
		if duplicate && entry.contentHash != contentHash {
			continue
		}
		if !duplicate {
			env := &EventEnvelope{
				HashedPayload: EventPayload{
					Type: LedgerStreamEventType, Timestamp: nowISO(), SessionID: bucket, Data: data,
				},
				Metadata: EventMetadata{Source: "ledger-append"},
			}
			if err := appendReservedLedgerEvent(workspaceRoot, bucket, env); err != nil {
				return nil, fmt.Errorf("ledger append: %w", err)
			}
			entry = &ledgerStreamHeld{seq: env.Metadata.Seq, eventHash: env.Metadata.Hash, contentHash: contentHash}
			held[id] = entry
			public := *env
			public.HashedPayload.Data = withholdStreamContent(env.HashedPayload.Type, data)
			publishLedgerEvent(&public)
		}
		if !entry.synced {
			unsynced = append(unsynced, entry)
		}
		results[i] = &LedgerAppendResult{
			Stream: stream, EntryID: id, Duplicate: duplicate, Bucket: bucket,
			EventHash: entry.eventHash, Seq: entry.seq, ContentHash: contentHash,
		}
	}
	// A failed sync leaves the entries held but not synced, so the client's
	// retry syncs them again instead of appending them twice.
	if len(unsynced) > 0 {
		if err := syncLedgerBucket(workspaceRoot, bucket); err != nil {
			return nil, fmt.Errorf("ledger append: %w", err)
		}
		for _, entry := range unsynced {
			entry.synced = true
		}
	}
	return results, nil
}

func syncLedgerBucket(workspaceRoot, bucket string) error {
	f, err := os.OpenFile(ledgerBucketFile(workspaceRoot, bucket), os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return fsyncFile(f)
}

// scanLedgerBucket calls visit for each line of bucket, in order, until visit
// returns false. A line that does not parse is visited as an error.
func scanLedgerBucket(workspaceRoot, bucket string, visit func(*EventEnvelope, error) bool) error {
	f, err := os.Open(ledgerBucketFile(workspaceRoot, bucket))
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), ledgerLineMaxBytes)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var env EventEnvelope
		if err := json.Unmarshal(sc.Bytes(), &env); err != nil {
			if !visit(nil, err) {
				return nil
			}
			continue
		}
		if !visit(&env, nil) {
			return nil
		}
	}
	return sc.Err()
}

// LedgerStreamEntry is one entry of a stream, as its writer reads it back.
type LedgerStreamEntry struct {
	Seq         int64                  `json:"seq"`
	EntryID     string                 `json:"entry_id"`
	EventHash   string                 `json:"event_hash"`
	PriorHash   string                 `json:"prior_hash,omitempty"`
	Timestamp   string                 `json:"timestamp"` // when the kernel recorded it
	ObservedAt  string                 `json:"observed_at"`
	RecordedBy  map[string]interface{} `json:"recorded_by"`
	SourceURI   string                 `json:"source_uri,omitempty"`
	RoomID      string                 `json:"room_id,omitempty"`
	Content     *string                `json:"content,omitempty"`
	ContentHash string                 `json:"content_hash"`
	Metadata    map[string]interface{} `json:"metadata,omitempty"`
}

// LedgerStreamPage is the GET /v1/ledger/entries response. LastSeq is the
// stream's newest entry, so a client that lost its cursor can tell what the
// kernel holds. A stream with nothing in it is an empty page.
type LedgerStreamPage struct {
	Stream       string              `json:"stream"`
	Bucket       string              `json:"bucket"`
	Entries      []LedgerStreamEntry `json:"entries"`
	LastSeq      int64               `json:"last_seq"`
	NextAfterSeq int64               `json:"next_after_seq,omitempty"` // set when there is more
	Verification LedgerVerification  `json:"verification"`             // of the whole stream, not the page
}

// readLedgerStream reads one page: up to limit entries after afterSeq, and up to
// maxBytes of content but always at least one entry.
func readLedgerStream(workspaceRoot string, writer ledgerStreamWriter, stream string, afterSeq int64, limit, maxBytes int, verify bool) (*LedgerStreamPage, error) {
	bucket, err := ledgerStreamBucket(writer, stream)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultLedgerLimit
	}
	limit = min(limit, maxLedgerLimit)
	page := &LedgerStreamPage{
		Stream: stream, Bucket: bucket, Entries: []LedgerStreamEntry{},
		Verification: LedgerVerification{Requested: verify, Valid: verify},
	}
	hashAlg := GetHashAlgorithm(workspaceRoot)
	broken := func(seq int64, err error) {
		if page.Verification.Valid {
			page.Verification.Valid = false
			page.Verification.FirstBrokenSeq = seq
			page.Verification.FirstBrokenSession = bucket
		}
		page.Verification.Errors = append(page.Verification.Errors, fmt.Sprintf("seq=%d: %v", seq, err))
	}
	var last string
	size, full := 0, false
	err = scanLedgerBucket(workspaceRoot, bucket, func(env *EventEnvelope, parseErr error) bool {
		if parseErr != nil {
			if verify {
				broken(page.LastSeq+1, parseErr)
			}
			return true
		}
		seq := env.Metadata.Seq
		if verify {
			page.Verification.TotalChecked++
			if err := verifyEventAgainstChain(env, last, hashAlg); err != nil {
				broken(seq, err)
			} else if seq != page.LastSeq+1 {
				broken(seq, fmt.Errorf("sequence gap after %d", page.LastSeq))
			}
		}
		last, page.LastSeq = env.Metadata.Hash, seq
		if seq <= afterSeq || full {
			return true
		}
		e := ledgerStreamEntry(env)
		if e.Content != nil {
			size += len(*e.Content)
		}
		if n := len(page.Entries); n == limit || (n > 0 && size > maxBytes) {
			full = true
			page.NextAfterSeq = page.Entries[n-1].Seq
			return true
		}
		page.Entries = append(page.Entries, e)
		return true
	})
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return page, nil
}

func ledgerStreamEntry(env *EventEnvelope) LedgerStreamEntry {
	d := env.HashedPayload.Data
	e := LedgerStreamEntry{
		Seq: env.Metadata.Seq, EntryID: dataString(d, "entry_id"),
		EventHash: env.Metadata.Hash, PriorHash: env.HashedPayload.PriorHash,
		Timestamp: env.HashedPayload.Timestamp, ObservedAt: dataString(d, "observed_at"),
		SourceURI: dataString(d, "source_uri"), RoomID: dataString(d, "room"),
		ContentHash: dataString(d, "content_hash"),
	}
	e.RecordedBy, _ = d["recorded_by"].(map[string]interface{})
	e.Metadata, _ = d["metadata"].(map[string]interface{})
	if c, ok := d["content"].(string); ok {
		e.Content = &c
	}
	return e
}

// handleLedgerEntries serves GET /v1/ledger/entries.
//
//	200 → LedgerStreamPage (with verify_chain, check verification.valid)   400 → invalid
func (s *Server) handleLedgerEntries(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	q := r.URL.Query()
	var afterSeq int64
	var limit int
	var verify bool
	var err error
	if v := q.Get("after_seq"); v != "" {
		if afterSeq, err = strconv.ParseInt(v, 10, 64); err != nil || afterSeq < 0 {
			writeLedgerError(w, http.StatusBadRequest, "after_seq must be a non-negative integer")
			return
		}
	}
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 0 {
			writeLedgerError(w, http.StatusBadRequest, "limit must be a non-negative integer")
			return
		}
	}
	if v := q.Get("verify_chain"); v != "" {
		if verify, err = strconv.ParseBool(v); err != nil {
			writeLedgerError(w, http.StatusBadRequest, "verify_chain must be true or false")
			return
		}
	}
	page, err := readLedgerStream(s.cfg.WorkspaceRoot, ledgerStreamWriterFrom(r), q.Get("stream"), afterSeq, limit, maxLedgerEntriesPage, verify)
	switch {
	case errors.Is(err, ErrLedgerAppendInvalid):
		writeLedgerError(w, http.StatusBadRequest, err.Error())
	case err != nil:
		writeLedgerError(w, http.StatusInternalServerError, err.Error())
	default:
		_ = json.NewEncoder(w).Encode(page)
	}
}
