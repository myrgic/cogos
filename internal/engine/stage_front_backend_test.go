// stage_front_backend_test.go — the live wiring of the front turner: the real
// HermesACPDriver (this test binary doubles as the ACP agent, ACPFAKE_AGENT=1),
// the real RoomBoardStore and the production constructor and adapters
// (stageFrontTurnerFor, stageFrontRoomSource), driven through post_message and
// await_run on the MCP stage tool set.
package engine

import (
	"context"
	"strings"
	"testing"
	"time"
)

// liveFrontFixture is a Server whose front turner runs on a fake-agent driver
// and a keyed room store, with that turner behind a stage backend whose
// bindings resolve (the server's own native backend resolves none yet).
type liveFrontFixture struct {
	s      *Server
	d      *HermesACPDriver
	f      *stagePostFixture
	turner *KernelStageFrontTurner
}

func newLiveFrontFixture(t *testing.T) *liveFrontFixture {
	t.Helper()
	f := newStagePostFixture(t, false)
	s := newTestServer(t)
	d := fakeHermesDriver(t, nil)
	s.managedSessions = d
	s.roomBoard = f.rooms
	t.Cleanup(s.closeStageFrontTurner) // before the driver's own cleanup closes it
	b := s.newStageEmptyBackend()
	tr, ok := b.Turner.(*KernelStageFrontTurner)
	if !ok || tr == nil {
		t.Fatalf("native backend Turner = %T, want the server's KernelStageFrontTurner", b.Turner)
	}
	if again := s.stageFrontTurnerFor(); again != tr {
		t.Fatal("a second backend built a second turner")
	}
	if b2 := s.newStageEmptyBackend(); b2.Turner != StageFrontTurner(tr) {
		t.Fatal("a second native backend got a different turner")
	}
	lf := &liveFrontFixture{s: s, d: d, f: f}
	lf.wire(tr)
	return lf
}

// wire puts the production turner behind the fixture's MCP server: everything
// else (bindings, attribution, the fence) stays the fixture's.
func (lf *liveFrontFixture) wire(tr *KernelStageFrontTurner) {
	nb := *lf.f.m.stageWiring().Load().b
	nb.Turner = tr
	lf.f.m.SetStageBackend(&nb)
	lf.turner = tr
}

// restartKernel stops the front turner and the session driver in shutdown's
// order and brings new ones up on the same workspace and session records. The
// rooms stay, as they do on disk.
func (lf *liveFrontFixture) restartKernel(t *testing.T, recordDir string) {
	t.Helper()
	lf.s.closeStageFrontTurner()
	lf.d.Close()
	lf.d = fakeHermesDriver(t, func(c *HermesACPDriverConfig) { c.RecordDir = recordDir })
	t.Cleanup(lf.s.closeStageFrontTurner)
	lf.s.managedSessions = lf.d
	lf.wire(lf.s.stageFrontTurnerFor())
}

// waitLine polls the room until a line matching pred appears.
func (lf *liveFrontFixture) waitLine(t *testing.T, pred func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		for _, l := range lf.f.lines() {
			if pred(l.Body) {
				return l.Body
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no matching line; room has %v", lf.f.lines())
	return nil
}

func kindIs(k string) func(map[string]any) bool {
	return func(b map[string]any) bool { return b["kind"] == k }
}

func countKind(lines []RoomLine, k string) int {
	n := 0
	for _, l := range lines {
		if l.Body["kind"] == k {
			n++
		}
	}
	return n
}

// The whole live path: post_message(turn=reply) records the line, queues the
// turn on the production turner, the turner opens a managed session on the
// real driver, prompts it, and writes the agent's answer back to the SAME
// kernel room as a Python-shaped cog line; await_run reports the run done.
func TestStageFrontLive_PostReplyAnsweredInRoom(t *testing.T) {
	lf := newLiveFrontFixture(t)
	out := lf.f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "ping from the live path"})
	rid, _ := out["run_id"].(string)
	if rid == "" {
		t.Fatalf("post_message = %v", out)
	}
	reply := lf.waitLine(t, kindIs("cog"))
	text, _ := reply["text"].(string)
	// acpfake echoes the prompt: the reply carries the preamble (an unprimed
	// session) and the line that asked, so the prompt was built from this room.
	if !strings.Contains(text, "ping from the live path") || !strings.Contains(text, "[stage]") {
		t.Fatalf("reply text = %q", text)
	}
	if id, _ := reply["id"].(string); !strings.HasPrefix(id, "m-") || len(id) != 10 {
		t.Errorf("reply id = %q, want m-xxxxxxxx", reply["id"])
	}
	if _, ok := reply["ts"]; !ok {
		t.Error("reply has no ts")
	}
	if strings.Contains(text, stageFrontMirrorLine) {
		t.Error("the kernel front claimed the room is mirrored to Discord")
	}
	if n := countKind(lf.f.lines(), "sys"); n != 0 {
		t.Fatalf("sys lines = %d: %v", n, lf.f.lines())
	}
	// acpfake answers faster than await_run's 1 s poll, so the front is never
	// seen busy; the run must still read done.
	if r := lf.f.call(t, "await_run", map[string]any{"binding_id": "CW-0001", "run_id": rid, "timeout_s": 5}); r["state"] != "done" {
		t.Errorf("await_run after a quick reply = %v", r)
	}
	waitFrontIdle(t, lf.turner, lf.f.roomID)
	if lf.turner.FrontBusy(lf.f.roomID) {
		t.Error("front still busy after its reply landed")
	}
	// One managed session for the room, labelled for it, in the workspace.
	// A kernel room id (64 hex) is not a managed-session room name, so Room
	// stays empty and the owner label carries the room.
	sess := lf.d.List()
	if len(sess) != 1 || sess[0].Cwd != lf.s.cfg.WorkspaceRoot || sess[0].Profile != stageFrontProfile {
		t.Fatalf("managed sessions = %+v", sess)
	}
	if want := ""; !validRoomID(lf.f.roomID) && sess[0].Room != want {
		t.Errorf("room = %q, want %q for an id the driver refuses", sess[0].Room, want)
	}
	if sess[0].Owner != "stage:room:"+lf.f.roomID {
		t.Errorf("owner = %q", sess[0].Owner)
	}

	// A second turn reuses the open session (no second process, primed: no
	// preamble) and its catch-up does not repeat the first line.
	lf.f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "second line"})
	deadline := time.Now().Add(15 * time.Second)
	for countKind(lf.f.lines(), "cog") < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	var replies []string
	for _, l := range lf.f.lines() {
		if l.Body["kind"] == "cog" {
			replies = append(replies, l.Body["text"].(string))
		}
	}
	if len(replies) != 2 {
		t.Fatalf("replies = %d", len(replies))
	}
	if !strings.Contains(replies[1], "second line") || strings.Contains(replies[1], "[stage] You are talking") {
		t.Fatalf("second reply = %q (want the new line, no preamble on a primed session)", replies[1])
	}
	if n := len(lf.d.List()); n != 1 {
		t.Errorf("sessions after two turns = %d, want 1", n)
	}
}

// await_run over a real turn that stays busy across its 1 s polls: the run
// reads "running" while the agent works and "done" once the reply landed.
func TestStageFrontLive_AwaitRunSeesTheTurn(t *testing.T) {
	lf := newLiveFrontFixture(t)
	lf.f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "open the session"})
	lf.waitLine(t, kindIs("cog"))
	waitFrontIdle(t, lf.turner, lf.f.roomID)
	// Past every onboarding note, so the prompt is the line alone and the
	// fake agent reads its "sleep<ms>" verb; no [from] prefix either.
	st, _ := lf.turner.cfg.State.LoadFrontState(lf.f.roomID)
	st.Primed, st.Caps, st.BubbleUsed, st.BubbleNoteTurns = true, stageFrontCaps, true, stageFrontBubbleNoteMax
	if err := lf.turner.cfg.State.SaveFrontState(lf.f.roomID, st); err != nil {
		t.Fatal(err)
	}
	a := *lf.f.attr.Load()
	a.Who = ""
	lf.f.attr.Store(&a)

	out := lf.f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "sleep2500 then answer"})
	rid, _ := out["run_id"].(string)
	deadline := time.Now().Add(5 * time.Second)
	for !lf.turner.FrontBusy(lf.f.roomID) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !lf.turner.FrontBusy(lf.f.roomID) {
		t.Fatal("the sleeping turn never showed busy")
	}
	if r := lf.f.call(t, "await_run", map[string]any{"binding_id": "CW-0001", "run_id": rid, "timeout_s": 0.01}); r["state"] != "running" {
		t.Fatalf("await_run mid-turn = %v", r)
	}
	r := lf.f.call(t, "await_run", map[string]any{"binding_id": "CW-0001", "run_id": rid, "timeout_s": 15})
	if r["state"] != "done" {
		t.Fatalf("await_run after the turn = %v", r)
	}
	if n := countKind(lf.f.lines(), "cog"); n != 2 {
		t.Fatalf("cog lines = %d, want 2 (the sleeping turn's reply landed by done)", n)
	}
}

// A front session reaped or detached under the turner (idle timeout, an
// operator's detach) must not strand the room: the next turn opens a session
// again and answers. Before the fix the held session was reused and every
// later turn failed "not found: resume it".
func TestStageFrontLive_ReapedSessionIsReopened(t *testing.T) {
	lf := newLiveFrontFixture(t)
	lf.f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "first"})
	lf.waitLine(t, kindIs("cog"))
	waitFrontIdle(t, lf.turner, lf.f.roomID)
	sess := lf.d.List()
	if len(sess) != 1 {
		t.Fatalf("sessions = %+v", sess)
	}
	if err := lf.d.DetachAuthorized(sess[0].SessionID, nil); err != nil {
		t.Fatal(err)
	}
	lf.f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "after the reap"})
	deadline := time.Now().Add(15 * time.Second)
	for countKind(lf.f.lines(), "cog") < 2 && countKind(lf.f.lines(), "sys") == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := countKind(lf.f.lines(), "sys"); n != 0 {
		t.Fatalf("turn after a reap failed: %v", lf.f.lines())
	}
	if n := countKind(lf.f.lines(), "cog"); n != 2 {
		t.Fatalf("cog lines = %d, want 2", n)
	}
}

// A kernel restart does not cost a room its conversation: the next turn loads
// the same session on the new driver, tells it what was said quietly since its
// last turn, and does not introduce the room again.
func TestStageFrontLive_RestartKeepsTheSession(t *testing.T) {
	lf := newLiveFrontFixture(t)
	records := t.TempDir()
	lf.restartKernel(t, records) // from here on the driver keeps its records
	lf.f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "before the restart"})
	lf.waitLine(t, kindIs("cog"))
	waitFrontIdle(t, lf.turner, lf.f.roomID)
	before := lf.d.List()
	if len(before) != 1 {
		t.Fatalf("sessions = %+v", before)
	}

	lf.restartKernel(t, records)
	if n := len(lf.d.List()); n != 0 {
		t.Fatalf("sessions right after the restart = %d", n)
	}
	lf.f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "a quiet aside", "turn": "none"})
	lf.f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "after the restart"})
	reply := lf.waitLine(t, func(b map[string]any) bool {
		text, _ := b["text"].(string)
		return b["kind"] == "cog" && strings.Contains(text, "after the restart")
	})
	text, _ := reply["text"].(string) // acpfake echoes the prompt
	if strings.Contains(text, "[stage] You are talking") || strings.Contains(text, "[session restarted]") {
		t.Errorf("the restart opened the room afresh: %q", text)
	}
	if !strings.Contains(text, "a quiet aside") {
		t.Errorf("the quiet line was lost: %q", text)
	}
	if after := lf.d.List(); len(after) != 1 || after[0].SessionID != before[0].SessionID {
		t.Errorf("sessions after = %+v, want %q again", after, before[0].SessionID)
	}
	if n := countKind(lf.f.lines(), "sys"); n != 0 {
		t.Errorf("sys lines: %v", lf.f.lines())
	}
}

// The history adapter: an imported Python line keeps its id/kind/by; a line
// post_message wrote (mid, no kind) reads as a "me" line under its mid.
func TestStageFrontRoomSource_History(t *testing.T) {
	f := newStagePostFixture(t, false)
	if _, err := f.rooms.AppendLine(f.roomID, map[string]any{"id": "m-0000aaaa", "kind": "cog", "text": "imported", "by": "x"}, RoomCaller{Admin: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.rooms.AppendLine(f.roomID, map[string]any{"mid": "m-0000bbbb", "text": "posted", "by": "claude-web",
		"origin": map[string]any{"kind": "connector"}}, RoomCaller{Admin: true}); err != nil {
		t.Fatal(err)
	}
	src := &stageFrontRoomSource{rooms: f.rooms, now: time.Now}
	h, err := src.FrontHistory(f.roomID)
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 2 || h[0].ID != "m-0000aaaa" || h[0].Kind != "cog" || h[1].ID != "m-0000bbbb" || h[1].Kind != "me" ||
		h[1].By != "claude-web" || h[1].Origin["kind"] != "connector" {
		t.Fatalf("history = %+v", h)
	}
	if _, err := src.FrontHistory("no-such-room"); err == nil {
		t.Error("history of a missing room read as empty")
	}
	if err := src.AppendFrontSys(context.Background(), "no-such-room", "x"); err == nil {
		t.Error("appended to a missing room")
	}
	if !src.FrontPrivate(f.roomID) {
		t.Error("a kernel room read as mirrored")
	}
}

// Shutdown closes the front turner before the session driver, and forgets it.
func TestStageFrontLive_ShutdownClosesTurner(t *testing.T) {
	s := newTestServer(t)
	s.cfg.StageUI = StageUIConfig{Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone, NativeDoors: true}
	var tr *KernelStageFrontTurner
	t.Run("serve", func(t *testing.T) {
		serveInProcess(t, s) // its cleanup runs Shutdown at the end of this subtest
		w := s.mcpServer.stageWiring().Load()
		if w == nil {
			t.Fatal("native listener did not wire the backend")
		}
		var ok bool
		if tr, ok = w.b.Turner.(*KernelStageFrontTurner); !ok || tr == nil {
			t.Fatalf("served backend Turner = %T", w.b.Turner)
		}
	})
	if tr == nil {
		t.FailNow()
	}
	s.stageFrontMu.Lock()
	left := s.stageFront
	s.stageFrontMu.Unlock()
	if left != nil {
		t.Fatal("Shutdown left the front turner in place")
	}
	if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{RoomID: "a1b2c3", Text: "x"}); err == nil {
		t.Fatal("the turner accepted a turn after Shutdown")
	}
}

// No session driver: no turner, and the backend's Turner stays a true nil
// (turn="reply" keeps being refused before any write).
func TestStageFrontBackend_NoDriverNoTurner(t *testing.T) {
	s := newTestServer(t)
	s.managedSessions = nil
	if b := s.newStageEmptyBackend(); b.Turner != nil {
		t.Fatalf("Turner = %#v, want nil", b.Turner)
	}
}
