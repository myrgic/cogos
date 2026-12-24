package engine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// These tests assert replayed STATE, not counts: build the registry a bus's
// history implies, force size rotation (several times), construct a fresh
// manager the way a restart does, replay, and require the rebuilt registry to
// equal the one the full history implies.

// setRotationThreshold lowers eventsFileMaxBytes for the test. 256 KiB keeps
// each rotation to a few hundred events while leaving the snapshot (a few
// KiB) well under the eventsFileMaxBytes/2 guard.
func setRotationThreshold(t *testing.T, n int64) {
	t.Helper()
	orig := eventsFileMaxBytes
	eventsFileMaxBytes = n
	t.Cleanup(func() { eventsFileMaxBytes = orig })
}

func busGeneration(m *BusSessionManager, busID string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.currentGenerationLocked(busID)
}

type genEvent struct {
	typ     string
	from    string
	payload map[string]interface{}
}

// driveUntilRotations appends gen(i) to busID until it has rotated `rotations`
// times, then `tail` more events. It returns every appended event in append
// order: the bus's true history, independent of what is left on disk.
func driveUntilRotations(t *testing.T, m *BusSessionManager, busID string, rotations int64, tail int, gen func(i int) genEvent) []BusBlock {
	t.Helper()
	var all []BusBlock
	i := 0
	for busGeneration(m, busID) < rotations {
		if i > 20000 {
			t.Fatalf("bus %s did not rotate %d times (generation=%d)", busID, rotations, busGeneration(m, busID))
		}
		ge := gen(i)
		evt, err := m.AppendEvent(busID, ge.typ, ge.from, ge.payload)
		if err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		all = append(all, *evt)
		i++
	}
	for k := 0; k < tail; k++ {
		ge := gen(i)
		evt, err := m.AppendEvent(busID, ge.typ, ge.from, ge.payload)
		if err != nil {
			t.Fatalf("append tail %d: %v", i, err)
		}
		all = append(all, *evt)
		i++
	}
	return all
}

func jsonOf(t *testing.T, v interface{}) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

const fillerText = "padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding-padding"

// sessionsGen produces a mixed register/heartbeat/fork/end stream over a
// growing session population, so the final state depends on early history.
func sessionsGen(i int) genEvent {
	n := i / 6
	sid := fmt.Sprintf("sess-%04d", n)
	switch i % 6 {
	case 0:
		return genEvent{EvtSessionRegister, sid, map[string]interface{}{
			"session_id": sid, "workspace": "ws-" + fmt.Sprint(n%3), "role": "builder",
			"model": "m-" + fmt.Sprint(n%2), "hostname": "h", "task": "t",
			"flavor": "extra-" + fmt.Sprint(n),
		}}
	case 1:
		return genEvent{EvtSessionHeartbeat, sid, map[string]interface{}{
			"session_id": sid, "status": "working", "current_task": "task-" + fmt.Sprint(i),
			"context_usage": float64(i%100)/100.0 + 0.01,
		}}
	case 2:
		return genEvent{string(KindSessionFork), sid, map[string]interface{}{
			"parent_session_hash": "hash-" + fmt.Sprint(n),
			"parent_session_id":   sid,
			"child_session_id":    fmt.Sprintf("child-%04d", n),
			"fork_point":          n,
			"overlay":             map[string]interface{}{},
		}}
	case 3:
		return genEvent{EvtSessionHeartbeat, sid, map[string]interface{}{
			"session_id": sid, "status": "idle", "filler": strings.Repeat(fillerText, 4),
		}}
	case 4:
		if n%2 == 0 {
			return genEvent{EvtSessionEnd, sid, map[string]interface{}{
				"session_id": sid, "reason": "done", "handoff_id": "ho-" + fmt.Sprint(n),
			}}
		}
		return genEvent{EvtSessionHeartbeat, sid, map[string]interface{}{"session_id": sid, "status": "busy"}}
	default:
		return genEvent{EvtSessionHeartbeat, sid, map[string]interface{}{"session_id": sid, "filler": strings.Repeat(fillerText, 4)}}
	}
}

// replayedSessionState reports the (sessions, forks) state a fresh manager
// over root rebuilds, the way kernel startup does.
func replayedSessionState(t *testing.T, root string) (*SessionRegistry, *ForkRegistry) {
	t.Helper()
	mgr := NewBusSessionManager(root)
	reg := NewSessionRegistry()
	fr := NewForkRegistry()
	if err := ReplaySessionRegistry(mgr, reg); err != nil {
		t.Fatal(err)
	}
	if err := ReplayForkRegistry(mgr, fr); err != nil {
		t.Fatal(err)
	}
	return reg, fr
}

func expectedSessionState(all []BusBlock) (*SessionRegistry, *ForkRegistry) {
	reg := NewSessionRegistry()
	fr := NewForkRegistry()
	applySessionEvents(reg, all)
	applyForkEvents(fr, all)
	return reg, fr
}

func TestRotationSnapshot_SessionsAndForksSurviveRestart(t *testing.T) {
	setRotationThreshold(t, 256*1024)
	root := t.TempDir()
	mgr := NewBusSessionManager(root)

	var snapshotsSeenByHandlers int
	mgr.AddEventHandler("t", func(busID string, b *BusBlock) {
		if b.Type == EvtBusSnapshot {
			snapshotsSeenByHandlers++
		}
	})

	// 3 rotations back to back, plus a tail after the last one.
	all := driveUntilRotations(t, mgr, BusSessions, 3, 25, sessionsGen)

	wantReg, wantFork := expectedSessionState(all)
	if wantReg.Len() < 50 {
		t.Fatalf("scenario too small to mean anything: %d sessions", wantReg.Len())
	}
	gotReg, gotFork := replayedSessionState(t, root)

	if g, w := jsonOf(t, gotReg.exportRows()), jsonOf(t, wantReg.exportRows()); g != w {
		t.Fatalf("session registry after restart differs from full-history state\n got %d sessions\nwant %d sessions", gotReg.Len(), wantReg.Len())
	}
	if g, w := jsonOf(t, gotFork.export()), jsonOf(t, wantFork.export()); g != w {
		t.Fatalf("fork registry after restart differs from full-history state")
	}
	now := time.Now().UTC()
	if !reflect.DeepEqual(gotFork.ForkChildren("sess-0000", now), wantFork.ForkChildren("sess-0000", now)) ||
		len(gotFork.ForkChildren("sess-0000", now)) == 0 && len(wantFork.ForkChildren("sess-0000", now)) != 0 {
		t.Fatalf("ForkChildren(sess-0000) differs")
	}
	if g, w := jsonOf(t, gotFork.ForkAncestors("child-0001")), jsonOf(t, wantFork.ForkAncestors("child-0001")); g != w || g == "null" {
		t.Fatalf("ForkAncestors(child-0001): got %s want %s", g, w)
	}

	if snapshotsSeenByHandlers != 0 {
		t.Fatalf("in-process handlers saw %d snapshot events; snapshots must not be dispatched", snapshotsSeenByHandlers)
	}

	// The live file opens with the snapshot at seq 1, followed by seq 2...
	live, err := NewBusSessionManager(root).ReadEvents(BusSessions)
	if err != nil {
		t.Fatal(err)
	}
	sort.SliceStable(live, func(i, j int) bool { return live[i].Seq < live[j].Seq })
	if len(live) < 2 || live[0].Type != EvtBusSnapshot || live[0].Seq != 1 || live[1].Seq != 2 {
		t.Fatalf("live file head = %+v", live[:min(2, len(live))])
	}
	if v, _ := live[0].Payload["snapshot_version"].(float64); int(v) != BusSnapshotVersion {
		t.Fatalf("snapshot_version = %v", live[0].Payload["snapshot_version"])
	}

	// A restarted manager continues the seq chain from the snapshot file and
	// the next append is replayed too.
	mgr2 := NewBusSessionManager(root)
	last := live[len(live)-1].Seq
	evt, err := mgr2.AppendEvent(BusSessions, EvtSessionRegister, "post-restart", map[string]interface{}{
		"session_id": "post-restart", "workspace": "w", "role": "r",
	})
	if err != nil {
		t.Fatal(err)
	}
	if evt.Seq != last+1 {
		t.Fatalf("post-restart seq = %d want %d", evt.Seq, last+1)
	}
	reg3, _ := replayedSessionState(t, root)
	if reg3.Len() != wantReg.Len()+1 {
		t.Fatalf("post-restart append lost: %d sessions want %d", reg3.Len(), wantReg.Len()+1)
	}
}

func TestRotationSnapshot_DisabledLosesState(t *testing.T) {
	// Behaviour of origin/main: no snapshot is written, so the replayers see
	// only the fresh file. This is the test that makes the one above bite.
	saved := busSnapshotBuilders
	busSnapshotBuilders = map[string]busSnapshotBuilder{}
	t.Cleanup(func() { busSnapshotBuilders = saved })

	setRotationThreshold(t, 256*1024)
	root := t.TempDir()
	mgr := NewBusSessionManager(root)
	all := driveUntilRotations(t, mgr, BusSessions, 2, 25, sessionsGen)

	wantReg, wantFork := expectedSessionState(all)
	gotReg, gotFork := replayedSessionState(t, root)

	if gotReg.Len() >= wantReg.Len() {
		t.Fatalf("expected state loss without snapshots: got %d sessions, full history has %d", gotReg.Len(), wantReg.Len())
	}
	if len(gotFork.ForkChildren("sess-0000", time.Now().UTC())) != 0 || len(wantFork.ForkChildren("sess-0000", time.Now().UTC())) == 0 {
		t.Fatalf("expected the earliest fork lineage to be lost without snapshots")
	}
	t.Logf("without snapshots: %d of %d sessions survive a restart after 2 rotations", gotReg.Len(), wantReg.Len())
}

// handoffsGen spends five events per handoff (offer, claim, complete, filler)
// so that after three rotations the unpruned snapshot (every row is inside
// the retention window) stays well under the half-file size guard even with
// nanosecond timestamps in created_at and expires_at.
func handoffsGen(i int) genEvent {
	n := i / 5
	id := fmt.Sprintf("ho-%04d", n)
	switch i % 5 {
	case 0:
		return genEvent{EvtHandoffOffer, "a", map[string]interface{}{
			"handoff_id": id, "from_session": "a", "to_session": "b", "reason": "r",
			"ttl_seconds": float64(3600), "created_at": time.Now().UTC().Format(time.RFC3339Nano),
		}}
	case 1:
		if n%3 != 0 {
			return genEvent{EvtHandoffClaim, "b", map[string]interface{}{"handoff_id": id, "claiming_session": "b"}}
		}
	case 2:
		if n%3 == 1 {
			return genEvent{EvtHandoffComplete, "b", map[string]interface{}{
				"handoff_id": id, "completing_session": "b", "outcome": "ok", "notes": "n", "next_handoff_id": "ho-next",
			}}
		}
	}
	return genEvent{"handoff.note", "a", map[string]interface{}{"filler": fillerText}}
}

func replayedHandoffs(t *testing.T, root string) *HandoffRegistry {
	t.Helper()
	reg := NewHandoffRegistry()
	if err := ReplayHandoffRegistry(NewBusSessionManager(root), reg); err != nil {
		t.Fatal(err)
	}
	return reg
}

func TestRotationSnapshot_HandoffsSurviveRestart(t *testing.T) {
	setRotationThreshold(t, 256*1024)
	root := t.TempDir()
	all := driveUntilRotations(t, NewBusSessionManager(root), BusHandoffs, 3, 20, handoffsGen)

	want := NewHandoffRegistry()
	applyHandoffEvents(want, all)
	if want.Len() < 50 {
		t.Fatalf("scenario too small: %d handoffs", want.Len())
	}
	got := replayedHandoffs(t, root)
	if g, w := jsonOf(t, got.exportRows()), jsonOf(t, want.exportRows()); g != w {
		t.Fatalf("handoff registry after restart differs: got %d rows, want %d", got.Len(), want.Len())
	}
	states := map[string]int{}
	for _, r := range got.exportRows() {
		states[r.State]++
	}
	if states[HandoffStateOpen] == 0 || states[HandoffStateClaimed] == 0 || states[HandoffStateCompleted] == 0 {
		t.Fatalf("scenario should cover open/claimed/completed, got %v", states)
	}
}

func TestRotationSnapshot_HandoffsDisabledLosesState(t *testing.T) {
	saved := busSnapshotBuilders
	busSnapshotBuilders = map[string]busSnapshotBuilder{}
	t.Cleanup(func() { busSnapshotBuilders = saved })
	setRotationThreshold(t, 256*1024)
	root := t.TempDir()
	all := driveUntilRotations(t, NewBusSessionManager(root), BusHandoffs, 2, 20, handoffsGen)
	want := NewHandoffRegistry()
	applyHandoffEvents(want, all)
	if got := replayedHandoffs(t, root); got.Len() >= want.Len() {
		t.Fatalf("expected handoff loss without snapshots: got %d want %d", got.Len(), want.Len())
	}
}

type managerBusReader struct{ m *BusSessionManager }

func (f managerBusReader) ReadEvents(id string) ([]BusBlock, error) { return f.m.ReadEvents(id) }

func peerRenderGen(i int) genEvent {
	recv := fmt.Sprintf("recv-%03d", i/3)
	return genEvent{EvtPeerAwarenessRendered, "kernel", map[string]interface{}{
		"sid":    recv,
		"peers":  []interface{}{fmt.Sprintf("peer-%d", i%7), fmt.Sprintf("peer-%d", (i+3)%11)},
		"filler": fillerText,
	}}
}

func TestRotationSnapshot_PeerEchoRiskSurvivesRestart(t *testing.T) {
	setRotationThreshold(t, 256*1024)
	root := t.TempDir()
	all := driveUntilRotations(t, NewBusSessionManager(root), PeerAwarenessRenderBus, 2, 10, peerRenderGen)

	want := peerRenderFold(all)
	reader := managerBusReader{NewBusSessionManager(root)}
	checked := 0
	for sid, peers := range want {
		got := echoRiskPeersForSid(reader, sid)
		wantSet := map[string]bool{}
		for p := range peers {
			wantSet[p] = true
		}
		if !reflect.DeepEqual(got, wantSet) {
			t.Fatalf("echo-risk peers for %s: got %v want %v", sid, got, wantSet)
		}
		checked++
	}
	if checked < 50 {
		t.Fatalf("scenario too small: %d sids", checked)
	}
}

func TestRotationSnapshot_PeerEchoRiskDisabledLosesState(t *testing.T) {
	saved := busSnapshotBuilders
	busSnapshotBuilders = map[string]busSnapshotBuilder{}
	t.Cleanup(func() { busSnapshotBuilders = saved })
	setRotationThreshold(t, 256*1024)
	root := t.TempDir()
	all := driveUntilRotations(t, NewBusSessionManager(root), PeerAwarenessRenderBus, 2, 10, peerRenderGen)
	reader := managerBusReader{NewBusSessionManager(root)}
	lost := 0
	for sid, peers := range peerRenderFold(all) {
		if len(echoRiskPeersForSid(reader, sid)) < len(peers) {
			lost++
		}
	}
	if lost == 0 {
		t.Fatal("expected echo-risk memory to be lost without snapshots")
	}
}

// A bus with no declared snapshotter rotates exactly as before: the fresh
// file holds no snapshot and seq restarts at 1 with the first real event.
func TestRotationSnapshot_NonStateBusUnchanged(t *testing.T) {
	setRotationThreshold(t, 8*1024)
	root := t.TempDir()
	mgr := NewBusSessionManager(root)
	driveUntilRotations(t, mgr, "plain-bus", 2, 3, func(i int) genEvent {
		return genEvent{"m", "t", map[string]interface{}{"data": strings.Repeat("x", 60)}}
	})
	evs, err := mgr.ReadEvents("plain-bus")
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) == 0 || evs[0].Seq != 1 || evs[0].Type != "m" {
		t.Fatalf("plain bus head = %+v", evs[:min(1, len(evs))])
	}
	for _, e := range evs {
		if e.Type == EvtBusSnapshot {
			t.Fatal("snapshot written for a bus that declares none")
		}
	}
}

// Pollers and bridges read through the HTTP surfaces; those must not carry
// the snapshot.
func TestRotationSnapshot_HiddenFromHTTPSurfaces(t *testing.T) {
	events := []BusBlock{
		{Seq: 1, Type: EvtBusSnapshot},
		{Seq: 2, Type: "session.heartbeat"},
	}
	got := dropBusSnapshots(events)
	if len(got) != 1 || got[0].Seq != 2 {
		t.Fatalf("dropBusSnapshots = %+v", got)
	}
	plain := []BusBlock{{Seq: 1, Type: "x"}}
	if out := dropBusSnapshots(plain); len(out) != 1 || &out[0] != &plain[0] {
		t.Fatal("dropBusSnapshots should return the input untouched when it holds no snapshot")
	}
	if !IsBusSnapshot(&events[0]) || IsBusSnapshot(&events[1]) || IsBusSnapshot(nil) {
		t.Fatal("IsBusSnapshot misclassifies")
	}
}

// A snapshot from a newer envelope version must not be half-applied.
func TestRotationSnapshot_NewerVersionIgnored(t *testing.T) {
	reg := NewSessionRegistry()
	applySessionEvents(reg, []BusBlock{{
		Seq: 1, Type: EvtBusSnapshot, BusID: BusSessions,
		Payload: map[string]interface{}{
			"snapshot_version": float64(BusSnapshotVersion + 1),
			"kind":             snapshotKindSessionsV1,
			"state":            map[string]interface{}{"sessions": []interface{}{map[string]interface{}{"session_id": "x"}}},
		},
	}})
	if reg.Len() != 0 {
		t.Fatalf("newer-version snapshot was applied (%d rows)", reg.Len())
	}
}

// The registry entry mirrors the fresh file: the snapshot is event 1.
func TestRotationSnapshot_RegistryEntryReflectsSnapshot(t *testing.T) {
	setRotationThreshold(t, 256*1024)
	root := t.TempDir()
	mgr := NewBusSessionManager(root)
	if err := mgr.RegisterBus(BusHandoffs, "s", "test"); err != nil {
		t.Fatal(err)
	}
	driveUntilRotations(t, mgr, BusHandoffs, 1, 0, handoffsGen)
	var entry *BusRegistryEntry
	for _, e := range mgr.LoadRegistry() {
		if e.BusID == BusHandoffs {
			e := e
			entry = &e
		}
	}
	if entry == nil || entry.LastEventSeq != 1 || entry.EventCount != 1 {
		t.Fatalf("registry entry after rotation = %+v (want seq 1, count 1)", entry)
	}
	if _, err := os.Stat(mgr.EventsPath(BusHandoffs) + ".snapshot.tmp"); !os.IsNotExist(err) {
		t.Fatalf("staging file left behind: %v", err)
	}
}

// GET /v1/bus/{bus}/events/{seq} must not serve the rotation snapshot that
// occupies seq 1 of a rotated state-bearing bus (cog-review on #736).
func TestRotationSnapshot_HiddenFromEventBySeq(t *testing.T) {
	setRotationThreshold(t, 256*1024)
	root := t.TempDir()
	cfg := &Config{WorkspaceRoot: root, CogDir: root + "/.cog", Port: 0, WriteRouteGrantAuthDisabled: true}
	nucleus := &Nucleus{Name: "test"}
	proc := NewProcess(cfg, nucleus)
	srv := NewServer(cfg, nucleus, proc)
	t.Cleanup(func() { _ = proc.Broker().Close() })
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	mgr := srv.busSessions
	if err := mgr.RegisterBus(BusHandoffs, "s", "test"); err != nil {
		t.Fatal(err)
	}
	driveUntilRotations(t, mgr, BusHandoffs, 1, 3, handoffsGen)
	evs, err := mgr.ReadEvents(BusHandoffs)
	if err != nil || len(evs) < 2 || !IsBusSnapshot(&evs[0]) || evs[0].Seq != 1 {
		t.Fatalf("precondition: fresh file should open with a seq-1 snapshot, got %d events (err %v)", len(evs), err)
	}

	get := func(seq int) int {
		resp, err := http.Get(fmt.Sprintf("%s/v1/bus/%s/events/%d", ts.URL, BusHandoffs, seq))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := get(1); code != http.StatusNotFound {
		t.Fatalf("GET events/1 (the snapshot) = %d, want 404", code)
	}
	if code := get(2); code != http.StatusOK {
		t.Fatalf("GET events/2 (first real event) = %d, want 200", code)
	}
}

// After a restart, the first append must continue the seq/hash chain even
// when the live file's last line is far longer than any fixed scanner buffer
// (a rotation snapshot is one line of MiBs). cog-review on #736: a 256 KiB
// bufio.Scanner cap made getLastEvent re-prime seq 0, so the next event
// reused seq 1 and was shadowed by the snapshot.
func TestRotationSnapshot_RestartAppendContinuesPastHugeLine(t *testing.T) {
	root := t.TempDir()
	m1 := NewBusSessionManager(root)
	if err := m1.EnsureBus(BusHandoffs); err != nil {
		t.Fatal(err)
	}
	big := BusBlock{
		V: 2, BusID: BusHandoffs, Seq: 1, Hash: "snapshot-hash",
		Type: EvtBusSnapshot, From: "kernel", Ts: time.Now().UTC().Format(time.RFC3339Nano),
		Payload: map[string]interface{}{"pad": strings.Repeat("x", 1<<20)},
	}
	line, err := json.Marshal(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m1.EventsPath(BusHandoffs), append(line, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	// Fresh manager == restarted kernel: no in-memory seq cache.
	m2 := NewBusSessionManager(root)
	evt, err := m2.AppendEvent(BusHandoffs, "handoff.offer", "a", map[string]interface{}{"handoff_id": "h1"})
	if err != nil {
		t.Fatal(err)
	}
	if evt.Seq != 2 {
		t.Fatalf("first append after restart got seq %d, want 2 (continuing past the 1 MiB snapshot line)", evt.Seq)
	}
	if len(evt.Prev) == 0 || evt.Prev[0] != "snapshot-hash" {
		t.Fatalf("first append after restart prev = %v, want [snapshot-hash]", evt.Prev)
	}
	evs, err := m2.ReadEvents(BusHandoffs)
	if err != nil || len(evs) != 2 || evs[1].Seq != 2 {
		t.Fatalf("ReadEvents after append = %d events (err %v), want snapshot + seq 2", len(evs), err)
	}
}

func TestReadLastNonEmptyLine(t *testing.T) {
	cases := map[string]string{
		"":           "",
		"\n\n":       "",
		"a":          "a",
		"a\n":        "a",
		"a\nb\n\n":   "b",
		"a\r\nb\r\n": "b",
		"x\n" + strings.Repeat("y", 200_000) + "\n": strings.Repeat("y", 200_000),
	}
	for in, want := range cases {
		f, err := os.CreateTemp(t.TempDir(), "tail")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(in); err != nil {
			t.Fatal(err)
		}
		got, err := readLastNonEmptyLine(f)
		f.Close()
		if err != nil || got != want {
			t.Errorf("readLastNonEmptyLine(%.20q...) = %.20q (err %v), want %.20q", in, got, err, want)
		}
	}
}
