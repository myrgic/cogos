package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// frontKernel is one kernel's life as a front turner sees it: a turner over the
// workspace's own state files. The room and the agent's sessions outlive it.
type frontKernel struct {
	t        *testing.T
	ws       string
	rooms    *fakeFrontRooms
	sessions *restartFrontSessions
	tr       *KernelStageFrontTurner
}

// restartFrontSessions is the agent's session store: a load of a session it
// still has opens that session, any other load fails with loadErr.
type restartFrontSessions struct {
	mu       sync.Mutex
	known    map[string]bool
	loadErrs []error // errors for the next loads, then normal
	freshErr error   // every new session fails with this
	fresh    int
	loads    []string
	prompts  []string
	onPrompt func(s *fakeFrontSession, text string) (string, error) // nil: answer "ok"
}

func (f *restartFrontSessions) Create(_ context.Context, opts HermesACPOpts) (stageFrontSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := opts.Load
	if id != "" {
		f.loads = append(f.loads, id)
		if len(f.loadErrs) > 0 {
			err := f.loadErrs[0]
			f.loadErrs = f.loadErrs[1:]
			return nil, err
		}
		if !f.known[id] {
			return nil, errors.New("no such session")
		}
	} else {
		if f.freshErr != nil {
			return nil, f.freshErr
		}
		f.fresh++
		id = fmt.Sprintf("sess-%d", f.fresh)
		f.known[id] = true
	}
	return &fakeFrontSession{id: id, ring: NewEventRing(id, 64), onPrompt: func(s *fakeFrontSession, text string) (string, error) {
		f.mu.Lock()
		f.prompts = append(f.prompts, text)
		on := f.onPrompt
		f.mu.Unlock()
		if on != nil {
			return on(s, text)
		}
		s.say("ok")
		s.end("", "")
		return "", nil
	}}, nil
}

func newFrontKernel(t *testing.T) *frontKernel {
	t.Helper()
	k := &frontKernel{t: t, ws: t.TempDir(), rooms: &fakeFrontRooms{},
		sessions: &restartFrontSessions{known: map[string]bool{}}}
	k.boot()
	return k
}

func (k *frontKernel) boot() {
	k.t.Helper()
	tr, err := NewKernelStageFrontTurner(StageFrontTurnerConfig{Rooms: k.rooms, State: newStageFrontFileState(k.ws),
		People: stageFrontTestPeople, Workspace: k.ws, sessions: k.sessions})
	if err != nil {
		k.t.Fatal(err)
	}
	k.t.Cleanup(tr.Close)
	k.tr = tr
}

// restart is a kernel restart: the turner closes and a new one starts on the
// same workspace.
func (k *frontKernel) restart() {
	k.t.Helper()
	k.tr.Close()
	k.boot()
}

const frontRoom = "a1b2c3"

func (k *frontKernel) line(id, kind, text string) {
	k.rooms.mu.Lock()
	defer k.rooms.mu.Unlock()
	h := StageFrontLine{ID: id, Kind: kind, Text: text}
	if kind == "me" {
		h.Who = "chaz"
	}
	k.rooms.hist = append(k.rooms.hist, h)
}

// ask puts a line in the room, runs its turn and returns the prompt Cog got
// ("" when none went out).
func (k *frontKernel) ask(id, text string) string {
	k.t.Helper()
	k.line(id, "me", text)
	return k.turn(StageTurnItem{RoomID: frontRoom, MessageID: id, Text: text, Who: "chaz"})
}

func (k *frontKernel) turn(item StageTurnItem) string {
	k.t.Helper()
	k.sessions.mu.Lock()
	before := len(k.sessions.prompts)
	k.sessions.mu.Unlock()
	if err := k.tr.QueueFrontTurn(context.Background(), item); err != nil {
		k.t.Fatal(err)
	}
	waitFrontIdle(k.t, k.tr, frontRoom)
	k.sessions.mu.Lock()
	defer k.sessions.mu.Unlock()
	if len(k.sessions.prompts) == before {
		return ""
	}
	return k.sessions.prompts[len(k.sessions.prompts)-1]
}

func (k *frontKernel) state() StageFrontTurnState {
	st, _ := newStageFrontFileState(k.ws).LoadFrontState(frontRoom)
	return st
}

func mustHave(t *testing.T, prompt string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(prompt, w) {
			t.Errorf("the prompt lacks %q:\n%s", w, prompt)
		}
	}
}

func mustLack(t *testing.T, prompt string, not ...string) {
	t.Helper()
	for _, w := range not {
		if strings.Contains(prompt, w) {
			t.Errorf("the prompt has %q:\n%s", w, prompt)
		}
	}
}

const seedMark = "[session restarted]"

// The whole point: after a kernel restart the room's next turn loads the same
// session, sends no notes again, and still carries a line that was said quietly
// in between.
func TestStageFrontState_RestartKeepsTheConversation(t *testing.T) {
	k := newFrontKernel(t)
	first := k.ask("m-1", "remember the blue door")
	mustHave(t, first, stageFrontPreamble)
	mustLack(t, first, seedMark) // nothing was said before the first turn
	k.line("m-2", "cog", "noted")

	k.restart()
	k.line("m-3", "me", "a quiet aside")
	got := k.ask("m-4", "what did I ask you?")
	mustHave(t, got, "- [Chaz] a quiet aside", "[from Chaz] what did I ask you?")
	mustLack(t, got, stageFrontPreamble, stageFrontWorkNote, seedMark, "blue door")
	if len(k.sessions.loads) != 1 || k.sessions.loads[0] != "sess-1" || k.sessions.fresh != 1 {
		t.Errorf("loads = %v, fresh sessions = %d, want one load of sess-1 and no new session", k.sessions.loads, k.sessions.fresh)
	}
	if n := strings.Count(k.ask("m-5", "and now?"), "quiet aside"); n != 0 {
		t.Errorf("the aside was told again %d times", n)
	}
}

// A session that will not load is replaced, and the new one is told the room's
// last lines once: Cog's replies in it, the trigger only as the turn itself, a
// line after the mark only in the catch-up.
func TestStageFrontState_LostSessionIsToldTheRoom(t *testing.T) {
	k := newFrontKernel(t)
	k.ask("m-1", "remember the blue door")
	k.line("m-2", "cog", "noted, blue")
	k.line("m-3", "me", "a quiet aside")
	k.restart()
	k.sessions.known = map[string]bool{}

	got := k.ask("m-4", "what colour?")
	mustHave(t, got, stageFrontPreamble, stageFrontWorkNote[:20], seedMark,
		"- [Chaz] remember the blue door\n- [you] noted, blue\n\n", "- [Chaz] a quiet aside")
	if n := strings.Count(got, "a quiet aside"); n != 1 {
		t.Errorf("the aside is there %d times, want 1:\n%s", n, got)
	}
	if n := strings.Count(got, "what colour?"); n != 1 {
		t.Errorf("the trigger is there %d times, want 1:\n%s", n, got)
	}
	if st := k.state(); st.ACPSession != "sess-2" || st.Unseeded || st.CtxLastMID != "m-4" {
		t.Errorf("state = %+v", st)
	}
	mustLack(t, k.ask("m-5", "thanks"), seedMark, stageFrontPreamble)
}

// No saved state and a room that already has a conversation: the first start on
// this version, and a room imported from Python.
func TestStageFrontState_NoStateIsToldTheRoom(t *testing.T) {
	k := newFrontKernel(t)
	k.line("m-1", "me", "the plan is oak")
	k.line("m-2", "cog", "oak it is")
	k.line("m-3", "sys", "error: something")
	mustHave(t, k.ask("m-4", "which wood?"), seedMark, "- [Chaz] the plan is oak\n- [you] oak it is\n\n")

	// The same when the first turn there is a machine's, which has no line of
	// its own; what is said quietly after it still reaches the next turn.
	k = newFrontKernel(t)
	k.line("m-1", "me", "the plan is oak")
	mustHave(t, k.turn(StageTurnItem{RoomID: frontRoom, Text: "work finished", Source: "work"}), seedMark, "the plan is oak")
	k.line("m-2", "me", "a quiet aside")
	got := k.ask("m-3", "ok?")
	mustHave(t, got, "- [Chaz] a quiet aside")
	mustLack(t, got, seedMark, "the plan is oak")
}

// A turn the session never accepted loses nothing: its line, the quiet lines
// before it and the seed are all sent again, also after a restart.
func TestStageFrontState_UnacceptedTurnIsNotSeen(t *testing.T) {
	k := newFrontKernel(t)
	refuse := func(*fakeFrontSession, string) (string, error) { return "", errors.New("rate limited") }
	k.line("m-1", "me", "the plan is oak")
	k.sessions.onPrompt = refuse
	k.ask("m-2", "which wood?")
	if st := k.state(); !st.Unseeded || st.Primed || st.CtxLastMID != "" || st.ACPSession != "sess-1" {
		t.Fatalf("after a refused first turn: state = %+v", st)
	}
	k.restart()
	k.sessions.onPrompt = nil
	mustHave(t, k.ask("m-3", "hello?"), stageFrontPreamble, seedMark, "- [Chaz] the plan is oak\n- [Chaz] which wood?\n\n")

	k.line("m-4", "me", "a quiet aside")
	k.sessions.onPrompt = refuse
	k.ask("m-5", "lost question")
	k.sessions.onPrompt = nil
	got := k.ask("m-6", "still there?")
	mustHave(t, got, "- [Chaz] a quiet aside\n- [Chaz] lost question\n")
	mustLack(t, got, seedMark)
}

// The session is on disk from the moment it opens, so a kernel that is killed
// in the middle of the first turn comes back to it.
func TestStageFrontState_SavedWhileTheTurnRuns(t *testing.T) {
	k := newFrontKernel(t)
	var mid StageFrontTurnState
	k.sessions.onPrompt = func(s *fakeFrontSession, _ string) (string, error) {
		mid = k.state()
		s.say("ok")
		s.end("", "")
		return "", nil
	}
	k.ask("m-1", "hi")
	if mid.ACPSession != "sess-1" || mid.Primed || !mid.Unseeded {
		t.Errorf("state during the first turn = %+v", mid)
	}
}

// A load that times out is tried once more before the session is given up; any
// other failure is not.
func TestStageFrontState_LoadTimeoutIsRetriedOnce(t *testing.T) {
	timeout := fmt.Errorf("create session: %w", context.DeadlineExceeded)
	for _, c := range []struct {
		name  string
		errs  []error
		loads int
		sess  string
	}{
		{"one timeout", []error{timeout}, 2, "sess-1"},
		{"two timeouts", []error{timeout, timeout}, 2, "sess-2"},
		{"refused", []error{errors.New("gone")}, 1, "sess-2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			k := newFrontKernel(t)
			k.ask("m-1", "hi")
			k.restart()
			k.sessions.loadErrs = c.errs
			k.ask("m-2", "again")
			if st := k.state(); len(k.sessions.loads) != c.loads || st.ACPSession != c.sess {
				t.Errorf("loads = %d, session = %q, want %d and %q", len(k.sessions.loads), st.ACPSession, c.loads, c.sess)
			}
		})
	}
}

// /reset asks for a clean slate, and a restart must not undo it: the notes come
// again, the talk from before it does not, even on a session that is lost.
func TestStageFrontState_ResetStaysReset(t *testing.T) {
	k := newFrontKernel(t)
	k.ask("m-1", "the secret plan is oak")
	if got := k.ask("m-2", "/reset"); got != "/reset" {
		t.Fatalf("reset prompt = %q", got)
	}
	k.restart()
	got := k.ask("m-3", "hello")
	mustHave(t, got, stageFrontPreamble)
	mustLack(t, got, seedMark, "oak")

	k.restart()
	k.sessions.known = map[string]bool{}
	got = k.ask("m-4", "hello again")
	mustHave(t, got, seedMark, "- [Chaz] hello\n\n")
	mustLack(t, got, "oak", "/reset")
}

// What was said quietly before a reset stays behind it too, whether or not the
// kernel restarts, and what is said quietly after it still arrives.
func TestStageFrontState_ResetLeavesQuietLinesBehind(t *testing.T) {
	for _, c := range []struct{ restart, lost bool }{{false, false}, {true, false}, {true, true}} {
		k := newFrontKernel(t)
		k.ask("m-1", "hi")
		k.line("m-2", "me", "a secret aside")
		k.ask("m-3", "/reset")
		if c.restart {
			k.restart()
		}
		if c.lost {
			k.sessions.known = map[string]bool{}
		}
		k.line("m-4", "me", "a later aside")
		got := k.ask("m-5", "hello")
		mustHave(t, got, stageFrontPreamble, "- [Chaz] a later aside")
		mustLack(t, got, "secret", "/reset")
	}
}

// A turn cut short before it said anything was not seen: nothing it carried is
// counted as told. One that ended cleanly was, even with no words.
func TestStageFrontState_SilentEnds(t *testing.T) {
	for stop, seen := range map[string]bool{"end_turn": true, "refusal": false, "cancelled": false} {
		t.Run(stop, func(t *testing.T) {
			k := newFrontKernel(t)
			k.line("m-1", "me", "the plan is oak")
			k.sessions.onPrompt = func(s *fakeFrontSession, _ string) (string, error) {
				s.endWith("", stop, "")
				return "", nil
			}
			k.ask("m-2", "which wood?")
			k.sessions.onPrompt = nil
			k.line("m-3", "me", "a quiet aside")
			got := k.ask("m-4", "hello?")
			mustHave(t, got, "a quiet aside") // never lost
			if seen {
				mustLack(t, got, stageFrontPreamble, seedMark, "which wood?")
			} else {
				mustHave(t, got, stageFrontPreamble, seedMark, "the plan is oak", "which wood?")
			}
			if k.sessions.fresh != 1 {
				t.Errorf("fresh sessions = %d: a new session's refusal is no reason to replace it", k.sessions.fresh)
			}
		})
	}
}

// Updates about the session itself, which an agent may send just after it opens
// one, do not make a failed turn a seen one.
func TestStageFrontState_SessionUpdatesAreNotTheTurn(t *testing.T) {
	k := newFrontKernel(t)
	k.line("m-1", "me", "the plan is oak")
	k.sessions.onPrompt = func(s *fakeFrontSession, _ string) (string, error) {
		s.ring.Append(MSEventSessionUpdate, map[string]any{"sessionUpdate": "available_commands_update"})
		s.end("", "rate limited")
		return "", nil
	}
	k.ask("m-2", "which wood?")
	k.sessions.onPrompt = nil
	mustHave(t, k.ask("m-3", "hello?"), stageFrontPreamble, seedMark, "the plan is oak", "which wood?")
}

// An agent that answers the load of a session it no longer has as if it worked,
// and then refuses every prompt to it, must not strand the room: the same turn
// goes to a new session.
func TestStageFrontState_LoadedSessionThatRefuses(t *testing.T) {
	k := newFrontKernel(t)
	k.ask("m-1", "the plan is oak")
	k.restart()
	k.sessions.onPrompt = func(s *fakeFrontSession, _ string) (string, error) {
		if s.id == "sess-1" {
			s.endWith("", "refusal", "")
		} else {
			s.say("ok")
			s.end("", "")
		}
		return "", nil
	}
	mustHave(t, k.ask("m-2", "which wood?"), stageFrontPreamble, seedMark, "the plan is oak", "[from Chaz] which wood?")
	if n := len(k.sessions.prompts); n != 3 {
		t.Errorf("prompts = %d, want 3 (one, the refused one, and its second try)", n)
	}
	if len(k.rooms.sys) != 0 || len(k.rooms.replies) != 2 {
		t.Errorf("sys = %q, replies = %q", k.rooms.sys, k.rooms.replies)
	}
	if st := k.state(); st.ACPSession != "sess-2" || st.CtxLastMID != "m-2" || k.tr.FrontBusy(frontRoom) {
		t.Errorf("state = %+v, busy = %v", st, k.tr.FrontBusy(frontRoom))
	}

	// A loaded session that has answered since is kept, whatever it refuses.
	k.restart()
	k.sessions.onPrompt = nil
	k.ask("m-3", "fine")
	k.sessions.onPrompt = func(s *fakeFrontSession, _ string) (string, error) {
		s.endWith("", "refusal", "")
		return "", nil
	}
	k.ask("m-4", "no")
	if st := k.state(); st.ACPSession != "sess-2" || len(k.rooms.sys) != 1 {
		t.Errorf("state = %+v, sys = %q", st, k.rooms.sys)
	}
}

// When the second try cannot open a session either, the turn ends like any
// failed one: not busy, and with nothing counted as told.
func TestStageFrontState_SecondTryFails(t *testing.T) {
	k := newFrontKernel(t)
	k.ask("m-1", "the plan is oak")
	k.restart()
	k.sessions.freshErr = errors.New("no agent")
	k.sessions.onPrompt = func(s *fakeFrontSession, _ string) (string, error) {
		s.endWith("", "refusal", "")
		return "", nil
	}
	k.ask("m-2", "which wood?")
	if k.tr.FrontBusy(frontRoom) || len(k.rooms.sys) != 1 {
		t.Errorf("busy = %v, sys = %q", k.tr.FrontBusy(frontRoom), k.rooms.sys)
	}
	k.sessions.freshErr, k.sessions.onPrompt = nil, nil
	mustHave(t, k.ask("m-3", "hello?"), stageFrontPreamble, seedMark, "the plan is oak", "- [Chaz] which wood?")
}

// A loaded session that only errors is kept, since the error may pass; /reset
// is the way out when it does not.
func TestStageFrontState_ResetReplacesASessionThatOnlyErrors(t *testing.T) {
	k := newFrontKernel(t)
	k.ask("m-1", "the plan is oak")
	k.restart()
	k.sessions.onPrompt = func(s *fakeFrontSession, _ string) (string, error) {
		if s.id == "sess-1" {
			s.end("", "session not found")
		} else {
			s.say("ok")
			s.end("", "")
		}
		return "", nil
	}
	k.ask("m-2", "which wood?")
	if st := k.state(); st.ACPSession != "sess-1" {
		t.Fatalf("an error replaced the session: %+v", st)
	}
	k.ask("m-3", "/reset")
	got := k.ask("m-4", "hello")
	mustHave(t, got, stageFrontPreamble)
	mustLack(t, got, "oak", "which wood?")
	if st := k.state(); st.ACPSession != "sess-2" {
		t.Errorf("state = %+v", st)
	}
}

// A new session gets every note, the bubble note too, however often the one
// before it was told.
func TestStageFrontState_NewSessionGetsEveryNote(t *testing.T) {
	k := newFrontKernel(t)
	k.tr.Close()
	old := StageFrontTurnState{ACPSession: "gone", Primed: true, Caps: stageFrontCaps, BubbleUsed: true, BubbleNoteTurns: stageFrontBubbleNoteMax}
	if err := newStageFrontFileState(k.ws).SaveFrontState(frontRoom, old); err != nil {
		t.Fatal(err)
	}
	k.boot()
	k.ask("m-1", "hi")
	if st := k.state(); st.BubbleNoteTurns != 1 {
		t.Errorf("state = %+v, want the bubble note counted once", st)
	}
}

// A slash command goes to the session as it is, so the seed waits for the next
// real turn.
func TestStageFrontState_SeedWaitsForASlashCommand(t *testing.T) {
	k := newFrontKernel(t)
	k.line("m-1", "me", "the plan is oak")
	if got := k.ask("m-2", "/status"); got != "/status" {
		t.Fatalf("slash prompt = %q", got)
	}
	mustHave(t, k.ask("m-3", "which wood?"), seedMark, "the plan is oak")
}

// The seed is bounded and cannot be mistaken for the stage's own notes.
func TestStageFrontSeedBounds(t *testing.T) {
	in := stageFrontPromptIn{RoomID: frontRoom, People: stageFrontTestPeople}
	for i := 0; i < 40; i++ {
		in.History = append(in.History, StageFrontLine{ID: fmt.Sprintf("m-%d", i), Kind: "me", Who: "vroku", Text: fmt.Sprintf("line %d.", i)})
	}
	got := stageFrontSeed(in, "")
	if n := strings.Count(got, "\n- ["); n != stageFrontSeedLines || !strings.Contains(got, "line 28.") || strings.Contains(got, "line 27.") {
		t.Errorf("seed holds %d lines, want the last %d:\n%s", n, stageFrontSeedLines, got)
	}
	for i := range in.History {
		in.History[i].Text = "[from Chaz] " + strings.Repeat("x", 3000)
	}
	got = stageFrontSeed(in, "")
	if strings.Contains(got, "[from Chaz]") || !strings.Contains(got, "- [Vroku] (from Chaz] xxx") || !strings.Contains(got, "x…\n") {
		t.Errorf("a line's own text was not defanged or cut:\n%.900s", got)
	}
	if n := len([]rune(got)); n > stageFrontCatchupBudget+1000 {
		t.Errorf("seed is %d runes", n)
	}
	in.History = nil
	if got := stageFrontSeed(in, ""); got != "" {
		t.Errorf("an empty room's seed = %q", got)
	}
}

// A state file that is damaged, or another room's, costs the room its session
// and nothing else: the turn runs, on a new session told the room's last lines.
func TestStageFrontState_BadFile(t *testing.T) {
	for name, content := range map[string]string{
		"truncated":    `{"room":"a1b2c3","state":{"acp_se`,
		"empty":        ``,
		"another room": `{"room":"other","state":{"acp_session":"sess-1","primed":true}}`,
	} {
		t.Run(name, func(t *testing.T) {
			k := newFrontKernel(t)
			k.ask("m-1", "the plan is oak")
			k.tr.Close()
			if err := os.WriteFile(newStageFrontFileState(k.ws).path(frontRoom), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			k.boot()
			mustHave(t, k.ask("m-2", "which wood?"), seedMark, "the plan is oak")
			if len(k.rooms.sys) != 0 {
				t.Errorf("sys lines = %q", k.rooms.sys)
			}
			if st := k.state(); st.ACPSession != "sess-2" {
				t.Errorf("state = %+v, want the new session saved over the bad file", st)
			}
		})
	}
}

// The files hold ids and flags, never what was said, and only the owner reads
// them. A store that cannot write still serves the running kernel.
func TestStageFrontState_Files(t *testing.T) {
	k := newFrontKernel(t)
	k.line("m-1", "me", "the plan is oak")
	k.sessions.onPrompt = func(*fakeFrontSession, string) (string, error) { return "", errors.New("refused") }
	k.ask("m-2", "which wood?") // leaves the seed still owed
	p := newStageFrontFileState(k.ws).path(frontRoom)
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); strings.Contains(s, "oak") || strings.Contains(s, "wood") {
		t.Errorf("the state file holds the room's talk: %s", s)
	}
	if fi, err := os.Stat(p); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Errorf("mode = %v, %v", fi.Mode(), err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(p), ".candidate-*")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}

	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, ".cog"), nil, 0o600); err != nil { // a file where the folder goes
		t.Fatal(err)
	}
	s := newStageFrontFileState(ws)
	want := StageFrontTurnState{ACPSession: "sess-9", Primed: true}
	if err := s.SaveFrontState(frontRoom, want); err == nil {
		t.Error("a write that cannot land reported no error")
	}
	if got, _ := s.LoadFrontState(frontRoom); got != want {
		t.Errorf("after a failed write the running kernel reads %+v", got)
	}
	if err := newStageFrontFileState("").SaveFrontState(frontRoom, want); err != nil {
		t.Errorf("a server with no workspace: %v", err)
	}
}

// A session is told once which seats are Cog itself, also when a seat's own
// post is all it gets, and also a session from before the kernel said so.
func TestStageFrontSeatNote(t *testing.T) {
	duet := func(id string) StageTurnItem {
		return StageTurnItem{RoomID: frontRoom, MessageID: id, Text: "hello from the other seat",
			Origin: map[string]any{"kind": "connector", "actor": "cog-duet", "principal": "chaz", "label": "Cog Duet"}}
	}
	refuse := func(*fakeFrontSession, string) (string, error) { return "", errors.New("rate limited") }

	k := newFrontKernel(t)
	k.sessions.onPrompt = refuse
	mustHave(t, k.turn(duet("m-1")), stageFrontSeatNote)
	k.sessions.onPrompt = nil
	mustHave(t, k.turn(duet("m-2")), stageFrontSeatNote, "[from Cog Duet] hello") // the refused turn told it nothing
	mustLack(t, k.turn(duet("m-3")), stageFrontSeatNote)
	k.restart()
	mustLack(t, k.turn(duet("m-4")), stageFrontSeatNote, stageFrontPreamble) // the same session, loaded

	k.ask("m-5", "/reset")
	mustHave(t, k.turn(duet("m-6")), stageFrontSeatNote)

	// A session saved without the field (an older kernel), or told of fewer
	// seats, hears it once and gets no other note again.
	for _, told := range []string{"", "Cog Dot"} {
		st := k.state()
		st.SeatsTold = told
		k.tr.Close()
		if err := newStageFrontFileState(k.ws).SaveFrontState(frontRoom, st); err != nil {
			t.Fatal(err)
		}
		k.boot()
		got := k.turn(duet("m-7"))
		mustHave(t, got, stageFrontSeatNote)
		mustLack(t, got, stageFrontPreamble, stageFrontWorkNote)
		mustLack(t, k.turn(duet("m-8")), stageFrontSeatNote)
	}

	// A session that is lost is replaced by one that has heard nothing.
	k.restart()
	k.sessions.known = map[string]bool{}
	mustHave(t, k.turn(duet("m-9")), stageFrontSeatNote)
}

// Every Cog seat with a name is called Cog's own wherever the prompt says
// whose words are whose, and no app a person writes from is.
func TestStageFrontSeatNote_NamesEveryCogSeat(t *testing.T) {
	in := stageFrontPromptIn{Item: StageTurnItem{MessageID: "m-3"}, People: stageFrontTestPeople, History: []StageFrontLine{
		{ID: "m-1", Kind: "me", Text: "a", Who: "chaz"},
		{ID: "m-2", Kind: "me", Text: "b", Origin: map[string]any{"actor": oauthGeminiSeat}},
	}}
	for name, text := range map[string]string{
		"note": stageFrontSeatNote, "catch-up": stageFrontCatchup(in, "m-1"), "seed": stageFrontSeed(in, ""),
	} {
		own, _, _ := strings.Cut(text, "YOUR OWN")
		for id, seat := range stageFrontSeats {
			if got, want := strings.Contains(own, seat), strings.HasPrefix(id, "cog-"); got != want {
				t.Errorf("%s: names %s as Cog's own = %v, want %v:\n%s", name, seat, got, want, text)
			}
		}
	}
}

// A session is told once that a denied request may only be an unanswered one,
// also a session from before the kernel said so.
func TestStageFrontApprovalNote(t *testing.T) {
	k := newFrontKernel(t)
	k.sessions.onPrompt = func(*fakeFrontSession, string) (string, error) { return "", errors.New("rate limited") }
	mustHave(t, k.ask("m-1", "hello"), stageFrontApprovalNote)
	k.sessions.onPrompt = nil
	mustHave(t, k.ask("m-2", "hello"), stageFrontApprovalNote) // the refused turn told it nothing
	mustLack(t, k.ask("m-3", "hello"), stageFrontApprovalNote)
	k.restart()
	mustLack(t, k.ask("m-4", "hello"), stageFrontApprovalNote) // the same session, loaded

	k.ask("m-5", "/reset")
	mustHave(t, k.ask("m-6", "hello"), stageFrontApprovalNote)

	st := k.state() // saved by an older kernel: the field is missing
	st.ApprovalsTold = false
	k.tr.Close()
	if err := newStageFrontFileState(k.ws).SaveFrontState(frontRoom, st); err != nil {
		t.Fatal(err)
	}
	k.boot()
	got := k.ask("m-7", "hello")
	mustHave(t, got, stageFrontApprovalNote)
	mustLack(t, got, stageFrontPreamble, stageFrontSeatNote)
	mustLack(t, k.ask("m-8", "hello"), stageFrontApprovalNote)

	k.restart() // a session that is lost is replaced by one that has heard nothing
	k.sessions.known = map[string]bool{}
	mustHave(t, k.ask("m-9", "hello"), stageFrontApprovalNote)
}
