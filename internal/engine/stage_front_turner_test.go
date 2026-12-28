package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------- goldens

type stageFrontGoldenLine struct {
	ID     string         `json:"id"`
	Kind   string         `json:"kind"`
	Text   string         `json:"text"`
	By     string         `json:"by"`
	Who    string         `json:"who"`
	Origin map[string]any `json:"origin"`
}

type stageFrontGoldenCase struct {
	Name  string `json:"name"`
	Input struct {
		Item struct {
			ID     string         `json:"id"`
			Text   string         `json:"text"`
			Who    string         `json:"who"`
			Source string         `json:"source"`
			Note   string         `json:"note"`
			Origin map[string]any `json:"origin"`
		} `json:"item"`
		Primed          bool                   `json:"primed"`
		Caps            int                    `json:"caps"`
		BubbleUsed      bool                   `json:"bubble_used"`
		BubbleNoteTurns int                    `json:"bubble_note_turns"`
		Private         bool                   `json:"private"`
		Mark            *string                `json:"mark"`
		RotationSeed    string                 `json:"rotation_seed"`
		TrigHist        bool                   `json:"trig_hist"`
		Hist            []stageFrontGoldenLine `json:"hist"`
		Board           []struct {
			ID, Section, State, Text, Author string
		} `json:"board"`
	} `json:"input"`
	Want struct {
		Text             string  `json:"text"`
		Blocks           int     `json:"blocks"`
		Slash            bool    `json:"slash"`
		Reset            bool    `json:"reset"`
		BubbleNoteTurns  int     `json:"bubble_note_turns"`
		Trigger          *string `json:"trigger"`
		RotationSeedLeft string  `json:"rotation_seed_left"`
	} `json:"want"`
}

type stageFrontGolden struct {
	Source    string                 `json:"source"`
	Here      string                 `json:"here"`
	Workspace string                 `json:"workspace"`
	Cases     []stageFrontGoldenCase `json:"cases"`
}

var stageFrontTestPeople = StageFrontPeopleMap{"chaz": "Chaz", "vroku": "Vroku", "claude-web": "Claude Web"}

func loadStageFrontPromptGolden(t *testing.T) stageFrontGolden {
	t.Helper()
	raw, err := os.ReadFile("testdata/stage_front_prompt_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g stageFrontGolden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Cases) != 14 {
		t.Fatalf("prompt golden: %d cases, want 14", len(g.Cases))
	}
	return g
}

// goldenPromptIn builds the turner's input and state from one golden case.
func goldenPromptIn(g stageFrontGolden, c stageFrontGoldenCase) (stageFrontPromptIn, StageFrontTurnState) {
	in := c.Input
	item := StageTurnItem{RoomID: "a1b2c3", MessageID: in.Item.ID, Text: in.Item.Text, Who: in.Item.Who,
		Source: in.Item.Source, Note: in.Item.Note, Origin: in.Item.Origin}
	var hist []StageFrontLine
	for _, h := range in.Hist {
		hist = append(hist, StageFrontLine{ID: h.ID, Kind: h.Kind, Text: h.Text, By: h.By, Who: h.Who, Origin: h.Origin})
	}
	if in.TrigHist && item.MessageID != "" {
		hist = append(hist, StageFrontLine{ID: item.MessageID, Kind: "me", Text: item.Text, Who: item.Who, Origin: item.Origin})
	}
	var board []StageFrontBoardItem
	for _, b := range in.Board {
		board = append(board, StageFrontBoardItem{ID: b.ID, Section: b.Section, State: b.State, Text: b.Text, Author: b.Author})
	}
	st := StageFrontTurnState{Primed: in.Primed, Caps: in.Caps, BubbleUsed: in.BubbleUsed,
		BubbleNoteTurns: in.BubbleNoteTurns, RotationSeed: in.RotationSeed,
		SeatsTold: stageFrontCogSeatNames, ApprovalsTold: true} // these two notes are the kernel's own; Python has none
	if in.Mark != nil {
		st.CtxLastMID = *in.Mark
	}
	return stageFrontPromptIn{RoomID: "a1b2c3", Item: item, History: hist, Board: board, Private: in.Private,
		Here: g.Here, Workspace: g.Workspace, People: stageFrontTestPeople}, st
}

func TestStageFrontPromptGolden(t *testing.T) {
	g := loadStageFrontPromptGolden(t)
	for _, c := range g.Cases {
		t.Run(c.Name, func(t *testing.T) {
			in, st := goldenPromptIn(g, c)
			out := stageFrontPrompt(in, &st)
			// Python's catch-up names three seats; the kernel names all of Cog's.
			want := strings.ReplaceAll(c.Want.Text, "(Cog, Cog Dot, Cog Duet, Cog Codex)", "(Cog, "+stageFrontCogSeatNames+")")
			if out.Text != want {
				t.Errorf("text differs from Python\n got: %q\nwant: %q", out.Text, want)
			}
			wantTrig := ""
			if c.Want.Trigger != nil {
				wantTrig = *c.Want.Trigger
			}
			if out.Slash != c.Want.Slash || out.Reset != c.Want.Reset || out.Trigger != wantTrig {
				t.Errorf("slash/reset/trigger = %v/%v/%q, want %v/%v/%q", out.Slash, out.Reset, out.Trigger,
					c.Want.Slash, c.Want.Reset, wantTrig)
			}
			if st.BubbleNoteTurns != c.Want.BubbleNoteTurns {
				t.Errorf("bubble_note_turns = %d, want %d", st.BubbleNoteTurns, c.Want.BubbleNoteTurns)
			}
			if st.RotationSeed != c.Want.RotationSeedLeft {
				t.Errorf("rotation seed left %q, want %q", st.RotationSeed, c.Want.RotationSeedLeft)
			}
			if c.Want.Blocks != 1 {
				t.Errorf("golden expects %d blocks; the turner sends exactly one", c.Want.Blocks)
			}
		})
	}
}

// Negative control: the golden comparison must notice a changed input.
func TestStageFrontPromptGoldenDetectsDrift(t *testing.T) {
	g := loadStageFrontPromptGolden(t)
	mutations := map[string]func(*stageFrontPromptIn, *StageFrontTurnState){
		"primed flipped":  func(_ *stageFrontPromptIn, st *StageFrontTurnState) { st.Primed = !st.Primed },
		"caps lowered":    func(_ *stageFrontPromptIn, st *StageFrontTurnState) { st.Caps = 0 },
		"private flipped": func(in *stageFrontPromptIn, _ *StageFrontTurnState) { in.Private = !in.Private },
		"people dropped":  func(in *stageFrontPromptIn, _ *StageFrontTurnState) { in.People = StageFrontPeopleMap{} },
	}
	for name, mut := range mutations {
		differs := 0
		for _, c := range g.Cases {
			in, st := goldenPromptIn(g, c)
			mut(&in, &st)
			if stageFrontPrompt(in, &st).Text != c.Want.Text {
				differs++
			}
		}
		if differs == 0 {
			t.Errorf("%s: no golden case noticed the mutation", name)
		}
	}
}

func TestStageFrontMediaGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/stage_front_media_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g struct {
		Cases []struct {
			In       string `json:"in"`
			Sub      string `json:"sub"`
			SubStrip string `json:"sub_strip"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Cases) != 20 {
		t.Fatalf("media golden: %d cases, want 20", len(g.Cases))
	}
	unchanged := 0
	for _, c := range g.Cases {
		got := stageFrontMediaSub(c.In)
		if got != c.Sub {
			t.Errorf("MEDIA_RE.sub(%q) = %q, want %q", c.In, got, c.Sub)
		}
		if s := stageFrontPyStrip(got); s != c.SubStrip {
			t.Errorf("strip(sub(%q)) = %q, want %q", c.In, s, c.SubStrip)
		}
		if c.In == c.Sub {
			unchanged++
		}
	}
	// Negative control: the goldens hold both matches and non-matches.
	if unchanged == 0 || unchanged == len(g.Cases) {
		t.Fatalf("media golden has %d/%d unchanged inputs; need both kinds", unchanged, len(g.Cases))
	}
}

// ---------------------------------------------------------------- fakes

type fakeFrontRooms struct {
	mu      sync.Mutex
	hist    []StageFrontLine
	replies []string
	sys     []string
}

func (r *fakeFrontRooms) FrontHistory(string) ([]StageFrontLine, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]StageFrontLine(nil), r.hist...), nil
}
func (r *fakeFrontRooms) FrontBoard(string) ([]StageFrontBoardItem, error) { return nil, nil }
func (r *fakeFrontRooms) FrontPrivate(string) bool                         { return false }
func (r *fakeFrontRooms) AppendFrontReply(_ context.Context, _, text, _ string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.replies = append(r.replies, text)
	return nil
}
func (r *fakeFrontRooms) AppendFrontSys(_ context.Context, _, text string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sys = append(r.sys, text)
	return nil
}

type fakeFrontState struct {
	mu sync.Mutex
	st map[string]StageFrontTurnState
}

func (s *fakeFrontState) LoadFrontState(id string) (StageFrontTurnState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st[id], nil
}
func (s *fakeFrontState) SaveFrontState(id string, st StageFrontTurnState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.st == nil {
		s.st = map[string]StageFrontTurnState{}
	}
	s.st[id] = st
	return nil
}
func (s *fakeFrontState) get(id string) StageFrontTurnState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st[id]
}

// fakeFrontSession scripts each Prompt with onPrompt, which may append events.
type fakeFrontSession struct {
	id       string
	ring     *EventRing
	onPrompt func(s *fakeFrontSession, text string) (string, error)
}

func (s *fakeFrontSession) ID() string         { return s.id }
func (s *fakeFrontSession) Events() *EventRing { return s.ring }
func (s *fakeFrontSession) Prompt(content json.RawMessage) (string, error) {
	var blocks []struct{ Text string }
	_ = json.Unmarshal(content, &blocks)
	text := ""
	if len(blocks) == 1 {
		text = blocks[0].Text
	}
	return s.onPrompt(s, text)
}

func (s *fakeFrontSession) say(text string) {
	s.ring.Append(MSEventSessionUpdate, map[string]any{"sessionUpdate": "agent_message_chunk",
		"content": map[string]any{"type": "text", "text": text}})
}
func (s *fakeFrontSession) end(turn, errText string) { s.endWith(turn, "end_turn", errText) }
func (s *fakeFrontSession) endWith(turn, stop, errText string) {
	s.ring.Append(MSEventTurnEnd, map[string]any{"turn_id": turn, "stop_reason": stop, "error": errText})
}

type fakeFrontSessions struct {
	mu      sync.Mutex
	sess    *fakeFrontSession
	creates []HermesACPOpts
	loadErr error
}

func (f *fakeFrontSessions) Create(_ context.Context, opts HermesACPOpts) (stageFrontSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates = append(f.creates, opts)
	if opts.Load != "" && f.loadErr != nil {
		return nil, f.loadErr
	}
	return f.sess, nil
}

func newTestFrontTurner(t *testing.T, onPrompt func(*fakeFrontSession, string) (string, error)) (*KernelStageFrontTurner, *fakeFrontRooms, *fakeFrontState, *fakeFrontSessions) {
	t.Helper()
	rooms := &fakeFrontRooms{hist: []StageFrontLine{{ID: "m-00000001", Kind: "me", Text: "hi", Who: "chaz"}}}
	state := &fakeFrontState{}
	sessions := &fakeFrontSessions{sess: &fakeFrontSession{id: "sess-1", ring: NewEventRing("sess-1", 64), onPrompt: onPrompt}}
	tr, err := NewKernelStageFrontTurner(StageFrontTurnerConfig{Rooms: rooms, State: state, People: stageFrontTestPeople,
		Here: "/opt/stage-python", Workspace: "/ws/cog", sessions: sessions})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tr.Close)
	return tr, rooms, state, sessions
}

func waitFrontIdle(t *testing.T, tr *KernelStageFrontTurner, room string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tr.mu.Lock()
		q := tr.rooms[room]
		idle := q == nil || (!q.running && len(q.queue) == 0)
		tr.mu.Unlock()
		if idle {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("room loop never went idle")
}

// ---------------------------------------------------------------- settling (#284)

func TestStageFrontSettledTurns(t *testing.T) {
	cases := []struct {
		name       string
		prompt     func(s *fakeFrontSession, text string) (string, error)
		wantPrimed bool
		wantCaps   int
		wantReply  bool
		wantSys    bool
	}{
		{"clean turn settles", func(s *fakeFrontSession, _ string) (string, error) {
			s.say("done. MEDIA:/tmp/x.png")
			s.end("t1", "")
			return "t1", nil
		}, true, stageFrontCaps, true, false},
		{"failed after an update is still settled", func(s *fakeFrontSession, _ string) (string, error) {
			s.say("partial")
			s.end("t1", "agent crashed")
			return "t1", nil
		}, true, stageFrontCaps, false, true},
		{"failed before any update is not settled (turn_end error)", func(s *fakeFrontSession, _ string) (string, error) {
			s.end("t1", "rate limited")
			return "t1", nil
		}, false, 0, false, true},
		{"failed before any update is not settled (Prompt refused)", func(*fakeFrontSession, string) (string, error) {
			return "", errors.New("session busy")
		}, false, 0, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr, rooms, state, _ := newTestFrontTurner(t, c.prompt)
			if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{RoomID: "a1b2c3", MessageID: "m-00000001", Text: "hi", Who: "chaz"}); err != nil {
				t.Fatal(err)
			}
			waitFrontIdle(t, tr, "a1b2c3")
			st := state.get("a1b2c3")
			if st.Primed != c.wantPrimed || st.Caps != c.wantCaps {
				t.Errorf("primed/caps = %v/%d, want %v/%d", st.Primed, st.Caps, c.wantPrimed, c.wantCaps)
			}
			// The context mark advances to the trigger once the session saw the
			// turn, even when it then errors, and not before.
			wantMark := ""
			if c.wantPrimed {
				wantMark = "m-00000001"
			}
			if st.CtxLastMID != wantMark {
				t.Errorf("ctx mark = %q, want %q", st.CtxLastMID, wantMark)
			}
			if st.ACPSession != "sess-1" {
				t.Errorf("acp session = %q", st.ACPSession)
			}
			rooms.mu.Lock()
			defer rooms.mu.Unlock()
			if got := len(rooms.replies) == 1; got != c.wantReply {
				t.Errorf("replies = %q", rooms.replies)
			}
			if c.wantReply && rooms.replies[0] != "done." {
				t.Errorf("reply = %q, want MEDIA stripped %q", rooms.replies[0], "done.")
			}
			if got := len(rooms.sys) == 1 && strings.HasPrefix(rooms.sys[0], "error: "); got != c.wantSys {
				t.Errorf("sys = %q", rooms.sys)
			}
		})
	}
}

// After a turn that failed before any update, the next turn re-sends the
// onboarding notes; after one that failed after an update, it does not.
func TestStageFrontUnsettledTurnResendsNotes(t *testing.T) {
	for _, acceptedFirst := range []bool{false, true} {
		var mu sync.Mutex
		var prompts []string
		n := 0
		tr, _, _, _ := newTestFrontTurner(t, func(s *fakeFrontSession, text string) (string, error) {
			mu.Lock()
			prompts = append(prompts, text)
			n++
			first := n == 1
			mu.Unlock()
			if first {
				if acceptedFirst {
					s.say("x")
				}
				s.end("t1", "boom")
				return "t1", nil
			}
			s.say("ok")
			s.end("t2", "")
			return "t2", nil
		})
		for _, id := range []string{"m-00000001", "m-00000002"} {
			if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{RoomID: "a1b2c3", MessageID: id, Text: "hi", Who: "chaz"}); err != nil {
				t.Fatal(err)
			}
			waitFrontIdle(t, tr, "a1b2c3")
		}
		mu.Lock()
		if len(prompts) != 2 {
			t.Fatalf("prompts = %d", len(prompts))
		}
		resent := strings.HasPrefix(prompts[1], stageFrontPreamble)
		mu.Unlock()
		if !strings.HasPrefix(prompts[0], stageFrontPreamble) {
			t.Fatal("first turn on a fresh session must carry the preamble")
		}
		if resent == acceptedFirst {
			t.Errorf("acceptedFirst=%v: second prompt resent notes=%v", acceptedFirst, resent)
		}
	}
}

func TestStageFrontSettleTable(t *testing.T) {
	base := StageFrontTurnState{Primed: true, Caps: 4}
	for _, c := range []struct {
		accepted, slash, reset bool
		want                   StageFrontTurnState
	}{
		{false, false, false, base}, // not accepted: untouched
		{false, true, true, base},   // not accepted /reset: untouched
		{true, false, false, StageFrontTurnState{Primed: true, Caps: stageFrontCaps, SeatsTold: stageFrontCogSeatNames, ApprovalsTold: true}},
		{true, true, false, base}, // a slash command teaches nothing
		{true, true, true, StageFrontTurnState{Primed: false, Caps: 0}},
	} {
		st := base
		stageFrontSettle(&st, c.accepted, c.slash, c.reset)
		if st != c.want {
			t.Errorf("settle(%v,%v,%v) = %+v, want %+v", c.accepted, c.slash, c.reset, st, c.want)
		}
	}
}

// ---------------------------------------------------------------- queue + busy

func TestStageFrontQueueHumanFirstStable(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	var order []string
	first := true
	tr, _, _, _ := newTestFrontTurner(t, func(s *fakeFrontSession, text string) (string, error) {
		mu.Lock()
		order = append(order, text[strings.LastIndex(text, "\n")+1:])
		f := first
		first = false
		mu.Unlock()
		if f {
			<-release
		}
		s.say("ok")
		s.end("", "")
		return "", nil
	})
	q := func(text, src string) {
		if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{RoomID: "a1b2c3", Text: text, Source: src}); err != nil {
			t.Fatal(err)
		}
	}
	q("A", "pad")
	deadline := time.Now().Add(5 * time.Second)
	for !tr.FrontBusy("a1b2c3") {
		if time.Now().After(deadline) {
			t.Fatal("first turn never started")
		}
		time.Sleep(time.Millisecond)
	}
	q("M1", "work")
	q("H2", "pad")
	q("M2", "kanban")
	q("H3", "") // "" reads as pad: human
	close(release)
	waitFrontIdle(t, tr, "a1b2c3")
	mu.Lock()
	defer mu.Unlock()
	want := []string{"A", "H2", "H3", "M1", "M2"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Errorf("order = %v, want %v", order, want)
	}
}

func TestStageFrontBusyWindow(t *testing.T) {
	var tr *KernelStageFrontTurner
	busyInPrompt := make(chan bool, 1)
	tr, _, _, _ = newTestFrontTurner(t, func(s *fakeFrontSession, _ string) (string, error) {
		busyInPrompt <- tr.FrontBusy("a1b2c3")
		s.say("ok")
		s.end("t1", "")
		return "t1", nil
	})
	if tr.FrontBusy("a1b2c3") {
		t.Fatal("busy before any turn")
	}
	if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{RoomID: "a1b2c3", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	select {
	case b := <-busyInPrompt:
		if !b {
			t.Error("FrontBusy false from inside Prompt")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Prompt never called")
	}
	waitFrontIdle(t, tr, "a1b2c3")
	if tr.FrontBusy("a1b2c3") {
		t.Error("still busy after the turn returned")
	}
	if tr.FrontBusy("other") {
		t.Error("an unknown room reads busy")
	}
}

// FrontTurnPending follows one message's turn: true while it waits behind
// another turn and while it runs, false once its own reply is in the room.
func TestStageFrontTurnPendingFollowsItsOwnMessage(t *testing.T) {
	const room = "a1b2c3"
	started, release := make(chan struct{}), make(chan struct{})
	tr, rooms, _, _ := newTestFrontTurner(t, func(s *fakeFrontSession, _ string) (string, error) {
		started <- struct{}{}
		<-release
		s.say("ok")
		s.end("", "")
		return "", nil
	})
	want := func(when string, first, second bool) {
		t.Helper()
		if a, b := tr.FrontTurnPending(room, "m-1"), tr.FrontTurnPending(room, "m-2"); a != first || b != second {
			t.Errorf("%s: pending = %v, %v, want %v, %v", when, a, b, first, second)
		}
	}
	want("before any turn", false, false)
	for _, mid := range []string{"m-1", "m-2"} {
		if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{RoomID: room, MessageID: mid, Text: mid}); err != nil {
			t.Fatal(err)
		}
		want("just queued "+mid, true, mid == "m-2")
	}
	<-started
	want("first turn running", true, true)
	release <- struct{}{}
	<-started // the second turn's prompt: the first turn is over
	want("second turn running", false, true)
	release <- struct{}{}
	deadline := time.Now().Add(5 * time.Second)
	for tr.FrontTurnPending(room, "m-2") {
		if time.Now().After(deadline) {
			t.Fatal("second turn never finished")
		}
		time.Sleep(time.Millisecond)
	}
	rooms.mu.Lock()
	n := len(rooms.replies)
	rooms.mu.Unlock()
	if n != 2 {
		t.Errorf("replies in the room once nothing is pending = %d, want 2", n)
	}
	if tr.FrontTurnPending(room, "") || tr.FrontTurnPending("other", "m-1") {
		t.Error("an empty message or an unknown room reads pending")
	}
}

// A turn that fails is over too: its error line is in the room, and the run
// must not read running for ever.
func TestStageFrontTurnPendingClearedOnError(t *testing.T) {
	const room = "a1b2c3"
	tr, rooms, _, _ := newTestFrontTurner(t, func(*fakeFrontSession, string) (string, error) {
		return "", errors.New("boom")
	})
	if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{RoomID: room, MessageID: "m-1", Text: "x"}); err != nil {
		t.Fatal(err)
	}
	waitFrontIdle(t, tr, room)
	rooms.mu.Lock()
	n := len(rooms.sys)
	rooms.mu.Unlock()
	if tr.FrontTurnPending(room, "m-1") || n != 1 {
		t.Errorf("after a failed turn: pending = %v, error lines = %d", tr.FrontTurnPending(room, "m-1"), n)
	}
}

// Every turn leaves an outcome in the room: a turn that was cut off, or ended
// without a word, says so instead of passing for a finished answer.
func TestStageFrontTurnAlwaysLeavesAnOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, say, stop string
		reply, sys      []string
	}{
		{"finished", "all done", "end_turn", []string{"all done"}, nil},
		{"no stop reason reported", "all done", "", []string{"all done"}, nil},
		{"cut off mid-answer keeps what was said", "I'll look it up", "cancelled", []string{"I'll look it up"}, []string{"error: turn ended early: cancelled"}},
		{"cut off before a word", "", "cancelled", nil, []string{"error: turn ended early: cancelled"}},
		{"ran out of tokens", "half an ans", "max_tokens", []string{"half an ans"}, []string{"error: turn ended early: max_tokens"}},
		{"finished without a word", "", "end_turn", nil, []string{"error: turn ended with no reply"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr, rooms, _, _ := newTestFrontTurner(t, func(s *fakeFrontSession, _ string) (string, error) {
				if tc.say != "" {
					s.say(tc.say)
				}
				s.endWith("", tc.stop, "")
				return "", nil
			})
			if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{RoomID: "a1b2c3", MessageID: "m-1", Text: "x"}); err != nil {
				t.Fatal(err)
			}
			waitFrontIdle(t, tr, "a1b2c3")
			rooms.mu.Lock()
			defer rooms.mu.Unlock()
			if !slices.Equal(rooms.replies, tc.reply) || !slices.Equal(rooms.sys, tc.sys) {
				t.Errorf("room has replies %q, sys %q, want %q, %q", rooms.replies, rooms.sys, tc.reply, tc.sys)
			}
		})
	}
}

func TestStageFrontBusyClearedOnError(t *testing.T) {
	tr, _, _, _ := newTestFrontTurner(t, func(*fakeFrontSession, string) (string, error) {
		return "", errors.New("refused")
	})
	if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{RoomID: "a1b2c3", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	waitFrontIdle(t, tr, "a1b2c3")
	if tr.FrontBusy("a1b2c3") {
		t.Error("busy left set after a failed Prompt")
	}
}

// ---------------------------------------------------------------- ensure

func TestStageFrontEnsureLoadThenFresh(t *testing.T) {
	tr, _, state, sessions := newTestFrontTurner(t, func(s *fakeFrontSession, _ string) (string, error) {
		s.say("ok")
		s.end("t1", "")
		return "t1", nil
	})
	_ = state.SaveFrontState("a1b2c3", StageFrontTurnState{ACPSession: "old-sess", Primed: true, Caps: 9})
	sessions.loadErr = errors.New("no such session")
	if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{RoomID: "a1b2c3", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	waitFrontIdle(t, tr, "a1b2c3")
	sessions.mu.Lock()
	creates := append([]HermesACPOpts(nil), sessions.creates...)
	sessions.mu.Unlock()
	if len(creates) != 2 || creates[0].Load != "old-sess" || creates[1].Load != "" {
		t.Fatalf("creates = %+v, want a load of old-sess then a fresh session", creates)
	}
	if creates[1].Room != "a1b2c3" || creates[1].Cwd != "/ws/cog" {
		t.Errorf("fresh opts = %+v", creates[1])
	}
	if st := state.get("a1b2c3"); st.ACPSession != "sess-1" {
		t.Errorf("acp session = %q, want the fresh one", st.ACPSession)
	}
}

// ensureFrontSessions is a session factory for ensure's own paths: a load
// returns a session with the loaded id (or loadErr), a fresh start returns
// fresh-1, fresh-2, ... so each path's session is told apart.
type ensureFrontSessions struct {
	loadErr error
	fresh   int
	creates []HermesACPOpts
}

func (f *ensureFrontSessions) Create(_ context.Context, opts HermesACPOpts) (stageFrontSession, error) {
	f.creates = append(f.creates, opts)
	id := opts.Load
	if id != "" {
		if f.loadErr != nil {
			return nil, f.loadErr
		}
	} else {
		f.fresh++
		id = "fresh-" + strconv.Itoa(f.fresh)
	}
	return &fakeFrontSession{id: id, ring: NewEventRing(id, 8)}, nil
}

// ensure itself records the room's front (noteFront), on each path that
// opens a session: list_pending places a room's held approvals by
// FrontSession, so a front that ensure opened but never recorded would hide
// the room's approvals. The test calls noteFront only to seed a stale
// front from an earlier turn; the front it checks is the one ensure records.
func TestStageFrontEnsureRecordsFront(t *testing.T) {
	const room = "a1b2c3"
	for _, tc := range []struct {
		name    string
		saved   string // the room's ACP session in its saved state
		stale   string // a front recorded before this ensure ("" = none)
		loadErr error
		want    string
		creates int
	}{
		{name: "fresh create", want: "fresh-1", creates: 1},
		{name: "load existing", saved: "sess-old", want: "sess-old", creates: 1},
		{name: "load fails, fresh start", saved: "sess-old", stale: "sess-old",
			loadErr: errors.New("no such session"), want: "fresh-1", creates: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessions := &ensureFrontSessions{loadErr: tc.loadErr}
			tr, err := NewKernelStageFrontTurner(StageFrontTurnerConfig{Rooms: &fakeFrontRooms{}, State: &fakeFrontState{},
				Workspace: "/ws/cog", sessions: sessions})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(tr.Close)
			if tc.stale != "" {
				tr.noteFront(room, tc.stale) // only to stand for an earlier turn's record
			}
			st := StageFrontTurnState{ACPSession: tc.saved}
			s, err := tr.ensure(context.Background(), room, &stageFrontRoomQ{}, &st)
			if err != nil {
				t.Fatal(err)
			}
			if s.ID() != tc.want || st.ACPSession != tc.want {
				t.Fatalf("ensure returned %q (state %q), want %q", s.ID(), st.ACPSession, tc.want)
			}
			if len(sessions.creates) != tc.creates {
				t.Errorf("creates = %+v, want %d", sessions.creates, tc.creates)
			}
			if id, ok := tr.FrontSession(room); !ok || id != s.ID() {
				t.Errorf("FrontSession(%q) = %q %v, want %q (the session ensure returned)", room, id, ok, s.ID())
			}
			if id, ok := tr.FrontSession("other-room"); ok {
				t.Errorf("another room reads as fronted by %q", id)
			}
		})
	}
}

// ---------------------------------------------------------------- negative controls

func TestStageFrontTurnerRefusals(t *testing.T) {
	if _, err := NewKernelStageFrontTurner(StageFrontTurnerConfig{Rooms: &fakeFrontRooms{}, State: &fakeFrontState{}}); err == nil {
		t.Error("built without a driver")
	}
	if _, err := NewKernelStageFrontTurner(StageFrontTurnerConfig{sessions: &fakeFrontSessions{}}); err == nil {
		t.Error("built without rooms/state")
	}
	tr, _, _, _ := newTestFrontTurner(t, func(*fakeFrontSession, string) (string, error) { return "", nil })
	if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{Text: "x"}); err == nil {
		t.Error("queued a turn with no room")
	}
	tr.Close()
	if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{RoomID: "a1b2c3", Text: "x"}); err == nil {
		t.Error("queued a turn after Close")
	}
}

func TestStageFrontSessionEndsWithoutTurnEnd(t *testing.T) {
	tr, rooms, state, _ := newTestFrontTurner(t, func(s *fakeFrontSession, _ string) (string, error) {
		s.ring.Close()
		return "t1", nil
	})
	if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{RoomID: "a1b2c3", MessageID: "m-00000001", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	waitFrontIdle(t, tr, "a1b2c3")
	if st := state.get("a1b2c3"); st.Primed {
		t.Error("a session that died with no update settled the turn")
	}
	rooms.mu.Lock()
	defer rooms.mu.Unlock()
	if len(rooms.sys) != 1 || !strings.Contains(rooms.sys[0], "without a turn_end") {
		t.Errorf("sys = %q", rooms.sys)
	}
}

// OnReply (the MCP Events wake) fires once per recorded reply, with the
// source of the turn, and never for a turn that produced no reply.
func TestStageFrontOnReplyHook(t *testing.T) {
	for _, c := range []struct {
		name   string
		say    string
		errMsg string
		want   int
	}{
		{"reply fires once", "hello dot", "", 1},
		{"failed turn does not fire", "partial", "agent crashed", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr, _, _, _ := newTestFrontTurner(t, func(s *fakeFrontSession, _ string) (string, error) {
				s.say(c.say)
				s.end("t1", c.errMsg)
				return "t1", nil
			})
			var mu sync.Mutex
			var got []string
			tr.cfg.OnReply = func(room, reply, source string) {
				mu.Lock()
				got = append(got, room+"|"+reply+"|"+source)
				mu.Unlock()
			}
			if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{RoomID: "a1b2c3", MessageID: "m-00000001", Text: "hi", Who: "chaz", Source: "connector"}); err != nil {
				t.Fatal(err)
			}
			waitFrontIdle(t, tr, "a1b2c3")
			mu.Lock()
			defer mu.Unlock()
			if len(got) != c.want || (c.want == 1 && got[0] != "a1b2c3|hello dot|connector") {
				t.Fatalf("OnReply calls = %q", got)
			}
		})
	}
}
