// stage_empty_backend.go — the StageBackend the native doors run on, and the
// binding resolver that makes the kernel Stage "empty" until the room map is
// written (amendment two-tracks §5.5, §5.6 "global stores", §5.7).
//
// The native room tools (post_message, await_run) take a binding id and ask a
// StageBindingResolver which room it names. This resolver answers only
// through the room map (stage_room_map.go):
//
//   - No map current (none written yet, or the current attempt's map was
//     retired by a rollback): every binding id answers Python's own "unknown
//     binding ...; call attach_room first", whatever the connector binding
//     table or the generic room store holds. Nothing is looked up. The two
//     cases answer with the same text. The state is read on every call, so a
//     Retire through the server's cached map (Server.StageRoomMap) empties the
//     Stage at once.
//   - Map current: the binding must resolve in the connector binding table for
//     this caller (a guest resolves only its own), its Python room id must be
//     named by the map, and the mapped kernel room must exist. Otherwise
//     "room X is gone; re-attach", Python's text for a room it no longer has.
//
// Resolving never slides a binding's expiry. The tools call
// TouchStageBinding after a successful resolve (Python's _room slides in the
// same place), and that slide, like the board digest stage_sync records, is
// served as a plain resolve while group:stage-writes is python: a pre-flip
// read never moves an imported binding's expiry or digest (§5.1 rule b). The
// one exception is a room whose own subject room:<python id> is kernel (§5.1
// rule a, the G3 canary).
//
// Every refusal of a binding (missing, malformed, expired, another seat's, or
// no table or no map at all) answers the same frozen text, byte for byte
// (T-b), and is logged once: the id's HMAC prefix (never the id), the reason
// (expired or unknown) and the Python room when a row named one.
//
// The connector binding table is the server's (Server.connectorBindings),
// built at boot from the vaulted stage/refs-hmac-key
// (stage_connector_bindings_boot.go). Without the key it is nil and every
// binding is unknown: the empty state.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"
)

// stageBindingSeatCapText answers an attach_room past the seat's live cap
// (retryable: a binding lapses after 24 idle hours).
var stageBindingSeatCapText = fmt.Sprintf("too many live bindings for this connector (at most %d); reuse a binding_id you already hold, "+
	"or retry once an unused one lapses (24 h idle); nothing was attached", maxConnectorBindingsPerSeat)

type stageAttributionCtxKey struct{}

// withStageAttribution records, on the request context, who the door that
// admitted the caller says it is. Only a door sets it; a caller cannot.
func withStageAttribution(ctx context.Context, a StageAttribution) context.Context {
	return context.WithValue(ctx, stageAttributionCtxKey{}, a)
}

type stageOAuthGrantCtxKey struct{}

// stageOAuthSession is the OAuth door's own record of the grant and client a
// request (and so its MCP session) is bound to. Only the OAuth door sets it.
type stageOAuthSession struct {
	GrantID  string
	ClientID string
}

func withStageOAuthGrant(ctx context.Context, p stageOAuthPrincipal) context.Context {
	return context.WithValue(ctx, stageOAuthGrantCtxKey{}, stageOAuthSession{GrantID: p.GrantID, ClientID: p.ClientID})
}

// stageOAuthGrantFromContext is the door's record, or false off the OAuth door.
func stageOAuthGrantFromContext(ctx context.Context) (stageOAuthSession, bool) {
	v, ok := ctx.Value(stageOAuthGrantCtxKey{}).(stageOAuthSession)
	return v, ok && v.GrantID != ""
}

type stageKeyLinkCtxKey struct{}

// withStageKeyLink records which share link (by LinkID, never the token) the
// door resolved for this request.
func withStageKeyLink(ctx context.Context, linkID string) context.Context {
	return context.WithValue(ctx, stageKeyLinkCtxKey{}, linkID)
}

// stageKeyLinkFromContext is the LinkID of the key the door admitted.
func stageKeyLinkFromContext(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(stageKeyLinkCtxKey{}).(string)
	return id, ok
}

// stageAttributionFromContext is StageBackend.Attribute for the native doors.
// A request that came through no door (an operator on the main listener) has
// none.
func stageAttributionFromContext(ctx context.Context) (StageAttribution, bool) {
	a, ok := ctx.Value(stageAttributionCtxKey{}).(StageAttribution)
	return a, ok
}

// stageMappedBindings is the room-map-gated StageBindingResolver.
type stageMappedBindings struct {
	// bindings supplies the connector binding table; nil, or a nil result,
	// means no table (every binding unknown).
	bindings func() *ConnectorBindingStore
	roomMap  *StageRoomMap
	rooms    *RoomBoardStore
	// mayWrite is the ownership record's KernelMayWrite. nil means the kernel
	// owns nothing: every slide and digest update is served as a resolve,
	// and attach_room mints nothing.
	mayWrite func(subject string) bool
	// liveSeats is the seats whose sign-in is still live, for
	// AttachedStageSeats (Server.stageLiveSeats). nil means not checked.
	liveSeats func() map[string]bool
	// refusals slows a seat that keeps presenting unknown bindings (a CW- id
	// is 16 bits). now is its window clock; nil is the wall clock.
	refusals stageRefusalThrottle
	now      func() time.Time
}

// Past stageBindingRefusalMax refusals for one seat within the window, each
// further REFUSAL for that seat is held stageBindingRefusalDelay before the
// same frozen text is returned (a cancelled request returns at once). A
// valid binding is never held or refused for it: seats are coarse (every
// claude.ai chat on the OAuth door shares one), and a burst of bindings that
// lapsed during the cutover downtime must not lock the seat's live ones out.
// At most stageBindingRefusalHeldMax refusals per seat are held at a time;
// past that a refusal returns at once, so held goroutines stay bounded. One
// WARN per seat per window says the seat is being slowed.
const (
	stageBindingRefusalMax     = 20
	stageBindingRefusalWindow  = time.Minute
	stageBindingRefusalHeldMax = 4
	stageRefusalSeatsMax       = 4096
)

// stageBindingRefusalDelay is how long a refusal past the threshold is held
// (a var so a test can shorten it).
var stageBindingRefusalDelay = 2 * time.Second

type stageRefusalSeat struct {
	times    []time.Time // the newest refusals, oldest first, at most stageBindingRefusalMax
	loggedAt time.Time
	held     int // refusals being held right now
}

type stageRefusalThrottle struct {
	mu    sync.Mutex
	seats map[string]*stageRefusalSeat
}

func (t *stageRefusalThrottle) prune(s *stageRefusalSeat, now time.Time) {
	kept := s.times[:0]
	for _, at := range s.times {
		if now.Sub(at) < stageBindingRefusalWindow {
			kept = append(kept, at)
		}
	}
	s.times = kept
}

// refuse records one refusal of seat. hold says whether to hold it (the seat
// is past the threshold and has room for one more held refusal); release
// must then be called once the hold ends. logIt is true for the window's
// first held refusal.
func (t *stageRefusalThrottle) refuse(seat string, now time.Time) (hold, logIt bool, release func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.seats == nil {
		t.seats = make(map[string]*stageRefusalSeat)
	}
	if len(t.seats) >= stageRefusalSeatsMax {
		for k, s := range t.seats {
			t.prune(s, now)
			if len(s.times) == 0 && s.held == 0 && now.Sub(s.loggedAt) >= stageBindingRefusalWindow {
				delete(t.seats, k)
			}
		}
	}
	s := t.seats[seat]
	if s == nil {
		s = &stageRefusalSeat{}
		t.seats[seat] = s
	}
	t.prune(s, now)
	over := len(s.times) >= stageBindingRefusalMax
	// Only the newest stageBindingRefusalMax refusals are kept: "at least Max
	// refusals in the window" is "the Max-th newest is in the window", so
	// dropping the oldest changes nothing and bounds the slice (and prune).
	if over {
		copy(s.times, s.times[1:])
		s.times[len(s.times)-1] = now
	} else {
		s.times = append(s.times, now)
	}
	if !over || s.held >= stageBindingRefusalHeldMax {
		return false, false, nil
	}
	s.held++
	if now.Sub(s.loggedAt) >= stageBindingRefusalWindow {
		s.loggedAt = now
		logIt = true
	}
	return true, logIt, func() {
		t.mu.Lock()
		s.held--
		t.mu.Unlock()
	}
}

// stageRefusalWait holds a refusal for d, or until ctx ends.
func stageRefusalWait(ctx context.Context, d time.Duration) {
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-ctx.Done():
	case <-tm.C:
	}
}

func (r *stageMappedBindings) clock() time.Time {
	if r != nil && r.now != nil {
		return r.now()
	}
	return time.Now()
}

var _ StageBindingTable = (*stageMappedBindings)(nil)

func (r *stageMappedBindings) table() *ConnectorBindingStore {
	if r == nil || r.bindings == nil {
		return nil
	}
	return r.bindings()
}

// stageBindingCaller is the seat presenting a binding, from what the door
// recorded on the context: the guest's person id, the seat (stageSeatOf) and
// the OAuth client_id.
func stageBindingCaller(ctx context.Context) ConnectorBindingCaller {
	c := ConnectorBindingCaller{Seat: stageSeatOf(ctx)}
	if a, ok := stageAttributionFromContext(ctx); ok {
		c.GuestPID = a.Guest
		c.ClientID = a.ClientID
	}
	return c
}

// stageSeatOf names the seat a door admitted, for the (seat, client_id)
// binding of a KB- id: the guest's person id on the guest door, the share
// link on the key door, the OAuth client otherwise. "" when the door recorded
// none (no KB- binding is minted for it).
func stageSeatOf(ctx context.Context) string {
	a, ok := stageAttributionFromContext(ctx)
	if !ok {
		return ""
	}
	if a.Guest != "" {
		return "guest:" + a.Guest
	}
	if id, ok := stageKeyLinkFromContext(ctx); ok && id != "" {
		return "link:" + id
	}
	if a.ClientID != "" {
		return "client:" + a.ClientID
	}
	if a.Legacy {
		// The claude.ai client on the OAuth door: its attribution is the
		// legacy claude-web surface with no ClientID and no key link (#800).
		return "oauth:" + stageClaudeWeb
	}
	return ""
}

// logStageBindingRefusal is the T-b log line: one per refusal, the id's HMAC
// prefix only (with no table there is no key, and a 16-bit id's plain hash
// would give the id away, so no hash at all), the reason and the room.
func logStageBindingRefusal(tbl *ConnectorBindingStore, bindingID string, why ConnectorBindingRefusal) {
	args := []any{"reason", why.Reason}
	if tbl != nil {
		args = append(args, "binding_hmac", tbl.IDHash(bindingID)[:16])
	}
	if why.Room != "" {
		args = append(args, "room", why.Room)
	}
	slog.Warn("stage: connector binding refused", args...)
}

// writesAdmitted is the fence on what a read may change: group:stage-writes
// kernel, or the room's own subject kernel (§5.1 rules a and b).
func (r *stageMappedBindings) writesAdmitted(pythonRoom string) bool {
	if r == nil || r.mayWrite == nil {
		return false
	}
	return r.mayWrite(StageWritesSubject) || (pythonRoom != "" && r.mayWrite("room:"+pythonRoom))
}

// ResolveStageBinding implements StageBindingResolver.
func (r *stageMappedBindings) ResolveStageBinding(ctx context.Context, bindingID string) (StageBinding, string) {
	if r == nil {
		return StageBinding{}, StageUnknownBinding(bindingID)
	}
	tbl := r.table()
	unknown := func(why ConnectorBindingRefusal) (StageBinding, string) {
		logStageBindingRefusal(tbl, bindingID, why)
		seat := stageSeatOf(ctx)
		if seat == "" {
			seat = "(no seat)"
		}
		hold, logIt, release := r.refusals.refuse(seat, r.clock())
		if logIt {
			slog.Warn("stage: connector binding refusals past the threshold for this seat; holding each further refusal",
				"seat", seat, "refusals", stageBindingRefusalMax, "window", stageBindingRefusalWindow, "delay", stageBindingRefusalDelay)
		}
		if hold {
			stageRefusalWait(ctx, stageBindingRefusalDelay)
			release()
		}
		return StageBinding{}, StageUnknownBinding(bindingID)
	}
	if !r.roomMap.Written() || tbl == nil {
		return unknown(ConnectorBindingRefusal{Reason: ConnectorBindingRefusedUnknown})
	}
	b, why := tbl.Explain(bindingID, stageBindingCaller(ctx))
	if b == nil {
		return unknown(why)
	}
	kernelRoom, ok := r.roomMap.Lookup(b.Room)
	if !ok && !r.roomMap.Written() {
		// The map was retired between the check above and the lookup: that is
		// the empty Stage, not a gone room.
		return unknown(ConnectorBindingRefusal{Reason: ConnectorBindingRefusedUnknown, Room: b.Room})
	}
	// _room's order (mcp_connector.py:644-675). A guest: a room it may not
	// reach answers as an unknown binding. The kernel carries no guest
	// allowlist or membership yet (guest_connector.may_reach), so every room
	// is unreachable for a guest: fail closed.
	if a, okA := stageAttributionFromContext(ctx); okA && a.Guest != "" {
		return unknown(ConnectorBindingRefusal{Reason: ConnectorBindingRefusedUnknown, Room: b.Room})
	}
	acc, known := r.roomMap.Access(b.Room)
	gone := "room " + b.Room + " is gone; re-attach"
	if known && acc.Archived {
		// An archived room left ROOMS; Python then says archived, not gone.
		return StageBinding{}, "room " + b.Room + " is archived (closed, not deleted); it cannot be used until it is unarchived"
	}
	if !ok || r.rooms == nil {
		return StageBinding{}, gone
	}
	if _, exists := r.rooms.Heads(kernelRoom); !exists {
		return StageBinding{}, gone
	}
	// Re-checked on every use: a private room this seat was not handed
	// answers exactly as a gone room (no oracle for which private ids exist).
	if !stageRoomVisible(ctx, b.Room, acc, known) {
		return StageBinding{}, gone
	}
	return StageBinding{RoomID: kernelRoom, Session: b.Session, PythonRoom: b.Room, BoardHash: b.BoardHash}, ""
}

// stageRoomVisible is Python's _attachable for a mapped room
// (mcp_connector.py:840-849): not archived, and either not private or handed
// over to this connector by the created_by mark (_created_by_claude_web: the
// mark equals _creator_mark, which is "claude-web" (the attribution's by) on
// the claude.ai path and the OAuth client_id for any other client; "" never
// matches). A guest reaches only its allowlisted rooms it is a member of,
// which the kernel does not carry yet, so a guest sees none. A share-key
// caller sees only its link's scope. Unknown is hidden: no record, or no door
// attribution.
func stageRoomVisible(ctx context.Context, pythonRoom string, acc StageRoomAccess, known bool) bool {
	if !known || acc.Archived {
		return false
	}
	a, ok := stageAttributionFromContext(ctx)
	if !ok || a.Guest != "" {
		return false
	}
	if a.Key != nil {
		// A share-key caller sees the room(s) its link was issued for and no
		// other, private or not (stage_key_scope.go).
		return a.Key.reaches(pythonRoom)
	}
	if !acc.Private {
		return true
	}
	mark := a.stageCreatorMark()
	return mark != "" && acc.CreatedBy == mark
}

// stageCreatorMark is Python's _creator_mark: what a room this caller creates
// records as created_by. "" never matches a room.
func (a StageAttribution) stageCreatorMark() string {
	if a.Key != nil {
		return "" // a share key makes no room and is handed none by a mark
	}
	if a.Legacy {
		return a.By
	}
	return a.ClientID
}

// TouchStageBinding implements StageBindingTable: Python's _touch_binding,
// served as a resolve (nothing moves) unless writes are admitted for the
// binding's room.
func (r *stageMappedBindings) TouchStageBinding(ctx context.Context, bindingID string, b StageBinding) {
	tbl := r.table()
	if tbl == nil || !r.writesAdmitted(b.PythonRoom) {
		return
	}
	_, _ = tbl.Touch(bindingID, stageBindingCaller(ctx))
}

// SetStageBindingBoardHash implements StageBindingTable, under the same
// fence as TouchStageBinding.
func (r *stageMappedBindings) SetStageBindingBoardHash(ctx context.Context, bindingID string, b StageBinding, hash string) {
	tbl := r.table()
	if tbl == nil || !r.writesAdmitted(b.PythonRoom) {
		return
	}
	_ = tbl.SetBoardHash(bindingID, stageBindingCaller(ctx), hash)
}

// StageRooms implements StageBindingTable: every room the map names that this
// caller may see (stageRoomVisible: not archived, not a private room it was
// not handed) and whose kernel room exists, in the map's order (sorted Python
// ids), with the title it was created under.
func (r *stageMappedBindings) StageRooms(ctx context.Context) []StageRoomRef {
	if r == nil || r.rooms == nil || !r.roomMap.Written() {
		return nil
	}
	var out []StageRoomRef
	for _, py := range r.roomMap.PythonRoomIDs() {
		k, ok := r.roomMap.Lookup(py)
		if !ok {
			continue
		}
		if acc, known := r.roomMap.Access(py); !stageRoomVisible(ctx, py, acc, known) {
			continue
		}
		spec, ok := r.rooms.Spec(k)
		if !ok {
			continue
		}
		out = append(out, StageRoomRef{PythonID: py, KernelID: k, Title: spec.Name})
	}
	return out
}

// MintStageBinding implements StageBindingTable: a new KB- binding for the
// caller's seat on a mapped room. It writes the binding table, so it is
// refused while writes are not admitted for that room.
func (r *stageMappedBindings) MintStageBinding(ctx context.Context, pythonRoom, session string) (string, string) {
	tbl := r.table()
	if tbl == nil || !r.roomMap.Written() {
		return "", stageNotReady
	}
	if !r.writesAdmitted(pythonRoom) {
		return "", stageImportInProcess
	}
	if acc, known := r.roomMap.Access(pythonRoom); !stageRoomVisible(ctx, pythonRoom, acc, known) {
		return "", "room " + pythonRoom + " is gone; re-attach"
	}
	caller := stageBindingCaller(ctx)
	if caller.Seat == "" {
		return "", stageNotReady
	}
	id, _, err := tbl.Mint(pythonRoom, session, caller)
	if errors.Is(err, ErrConnectorBindingSeatCap) {
		slog.Warn("stage: attach_room refused: the seat holds the most live bindings it may", "seat", caller.Seat,
			"max", maxConnectorBindingsPerSeat, "room", pythonRoom)
		return "", stageBindingSeatCapText
	}
	if err != nil {
		slog.Warn("stage: attach_room could not mint a binding", "room", pythonRoom, "err", err)
		return "", "attach failed: the binding could not be recorded"
	}
	return id, ""
}

// newStageEmptyBackend builds the backend of a listener with native doors.
// Writes are decided by the ownership record's group:stage-writes, which is
// python until the cutover's step 6, and by a nil record (kernel owns
// nothing) when none could be opened.
func (s *Server) newStageEmptyBackend() *StageBackend {
	b := &StageBackend{
		Rooms: s.roomBoard,
		Bindings: &stageMappedBindings{
			bindings:  s.ConnectorBindings,
			roomMap:   s.StageRoomMap(),
			rooms:     s.roomBoard,
			mayWrite:  s.stageOwnership.KernelMayWrite,
			liveSeats: s.stageLiveSeats,
		},
		Attribute:      stageAttributionFromContext,
		KernelMayWrite: s.stageOwnership.KernelMayWrite,
		// await_run's cursor is Python's str(room.rev): the room's head rev.
		Cursor: func(roomID string) string { return strconv.FormatInt(stageRoomHeadRev(s.roomBoard, roomID), 10) },
	}
	// The front turner (stage_front_backend.go). Assigned only when built: a
	// nil *KernelStageFrontTurner in the interface would read as a turner.
	t := s.stageFrontTurnerFor()
	if t != nil {
		b.Turner = t
	}
	// list_pending's source: read-only views of the approval broker, the
	// turner's front sessions and the managed sessions' parked holds.
	b.Pending = s.newStageKernelPending(t)
	// review_sign_ins' source: the consent requests and the elicited answer
	// path (serve_oauth_consent_elicit.go). Inert unless
	// oauth.elicitation_consent is on.
	b.SignIns = stageServerSignIns{s: s}
	// post_message's `to`: one waker per server, so its caps hold across
	// native listeners. Off until .cog/config/relay-wake.hcl declares a seat.
	b.Wake = s.stageSeatWaker()
	// revoke_keys' store: the kernel's own share-link store, written in
	// process past the group:stage-keys fence (mcp_stage_keys.go). Assigned
	// only when present: a nil *ShareLinkStore in the interface would read as
	// a store.
	if s.shareLinks != nil {
		b.Keys = s.shareLinks
	}
	// list_files' index: the server's read-only view of the room metadata
	// store, or, when its log failed to replay, a reader that answers
	// unavailable (an unreadable index is never listed as empty).
	b.Files = s.roomFiles
	if b.Files == nil {
		b.Files = stageFilesUnavailable{}
	}
	// fetch_attachment and upload_file: the process's blob store, and the one
	// write into that same metadata store a seat has. Both nil when absent.
	b.Blobs = s.BlobStore()
	b.FilesWriter = serverRoomFilesWriter(s)
	// delegate_task and its reads: the server's run board and executor.
	b.Work = s.stageWorkFor()
	return b
}

// wireStageNativeBackend is the one production call of SetStageBackend. It is
// reached only from startStageUI, for a listener with stage_ui.native_doors on
// and upstream: none (serve_stage_ui.go), and only after that listener's
// config validated and its port bound, so a bad owned_prefixes list or a bind
// failure leaves the shared MCP server unwired, as does a kernel without that
// block. TestStageBackendHasNoProductionCaller pins this file as the only
// caller, and the call as the one inside startStageUI's NativeDoors branch.
func (s *Server) wireStageNativeBackend() {
	if s.mcpServer == nil {
		return
	}
	s.mcpServer.SetStageBackend(s.newStageEmptyBackend())
}

// StageRoomMap returns the server's room map, opening it from the ledger on
// first use. A bucket that cannot be trusted leaves it in the "no map yet"
// state (stage_room_map.go). The importer's operator step will call Write on
// it after G2 and Retire on rollback, in-process (candidate only: nothing
// calls either yet); both act on this one instance, so the resolver above sees
// them on its next call. The ledger format behind it is one-way: do not run an
// older binary against a bucket holding retire events.
func (s *Server) StageRoomMap() *StageRoomMap {
	s.stageUIMu.Lock()
	defer s.stageUIMu.Unlock()
	if s.stageRoomMap == nil {
		m, err := OpenStageRoomMap(s.cfg.WorkspaceRoot)
		if err != nil {
			// m is the unwritten map; OpenStageRoomMap logged the reason.
			_ = err
		}
		s.stageRoomMap = m
	}
	return s.stageRoomMap
}
