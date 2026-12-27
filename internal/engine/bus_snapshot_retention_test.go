package engine

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

// These tests cover snapshot pruning (bus_snapshot_retention.go). They drive
// a bus on a fake clock, rotate it several times, restart with a fresh
// manager, and compare the replayed registries with an ORACLE: the full event
// history folded in order, with the retention rule applied at each rotation
// instant by code that does not go through the snapshot builders or the
// snapshot restore path.

var retentionEpoch = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

// useFakeClock makes appended events carry a deterministic clock and returns
// a function that advances it by d. The previous clock and retention policy
// are restored on cleanup.
func useFakeClock(t *testing.T, ret BusSnapshotRetention) (tick func(d time.Duration)) {
	t.Helper()
	origNow, origRet := busNow, busSnapshotRetention
	cur := retentionEpoch
	busNow = func() time.Time { return cur }
	busSnapshotRetention = ret
	t.Cleanup(func() { busNow, busSnapshotRetention = origNow, origRet })
	return func(d time.Duration) { cur = cur.Add(d) }
}

// driveClocked appends gen(i) with the clock advanced by step before each
// append until busID has rotated `rotations` times, then `tail` more events.
// It returns the full history and, per rotation, the index in it of the event
// whose append rotated the bus.
func driveClocked(t *testing.T, m *BusSessionManager, busID string, rotations int64, tail int,
	tick func(time.Duration), step time.Duration, gen func(i int) genEvent) (all []BusBlock, rotIdx []int) {
	t.Helper()
	appendOne := func(i int) {
		tick(step)
		ge := gen(i)
		evt, err := m.AppendEvent(busID, ge.typ, ge.from, ge.payload)
		if err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		all = append(all, *evt)
	}
	i, gen0 := 0, busGeneration(m, busID)
	for busGeneration(m, busID) < rotations {
		if i > 50000 {
			t.Fatalf("bus %s did not rotate %d times", busID, rotations)
		}
		appendOne(i)
		i++
		if g := busGeneration(m, busID); g > gen0 {
			rotIdx = append(rotIdx, len(all)-1)
			gen0 = g
		}
	}
	for k := 0; k < tail; k++ {
		appendOne(i)
		i++
	}
	return all, rotIdx
}

func tsOf(t *testing.T, b BusBlock) time.Time {
	t.Helper()
	ts, err := parseBusTS(b.Ts)
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

// ─── oracle ──────────────────────────────────────────────────────────────────

// oracleSessionState folds history in order and, after the event at each
// rotation index, deletes rows and fork entries by the documented rule,
// written directly against the registries' maps.
func oracleSessionState(t *testing.T, all []BusBlock, rotIdx []int, ret BusSnapshotRetention) (*SessionRegistry, *ForkRegistry) {
	t.Helper()
	reg, fr := NewSessionRegistry(), NewForkRegistry()
	from := 0
	prune := func(now time.Time) {
		cut := now.Add(-ret.Sessions)
		keep := map[string]bool{}
		for id, row := range reg.rows {
			last := row.LastSeen
			if row.EndedAt.After(last) {
				last = row.EndedAt
			}
			if last.Before(cut) {
				delete(reg.rows, id)
			} else {
				keep[id] = true
			}
		}
		for p, es := range fr.children {
			var live []forkEntry
			for _, e := range es {
				if now.Before(e.expiresAt) {
					live = append(live, e)
				}
			}
			if len(live) == 0 {
				delete(fr.children, p)
			} else {
				fr.children[p] = live
			}
		}
		// byChild: keep unexpired or retained child, then close upward.
		want := map[string]bool{}
		for c, e := range fr.byChild {
			if now.Before(e.expiresAt) || keep[c] {
				want[c] = true
			}
		}
		for changed := true; changed; {
			changed = false
			for c := range want {
				if p := fr.byChild[c].body.ParentSessionID; !want[p] {
					if _, ok := fr.byChild[p]; ok {
						want[p] = true
						changed = true
					}
				}
			}
		}
		for c := range fr.byChild {
			if !want[c] {
				delete(fr.byChild, c)
			}
		}
	}
	for _, k := range rotIdx {
		applySessionEvents(reg, all[from:k+1])
		applyForkEvents(fr, all[from:k+1])
		from = k + 1
		prune(tsOf(t, all[k]))
	}
	applySessionEvents(reg, all[from:])
	applyForkEvents(fr, all[from:])
	return reg, fr
}

// ─── sessions + forks ────────────────────────────────────────────────────────

func TestSnapshotPruning_SessionsAndForksRestartMatchesOracle(t *testing.T) {
	setRotationThreshold(t, 256*1024)
	ret := BusSnapshotRetention{Sessions: 12 * time.Hour, Handoffs: 12 * time.Hour, PeerRender: 12 * time.Hour}
	tick := useFakeClock(t, ret)
	root := t.TempDir()
	mgr := NewBusSessionManager(root)

	// 30 min per event: a session's six events span 3h, a rotation spans
	// ~100h, retention is 12h, fork expiry (default) is 7d.
	all, rotIdx := driveClocked(t, mgr, BusSessions, 4, 20, tick, 30*time.Minute, sessionsGen)
	if len(rotIdx) != 4 {
		t.Fatalf("rotations = %d", len(rotIdx))
	}

	wantReg, wantFork := oracleSessionState(t, all, rotIdx, ret)
	fullReg, _ := expectedSessionState(all)
	gotReg, gotFork := replayedSessionState(t, root)

	if gotReg.Len() >= fullReg.Len()/2 {
		t.Fatalf("pruning did nothing meaningful: got %d rows, full history %d", gotReg.Len(), fullReg.Len())
	}
	if g, w := jsonOf(t, gotReg.exportRows()), jsonOf(t, wantReg.exportRows()); g != w {
		t.Fatalf("session rows after restart differ from oracle: got %d rows, want %d", gotReg.Len(), wantReg.Len())
	}
	if g, w := jsonOf(t, gotFork.export()), jsonOf(t, wantFork.export()); g != w {
		t.Fatalf("fork registry after restart differs from oracle")
	}

	// Independent of the oracle: classify sessions by the clock.
	lastRot := rotIdx[len(rotIdx)-1]
	cut := tsOf(t, all[lastRot]).Add(-ret.Sessions)
	lastEvent := map[string]int{}
	for i, e := range all {
		if id, _ := e.Payload["session_id"].(string); id != "" && e.Type != string(KindSessionFork) {
			lastEvent[id] = i
		}
	}
	var oldEnded, oldQuiet, recentEnded, recentLive int
	for n := 0; ; n++ {
		id := fmt.Sprintf("sess-%04d", n)
		li, ok := lastEvent[id]
		if !ok {
			break
		}
		if li > lastRot {
			continue // touched after the final rotation: not pruned yet
		}
		row, present := gotReg.Get(id)
		recent := !tsOf(t, all[li]).Before(cut)
		ended := n%2 == 0
		switch {
		case recent && present && ended && row.Ended:
			recentEnded++
		case recent && present && !ended && !row.Ended:
			recentLive++
		case !recent && !present && ended:
			oldEnded++
		case !recent && !present && !ended:
			oldQuiet++
		default:
			t.Fatalf("%s: recent=%v present=%v ended=%v", id, recent, present, ended)
		}
	}
	if oldEnded == 0 || oldQuiet == 0 || recentEnded == 0 || recentLive == 0 {
		t.Fatalf("scenario must cover all four classes: oldEnded=%d oldQuiet=%d recentEnded=%d recentLive=%d",
			oldEnded, oldQuiet, recentEnded, recentLive)
	}

	// Fork lineage of retained sessions survives, with and without expiry.
	now := tsOf(t, all[len(all)-1])
	checked := 0
	for n := 0; n < 1000; n++ {
		child := fmt.Sprintf("child-%04d", n)
		w := wantFork.ForkAncestors(child)
		if g := gotFork.ForkAncestors(child); jsonOf(t, g) != jsonOf(t, w) {
			t.Fatalf("ForkAncestors(%s): got %s want %s", child, jsonOf(t, g), jsonOf(t, w))
		}
		if len(w) > 0 {
			checked++
		}
		parent := fmt.Sprintf("sess-%04d", n)
		if jsonOf(t, gotFork.ForkChildren(parent, now)) != jsonOf(t, wantFork.ForkChildren(parent, now)) {
			t.Fatalf("ForkChildren(%s) differs", parent)
		}
	}
	if checked == 0 || checked == len(all)/6+1 {
		t.Fatalf("expected some, but not all, fork lineage to be pruned: %d", checked)
	}
}

// buildSessionsAt builds a sessions snapshot from synthetic events and
// restores it into fresh registries, as a restart would.
func restoreSessionsSnapshot(t *testing.T, events []BusBlock, now time.Time) (*SessionRegistry, *ForkRegistry) {
	t.Helper()
	state, err := buildSessionsSnapshot(events, now)
	if err != nil {
		t.Fatal(err)
	}
	snap := BusBlock{Type: EvtBusSnapshot, BusID: BusSessions, Seq: 1, Payload: map[string]interface{}{
		"snapshot_version": float64(BusSnapshotVersion), "kind": snapshotKindSessionsV1, "state": state,
	}}
	reg, fr := NewSessionRegistry(), NewForkRegistry()
	applySessionEvents(reg, []BusBlock{snap})
	applyForkEvents(fr, []BusBlock{snap})
	return reg, fr
}

func synth(typ, from string, at time.Time, payload map[string]interface{}) BusBlock {
	return BusBlock{Type: typ, From: from, Ts: at.UTC().Format(time.RFC3339Nano), Payload: payload}
}

func TestSnapshotPruning_RulesBySessionClassAndForkLineage(t *testing.T) {
	useFakeClock(t, DefaultBusSnapshotRetention)
	now := retentionEpoch.Add(365 * 24 * time.Hour)
	day := 24 * time.Hour
	reg := func(id string, at time.Time) BusBlock {
		return synth(EvtSessionRegister, id, at, map[string]interface{}{"session_id": id, "workspace": "w", "role": "r"})
	}
	end := func(id string, at time.Time) BusBlock {
		return synth(EvtSessionEnd, id, at, map[string]interface{}{"session_id": id, "reason": "done"})
	}
	hb := func(id string, at time.Time) BusBlock {
		return synth(EvtSessionHeartbeat, id, at, map[string]interface{}{"session_id": id})
	}
	fork := func(parent, child string, at time.Time) BusBlock {
		return synth(string(KindSessionFork), parent, at, map[string]interface{}{
			"parent_session_id": parent, "child_session_id": child, "parent_session_hash": "h-" + parent,
			"fork_point": 1, "overlay": map[string]interface{}{},
		})
	}
	ev := []BusBlock{
		// Active now.
		reg("live", now.Add(-30*day)), hb("live", now.Add(-time.Minute)),
		// Ended 3 days ago (inside 14d), and ended 40 days ago (outside).
		reg("ended-recent", now.Add(-5*day)), end("ended-recent", now.Add(-3*day)),
		reg("ended-old", now.Add(-60*day)), end("ended-old", now.Add(-40*day)),
		// Never ended, silent for 20 days (reaper would have ended it).
		reg("quiet-old", now.Add(-50*day)), hb("quiet-old", now.Add(-20*day)),
		// Lineage chain root -> mid -> leaf, all forked 100+ days ago (expired).
		// Only leaf is still live.
		reg("root", now.Add(-200*day)), end("root", now.Add(-190*day)),
		fork("root", "mid", now.Add(-180*day)),
		fork("mid", "leaf", now.Add(-170*day)),
		hb("leaf", now.Add(-time.Hour)),
		// Expired fork whose child is long gone.
		reg("p2", now.Add(-100*day)), end("p2", now.Add(-99*day)),
		fork("p2", "dead-child", now.Add(-98*day)),
		// Unexpired fork (3 days old) of a dead parent, child never heard from.
		fork("p3", "fresh-child", now.Add(-3*day)),
	}
	got, fr := restoreSessionsSnapshot(t, ev, now)

	wantPresent := []string{"live", "ended-recent", "leaf", "fresh-child"}
	wantAbsent := []string{"ended-old", "quiet-old", "root", "mid", "p2", "dead-child"}
	for _, id := range wantPresent {
		if _, ok := got.Get(id); !ok {
			t.Errorf("%s should survive", id)
		}
	}
	for _, id := range wantAbsent {
		if _, ok := got.Get(id); ok {
			t.Errorf("%s should be pruned", id)
		}
	}
	if r, _ := got.Get("ended-recent"); r == nil || !r.Ended {
		t.Errorf("ended-recent must stay ended: %+v", r)
	}

	anc := fr.ForkAncestors("leaf")
	if len(anc) != 2 || anc[0].SessionID != "mid" || anc[1].SessionID != "root" {
		t.Errorf("lineage of live leaf must survive through expired forks: %s", jsonOf(t, anc))
	}
	if len(fr.ForkAncestors("dead-child")) != 0 {
		t.Errorf("expired fork of a dead child must be dropped")
	}
	if kids := fr.ForkChildren("p3", now); len(kids) != 1 || kids[0] != "fresh-child" {
		t.Errorf("unexpired fork must survive: %v", kids)
	}
	if kids := fr.ForkChildren("root", now); len(kids) != 0 {
		t.Errorf("expired fork must not list as child: %v", kids)
	}
	if len(fr.export().Children["root"]) != 0 {
		t.Errorf("expired children[] entries must be dropped")
	}
}

// ─── handoffs ────────────────────────────────────────────────────────────────

func TestSnapshotPruning_HandoffRules(t *testing.T) {
	useFakeClock(t, DefaultBusSnapshotRetention)
	now := retentionEpoch.Add(365 * 24 * time.Hour)
	day := 24 * time.Hour
	offer := func(id string, at time.Time, ttl int) BusBlock {
		return synth(EvtHandoffOffer, "a", at, map[string]interface{}{
			"handoff_id": id, "from_session": "a", "to_session": "b", "ttl_seconds": float64(ttl),
			"created_at": at.UTC().Format(time.RFC3339Nano),
		})
	}
	claim := func(id string, at time.Time) BusBlock {
		return synth(EvtHandoffClaim, "b", at, map[string]interface{}{"handoff_id": id, "claiming_session": "b"})
	}
	complete := func(id string, at time.Time) BusBlock {
		return synth(EvtHandoffComplete, "b", at, map[string]interface{}{"handoff_id": id, "completing_session": "b", "outcome": "ok"})
	}
	ev := []BusBlock{
		offer("open-live", now.Add(-time.Minute), 3600),
		offer("open-no-ttl", now.Add(-300*day), 0),
		offer("open-expired-old", now.Add(-100*day), 3600),
		offer("open-expired-recent", now.Add(-5*day), 3600),
		offer("claimed-recent", now.Add(-4*day), 3600), claim("claimed-recent", now.Add(-4*day+time.Minute)),
		offer("claimed-abandoned", now.Add(-90*day), 3600), claim("claimed-abandoned", now.Add(-90*day+time.Minute)),
		offer("done-recent", now.Add(-6*day), 3600), claim("done-recent", now.Add(-6*day+time.Minute)), complete("done-recent", now.Add(-6*day+2*time.Minute)),
		offer("done-old", now.Add(-80*day), 3600), claim("done-old", now.Add(-80*day+time.Minute)), complete("done-old", now.Add(-80*day+2*time.Minute)),
	}
	state, err := buildHandoffsSnapshot(ev, now)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(state)
	var st handoffsSnapshotState
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, h := range st.Handoffs {
		got[h.HandoffID] = true
	}
	for _, id := range []string{"open-live", "open-no-ttl", "open-expired-recent", "claimed-recent", "done-recent"} {
		if !got[id] {
			t.Errorf("%s should survive", id)
		}
	}
	for _, id := range []string{"open-expired-old", "claimed-abandoned", "done-old"} {
		if got[id] {
			t.Errorf("%s should be pruned", id)
		}
	}
}

func clockedHandoffsGen(i int) genEvent {
	n := i / 4
	id := fmt.Sprintf("ho-%04d", n)
	switch i % 4 {
	case 0:
		return genEvent{EvtHandoffOffer, "a", map[string]interface{}{
			"handoff_id": id, "from_session": "a", "to_session": "b", "reason": "r",
			"ttl_seconds": float64(3600), "created_at": busNow().UTC().Format(time.RFC3339Nano),
		}}
	case 1:
		if n%3 != 0 {
			return genEvent{EvtHandoffClaim, "b", map[string]interface{}{"handoff_id": id, "claiming_session": "b"}}
		}
	case 2:
		if n%3 == 1 {
			return genEvent{EvtHandoffComplete, "b", map[string]interface{}{
				"handoff_id": id, "completing_session": "b", "outcome": "ok", "notes": "n",
			}}
		}
	}
	return genEvent{"handoff.note", "a", map[string]interface{}{"filler": fillerText}}
}

func TestSnapshotPruning_HandoffsRestartMatchesOracle(t *testing.T) {
	setRotationThreshold(t, 256*1024)
	ret := BusSnapshotRetention{Sessions: 12 * time.Hour, Handoffs: 12 * time.Hour, PeerRender: 12 * time.Hour}
	tick := useFakeClock(t, ret)
	root := t.TempDir()
	all, rotIdx := driveClocked(t, NewBusSessionManager(root), BusHandoffs, 3, 12, tick, 30*time.Minute, clockedHandoffsGen)

	want := NewHandoffRegistry()
	from := 0
	for _, k := range rotIdx {
		applyHandoffEvents(want, all[from:k+1])
		from = k + 1
		cut := tsOf(t, all[k]).Add(-ret.Handoffs)
		for id, h := range want.rows {
			clock := h.CreatedAt
			for _, c := range []time.Time{h.ClaimedAt, h.CompletedAt, h.CreatedAt.Add(time.Duration(h.TTLSeconds) * time.Second)} {
				if c.After(clock) {
					clock = c
				}
			}
			if clock.Before(cut) {
				delete(want.rows, id)
			}
		}
	}
	applyHandoffEvents(want, all[from:])

	full := NewHandoffRegistry()
	applyHandoffEvents(full, all)
	got := replayedHandoffs(t, root)
	if got.Len() >= full.Len()/2 || got.Len() == 0 {
		t.Fatalf("pruning not meaningful: got %d, full history %d", got.Len(), full.Len())
	}
	if g, w := jsonOf(t, got.exportRows()), jsonOf(t, want.exportRows()); g != w {
		t.Fatalf("handoffs after restart differ from oracle: got %d want %d", got.Len(), want.Len())
	}
}

// ─── peer render ─────────────────────────────────────────────────────────────

func TestSnapshotPruning_PeerRenderRestartMatchesOracle(t *testing.T) {
	setRotationThreshold(t, 256*1024)
	ret := BusSnapshotRetention{Sessions: 12 * time.Hour, Handoffs: 12 * time.Hour, PeerRender: 12 * time.Hour}
	tick := useFakeClock(t, ret)
	root := t.TempDir()
	all, rotIdx := driveClocked(t, NewBusSessionManager(root), PeerAwarenessRenderBus, 3, 10, tick, 30*time.Minute, peerRenderGen)

	type sidState struct {
		peers map[string]bool
		last  time.Time
	}
	want := map[string]*sidState{}
	apply := func(evs []BusBlock) {
		for _, e := range evs {
			sid, _ := e.Payload["sid"].(string)
			if sid == "" {
				continue
			}
			s := want[sid]
			if s == nil {
				s = &sidState{peers: map[string]bool{}}
				want[sid] = s
			}
			for _, p := range e.Payload["peers"].([]interface{}) {
				s.peers[p.(string)] = true
			}
			s.last = tsOf(t, e)
		}
	}
	from := 0
	for _, k := range rotIdx {
		apply(all[from : k+1])
		from = k + 1
		cut := tsOf(t, all[k]).Add(-ret.PeerRender)
		for sid, s := range want {
			if s.last.Before(cut) {
				delete(want, sid)
			}
		}
	}
	apply(all[from:])

	reader := managerBusReader{NewBusSessionManager(root)}
	full := peerRenderFold(all)
	kept, dropped := 0, 0
	for sid := range full {
		got := echoRiskPeersForSid(reader, sid)
		w := map[string]bool{}
		if s := want[sid]; s != nil {
			w = s.peers
		}
		if jsonOf(t, sortedSetKeys(got)) != jsonOf(t, sortedSetKeys(w)) {
			t.Fatalf("echo-risk peers for %s: got %v want %v", sid, sortedSetKeys(got), sortedSetKeys(w))
		}
		if len(w) > 0 {
			kept++
		} else {
			dropped++
		}
	}
	if kept == 0 || dropped < kept {
		t.Fatalf("pruning not meaningful: kept %d dropped %d", kept, dropped)
	}
}

func sortedSetKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// A snapshot written before pruning existed has no last_render map: its sids
// are dated at the snapshot's own timestamp and so survive the next rotation
// when that is recent, and are pruned when it is old.
func TestSnapshotPruning_PeerRenderLegacySnapshotDatedAtItsOwnTimestamp(t *testing.T) {
	useFakeClock(t, DefaultBusSnapshotRetention)
	snapAt := retentionEpoch
	legacy := BusBlock{Type: EvtBusSnapshot, BusID: PeerAwarenessRenderBus, Seq: 1, Ts: snapAt.Format(time.RFC3339Nano),
		Payload: map[string]interface{}{
			"snapshot_version": float64(1), "kind": snapshotKindPeerRenderV1,
			"state": map[string]interface{}{"rendered": map[string]interface{}{"old-sid": []interface{}{"p1"}}},
		}}
	for _, tc := range []struct {
		name string
		now  time.Time
		keep bool
	}{
		{"recent", snapAt.Add(24 * time.Hour), true},
		{"old", snapAt.Add(60 * 24 * time.Hour), false},
	} {
		state, err := buildPeerRenderSnapshot([]BusBlock{legacy}, tc.now)
		if err != nil {
			t.Fatal(err)
		}
		var st peerRenderSnapshotState
		raw, _ := json.Marshal(state)
		_ = json.Unmarshal(raw, &st)
		if _, ok := st.Rendered["old-sid"]; ok != tc.keep {
			t.Errorf("%s: kept=%v want %v", tc.name, ok, tc.keep)
		}
	}
}

// ─── size ────────────────────────────────────────────────────────────────────

// firstLineLen returns the byte length of the live file's first line when it
// is a snapshot, 0 otherwise.
func liveSnapshotBytes(t *testing.T, root, busID string) int {
	t.Helper()
	f, err := os.Open(NewBusSessionManager(root).EventsPath(busID))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	line, err := r.ReadString('\n')
	if err != nil || !strings.Contains(line, `"`+EvtBusSnapshot+`"`) {
		return 0
	}
	return len(line)
}

func TestSnapshotPruning_SizeBoundedAcrossManyRotations(t *testing.T) {
	setRotationThreshold(t, 256*1024)
	ret := BusSnapshotRetention{Sessions: 12 * time.Hour, Handoffs: 12 * time.Hour, PeerRender: 12 * time.Hour}
	tick := useFakeClock(t, ret)
	root := t.TempDir()
	mgr := NewBusSessionManager(root)

	const rotations = 10
	var sizes []int
	var all []BusBlock
	i, gen0 := 0, int64(0)
	for busGeneration(mgr, BusSessions) < rotations {
		tick(30 * time.Minute)
		ge := sessionsGen(i)
		evt, err := mgr.AppendEvent(BusSessions, ge.typ, ge.from, ge.payload)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, *evt)
		i++
		if g := busGeneration(mgr, BusSessions); g > gen0 {
			gen0 = g
			sizes = append(sizes, liveSnapshotBytes(t, root, BusSessions))
		}
	}
	if len(sizes) != rotations {
		t.Fatalf("rotations observed = %d", len(sizes))
	}
	maxSize, minSize := 0, 1<<30
	for _, s := range sizes {
		if s == 0 {
			t.Fatalf("a rotation lost its snapshot (size guard tripped?): %v", sizes)
		}
		if s > maxSize {
			maxSize = s
		}
		if s < minSize {
			minSize = s
		}
	}

	// Control: what the snapshot would be with no pruning at the same point.
	unlimited := BusSnapshotRetention{Sessions: 100 * 365 * 24 * time.Hour, Handoffs: 100 * 365 * 24 * time.Hour, PeerRender: 100 * 365 * 24 * time.Hour}
	busSnapshotRetention = unlimited
	full, err := buildSessionsSnapshot(all, tsOf(t, all[len(all)-1]))
	if err != nil {
		t.Fatal(err)
	}
	fullRaw, _ := json.Marshal(full)

	t.Logf("snapshot bytes per rotation: %v; unpruned equivalent: %d", sizes, len(fullRaw))
	// Steady: later snapshots are no bigger than the first ones (+25%).
	if sizes[rotations-1] > sizes[1]*5/4 {
		t.Fatalf("snapshot keeps growing: %v", sizes)
	}
	if maxSize > minSize*3 {
		t.Fatalf("snapshot size not steady: %v", sizes)
	}
	if len(fullRaw) < maxSize*4 {
		t.Fatalf("unpruned control (%d bytes) should dwarf pruned snapshots (max %d)", len(fullRaw), maxSize)
	}
}
