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
// The resolver never slides a binding's expiry (Touch): while
// group:stage-writes is python a read must not move an imported binding
// (§5.1 rule b), and the slide belongs with the write flip.
//
// The connector binding table is not constructed by the server yet (its HMAC
// key is the vaulted stage/refs-hmac-key, and nothing loads it), so the
// provider returns nil and every binding is unknown. That is the empty state;
// the table's constructor lands with the importer's step that fills it.
package engine

import (
	"context"
)

type stageAttributionCtxKey struct{}

// withStageAttribution records, on the request context, who the door that
// admitted the caller says it is. Only a door sets it; a caller cannot.
func withStageAttribution(ctx context.Context, a StageAttribution) context.Context {
	return context.WithValue(ctx, stageAttributionCtxKey{}, a)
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
}

// ResolveStageBinding implements StageBindingResolver.
func (r *stageMappedBindings) ResolveStageBinding(ctx context.Context, bindingID string) (StageBinding, string) {
	if r == nil || !r.roomMap.Written() {
		return StageBinding{}, StageUnknownBinding(bindingID)
	}
	var tbl *ConnectorBindingStore
	if r.bindings != nil {
		tbl = r.bindings()
	}
	if tbl == nil {
		return StageBinding{}, StageUnknownBinding(bindingID)
	}
	caller := ConnectorBindingCaller{}
	if a, ok := stageAttributionFromContext(ctx); ok {
		caller.GuestPID = a.Guest
	}
	b, err := tbl.Resolve(bindingID, caller)
	if err != nil {
		return StageBinding{}, StageUnknownBinding(bindingID)
	}
	kernelRoom, ok := r.roomMap.Lookup(b.Room)
	if !ok && !r.roomMap.Written() {
		// The map was retired between the check above and the lookup: that is
		// the empty Stage, not a gone room.
		return StageBinding{}, StageUnknownBinding(bindingID)
	}
	if !ok || r.rooms == nil {
		return StageBinding{}, "room " + b.Room + " is gone; re-attach"
	}
	if _, exists := r.rooms.Heads(kernelRoom); !exists {
		return StageBinding{}, "room " + b.Room + " is gone; re-attach"
	}
	return StageBinding{RoomID: kernelRoom, Session: b.Session}, ""
}

// newStageEmptyBackend builds the backend of a listener with native doors.
// Writes are decided by the ownership record's group:stage-writes, which is
// python until the cutover's step 6, and by a nil record (kernel owns
// nothing) when none could be opened.
func (s *Server) newStageEmptyBackend() *StageBackend {
	b := &StageBackend{
		Rooms: s.roomBoard,
		Bindings: &stageMappedBindings{
			bindings: func() *ConnectorBindingStore { return nil },
			roomMap:  s.StageRoomMap(),
			rooms:    s.roomBoard,
		},
		Attribute:      stageAttributionFromContext,
		KernelMayWrite: s.stageOwnership.KernelMayWrite,
	}
	// The front turner (stage_front_backend.go). Assigned only when built: a
	// nil *KernelStageFrontTurner in the interface would read as a turner.
	if t := s.stageFrontTurnerFor(); t != nil {
		b.Turner = t
	}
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
