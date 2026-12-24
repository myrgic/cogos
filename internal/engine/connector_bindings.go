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
// bindings that guest minted (b.guest == its person id), and a guest's
// binding resolves for no one else (§6: "A guest binding resolves only for
// that guest"); any other caller resolves any non-guest binding. The recorded client is NOT compared: Python's room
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
// Attempt lifecycle (Amendment 1 §5.6): every imported row carries the id of
// the import attempt that wrote it ("" when untagged). An importer that
// rolls back calls RetireAttempt, which removes that attempt's rows and
// refuses it any further import. A new attempt calls StaleUnits first and
// must see 0; live rows of other attempts, and untagged rows, block it.
// RetireUntagged clears the untagged rows. Expired rows are never counted.
//
// New bindings (§6, "New bindings"): Mint issues KB- ids, 128 random bits
// ("KB-" plus 32 lowercase hex digits), bound to the (seat, client_id) that
// attached. A KB- row resolves only for that same seat and client; the TTL
// rule is the same sliding 24 h. CW- ids are never minted again. KB- rows
// carry no import attempt: they are not import units, so StaleUnits,
// LiveByAttempt and the retire calls never count or remove them.
//
// The server builds one table at boot from the vaulted stage/refs-hmac-key
// (stage_connector_bindings_boot.go).
package engine

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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

// maxConnectorBindingsPerSeat bounds the live KB- bindings one seat may hold,
// so no seat can fill the table. A seat is coarse: every chat of one OAuth
// client shares client:<client_id>, and on the Python Stage cog-duet minted
// 62 bindings in 24 h and ChatGPT peaked at 41 live (cutover readiness audit,
// CN-C9), so a cap of 50 would have refused attach_room within a day of the
// flip. 500 is about 8x the busiest client. Twenty seats at the cap fill
// maxConnectorBindings; the Stage has a handful of seats (claude-web's key
// link and OAuth seat, cog-duet, ChatGPT, the guest), and expired rows are
// evicted when the table is full.
const maxConnectorBindingsPerSeat = 500

var (
	// ErrConnectorBindingUnknown is every refusal of a binding: missing,
	// expired, or recorded for another seat.
	ErrConnectorBindingUnknown = errors.New("unknown connector binding")
	// ErrConnectorBindingExpired refuses an import whose binding is already
	// idle past the TTL. Nothing is written.
	ErrConnectorBindingExpired = errors.New("connector binding already expired")
	// ErrConnectorBindingSeatCap refuses a mint past the seat's live cap.
	ErrConnectorBindingSeatCap = errors.New("connector binding: this seat holds the most live bindings it may")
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
	// The kernel's own ids: "KB-" plus 128 random bits in lowercase hex.
	connectorBindingKBRe = regexp.MustCompile(`^KB-[0-9a-f]{32}$`)
	// Import attempt ids are lowercase hex. Empty means "no attempt" and is
	// accepted by Import but never retired.
	connectorBindingAttemptRe = regexp.MustCompile(`^[0-9a-f]{8,64}$`)
)

// ConnectorBinding is one row. IDHash is the HMAC of the id, never the id.
// Immutable once published: a touch replaces the pointer.
type ConnectorBinding struct {
	IDHash    string
	Room      string
	Client    string // OAuth client_id of the seat that attached, as data; "" = none. Not compared (§6).
	Guest     string // guest person id when a guest connector attached; "" otherwise
	Session   string // the attach call's optional session label
	BoardHash string // last board digest sent to this binding (stage_sync), carried as data
	Attempt   string // the import attempt that wrote the row; "" = untagged (§5.6)
	// Minted marks a KB- row the kernel issued (Mint); Seat is the seat it is
	// bound to. Both are zero for an imported CW- row.
	Minted     bool
	Seat       string
	CreatedAt  time.Time
	LastUsedAt time.Time
	// persistedAt is the LastUsedAt the ledger last recorded.
	persistedAt time.Time
}

// validConnectorBindingID reports whether id has the form of a CW- or KB-
// binding. Anything else is unknown without a lookup.
func validConnectorBindingID(id string) bool {
	return connectorBindingIDRe.MatchString(id) || connectorBindingKBRe.MatchString(id)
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
	// Seat names the seat presenting the binding (the door's principal: a
	// key link, a guest, an OAuth client). ClientID is its OAuth client_id,
	// "" when none. Both are compared for KB- rows only (§6).
	Seat     string
	ClientID string
}

// admits is Python's seat check for an imported row (`if g and
// b.get("guest") != g: unknown`, and nothing else: the recorded client is
// not compared), and the (seat, client_id) check for a minted KB- row.
func (b *ConnectorBinding) admits(c ConnectorBindingCaller) bool {
	if b.Minted && (b.Seat == "" || c.Seat != b.Seat || c.ClientID != b.Client) {
		return false
	}
	// A guest's binding resolves only for that guest (§6), and a guest
	// resolves only its own.
	if b.Guest != "" || c.GuestPID != "" {
		return b.Guest == c.GuestPID
	}
	return true
}

// Refusal reasons, for the log line of a refused binding (T-b). The caller
// always gets the same ErrConnectorBindingUnknown, whatever the reason.
const (
	ConnectorBindingRefusedUnknown = "unknown"
	ConnectorBindingRefusedExpired = "expired"
)

// ConnectorBindingRefusal says why a binding was refused, for logs only.
// Room is the Python room id the row named, "" when there is no row.
type ConnectorBindingRefusal struct {
	Reason string
	Room   string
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
	// tornAt is where a torn final fragment found at replay starts (cut
	// before the next append); -1 when there is none.
	tornAt int64
	now    func() time.Time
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
		tornAt:      -1,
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
// expired at the stop is not imported"). An import under a retired attempt
// is refused with ErrConnectorBindingAttemptRetired before the expiry check,
// so it gets that error even when the row would also be expired.
//
// Re-importing a live row under the same attempt returns the row already
// held and writes nothing, so an interrupted import re-runs as is (§5.6).
// An import whose attempt differs from a live row's attempt is refused with
// ErrConnectorBindingStaleAttempt. This includes an import with an empty
// attempt over a live tagged row: that used to be idempotent before attempt
// tags existed, and is refused now.
func (st *ConnectorBindingStore) Import(in ConnectorBindingImport) (*ConnectorBinding, error) {
	if err := in.validate(); err != nil {
		return nil, err
	}

	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	// A rolled-back attempt can never write again. This check comes before
	// the expiry check. The empty attempt is never in this set (RetireAttempt
	// refuses it).
	if st.retiredAttempts[in.Attempt] {
		return nil, ErrConnectorBindingAttemptRetired
	}
	lastUsed := in.LastUsedAt.UTC()
	if now.Sub(lastUsed) > ConnectorBindingTTL {
		return nil, ErrConnectorBindingExpired
	}
	// A last use in the future (clock skew, a bad export) is clamped to now,
	// so no binding is ever carried in with more than a full TTL left.
	if lastUsed.After(now) {
		lastUsed = now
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
	b, _ := st.Explain(id, caller)
	if b == nil {
		return nil, ErrConnectorBindingUnknown
	}
	return b, nil
}

// Explain is Resolve with the reason of a refusal, for the refusal's log
// line only: a nil binding comes with the reason ("unknown" or "expired")
// and the room the row named, if there was a row. What a caller is TOLD is
// the same for every reason (ErrConnectorBindingUnknown, T-b). A row held for
// another seat is reported as unknown.
func (st *ConnectorBindingStore) Explain(id string, caller ConnectorBindingCaller) (*ConnectorBinding, ConnectorBindingRefusal) {
	if !validConnectorBindingID(id) {
		return nil, ConnectorBindingRefusal{Reason: ConnectorBindingRefusedUnknown}
	}
	h := st.IDHash(id)
	st.mu.RLock()
	defer st.mu.RUnlock()
	b, ok := st.byHash[h]
	switch {
	case !ok:
		return nil, ConnectorBindingRefusal{Reason: ConnectorBindingRefusedUnknown}
	case b.expired(st.now()):
		return nil, ConnectorBindingRefusal{Reason: ConnectorBindingRefusedExpired, Room: b.Room}
	case !b.admits(caller):
		return nil, ConnectorBindingRefusal{Reason: ConnectorBindingRefusedUnknown, Room: b.Room}
	}
	return b, ConnectorBindingRefusal{}
}

// Mint issues a new KB- binding for room, bound to caller's seat and client
// (§6, "New bindings"). It returns the raw id, which only the caller ever
// sees: the table keeps its HMAC. A caller with no seat is refused. The
// ledger event is written before memory changes.
func (st *ConnectorBindingStore) Mint(room, session string, caller ConnectorBindingCaller) (string, *ConnectorBinding, error) {
	if !stageOwnershipRoomRe.MatchString(room) {
		return "", nil, fmt.Errorf("room must match %s", stageOwnershipRoomRe)
	}
	if caller.Seat == "" || len(caller.Seat) > 512 || len(caller.ClientID) > 512 || len(session) > 256 {
		return "", nil, fmt.Errorf("connector bindings: a minted binding needs a seat, and seat, client and session have length limits")
	}
	if caller.GuestPID != "" && !validActorID(caller.GuestPID) {
		return "", nil, fmt.Errorf("guest must match %s", actorIDPattern)
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, fmt.Errorf("connector bindings: random: %w", err)
	}
	id := "KB-" + hex.EncodeToString(raw)
	h := st.IDHash(id)

	st.mu.Lock()
	defer st.mu.Unlock()
	now := st.now()
	live := 0
	for _, r := range st.byHash {
		if r.Minted && r.Seat == caller.Seat && !r.expired(now) {
			live++
		}
	}
	if live >= maxConnectorBindingsPerSeat {
		return "", nil, fmt.Errorf("%w: %d live", ErrConnectorBindingSeatCap, maxConnectorBindingsPerSeat)
	}
	if len(st.byHash) >= maxConnectorBindings {
		st.evictExpiredLocked(now)
		if len(st.byHash) >= maxConnectorBindings {
			return "", nil, fmt.Errorf("%w: %d bindings", ErrConnectorBindingsAtCapacity, maxConnectorBindings)
		}
	}
	b := &ConnectorBinding{
		IDHash: h, Room: room, Client: caller.ClientID, Guest: caller.GuestPID, Session: session,
		Minted: true, Seat: caller.Seat, CreatedAt: now, LastUsedAt: now,
	}
	b.persistedAt = now
	d := bindingData(b)
	d["seat"] = b.Seat
	if err := st.appendLocked("connector.binding.minted", d, now); err != nil {
		return "", nil, fmt.Errorf("%w: %w", ErrConnectorBindingsLedgerAppendFailed, err)
	}
	st.byHash[h] = b
	return id, b, nil
}

// SetBoardHash records the board digest last sent to this binding
// (stage_sync's board_hash, mcp_connector.py:1254). The caller decides when
// it may (§5.1 rule b: not while group:stage-writes is python). Memory
// changes even when the ledger write fails: a lost digest costs one resend
// of an unchanged board, never a missed change.
func (st *ConnectorBindingStore) SetBoardHash(id string, caller ConnectorBindingCaller, boardHash string) error {
	if !validConnectorBindingID(id) || len(boardHash) > 64 {
		return ErrConnectorBindingUnknown
	}
	h := st.IDHash(id)
	now := st.now()
	st.mu.Lock()
	defer st.mu.Unlock()
	b, ok := st.byHash[h]
	if !ok || b.expired(now) || !b.admits(caller) {
		return ErrConnectorBindingUnknown
	}
	if b.BoardHash == boardHash {
		return nil
	}
	next := *b
	next.BoardHash = boardHash
	_ = st.appendLocked("connector.binding.board_hash", map[string]interface{}{"id_hmac": h, "board_hash": boardHash}, now)
	st.byHash[h] = &next
	return nil
}

// Touch records a successful use: the binding's last use becomes now, so it
// has a full TTL left from this moment (the sliding expiry). The caller has
// already passed Resolve and its room checks. A binding that expired in
// between, or that this seat may not use, is refused and not revived. The
// returned error is ErrConnectorBindingUnknown, or nil: a failed ledger
// write of the slide is not the caller's failure (the use happened), so it
// leaves memory slid and is retried on the next touch.
func (st *ConnectorBindingStore) Touch(id string, caller ConnectorBindingCaller) (*ConnectorBinding, error) {
	if !validConnectorBindingID(id) {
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

// LiveMintedRooms is the set of rooms on which caller holds a live KB-
// binding the kernel minted for its seat (admits: same seat and client). It
// is a read: nothing slides and nothing is evicted. An imported CW- row is not
// counted: it is a bearer id bound to no seat, so the table cannot say which
// seat holds it.
func (st *ConnectorBindingStore) LiveMintedRooms(caller ConnectorBindingCaller) map[string]bool {
	out := map[string]bool{}
	if st == nil || caller.Seat == "" {
		return out
	}
	st.mu.RLock()
	defer st.mu.RUnlock()
	now := st.now()
	for _, b := range st.byHash {
		if b.Minted && !b.expired(now) && b.admits(caller) {
			out[b.Room] = true
		}
	}
	return out
}

// LiveMintedSeats is every seat holding a live KB- binding on room, with the
// newest last use among that seat's bindings there. A last use is a mint or a
// Touch; after a restart it is the one the ledger last recorded, up to
// connectorBindingTouchPersistEvery early. It is a read, and leaves
// out imported CW- rows, as LiveMintedRooms.
func (st *ConnectorBindingStore) LiveMintedSeats(room string) map[string]time.Time {
	out := map[string]time.Time{}
	if st == nil {
		return out
	}
	st.mu.RLock()
	defer st.mu.RUnlock()
	now := st.now()
	for _, b := range st.byHash {
		if !b.Minted || b.Room != room || b.expired(now) {
			continue
		}
		if at, ok := out[b.Seat]; !ok || b.LastUsedAt.After(at) {
			out[b.Seat] = b.LastUsedAt
		}
	}
	return out
}

// LiveMintedSessions is the sessions that LiveMintedSeats' bindings on room
// were attached with, by seat, each once and in order. A binding attached with
// no session adds none.
func (st *ConnectorBindingStore) LiveMintedSessions(room string) map[string][]string {
	out := map[string][]string{}
	if st == nil {
		return out
	}
	st.mu.RLock()
	defer st.mu.RUnlock()
	now := st.now()
	for _, b := range st.byHash {
		if b.Minted && b.Room == room && !b.expired(now) && b.Session != "" && !slices.Contains(out[b.Seat], b.Session) {
			out[b.Seat] = append(out[b.Seat], b.Session)
		}
	}
	for _, sessions := range out {
		slices.Sort(sessions)
	}
	return out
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
// attempt already retired returns 0 and writes nothing.
//
// The returned count, and the event's "count", include expired rows still in
// the table. After a crash between the append and the memory change, a retry
// returns 0, so a caller must not read 0 as "this attempt wrote nothing".
// Retiring an attempt that has no rows still appends the event and marks the
// attempt retired, on purpose, so a write still in flight for that attempt is
// refused.
//
// One-way ledger format: a binary older than this change ignores
// connector.binding.attempt_retired, connector.binding.untagged_retired and
// the "attempt" field. If the kernel is downgraded after a retire, retired
// rows replay as live. Do not run an older binary against a connector-bindings
// ledger that holds a retire event; roll forward instead.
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

// RetireUntagged removes every untagged row ("" attempt), live or expired,
// and returns how many it removed. Write-ahead like RetireAttempt: one
// connector.binding.untagged_retired event with {"count": n} is appended
// first, and memory changes only if that append succeeds. With no untagged
// rows it appends nothing and returns 0, nil.
//
// Unlike RetireAttempt it marks nothing: later untagged imports are still
// accepted. The one-way ledger note on RetireAttempt applies here too.
func (st *ConnectorBindingStore) RetireUntagged() (int, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	n := 0
	for _, b := range st.byHash {
		if b.Attempt == "" && !b.Minted {
			n++
		}
	}
	if n == 0 {
		return 0, nil
	}
	now := st.now()
	data := map[string]interface{}{"count": n}
	if err := st.appendLocked("connector.binding.untagged_retired", data, now); err != nil {
		return 0, fmt.Errorf("%w: %w", ErrConnectorBindingsLedgerAppendFailed, err)
	}
	for h, b := range st.byHash {
		if b.Attempt == "" && !b.Minted {
			delete(st.byHash, h)
		}
	}
	return n, nil
}

// StaleUnits counts the LIVE rows (not expired) whose attempt differs from
// attempt. Untagged rows count as different from any non-empty attempt, so
// they block every attempt until RetireUntagged removes them. This is this
// store's contribution to stage_global_units.stale_global_units: an importer
// starting attempt attempt must find 0.
func (st *ConnectorBindingStore) StaleUnits(attempt string) int {
	st.mu.RLock()
	defer st.mu.RUnlock()
	now := st.now()
	n := 0
	for _, b := range st.byHash {
		if !b.Minted && !b.expired(now) && b.Attempt != attempt {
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
		if !b.Minted && !b.expired(now) {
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
	if st.tornAt >= 0 {
		// A torn final fragment found at replay goes before the ledger's
		// newline can bury it mid-file. st.mu is held: no other append of
		// this store is in flight.
		if err := connectorBindingsCutTornTail(connectorBindingsLedgerPath(st.workspaceRoot), st.tornAt); err != nil {
			return fmt.Errorf("cut torn final fragment: %w", err)
		}
		slog.Warn("connector-bindings: cut a torn final fragment off the bucket before appending", "bytes_kept", st.tornAt)
		st.tornAt = -1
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

func connectorBindingsLedgerPath(workspaceRoot string) string {
	return filepath.Join(workspaceRoot, ".cog", "ledger", connectorBindingsLedgerSession, "events.jsonl")
}

// connectorBindingsCutTornTail truncates the bucket to bodyLen and fsyncs it.
func connectorBindingsCutTornTail(path string, bodyLen int64) error {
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
	return rebuildConnectorBindingStoreAt(workspaceRoot, hmacKey, nil)
}

// rebuildConnectorBindingStoreAt is the replay with an injectable clock. A nil
// now means the wall clock. Tests use it so the clamp and eviction at replay
// see the same time as the rest of the test.
func rebuildConnectorBindingStoreAt(workspaceRoot string, hmacKey []byte, clock func() time.Time) (*ConnectorBindingStore, error) {
	st, _, err := rebuildConnectorBindingStore(workspaceRoot, hmacKey, clock)
	return st, err
}

// RebuildConnectorBindingStoreFromLedgerStrict is the server's replay: the
// same fold, but any line that does not parse, any event of a type this
// store never writes and any event missing what its type needs is an error,
// and the store is not returned. The bucket is reserved, so only this store
// writes it: such a line means corruption or a format this binary does not
// know, and a partial table could serve a binding that was retired or slid
// in a line it skipped.
func RebuildConnectorBindingStoreFromLedgerStrict(workspaceRoot string, hmacKey []byte) (*ConnectorBindingStore, error) {
	st, bad, err := rebuildConnectorBindingStore(workspaceRoot, hmacKey, nil)
	if err != nil {
		return nil, err
	}
	if bad != "" {
		return nil, fmt.Errorf("connector-bindings ledger: %s", bad)
	}
	return st, nil
}

// rebuildConnectorBindingStore folds the bucket and reports the first
// malformed line ("" when none). The lenient callers skip such lines.
func rebuildConnectorBindingStore(workspaceRoot string, hmacKey []byte, clock func() time.Time) (*ConnectorBindingStore, string, error) {
	bad := ""
	st, err := NewConnectorBindingStore(workspaceRoot, hmacKey)
	if err == nil && clock != nil {
		st.now = clock
	}
	if err != nil || workspaceRoot == "" {
		return st, bad, err
	}
	path := connectorBindingsLedgerPath(workspaceRoot)
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return st, bad, nil
		}
		return st, bad, fmt.Errorf("read connector-bindings ledger: %w", err)
	}
	// The torn-tail rule of the room map (stage_room_map.go): bytes after the
	// last newline that are not JSON are the trace of an append cut short by
	// a crash. That append never returned success and no reader saw it, so
	// the fragment is skipped with one warning and cut off before this
	// store's next append (the ledger would otherwise end it with a newline
	// and leave an unreadable line mid-file). Every other bad line is
	// reported as malformed, final ones included.
	body, tail := raw, []byte(nil)
	if i := bytes.LastIndexByte(raw, '\n'); i < len(raw)-1 {
		body, tail = raw[:i+1], raw[i+1:]
	}
	lines := bytes.Split(body, []byte("\n"))
	if len(body) > 0 {
		lines = lines[:len(lines)-1] // Split yields one empty element after the final newline
	}
	if trimmed := bytes.TrimSpace(tail); len(trimmed) > 0 {
		if json.Valid(trimmed) {
			lines = append(lines, trimmed) // a whole event still waiting for its newline
		} else {
			st.tornAt = int64(len(body))
			slog.Warn("connector-bindings: ignoring a torn final fragment (no trailing newline, not JSON); the next append cuts it off",
				"path", path, "line", len(lines)+1, "bytes", len(tail))
		}
	}
	for i, rawLine := range lines {
		n := i + 1
		line := bytes.TrimSpace(rawLine)
		if len(line) == 0 {
			continue
		}
		var env EventEnvelope
		if err := json.Unmarshal(line, &env); err != nil {
			if bad == "" {
				bad = fmt.Sprintf("line %d does not parse", n)
			}
			continue
		}
		if why := st.applyLedgerEvent(&env); why != "" && bad == "" {
			bad = fmt.Sprintf("line %d (%s): %s", n, env.HashedPayload.Type, why)
		}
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
	return st, bad, nil
}

// applyLedgerEvent runs only during rebuild, before the store is published.
// It returns why an event is malformed ("" when it is not); a malformed
// event changes nothing.
func (st *ConnectorBindingStore) applyLedgerEvent(env *EventEnvelope) string {
	d := env.HashedPayload.Data
	str := func(k string) string { s, _ := d[k].(string); return s }
	// The retirement events name an attempt or the untagged set, not a row,
	// so they are handled before the id_hmac check. attempt_retired removes
	// the rows that attempt had at this point in the log and marks it retired
	// for later imports. untagged_retired removes the untagged rows present
	// at this point; it marks nothing.
	switch env.HashedPayload.Type {
	case "connector.binding.attempt_retired":
		a := str("attempt")
		if !connectorBindingAttemptRe.MatchString(a) {
			return "malformed attempt"
		}
		for h, b := range st.byHash {
			if b.Attempt == a {
				delete(st.byHash, h)
			}
		}
		st.retiredAttempts[a] = true
		return ""
	case "connector.binding.untagged_retired":
		for h, b := range st.byHash {
			if b.Attempt == "" && !b.Minted {
				delete(st.byHash, h)
			}
		}
		return ""
	case "connector.binding.imported", "connector.binding.minted", "connector.binding.board_hash", "connector.binding.touched":
	default:
		return "unknown event type"
	}
	h := str("id_hmac")
	if !connectorBindingHashRe.MatchString(h) {
		return "malformed id_hmac"
	}
	switch env.HashedPayload.Type {
	case "connector.binding.imported":
		// An import written under an attempt that was later retired is not
		// replayed: a retired attempt never holds a row.
		if st.retiredAttempts[str("attempt")] {
			return ""
		}
		b := &ConnectorBinding{
			IDHash: h, Room: str("room_id"), Client: str("client"), Guest: str("guest"),
			Session: str("session"), BoardHash: str("board_hash"), Attempt: str("attempt"),
			CreatedAt:  parseRFC3339NanoLenient(d["created_at"]),
			LastUsedAt: parseRFC3339NanoLenient(d["last_used_at"]),
		}
		if b.Room == "" || b.LastUsedAt.IsZero() {
			return "imported row without room_id or last_used_at"
		}
		b.persistedAt = b.LastUsedAt
		st.byHash[h] = b
	case "connector.binding.minted":
		// A KB- row: no attempt, bound to its seat. A row without a seat
		// could never resolve, so it is not replayed.
		b := &ConnectorBinding{
			IDHash: h, Room: str("room_id"), Client: str("client"), Guest: str("guest"),
			Session: str("session"), BoardHash: str("board_hash"), Minted: true, Seat: str("seat"),
			CreatedAt:  parseRFC3339NanoLenient(d["created_at"]),
			LastUsedAt: parseRFC3339NanoLenient(d["last_used_at"]),
		}
		if b.Room == "" || b.Seat == "" || b.LastUsedAt.IsZero() {
			return "minted row without room_id, seat or last_used_at"
		}
		b.persistedAt = b.LastUsedAt
		st.byHash[h] = b
	case "connector.binding.board_hash":
		b, ok := st.byHash[h]
		if !ok {
			return "" // the row was retired or lapsed before this line
		}
		next := *b
		next.BoardHash = str("board_hash")
		st.byHash[h] = &next
	case "connector.binding.touched":
		b, ok := st.byHash[h]
		t := parseRFC3339NanoLenient(d["last_used_at"])
		if t.IsZero() {
			return "touch without last_used_at"
		}
		if !ok || !t.After(b.LastUsedAt) {
			return ""
		}
		next := *b
		next.LastUsedAt, next.persistedAt = t, t
		st.byHash[h] = &next
	}
	return ""
}
