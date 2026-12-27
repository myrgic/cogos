// bus_snapshot.go — snapshot-on-rotation for state-bearing buses.
//
// Problem: several kernel registries are rebuilt at startup by replaying a
// bus's CURRENT events.jsonl (ReplaySessionRegistry, ReplayHandoffRegistry,
// ReplayForkRegistry, echoRiskPeersForSid). Size rotation (AppendEvent) moves
// the whole file into a timestamped archive and starts a fresh one at seq 1,
// and archive retention later prunes archives, so after a rotation the next
// restart rebuilt those registries from a near-empty file.
//
// Fix: when a state-bearing bus rotates, AppendEvent writes ONE snapshot
// event as seq 1 of the fresh file. It carries the materialised state the
// bus's replayers need, computed from the file being retired (which itself
// starts with the previous snapshot, so the state carries across any number
// of rotations). Each replayer treats a snapshot as "state so far" and
// applies the events after it. Rotation thresholds and the per-file seq
// contract are unchanged.
//
// Snapshot event format (version 1):
//
//	type:    "bus.snapshot"                       (EvtBusSnapshot)
//	from:    "kernel.bus-snapshot"
//	seq:     1 (always the first line of the file it opens)
//	payload: {
//	  "snapshot_version":    1,
//	  "kind":                "<state kind, see busSnapshotBuilders>",
//	  "bus_id":              "<bus>",
//	  "rotated_from_seq":    <last seq of the retired file>,
//	  "rotated_from_hash":   "<hash of that last event>",
//	  "rotated_from_events": <count of events the snapshot folded in>,
//	  "state":               { ...kind-specific, versioned by kind suffix... }
//	}
//
// Retention: a snapshot carries LIVE state, not all-time history. When it is
// built, rows no reader can still need are dropped (see busSnapshotRetention
// and bus_snapshot_retention.go for the rules and the evidence behind them).
// Pruning happens only here: the in-memory registries between rotations are
// untouched, so the sole behavioural difference is that a restart after a
// rotation no longer lists long-dead rows.
//
// A snapshot is infrastructure, not an event: it is never dispatched to
// in-process handlers (so SSE/broker subscribers never see it live) and the
// HTTP read surfaces (/events, /stream replay, /stats, cross-bus search) drop
// it, so pollers and bridges never mistake it for a normal event.
package engine

import (
	"encoding/json"
	"log/slog"
	"sort"
	"time"
)

// EvtBusSnapshot is the event type of a rotation snapshot.
const EvtBusSnapshot = "bus.snapshot"

// BusSnapshotVersion is the envelope version written into every snapshot
// payload's snapshot_version. Bump when the envelope changes; kind-specific
// state formats version themselves through the kind string (".v1").
const BusSnapshotVersion = 1

const busSnapshotFrom = "kernel.bus-snapshot"

// Snapshot kinds. One kind per state-bearing bus; the replayers of that bus
// each read the slice of state they own.
const (
	snapshotKindSessionsV1   = "sessions.v1"    // bus_sessions: session rows + fork lineage
	snapshotKindHandoffsV1   = "handoffs.v1"    // bus_handoffs: handoff rows
	snapshotKindPeerRenderV1 = "peer_render.v1" // bus_peer_awareness: sid -> peers rendered
)

// busSnapshotBuilder materialises a bus's replay state from the events of the
// file being retired (the first of which may itself be a snapshot).
type busSnapshotBuilder struct {
	kind string
	// build folds events into the kind's state, pruned per busSnapshotRetention
	// relative to now (the rotating event's timestamp, so the result is a pure
	// function of the file being retired).
	build func(events []BusBlock, now time.Time) (map[string]interface{}, error)
}

// busSnapshotBuilders declares which buses are state-bearing. A bus absent
// from this map rotates exactly as before (no snapshot).
var busSnapshotBuilders = map[string]busSnapshotBuilder{
	BusSessions:            {snapshotKindSessionsV1, buildSessionsSnapshot},
	BusHandoffs:            {snapshotKindHandoffsV1, buildHandoffsSnapshot},
	PeerAwarenessRenderBus: {snapshotKindPeerRenderV1, buildPeerRenderSnapshot},
}

// IsBusSnapshot reports whether b is a rotation snapshot envelope.
func IsBusSnapshot(b *BusBlock) bool {
	return b != nil && b.Type == EvtBusSnapshot
}

// dropBusSnapshots returns events without rotation snapshots. Used by the
// HTTP read surfaces so external pollers never see the infrastructure event.
// Returns the input slice untouched when it holds none.
func dropBusSnapshots(events []BusBlock) []BusBlock {
	has := false
	for i := range events {
		if events[i].Type == EvtBusSnapshot {
			has = true
			break
		}
	}
	if !has {
		return events
	}
	out := make([]BusBlock, 0, len(events))
	for i := range events {
		if events[i].Type != EvtBusSnapshot {
			out = append(out, events[i])
		}
	}
	return out
}

// snapshotState decodes the kind-specific state of snapshot event b into dst
// when b is a snapshot of wantKind and a version this kernel understands.
// Returns false (and logs when the snapshot is of the right bus but
// unreadable) otherwise.
func snapshotState(b *BusBlock, wantKind string, dst interface{}) bool {
	if !IsBusSnapshot(b) || b.Payload == nil {
		return false
	}
	kind, _ := b.Payload["kind"].(string)
	if kind != wantKind {
		return false
	}
	if v, _ := b.Payload["snapshot_version"].(float64); int(v) > BusSnapshotVersion {
		slog.Error("bus: snapshot from a newer kernel, state not restored",
			"bus_id", b.BusID, "snapshot_version", v, "supported", BusSnapshotVersion)
		return false
	}
	raw, err := json.Marshal(b.Payload["state"])
	if err != nil {
		slog.Error("bus: snapshot state unreadable", "bus_id", b.BusID, "err", err)
		return false
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		slog.Error("bus: snapshot state unreadable", "bus_id", b.BusID, "err", err)
		return false
	}
	return true
}

// buildRotationSnapshotLocked builds the seq-1 snapshot block that opens the
// fresh file after busID rotates. last is the event whose append crossed the
// threshold (the final event of the file being retired). It reads the live
// file through ReadEvents, which never takes m.mu, so it is safe under it.
// Returns nil when busID is not state-bearing or the build failed (a failure
// is logged at error level and rotation proceeds without a snapshot: bounded
// growth wins over carrying state, and builders only fail on marshal errors).
func (m *BusSessionManager) buildRotationSnapshotLocked(busID string, last *BusBlock) *BusBlock {
	b, ok := busSnapshotBuilders[busID]
	if !ok {
		return nil
	}
	events, err := m.ReadEvents(busID)
	if err != nil {
		slog.Error("bus: rotation snapshot read failed; rotating without snapshot",
			"bus_id", busID, "err", err)
		return nil
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].Seq < events[j].Seq })
	now, tsErr := parseBusTS(last.Ts)
	if tsErr != nil {
		now = busNow().UTC()
	}
	state, err := b.build(events, now)
	if err != nil {
		slog.Error("bus: rotation snapshot build failed; rotating without snapshot",
			"bus_id", busID, "err", err)
		return nil
	}
	snap := BusBlock{
		V:     2,
		BusID: busID,
		Seq:   1,
		Ts:    last.Ts,
		From:  busSnapshotFrom,
		Type:  EvtBusSnapshot,
		Payload: map[string]interface{}{
			"snapshot_version":    BusSnapshotVersion,
			"kind":                b.kind,
			"bus_id":              busID,
			"rotated_from_seq":    last.Seq,
			"rotated_from_hash":   last.Hash,
			"rotated_from_events": len(events),
			"state":               state,
		},
	}
	snap.Hash = computeBusBlockHash(&snap)
	return &snap
}

// ─── sessions (bus_sessions): session rows + fork lineage ────────────────────

type sessionsSnapshotState struct {
	Sessions []SessionState `json:"sessions"`
	Forks    forkSnapshot   `json:"forks"`
	// RegisteredBy maps session id to SessionState.RegisteredBy, which the
	// row's own JSON leaves out.
	RegisteredBy map[string]presenceOwner `json:"registered_by,omitempty"`
}

func buildSessionsSnapshot(events []BusBlock, now time.Time) (map[string]interface{}, error) {
	reg := NewSessionRegistry()
	fr := NewForkRegistry()
	applySessionEvents(reg, events)
	applyForkEvents(fr, events)
	all := reg.exportRows()
	rows, keep := pruneSessionRows(all, now, busSnapshotRetention.Sessions)
	forks := pruneForkSnapshot(fr.export(), keep, now)
	slog.Info("bus: sessions snapshot pruned",
		"sessions_in", len(all), "sessions_kept", len(rows),
		"fork_children_kept", len(forks.ByChild))
	var by map[string]presenceOwner
	for _, row := range rows {
		if row.RegisteredBy.owned() {
			if by == nil {
				by = map[string]presenceOwner{}
			}
			by[row.SessionID] = row.RegisteredBy
		}
	}
	return toStateMap(sessionsSnapshotState{Sessions: rows, Forks: forks, RegisteredBy: by})
}

// exportRows returns every row by value, ordered by session id.
func (r *SessionRegistry) exportRows() []SessionState {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]SessionState, 0, len(r.rows))
	for _, row := range r.rows {
		out = append(out, *row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SessionID < out[j].SessionID })
	return out
}

// restoreRows replaces the registry contents with rows, putting back each
// row's registering surface from registeredBy.
func (r *SessionRegistry) restoreRows(rows []SessionState, registeredBy map[string]presenceOwner) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows = make(map[string]*SessionState, len(rows))
	for i := range rows {
		row := rows[i]
		row.RegisteredBy = registeredBy[row.SessionID]
		r.rows[row.SessionID] = &row
	}
}

type forkSnapshotEntry struct {
	Body      SessionForkBody `json:"body"`
	ExpiresAt string          `json:"expires_at"`
}

type forkSnapshot struct {
	Children map[string][]forkSnapshotEntry `json:"children"`
	ByChild  map[string]forkSnapshotEntry   `json:"by_child"`
}

func (r *ForkRegistry) export() forkSnapshot {
	r.mu.RLock()
	defer r.mu.RUnlock()
	fs := forkSnapshot{
		Children: make(map[string][]forkSnapshotEntry, len(r.children)),
		ByChild:  make(map[string]forkSnapshotEntry, len(r.byChild)),
	}
	for p, es := range r.children {
		for _, e := range es {
			fs.Children[p] = append(fs.Children[p], forkSnapshotEntry{e.body, e.expiresAt.UTC().Format(timeRFC3339Nano)})
		}
	}
	for c, e := range r.byChild {
		fs.ByChild[c] = forkSnapshotEntry{e.body, e.expiresAt.UTC().Format(timeRFC3339Nano)}
	}
	return fs
}

func (r *ForkRegistry) restore(fs forkSnapshot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.children = make(map[string][]forkEntry, len(fs.Children))
	r.byChild = make(map[string]forkEntry, len(fs.ByChild))
	conv := func(e forkSnapshotEntry) forkEntry {
		exp, _ := parseBusTS(e.ExpiresAt)
		return forkEntry{body: e.Body, expiresAt: exp}
	}
	for p, es := range fs.Children {
		for _, e := range es {
			r.children[p] = append(r.children[p], conv(e))
		}
	}
	for c, e := range fs.ByChild {
		r.byChild[c] = conv(e)
	}
}

// ─── handoffs (bus_handoffs) ─────────────────────────────────────────────────

type handoffsSnapshotState struct {
	Handoffs []HandoffState `json:"handoffs"`
}

func buildHandoffsSnapshot(events []BusBlock, now time.Time) (map[string]interface{}, error) {
	reg := NewHandoffRegistry()
	applyHandoffEvents(reg, events)
	all := reg.exportRows()
	rows := pruneHandoffRows(all, now, busSnapshotRetention.Handoffs)
	slog.Info("bus: handoffs snapshot pruned", "handoffs_in", len(all), "handoffs_kept", len(rows))
	return toStateMap(handoffsSnapshotState{Handoffs: rows})
}

func (r *HandoffRegistry) exportRows() []HandoffState {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]HandoffState, 0, len(r.rows))
	for _, row := range r.rows {
		out = append(out, *row)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].HandoffID < out[j].HandoffID })
	return out
}

func (r *HandoffRegistry) restoreRows(rows []HandoffState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows = make(map[string]*HandoffState, len(rows))
	for i := range rows {
		row := rows[i]
		// Snapshots written before replay derived ExpiresAt carry it zero.
		row.fillExpiry()
		r.rows[row.HandoffID] = &row
	}
}

// ─── peer-awareness render bus: echo-risk memory ─────────────────────────────

type peerRenderSnapshotState struct {
	// Rendered maps a receiving sid to the sorted set of peer sids a packet
	// rendered for it has mentioned (within the retention window).
	Rendered map[string][]string `json:"rendered"`
	// LastRender maps a receiving sid to the timestamp of its latest render
	// beacon (RFC3339Nano). Absent in snapshots written before pruning
	// existed; such sids are treated as last rendered at the snapshot's own
	// timestamp.
	LastRender map[string]string `json:"last_render,omitempty"`
}

// peerRenderFold folds events (snapshots and peer_awareness.rendered beacons)
// into sid -> peer set. Set union is order-independent, so a snapshot and the
// events after it combine the same way regardless of position.
func peerRenderFold(events []BusBlock) map[string]map[string]bool {
	out, _ := peerRenderFoldTimes(events)
	return out
}

// peerRenderFoldTimes is peerRenderFold plus the latest render time per sid.
func peerRenderFoldTimes(events []BusBlock) (map[string]map[string]bool, map[string]time.Time) {
	out := map[string]map[string]bool{}
	last := map[string]time.Time{}
	touch := func(sid string, ts time.Time) {
		if ts.After(last[sid]) {
			last[sid] = ts
		}
	}
	add := func(sid, peer string) {
		if sid == "" || peer == "" {
			return
		}
		if out[sid] == nil {
			out[sid] = map[string]bool{}
		}
		out[sid][peer] = true
	}
	for i := range events {
		e := &events[i]
		var st peerRenderSnapshotState
		if snapshotState(e, snapshotKindPeerRenderV1, &st) {
			snapTs, _ := parseBusTS(e.Ts)
			for sid, peers := range st.Rendered {
				for _, p := range peers {
					add(sid, p)
				}
				ts := snapTs
				if raw := st.LastRender[sid]; raw != "" {
					if t, err := parseBusTS(raw); err == nil {
						ts = t
					}
				}
				touch(sid, ts)
			}
			continue
		}
		if e.Type != EvtPeerAwarenessRendered {
			continue
		}
		sid, _ := e.Payload["sid"].(string)
		peers, _ := e.Payload["peers"].([]interface{})
		for _, p := range peers {
			if s, ok := p.(string); ok {
				add(sid, s)
			}
		}
		if sid != "" {
			ts, _ := parseBusTS(e.Ts)
			touch(sid, ts)
		}
	}
	return out, last
}

func buildPeerRenderSnapshot(events []BusBlock, now time.Time) (map[string]interface{}, error) {
	fold, last := peerRenderFoldTimes(events)
	cutoff := now.Add(-busSnapshotRetention.PeerRender)
	st := peerRenderSnapshotState{
		Rendered:   make(map[string][]string, len(fold)),
		LastRender: make(map[string]string, len(fold)),
	}
	for sid, set := range fold {
		// A sid with no usable render time is kept: unknown is not old.
		if t := last[sid]; !t.IsZero() && t.Before(cutoff) {
			continue
		}
		peers := make([]string, 0, len(set))
		for p := range set {
			peers = append(peers, p)
		}
		sort.Strings(peers)
		st.Rendered[sid] = peers
		if t := last[sid]; !t.IsZero() {
			st.LastRender[sid] = t.UTC().Format(timeRFC3339Nano)
		}
	}
	slog.Info("bus: peer render snapshot pruned", "sids_in", len(fold), "sids_kept", len(st.Rendered))
	return toStateMap(st)
}

// ─── helpers ─────────────────────────────────────────────────────────────────

const timeRFC3339Nano = "2006-01-02T15:04:05.999999999Z07:00"

// toStateMap converts a typed state struct to the generic map a BusBlock
// payload carries, via JSON so the in-memory shape equals what a reader will
// decode from disk.
func toStateMap(v interface{}) (map[string]interface{}, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]interface{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}
