// connector_bindings.go — the kernel's table of connector room bindings
// (Amendment 1 §6 to rfc-stage-into-the-kernel: "Connector bindings and
// connector keys after the cutover").
//
// A binding is the bearer handle a connector seat gets back from attach_room
// ("CW-1A2B" on the Python Stage) and passes to every room tool after it. It
// names one room. The Python Stage keeps them in STATE/connector-bindings.json;
// the snapshot cutover imports every still-valid one into this table, so a
// seat keeps working across the cutover without calling attach_room again
// (test T-a).
//
// Lifecycle: Python's rule, not a new one (mcp_connector.py _live_binding,
// _touch_binding, BINDING_TTL_S). A binding is live while it has been idle for
// at most ConnectorBindingTTL (24 h) since its LAST USE, and every successful
// use slides that window forward to a full 24 h from the moment of use. It is
// not a fixed expiry from creation or from import: a seat that keeps using
// its binding never loses it, and an idle one lapses exactly when it would
// have on Python. The boundary is Python's too: refused only when
// now - last_used > TTL (strictly), so a binding used exactly 24 h ago is
// still live.
//
// Resolve and Touch are separate on purpose. Python slides the window only
// after the whole room check passes (the room exists, is not archived, is
// still reachable), so a refused call does not keep a binding alive. The tool
// layer therefore calls Resolve, runs its room checks, and then Touch. Touch
// re-checks expiry under the lock, so an expired binding cannot be revived.
//
// Seat check (§6, draft 6): Python's, and only Python's (_room,
// mcp_connector.py:644-675). A caller on a guest connector resolves only the
// bindings that guest minted (b.guest == its person id); any other caller
// resolves any binding. The recorded client is NOT compared: Python's room
// tools never compare it (only the events subscription path reads it,
// mcp_events.py:242), so it is carried as data. Draft 5 proposed refusing an
// OAuth caller whose client differs or is missing; draft 6 withdrew that as
// an untested tightening that could strand a seat. The (seat, client_id)
// binding belongs to new KB- bindings, not to imported CW- ones. Every
// refusal, whether the id is missing, expired or another guest's, is the same
// ErrConnectorBindingUnknown (Python: "unknown binding ...; call attach_room
// first").
//
// Ids are secrets of 16 bits ("CW-" plus 4 hex digits), cheap to brute-force
// from a plain sha256, so the table never holds or logs one. It is keyed by
// HMAC-SHA256(key, id), with key the vaulted binding-HMAC key that the export
// also uses (§5.4: "A CW- binding id becomes its HMAC under the vaulted
// binding-HMAC key"). Import takes that HMAC; Resolve and Touch take the raw
// id a seat presents and compute it.
//
// Durability follows the share-link store: an import appends a ledger event
// (.cog/ledger/connector-bindings/events.jsonl, a reserved bucket so no
// session id can splice into it) BEFORE memory changes, and
// RebuildConnectorBindingStoreFromLedger replays the bucket at boot. A use is
// recorded in memory at once, and written to the ledger at most once every
// connectorBindingTouchPersistEvery (5 min) per binding: Python's
// _BINDINGS_REFRESH_SAVE_S. A restart can therefore lose up to five minutes
// of sliding on a binding, which shortens its life and never lengthens it.
//
// Candidate only: nothing in the server constructs this store yet. Minting
// new (KB-) bindings is a later slice (§6, "New bindings"); CW- ids are never
// minted again, so this table only imports, resolves and slides.
package engine

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// connectorBindingsLedgerSession is the ledger bucket for binding events.
const connectorBindingsLedgerSession = "connector-bindings"

// ConnectorBindingTTL is Python's BINDING_TTL_S: idle time after which a
// binding answers as unknown.
const ConnectorBindingTTL = 24 * time.Hour

// connectorBindingTouchPersistEvery is Python's _BINDINGS_REFRESH_SAVE_S.
const connectorBindingTouchPersistEvery = 5 * time.Minute

// maxConnectorBindings bounds the table. The live Stage holds about 220.
const maxConnectorBindings = 10000

var (
	// ErrConnectorBindingUnknown is every refusal of a binding: missing,
	// expired, or recorded for another seat.
	ErrConnectorBindingUnknown = errors.New("unknown connector binding")
	// ErrConnectorBindingExpired refuses an import whose binding is already
	// idle past the TTL. Nothing is written.
	ErrConnectorBindingExpired = errors.New("connector binding already expired")
	// ErrConnectorBindingsAtCapacity maps to 429.
	ErrConnectorBindingsAtCapacity = errors.New("connector binding table at capacity")
	// ErrConnectorBindingsLedgerAppendFailed maps to 503; memory is untouched.
	ErrConnectorBindingsLedgerAppendFailed = errors.New("connector-bindings ledger append failed")
	// ErrConnectorBindingStaleAttempt refuses an import whose id is held live
	// by a different import attempt. Nothing is written.
	ErrConnectorBindingStaleAttempt = errors.New("connector binding held live by another import attempt")
	// ErrConnectorBindingAttemptRetired refuses an import under an attempt
	// that was rolled back. Nothing is written.
	ErrConnectorBindingAttemptRetired = errors.New("connector binding import attempt was retired")
	// ErrConnectorBindingAttemptInvalid refuses a malformed attempt id.
	ErrConnectorBindingAttemptInvalid = errors.New("connector binding attempt id must be 8 to 64 lowercase hex characters")
)

var (
	connectorBindingHashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// The Python Stage's ids: f"CW-{secrets.token_hex(2).upper()}".
	connectorBindingIDRe = regexp.MustCompile(`^CW-[0-9A-F]{4}$`)
	// Import attempt ids are lowercase hex. Empty means "no attempt" and is
	// accepted by Import but never retired.
	connectorBindingAttemptRe = regexp.MustCompile(`^[0-9a-f]{8,64}$`)
)

// ConnectorBinding is one row. IDHash is the HMAC of the id, never the id.
// Immutable once published: a touch replaces the pointer.
type ConnectorBinding struct {
	IDHash     string
	Room       string
	Client     string // OAuth client_id of the seat that attached, as data; "" = none. Not compared (§6).
	Guest      string // guest person id when a guest connector attached; "" otherwise
	Session    string // the attach call's optional session label
	BoardHash  string // last board digest sent to this binding (stage_sync), carried as data
	Attempt    string // the import attempt that wrote the row; "" = untagged (§5.6)
	CreatedAt  time.Time
	LastUsedAt time.Time
	// persistedAt is the LastUsedAt the ledger last recorded.
	persistedAt time.Time
}

// ExpiresAt is the moment the binding stops answering: a full TTL after its
// last use. It moves every time the binding is used.
func (b *ConnectorBinding) ExpiresAt() time.Time { return b.LastUsedAt.Add(ConnectorBindingTTL) }

// expired is Python's `time.time() - ts > BINDING_TTL_S`.
func (b *ConnectorBinding) expired(now time.Time) bool {
	return now.Sub(b.LastUsedAt) > ConnectorBindingTTL
}

// ConnectorBindingCaller is the seat presenting a binding.
type ConnectorBindingCaller struct {
	// GuestPID is the person id when the request came in on a guest
	// connector (Python's _guest_pid()), "" for every other door.
	GuestPID string
}

// admits is Python's seat check: `if g and b.get("guest") != g: unknown`.
func (b *ConnectorBinding) admits(c ConnectorBindingCaller) bool {
	if c.GuestPID != "" {
		return b.Guest == c.GuestPID
	}
	return true
}

// ConnectorBindingImport is one row of the importer's input: a Python
// binding with its id already replaced by the HMAC.
type ConnectorBindingImport struct {
	IDHash    string `json:"id_hmac"`
	Room      string `json:"room_id"`
	Client    string `json:"client,omitempty"`
	Guest     string `json:"guest,omitempty"`
	Session   string `json:"session,omitempty"`
	BoardHash string `json:"board_hash,omitempty"`
	// LastUsedAt is Python's `ts`, the last use (or the attach, if never
	// used since). Its expiry is LastUsedAt + TTL, carried over unchanged.
	LastUsedAt time.Time `json:"last_used_at"`
	// Attempt is the importer's attempt id (§5.6). "" for callers that do not
	// track attempts; otherwise lowercase hex, 8 to 64 characters.
	Attempt string `json:"attempt,omitempty"`
}

func (in *ConnectorBindingImport) validate() error {
	if !connectorBindingHashRe.MatchString(in.IDHash) {
		return fmt.Errorf("id_hmac must be 64 lowercase hex characters (HMAC-SHA256 of the binding id)")
	}
	if in.Attempt != "" && !connectorBindingAttemptRe.MatchString(in.Attempt) {
		return fmt.Errorf("attempt: %w", ErrConnectorBindingAttemptInvalid)
	}
	// The shared Stage room-id rule (stage_ownership.go); every room_id in the
	// live snapshot matches it.
	if !stageOwnershipRoomRe.MatchString(in.Room) {
		return fmt.Errorf("room_id must match %s", stageOwnershipRoomRe)
	}
	if len(in.Client) > 512 || len(in.Guest) > 128 || len(in.Session) > 256 || len(in.BoardHash) > 64 {
		return fmt.Errorf("client, guest, session or board_hash is too long")
	}
	if in.Guest != "" && !validActorID(in.Guest) {
		return fmt.Errorf("guest must match %s", actorIDPattern)
	}
	if in.LastUsedAt.IsZero() {
		return fmt.Errorf("last_used_at is required")
	}
	return nil
}

// ConnectorBindingStore is the in-memory, ledger-backed table.
type ConnectorBindingStore struct {
	mu              sync.RWMutex
	byHash          map[string]*ConnectorBinding
	retiredAttempts map[string]bool // attempts rolled back by RetireAttempt; never written again
	hmacKey         []byte
	workspaceRoot   string
	appendEvent     identityGrantAppendFunc
	now             func() time.Time
}

// NewConnectorBindingStore returns an empty table. hmacKey is the vaulted
// binding-HMAC key and must not be empty. workspaceRoot "" means in-memory
// only.
func NewConnectorBindingStore(workspaceRoot string, hmacKey []byte) (*ConnectorBindingStore, error) {
	if len(hmacKey) < 16 {
		return nil, fmt.Errorf("connector bindings: the HMAC key must be at least 16 bytes")
	}
	return &ConnectorBindingStore{
		byHash:          make(map[string]*ConnectorBinding),
		retiredAttempts: make(map[string]bool),
		hmacKey:         append([]byte(nil), hmacKey...),
		workspaceRoot:   workspaceRoot,
		// The bucket is reserved (ledger.go), so only this path writes it.
		// Events are not published: they carry nothing a subscriber reads.
		appendEvent: appendReservedLedgerEvent,
		now:         func() time.Time { return time.Now().UTC() },
	}, nil
}

// IDHash is HMAC-SHA256(key, id) in lowercase hex: the table's key for a raw
// binding id, and the form the export carries.
func (st *ConnectorBindingStore) IDHash(id string) string {
	m := hmac.New(sha256.New, st.hmacKey)
	m.Write([]byte(id))
	return hex.EncodeToString(m.Sum(nil))
}

// Import writes one still-valid binding as it is: room, seat, session, board
// digest and last use unchanged, so its expiry is the one it had on Python.
// A binding already idle past the TTL is refused with
// ErrConnectorBindingExpired and nothing is written (§6: "A binding already
// expired at the stop is not imported"). Idempotent by HMAC: re-importing a
// live binding returns the row already held and writes nothing, so an
// interrupted import re-runs as is (§5.6).
func (st *ConnectorBindingStore) Import(in ConnectorBindingImport) (*ConnectorBinding, error) {
	if err := in.validate(); err != nil {
		return nil, err
	}
	now := st.now()
	lastUsed := in.LastUsedAt.UTC()
	if now.Sub(lastUsed) > ConnectorBindingTTL {
		return nil, ErrConnectorBindingExpired
	}
	// A last use in the future (clock skew, a bad export) is clamped to now,
	// so no binding is ever carried in with more than a full TTL left.
	if lastUsed.After(now) {
		lastUsed = now
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	// A rolled-back attempt can never write again. The empty attempt is never
	// in this set (RetireAttempt refuses it).
	if st.retiredAttempts[in.Attempt] {
		return nil, ErrConnectorBindingAttemptRetired
	}
	if cur, ok := st.byHash[in.IDHash]; ok && !cur.expired(now) {
		// The same attempt (both empty included) keeps the idempotent
		// behaviour; another attempt's live row is not silently reused (§5.6).
		if cur.Attempt != in.Attempt {
			return nil, ErrConnectorBindingStaleAttempt
		}
		return cur, nil
	}
	if _, ok := st.byHash[in.IDHash]; !ok && len(st.byHash) >= maxConnectorBindings {
		st.evictExpiredLocked(now)
		if len(st.byHash) >= maxConnectorBindings {
			return nil, fmt.Errorf("%w: %d bindings", ErrConnectorBindingsAtCapacity, maxConnectorBindings)
		}
	}
	b := &ConnectorBinding{
		IDHash: in.IDHash, Room: in.Room, Client: in.Client, Guest: in.Guest,
		Session: in.Session, BoardHash: in.BoardHash, Attempt: in.Attempt,
		CreatedAt: now, LastUsedAt: lastUsed,
	}
	b.persistedAt = b.LastUsedAt
	if err := st.appendLocked("connector.binding.imported", bindingData(b), now); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrConnectorBindingsLedgerAppendFailed, err)
	}
	st.byHash[b.IDHash] = b
	return b, nil
}

// Resolve returns the binding a seat presents, without using it. It answers
// ErrConnectorBindingUnknown for a malformed, missing or expired id and for
// one recorded for another seat.
func (st *ConnectorBindingStore) Resolve(id string, caller ConnectorBindingCaller) (*ConnectorBinding, error) {
	if !connectorBindingIDRe.MatchString(id) {
		return nil, ErrConnectorBindingUnknown
	}
	h := st.IDHash(id)
	st.mu.RLock()
	defer st.mu.RUnlock()
	b, ok := st.byHash[h]
	if !ok || b.expired(st.now()) || !b.admits(caller) {
		return nil, ErrConnectorBindingUnknown
	}
	return b, nil
}

// Touch records a successful use: the binding's last use becomes now, so it
// has a full TTL left from this moment (the sliding expiry). The caller has
// already passed Resolve and its room checks. A binding that expired in
// between, or that this seat may not use, is refused and not revived. The
// returned error is ErrConnectorBindingUnknown, or nil: a failed ledger
// write of the slide is not the caller's failure (the use happened), so it
// leaves memory slid and is retried on the next touch.
func (st *ConnectorBindingStore) Touch(id string, caller ConnectorBindingCaller) (*ConnectorBinding, error) {
	if !connectorBindingIDRe.MatchString(id) {
		return nil, ErrConnectorBindingUnknown
	}
	h := st.IDHash(id)
	now := st.now()
	st.mu.Lock()
	defer st.mu.Unlock()
	b, ok := st.byHash[h]
	if !ok || b.expired(now) || !b.admits(caller) {
		return nil, ErrConnectorBindingUnknown
	}
	next := *b
	next.LastUsedAt = now
	if now.Sub(b.persistedAt) >= connectorBindingTouchPersistEvery {
		d := map[string]interface{}{"id_hmac": next.IDHash, "last_used_at": now.Format(time.RFC3339Nano)}
		if err := st.appendLocked("connector.binding.touched", d, now); err == nil {
			next.persistedAt = now
		}
	}
	st.byHash[h] = &next
	return &next, nil
}

// Len returns the number of rows held, expired ones included.
func (st *ConnectorBindingStore) Len() int {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return len(st.byHash)
}

func (st *ConnectorBindingStore) evictExpiredLocked(now time.Time) {
	for h, b := range st.byHash {
		if b.expired(now) {
			delete(st.byHash, h)
		}
	}
}

// RetireAttempt rolls back one import attempt: every row it wrote, live or
// expired, leaves the table, and the attempt can never import again. The
// ledger keeps its history. Retirement is a state event, not a rewrite.
//
// Write-ahead: ONE connector.binding.attempt_retired event is appended first,
// and memory changes only if that append succeeds (otherwise the error wraps
// ErrConnectorBindingsLedgerAppendFailed and nothing changes). Retiring an
// attempt already retired returns 0 and writes nothing. The count is the
// number of rows the attempt had in the table.
func (st *ConnectorBindingStore) RetireAttempt(attempt string) (int, error) {
	if !connectorBindingAttemptRe.MatchString(attempt) {
		return 0, fmt.Errorf("retire: %w", ErrConnectorBindingAttemptInvalid)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.retiredAttempts[attempt] {
		return 0, nil
	}
	n := 0
	for _, b := range st.byHash {
		if b.Attempt == attempt {
			n++
		}
	}
	now := st.now()
	data := map[string]interface{}{"attempt": attempt, "count": n}
	if err := st.appendLocked("connector.binding.attempt_retired", data, now); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrConnectorBindingsLedgerAppendFailed, err)
	}
	for h, b := range st.byHash {
		if b.Attempt == attempt {
			delete(st.byHash, h)
		}
	}
	st.retiredAttempts[attempt] = true
	return n, nil
}

// StaleUnits counts the LIVE rows (not expired) whose attempt differs from
// attempt. Untagged rows count as different from any non-empty attempt. This
// is this store's contribution to stage_global_units.stale_global_units: an
// importer starting attempt attempt must find 0.
func (st *ConnectorBindingStore) StaleUnits(attempt string) int {
	st.mu.RLock()
	defer st.mu.RUnlock()
	now := st.now()
	n := 0
	for _, b := range st.byHash {
		if !b.expired(now) && b.Attempt != attempt {
			n++
		}
	}
	return n
}

// LiveByAttempt counts the live rows per attempt, for reporting. Untagged
// rows are under the key "".
func (st *ConnectorBindingStore) LiveByAttempt() map[string]int {
	st.mu.RLock()
	defer st.mu.RUnlock()
	now := st.now()
	out := make(map[string]int)
	for _, b := range st.byHash {
		if !b.expired(now) {
			out[b.Attempt]++
		}
	}
	return out
}

// ─── ledger ──────────────────────────────────────────────────────────────────

func bindingData(b *ConnectorBinding) map[string]interface{} {
	return map[string]interface{}{
		"id_hmac":      b.IDHash,
		"room_id":      b.Room,
		"client":       b.Client,
		"guest":        b.Guest,
		"session":      b.Session,
		"board_hash":   b.BoardHash,
		"attempt":      b.Attempt,
		"created_at":   b.CreatedAt.Format(time.RFC3339Nano),
		"last_used_at": b.LastUsedAt.Format(time.RFC3339Nano),
	}
}

func (st *ConnectorBindingStore) appendLocked(eventType string, data map[string]interface{}, now time.Time) error {
	if st.workspaceRoot == "" {
		return nil
	}
	env := &EventEnvelope{
		HashedPayload: EventPayload{
			Type:      eventType,
			Timestamp: now.Format(time.RFC3339),
			SessionID: connectorBindingsLedgerSession,
			Data:      data,
		},
		Metadata: EventMetadata{Source: "connector-bindings"},
	}
	return st.appendEvent(st.workspaceRoot, connectorBindingsLedgerSession, env)
}

func parseRFC3339NanoLenient(v interface{}) time.Time {
	s, ok := v.(string)
	if !ok {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// RebuildConnectorBindingStoreFromLedger replays the bindings ledger. A
// missing file is an empty table; malformed lines are skipped. Rows already
// expired are dropped, and a last use later than now is clamped to now.
func RebuildConnectorBindingStoreFromLedger(workspaceRoot string, hmacKey []byte) (*ConnectorBindingStore, error) {
	st, err := NewConnectorBindingStore(workspaceRoot, hmacKey)
	if err != nil || workspaceRoot == "" {
		return st, err
	}
	path := filepath.Join(workspaceRoot, ".cog", "ledger", connectorBindingsLedgerSession, "events.jsonl")
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return st, fmt.Errorf("open connector-bindings ledger: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var env EventEnvelope
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			continue
		}
		st.applyLedgerEvent(&env)
	}
	if err := sc.Err(); err != nil {
		return st, fmt.Errorf("scan connector-bindings ledger: %w", err)
	}
	now := st.now()
	for h, b := range st.byHash {
		if b.LastUsedAt.After(now) {
			next := *b
			next.LastUsedAt, next.persistedAt = now, now
			st.byHash[h] = &next
		}
	}
	st.evictExpiredLocked(now)
	return st, nil
}

// applyLedgerEvent runs only during rebuild, before the store is published.
func (st *ConnectorBindingStore) applyLedgerEvent(env *EventEnvelope) {
	d := env.HashedPayload.Data
	str := func(k string) string { s, _ := d[k].(string); return s }
	// The retirement event names an attempt, not a row, so it is handled
	// before the id_hmac check. It removes the rows the attempt had at this
	// point in the log, and marks the attempt retired for later imports.
	if env.HashedPayload.Type == "connector.binding.attempt_retired" {
		a := str("attempt")
		if !connectorBindingAttemptRe.MatchString(a) {
			return
		}
		for h, b := range st.byHash {
			if b.Attempt == a {
				delete(st.byHash, h)
			}
		}
		st.retiredAttempts[a] = true
		return
	}
	h := str("id_hmac")
	if !connectorBindingHashRe.MatchString(h) {
		return
	}
	switch env.HashedPayload.Type {
	case "connector.binding.imported":
		// An import written under an attempt that was later retired is not
		// replayed: a retired attempt never holds a row.
		if st.retiredAttempts[str("attempt")] {
			return
		}
		b := &ConnectorBinding{
			IDHash: h, Room: str("room_id"), Client: str("client"), Guest: str("guest"),
			Session: str("session"), BoardHash: str("board_hash"), Attempt: str("attempt"),
			CreatedAt:  parseRFC3339NanoLenient(d["created_at"]),
			LastUsedAt: parseRFC3339NanoLenient(d["last_used_at"]),
		}
		if b.Room == "" || b.LastUsedAt.IsZero() {
			return
		}
		b.persistedAt = b.LastUsedAt
		st.byHash[h] = b
	case "connector.binding.touched":
		b, ok := st.byHash[h]
		t := parseRFC3339NanoLenient(d["last_used_at"])
		if !ok || t.IsZero() || !t.After(b.LastUsedAt) {
			return
		}
		next := *b
		next.LastUsedAt, next.persistedAt = t, t
		st.byHash[h] = &next
	}
}
