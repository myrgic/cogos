// stage_front_turner.go — a StageFrontTurner on kernel managed sessions
// (amendment A4 part 2, candidate only).
//
// Twin of stage-python's front loop, frozen at 611027f: rooms.Room.run
// (:1395-1530), prompt_blocks (:1238), _speaker_label (:696), _unseen_catchup
// (:733), _advance_ctx_mark (:777), _settle_turn (:1371), board.board_text
// (:281) and board_block (:688), frontloop._fl_prioritize (:197) and
// is_human / origin_label / MACHINE_SOURCES, and common.MEDIA_RE (:70).
//
// What it does: a queued front turn loads the room's front session on the
// SAME harness and account Python's front uses (HermesACPDriver.Create with
// Load: the room's acp_session, a fresh session when that load fails, told the
// room's last lines: stageFrontSeed), builds
// the prompt from the room's own history and board exactly as prompt_blocks
// does, sends it with Prompt and waits for the session's turn_end (the
// HermesRunExecutor pattern), then appends the reply to the same room.
// FrontBusy is Python's front_busy: true from just before the prompt is sent
// until the turn ends or fails.
//
// Settling (#284, carried exactly): a turn the session ACCEPTED carries its
// notes into the session's history, so primed/caps advance. "Accepted" is
// Python's _turn_accepted: the session sent at least one session/update for
// this turn (not one about the session itself: stageFrontIsTurnUpdate), or
// ended it cleanly. A turn that fails AFTER it was accepted is still settled
// (_settle_turn(accepted=self._turn_accepted) in run()'s except); a turn that
// failed before any update is not, and the next turn re-sends the notes. The
// context mark follows the same rule: a turn the session never accepted leaves
// it where it was, so the next turn's catch-up still carries what was said.
//
// Explicitly NOT here (deferred, named in the PR): mid-turn ack / forward /
// owner interrupt and the long-turn alarm (frontloop._fl_watch), refusal
// rewind, streaming edits and the reply bubble, media export (MEDIA: paths
// are stripped from the reply text, nothing is exported), Discord mirroring,
// session rotation (its seed slot is used only for a fresh session, below),
// the opencode seat's quota fallback, the stage-voice MCP server on the
// session, and the prompt parts whose inputs the kernel does not hold yet
// (discord_ctx, heard/voice/device tags, attachments, speech_note, dead_note,
// heartbeat_note, guest/collab notes, presence line, app note, skill
// prefilter, repo rooms).
//
// Wired, not live: the one production constructor is stageFrontTurnerFor
// (stage_front_backend.go), reached only from the native Stage backend, whose
// binding table, room map and group:stage-writes fence still refuse every
// real turn until the cutover opens them. Room turn state goes through
// StageFrontStateStore; the wiring keeps it on disk (stage_front_state.go).
//
// The note constants are generated into stage_front_notes.go from
// stage-python 611027f's venv (json-quoted); regenerate the same way.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Python's constants, by name.
const (
	stageFrontCaps          = 9 // rooms.CAPS
	stageFrontBubbleNoteMax = 5 // rooms.BUBBLE_NOTE_MAX
	stageFrontUnknownAuthor = "unknown"
	stageFrontCatchupBudget = 6000
	stageFrontCatchupLine   = 1000
	stageFrontSeedLines     = 12 // rotation.SEED_EXCHANGES * 2
	stageFrontBoardLimit    = 1500
	stageFrontEventBuffer   = 1024
)

// stageFrontMachineSources is frontloop.MACHINE_SOURCES.
var stageFrontMachineSources = map[string]bool{"work": true, "worker": true, "kanban": true, "heartbeat": true, "meeting": true}

// stageFrontSeats is connector_seats.SEATS: actor id -> display name.
var stageFrontSeats = map[string]string{"cog-dot": "Cog Dot", "cog-duet": "Cog Duet", "cog-codex": "Cog Codex", oauthGeminiSeat: "Cog Gemini", "stage-web": "Stage Web", "stage-android": "Stage for Android"}

// stageFrontCogSeats are the seats in stageFrontSeats that are Cog itself, in
// the order the notes name them. The rest are apps a person writes from.
var stageFrontCogSeats = []string{"cog-dot", "cog-duet", "cog-codex", oauthGeminiSeat}

// stageFrontCogSeatNames is those seats as a line's label shows them.
var stageFrontCogSeatNames = func() string {
	names := make([]string, len(stageFrontCogSeats))
	for i, id := range stageFrontCogSeats {
		names[i] = stageFrontSeats[id]
	}
	return strings.Join(names, ", ")
}()

// StageFrontTurnState is a room's front-turn state (Room attributes of the
// same names). CtxLastMID "" is Python's None.
type StageFrontTurnState struct {
	ACPSession      string `json:"acp_session,omitempty"`
	Primed          bool   `json:"primed"`
	Caps            int    `json:"caps"`
	BubbleUsed      bool   `json:"bubble_used"`
	BubbleNoteTurns int    `json:"bubble_note_turns"`
	CtxLastMID      string `json:"ctx_last_mid,omitempty"`
	RotationSeed    string `json:"rotation_seed,omitempty"`
	// Unseeded: ACPSession is a fresh session that has not yet been told what
	// was said in the room before it opened (stageFrontSeed). The seed is built
	// from the room at each turn until one is accepted, never stored.
	Unseeded bool `json:"unseeded,omitempty"`
	// SeatsTold is the Cog seats ACPSession has been told are itself
	// (stageFrontSeatNote), "" when it has not been told. Python has no twin.
	SeatsTold string `json:"seats_told,omitempty"`
	// ApprovalsTold: ACPSession has been told that a denied request may only
	// be an unanswered one (stageFrontApprovalNote). Python has no twin.
	ApprovalsTold bool `json:"approvals_told,omitempty"`
}

// StageFrontStateStore holds each room's front-turn state.
type StageFrontStateStore interface {
	LoadFrontState(roomID string) (StageFrontTurnState, error)
	SaveFrontState(roomID string, st StageFrontTurnState) error
}

// StageFrontLine is one history line (a Room.history record).
type StageFrontLine struct {
	ID     string
	Kind   string // me | cog | room | sys | ...
	Text   string
	By     string
	Who    string
	Origin map[string]any
	// Callsign is from the line's stamp (stage_callsigns.go), "" when it has none.
	Callsign string
}

// StageFrontBoardItem is one board item.
type StageFrontBoardItem struct {
	ID      string
	Section string // "" reads as tasks, as in Python
	State   string
	Text    string
	Author  string
}

// StageFrontRoomSource is the room the turn reads and answers in.
type StageFrontRoomSource interface {
	FrontHistory(roomID string) ([]StageFrontLine, error)
	FrontBoard(roomID string) ([]StageFrontBoardItem, error)
	FrontPrivate(roomID string) bool
	// AppendFrontReply records Cog's reply (kind "cog") to the turn whose
	// trigger line is trigger ("" for a machine turn).
	AppendFrontReply(ctx context.Context, roomID, text, trigger string) error
	// AppendFrontSys records a sys line (Python's "error: ..." after a failed turn).
	AppendFrontSys(ctx context.Context, roomID, text string) error
}

// StageFrontPeople resolves person ids (people.py). Lookup returns the
// display name and whether the id is registered (or the owner).
type StageFrontPeople interface {
	Lookup(id string) (name string, ok bool)
}

// StageFrontPeopleMap is a fixed StageFrontPeople.
type StageFrontPeopleMap map[string]string

// stageFrontOwnerPeople is who a turner knows when it is given no people.
var stageFrontOwnerPeople = StageFrontPeopleMap{"chaz": "Chaz"}

// Lookup implements StageFrontPeople.
func (m StageFrontPeopleMap) Lookup(id string) (string, bool) {
	n, ok := m[id]
	return n, ok
}

// stageFrontSession is the part of *HermesACPSession a front turn uses.
type stageFrontSession interface {
	ID() string
	Events() *EventRing
	Prompt(content json.RawMessage) (string, error)
}

type stageFrontSessions interface {
	Create(ctx context.Context, opts HermesACPOpts) (stageFrontSession, error)
}

type hermesFrontSessions struct{ d *HermesACPDriver }

func (h hermesFrontSessions) Create(ctx context.Context, opts HermesACPOpts) (stageFrontSession, error) {
	s, err := h.d.Create(ctx, opts)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// StageFrontTurnerConfig configures a KernelStageFrontTurner.
type StageFrontTurnerConfig struct {
	Driver    *HermesACPDriver
	Rooms     StageFrontRoomSource
	State     StageFrontStateStore
	People    StageFrontPeople // nil: the owner only (chaz -> Chaz)
	Here      string           // DEV_NOTE {here}: the Stage code checkout
	Workspace string           // DEV_NOTE {workspace}; also the session cwd
	Profile   string           // Hermes profile of the front session ("" = default)
	// OnReply, when set, is called once per finished reply that was recorded,
	// with the source of the turn it answered (the MCP Events wake). It must
	// not block.
	OnReply func(roomID, reply, source string)

	sessions stageFrontSessions // test seam; defaults to Driver
}

// KernelStageFrontTurner implements StageFrontTurner on managed sessions.
type KernelStageFrontTurner struct {
	cfg    StageFrontTurnerConfig
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	rooms  map[string]*stageFrontRoomQ
	closed bool
	// fronts is each room's front session id, as this turner opened (or
	// loaded) it in ensure, under mu: the kernel's own record of which
	// managed session speaks for which room. list_pending reads it
	// (FrontSession) to place a session's held permission requests in a room;
	// a session body's room or owner label is never read for that.
	fronts map[string]string
}

type stageFrontRoomQ struct {
	queue   []StageTurnItem
	running bool
	// current is the message whose turn the loop is running, "" between turns
	// (and for a turn queued with no message).
	current string
	busy    bool
	// busySince is when busy last went on (Python's _fl["t0"]).
	busySince time.Time
	// live is the room's open front session (Python's self.acp while its
	// process runs). Only the room's own loop goroutine touches it.
	live stageFrontSession
	// unproven: live was loaded and has not accepted a turn since. An agent
	// may answer the load of a session it no longer has with a null result,
	// which reads as a success, and then refuse every prompt to it.
	unproven bool
}

var _ StageFrontTurner = (*KernelStageFrontTurner)(nil)

// NewKernelStageFrontTurner builds a turner. Its one production caller is
// Server.stageFrontTurnerFor.
func NewKernelStageFrontTurner(cfg StageFrontTurnerConfig) (*KernelStageFrontTurner, error) {
	if cfg.sessions == nil {
		if cfg.Driver == nil {
			return nil, errors.New("stage front turner: no driver")
		}
		cfg.sessions = hermesFrontSessions{cfg.Driver}
	}
	if cfg.Rooms == nil || cfg.State == nil {
		return nil, errors.New("stage front turner: rooms and state are required")
	}
	if cfg.People == nil {
		cfg.People = stageFrontOwnerPeople
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &KernelStageFrontTurner{cfg: cfg, ctx: ctx, cancel: cancel, rooms: make(map[string]*stageFrontRoomQ)}, nil
}

// Close stops accepting turns, cancels the running ones' waits and returns
// once every room loop has exited.
func (t *KernelStageFrontTurner) Close() {
	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	t.cancel()
	t.wg.Wait()
}

// QueueFrontTurn queues a turn and returns at once. Per room the queue is
// FIFO with human lines moved ahead of machine reports, stable within each
// kind (_fl_prioritize, run on every arrival).
func (t *KernelStageFrontTurner) QueueFrontTurn(_ context.Context, item StageTurnItem) error {
	if item.RoomID == "" {
		return errors.New("stage front turner: no room")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return errors.New("stage front turner: closed")
	}
	q := t.rooms[item.RoomID]
	if q == nil {
		q = &stageFrontRoomQ{}
		t.rooms[item.RoomID] = q
	}
	q.queue = append(q.queue, item)
	sort.SliceStable(q.queue, func(i, j int) bool {
		return stageFrontIsHuman(q.queue[i]) && !stageFrontIsHuman(q.queue[j])
	})
	if !q.running {
		q.running = true
		t.wg.Add(1)
		go t.loop(item.RoomID, q)
	}
	return nil
}

// FrontBusy is Python's front_busy for the room.
func (t *KernelStageFrontTurner) FrontBusy(roomID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	q := t.rooms[roomID]
	return q != nil && q.busy
}

// FrontTurnPending reports whether the turn queued for messageID is still
// waiting or running. It goes false only once runTurn has returned, so the
// turn's reply (or its error line) is already in the room by then.
func (t *KernelStageFrontTurner) FrontTurnPending(roomID, messageID string) bool {
	if messageID == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	q := t.rooms[roomID]
	if q == nil {
		return false
	}
	if q.current == messageID {
		return true
	}
	for _, item := range q.queue {
		if item.MessageID == messageID {
			return true
		}
	}
	return false
}

// FrontTurnAge is how long the room's front turn has been running (Python's
// front_turn_age_s); ok is false while the front is idle.
func (t *KernelStageFrontTurner) FrontTurnAge(roomID string) (time.Duration, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	q := t.rooms[roomID]
	if q == nil || !q.busy {
		return 0, false
	}
	return time.Since(q.busySince), true
}

func (t *KernelStageFrontTurner) setBusy(q *stageFrontRoomQ, on bool) {
	t.mu.Lock()
	if on && !q.busy {
		q.busySince = time.Now()
	}
	q.busy = on
	t.mu.Unlock()
}

func (t *KernelStageFrontTurner) loop(roomID string, q *stageFrontRoomQ) {
	defer t.wg.Done()
	for {
		t.mu.Lock()
		if len(q.queue) == 0 || t.ctx.Err() != nil {
			q.running = false
			t.mu.Unlock()
			return
		}
		item := q.queue[0]
		q.queue = q.queue[1:]
		q.current = item.MessageID
		t.mu.Unlock()
		t.runTurn(roomID, q, item)
		t.mu.Lock()
		q.current = ""
		t.mu.Unlock()
	}
}

// stageFrontTurnResult is what one prompt produced.
type stageFrontTurnResult struct {
	accepted bool
	text     string
	early    string // the stop reason of a turn that ended before the agent was finished; "" = it finished
}

// runTurn is one pass of Room.run's loop body.
func (t *KernelStageFrontTurner) runTurn(roomID string, q *stageFrontRoomQ, item StageTurnItem) {
	ctx := t.ctx
	st, err := t.cfg.State.LoadFrontState(roomID)
	if err != nil {
		slog.Warn("stage front turner: load state", "room", roomID, "err", err)
		_ = t.cfg.Rooms.AppendFrontSys(ctx, roomID, "error: "+err.Error())
		return
	}
	var trigger string
	var bp stageFrontPromptOut
	accepted := false
	save := func() {
		if serr := t.cfg.State.SaveFrontState(roomID, st); serr != nil {
			slog.Warn("stage front turner: save state", "room", roomID, "err", serr)
		}
	}
	defer func() {
		// finally: advance the context mark to the trigger, even on error,
		// when the trigger is in the history and the session saw it. A turn it
		// never accepted keeps the old mark: those lines are still unseen.
		// An accepted reset has no trigger, and moves the mark to its own line:
		// what was said before it is what it asked the session to forget.
		seen := trigger
		if bp.Reset {
			seen = item.MessageID
		}
		if seen != "" && accepted {
			if hist, herr := t.cfg.Rooms.FrontHistory(roomID); herr == nil && stageFrontLineIndex(hist, seen) >= 0 {
				st.CtxLastMID = seen
			}
		}
		save()
	}()
	fail := func(err error) {
		t.setBusy(q, false)
		// except: settle on what the session accepted (#284), then say so.
		stageFrontSettle(&st, accepted, bp.Slash, bp.Reset)
		slog.Warn("stage front turner: turn failed", "room", roomID, "err", err, "accepted", accepted)
		if aerr := t.cfg.Rooms.AppendFrontSys(ctx, roomID, "error: "+stageFrontTrunc(err.Error(), 200)); aerr != nil {
			slog.Warn("stage front turner: append sys", "room", roomID, "err", aerr)
		}
	}

	var hist []StageFrontLine
	var seeding bool
	var res stageFrontTurnResult
	var turnErr error
	for {
		opened := st
		sess, err := t.ensure(ctx, roomID, q, &st)
		if err != nil {
			fail(err)
			return
		}
		if st != opened {
			save() // a kernel that dies mid-turn still knows which session it opened
		}
		if hist, err = t.cfg.Rooms.FrontHistory(roomID); err != nil {
			fail(err)
			return
		}
		board, err := t.cfg.Rooms.FrontBoard(roomID)
		if err != nil {
			fail(err)
			return
		}
		in := stageFrontPromptIn{
			RoomID: roomID, Item: item, History: hist, Board: board, Private: t.cfg.Rooms.FrontPrivate(roomID),
			Here: t.cfg.Here, Workspace: t.cfg.Workspace, People: t.cfg.People,
		}
		seeding = st.Unseeded && !stageFrontIsSlash(item.Text)
		if seeding {
			st.RotationSeed = stageFrontSeed(in, st.CtxLastMID)
		}
		bp = stageFrontPrompt(in, &st)
		trigger = bp.Trigger
		blocks, _ := json.Marshal([]map[string]any{{"type": "text", "text": bp.Text}})

		t.setBusy(q, true) // front_turn_begin: just before the prompt goes out
		var approvals stageFrontApprovals
		say := func(line string) {
			if aerr := t.cfg.Rooms.AppendFrontSys(ctx, roomID, line); aerr != nil {
				slog.Warn("stage front turner: append sys", "room", roomID, "err", aerr)
			}
		}
		res, turnErr = stageFrontPromptAndWait(ctx, sess, blocks, func(ev ManagedSessionEvent) {
			if line := approvals.observe(ev); line != "" {
				say(line)
			}
		})
		if ctx.Err() == nil { // else the wait ended, not the turn
			for _, line := range approvals.turnEnded() {
				say(line)
			}
		}
		// A turn that ended cleanly was seen, even one with nothing to show for
		// it. One cut short before any update of its own was not.
		accepted = res.accepted || turnErr == nil && res.early == ""
		if accepted {
			q.unproven = false
		}
		if q.unproven && ctx.Err() == nil && (bp.Reset || turnErr == nil && res.early == "refusal") {
			// The loaded session is one the agent no longer has. Kept, it would
			// refuse every turn from now on, so the turn goes to a new session.
			// An error alone does not say that (it may be a rate limit), so a
			// session that only errors is kept until a reset asks for a new start.
			slog.Warn("stage front turner: the loaded session took no turn, starting fresh", "room", roomID, "session", st.ACPSession, "err", turnErr)
			q.live, st.ACPSession = nil, ""
			continue
		}
		break
	}
	t.setBusy(q, false) // front_turn_end: when it returns or raises
	if accepted && seeding && trigger == "" && stageFrontLineIndex(hist, st.CtxLastMID) < 0 && len(hist) > 0 {
		// A machine turn has no line of its own to mark. With no mark either,
		// the seed took the session up to the newest line: count on from there.
		st.CtxLastMID = hist[len(hist)-1].ID
	}
	if errors.Is(turnErr, errStageFrontSessionEnded) || errors.Is(turnErr, ErrManagedSessionNotFound) || errors.Is(turnErr, ErrSessionNotLive) {
		// The process is gone, or the session was reaped/detached under us:
		// the next turn re-ensures instead of reusing a dead session forever.
		q.live = nil
	}
	if turnErr != nil {
		fail(turnErr)
		return
	}
	stageFrontSettle(&st, accepted, bp.Slash, bp.Reset)
	reply := stageFrontPyStrip(stageFrontMediaSub(res.text))
	if reply != "" {
		if err := t.cfg.Rooms.AppendFrontReply(ctx, roomID, reply, trigger); err != nil {
			slog.Warn("stage front turner: append reply", "room", roomID, "err", err)
			_ = t.cfg.Rooms.AppendFrontSys(ctx, roomID, "error: "+stageFrontTrunc(err.Error(), 200))
		} else if t.cfg.OnReply != nil {
			t.cfg.OnReply(roomID, reply, item.Source)
		}
	}
	// Every turn leaves its outcome in the room: the reply, or a line saying
	// why there is none or why it stops short. Python left a cut-off or
	// wordless turn silent, which read as a finished answer.
	short := ""
	switch {
	case res.early != "":
		short = "turn ended early: " + res.early
	case reply == "":
		short = "turn ended with no reply"
	}
	if short != "" {
		slog.Warn("stage front turner: "+short, "room", roomID, "trigger", trigger, "reply_chars", len(reply))
		if err := t.cfg.Rooms.AppendFrontSys(ctx, roomID, "error: "+short); err != nil {
			slog.Warn("stage front turner: append sys", "room", roomID, "err", err)
		}
	}
}

// ensure is Room.ensure's session half: a live session is reused untouched
// (Python returns early while the process runs, so primed is NOT forced on
// it); otherwise load the room's front session, or start a fresh one when
// there is none or the load fails. A load that times out is tried once more:
// the kernel may just be back up and busy, and giving up on it costs the room
// its conversation (stage-python learned this from two lost rooms).
//
// Python marks a loaded session primed whatever the room says, because it
// never saved primed. Here it is saved with the session it belongs to, so it
// is kept: a session that was opened but never accepted a turn, or was reset,
// still needs its notes after a restart.
func (t *KernelStageFrontTurner) ensure(ctx context.Context, roomID string, q *stageFrontRoomQ, st *StageFrontTurnState) (stageFrontSession, error) {
	if q.live != nil && q.live.ID() == st.ACPSession && stageFrontSessionLive(q.live) {
		return q.live, nil
	}
	q.live = nil
	opts := HermesACPOpts{Profile: t.cfg.Profile, Cwd: t.cfg.Workspace, Owner: "stage:room:" + roomID}
	if validRoomID(roomID) {
		opts.Room = roomID
	}
	if st.ACPSession != "" {
		lo := opts
		lo.Load = st.ACPSession
		s, err := t.cfg.sessions.Create(ctx, lo)
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			slog.Warn("stage front turner: load timed out, trying once more", "room", roomID, "session", st.ACPSession, "err", err)
			s, err = t.cfg.sessions.Create(ctx, lo)
		}
		if err == nil {
			st.ACPSession = s.ID()
			q.live, q.unproven = s, true
			t.noteFront(roomID, s.ID())
			return s, nil
		}
		slog.Warn("stage front turner: load failed, starting fresh", "room", roomID, "session", st.ACPSession, "err", err)
	}
	s, err := t.cfg.sessions.Create(ctx, opts)
	if err != nil {
		return nil, err
	}
	// A new session has heard nothing: every note, and the room so far.
	st.ACPSession, st.Primed, st.Caps, st.Unseeded = s.ID(), false, 0, true
	st.BubbleUsed, st.BubbleNoteTurns, st.SeatsTold, st.ApprovalsTold = false, 0, "", false
	q.live, q.unproven = s, false
	t.noteFront(roomID, s.ID())
	return s, nil
}

// noteFront records roomID's front session (ensure, on the room's loop).
func (t *KernelStageFrontTurner) noteFront(roomID, sessionID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.fronts == nil {
		t.fronts = map[string]string{}
	}
	t.fronts[roomID] = sessionID
}

// FrontSession is the id of the managed session this turner last opened as
// roomID's front (the kernel room id), or false when it opened none. A read:
// it neither opens nor touches a session.
func (t *KernelStageFrontTurner) FrontSession(roomID string) (string, bool) {
	if t == nil {
		return "", false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	id, ok := t.fronts[roomID]
	return id, ok && id != ""
}

// errStageFrontSessionEnded: the session's event ring closed with no turn_end.
var errStageFrontSessionEnded = errors.New("session ended without a turn_end")

// stageFrontSessionLive reports whether a held session can still take a
// prompt. A *HermesACPSession that was reaped (idle timeout), detached or
// crashed answers its live() check with an error; reusing it would fail every
// later turn in the room. A session without the check (a test fake) is live.
func stageFrontSessionLive(s stageFrontSession) bool {
	if l, ok := s.(interface{ live() error }); ok {
		return l.live() == nil
	}
	return true
}

// The production session must carry the live check, or reap detection above
// silently turns off.
var _ interface{ live() error } = (*HermesACPSession)(nil)

// stageFrontSettle is Room._settle_turn.
func stageFrontSettle(st *StageFrontTurnState, accepted, slash, reset bool) {
	switch {
	case accepted && reset:
		st.Primed, st.Caps, st.Unseeded = false, 0, false // a reset asks for a clean slate
		st.SeatsTold, st.ApprovalsTold = "", false
	case accepted && slash:
	case accepted:
		st.Primed, st.Caps, st.Unseeded = true, stageFrontCaps, false
		st.SeatsTold, st.ApprovalsTold = stageFrontCogSeatNames, true
	}
}

// stageFrontPromptAndWait sends the prompt and waits for its turn_end. It
// reports accepted once any session/update of the turn's own arrived. A turn_end
// carrying an error, a refused Prompt, a session that ended without a
// turn_end, or ctx done is an error. see gets each of the turn's events once,
// in order.
func stageFrontPromptAndWait(ctx context.Context, sess stageFrontSession, blocks json.RawMessage, see func(ManagedSessionEvent)) (stageFrontTurnResult, error) {
	ring := sess.Events()
	baseline := ring.LastSeq()
	sub := ring.Subscribe(baseline, stageFrontEventBuffer)
	defer func() { ring.Unsubscribe(sub) }()
	turnID, err := sess.Prompt(blocks)
	if err != nil {
		return stageFrontTurnResult{}, fmt.Errorf("prompt: %w", err)
	}
	var res stageFrontTurnResult
	var text strings.Builder
	seq := baseline
	observe := func(ev ManagedSessionEvent) (runTurnEnd, bool) {
		if ev.Seq <= seq {
			return runTurnEnd{}, false
		}
		seq = ev.Seq
		see(ev)
		if ev.Kind == MSEventSessionUpdate {
			res.accepted = res.accepted || stageFrontIsTurnUpdate(ev.Data)
			text.WriteString(agentMessageText(ev.Data))
		}
		if isRunTurnEnd(ev, turnID) {
			return parseTurnEnd(ev), true
		}
		return runTurnEnd{}, false
	}
	done := func(end runTurnEnd) (stageFrontTurnResult, error) {
		res.text = text.String()
		if end.Error != "" {
			return res, errors.New(end.Error)
		}
		if end.StopReason != "" && end.StopReason != "end_turn" {
			res.early = end.StopReason // cancelled, max_tokens, max_turn_requests, refusal
		}
		return res, nil
	}
	for {
		for _, ev := range sub.Replay {
			if end, ok := observe(ev); ok {
				return done(end)
			}
		}
		got := 0
		for open := true; open; {
			select {
			case ev, ok := <-sub.Live:
				if !ok {
					open = false
					continue
				}
				got++
				if end, ok := observe(ev); ok {
					return done(end)
				}
			case <-ctx.Done():
				res.text = text.String()
				return res, ctx.Err()
			}
		}
		// The subscription ended: a dropped subscriber or a closed ring.
		// Re-read what the ring kept, then re-attach; a ring that closes
		// again with nothing new is a session that ended without a turn_end.
		evs, _ := ring.Since(baseline)
		before := seq
		for _, ev := range evs {
			if end, ok := observe(ev); ok {
				return done(end)
			}
		}
		if got == 0 && seq == before {
			res.text = text.String()
			return res, errStageFrontSessionEnded
		}
		ring.Unsubscribe(sub)
		sub = ring.Subscribe(seq, stageFrontEventBuffer)
	}
}

// stageFrontIsTurnUpdate is false for the updates an agent sends about the
// session itself. Some arrive just after a session opens, so one of them can
// land after the prompt went out and says nothing about it.
func stageFrontIsTurnUpdate(data json.RawMessage) bool {
	var u struct {
		Kind string `json:"sessionUpdate"`
	}
	if json.Unmarshal(data, &u) != nil {
		return true
	}
	switch u.Kind {
	case "available_commands_update", "current_mode_update", "config_option_update", "session_info_update", "usage_update":
		return false
	}
	return true
}

// ---------------------------------------------------------------- prompt

type stageFrontPromptIn struct {
	RoomID    string
	Item      StageTurnItem
	History   []StageFrontLine
	Board     []StageFrontBoardItem
	Private   bool
	Here      string
	Workspace string
	People    StageFrontPeople
}

type stageFrontPromptOut struct {
	Text    string
	Slash   bool
	Reset   bool
	Trigger string // _turn_trigger_mid; "" = None
}

// stageFrontPrompt is Room.prompt_blocks (one text block). It mutates st as
// Python mutates the room: bubble_note_turns, the rotation seed.
func stageFrontPrompt(in stageFrontPromptIn, st *StageFrontTurnState) stageFrontPromptOut {
	item := in.Item
	text := item.Text
	out := stageFrontPromptOut{}
	out.Slash = stageFrontIsSlash(text)
	if out.Slash {
		out.Reset = stageFrontIsReset(text)
		out.Text = stageFrontPyStrip(text)
		return out
	}
	if item.Note != "" {
		text = text + "\n" + item.Note
	}
	if label, ok := stageFrontFromLabel(in.People, item); ok {
		text = "[from " + label + "] " + stageFrontDefang(text)
	}
	out.Trigger = item.MessageID
	if out.Trigger != "" {
		text = stageFrontCatchup(in, st.CtxLastMID) + text
	}
	pre := ""
	if !st.Primed {
		pre += stageFrontPreamble + stageFrontBoardBlock(in.Board)
	}
	pre += st.RotationSeed
	st.RotationSeed = ""
	if st.SeatsTold != stageFrontCogSeatNames {
		pre += stageFrontSeatNote
	}
	if !st.ApprovalsTold {
		pre += stageFrontApprovalNote
	}
	if !st.Primed && in.Private {
		pre = strings.ReplaceAll(pre, stageFrontMirrorLine, stageFrontPrivateLine)
	}
	fill := strings.NewReplacer("{room}", in.RoomID, "{here}", in.Here, "{workspace}", in.Workspace)
	if st.Caps < 2 {
		pre += stageFrontCapsNote
	}
	if st.Caps < 3 {
		pre += fill.Replace(stageFrontDevNote)
	}
	if (st.Caps < 4 || !st.BubbleUsed) && st.BubbleNoteTurns < stageFrontBubbleNoteMax {
		pre += fill.Replace(stageFrontBubbleNote)
		st.BubbleNoteTurns++
	}
	if st.Caps < 5 {
		pre += fill.Replace(stageFrontWorkNote)
	}
	if st.Caps < 7 {
		pre += fill.Replace(stageFrontSpeakNote)
	}
	if st.Caps < 8 {
		pre += fill.Replace(stageFrontBoardNote)
	}
	if st.Caps < 9 {
		pre += fill.Replace(stageFrontArtNote)
	}
	out.Text = pre + text
	return out
}

// stageFrontSeatNote tells a session which speakers are Cog itself. The
// catch-up and the seed say it above the lines they carry, but a seat's own
// post can be what wakes the session, with neither. It goes out until a turn
// that carries it is accepted, and again when the list of seats changes.
var stageFrontSeatNote = "[identity] You are Cog. " + stageFrontCogSeatNames + " are seats of the one Cog, you: a line " +
	"labelled with one of them is YOUR OWN words from another seat, and you need nobody's say-so to know that. Every " +
	"other label is a DIFFERENT speaker, not you" + stageFrontCallsignNote + ".\n\n"

func stageFrontIsSlash(text string) bool {
	return strings.HasPrefix(stageFrontPyLStrip(text), "/")
}

func stageFrontIsReset(text string) bool {
	s := strings.ToLower(stageFrontPyStrip(text))
	return s == "/reset" || s == "/new"
}

// stageFrontLineIndex is where the line with this id is, or -1 ("" is no line).
func stageFrontLineIndex(hist []StageFrontLine, id string) int {
	if id == "" {
		return -1
	}
	return slices.IndexFunc(hist, func(h StageFrontLine) bool { return h.ID == id })
}

// stageFrontFromLabel names who a turn is from; ok is false for the owner's
// own words, which carry no label.
func stageFrontFromLabel(people StageFrontPeople, item StageTurnItem) (label string, ok bool) {
	if label, ok := stageFrontShareLinkLabel(item.Origin); ok {
		return label, true
	}
	if label, ok := stageFrontGuestAgent(item.Origin); ok {
		return label, true
	}
	if item.Who != "" {
		return stageFrontPersonName(people, item.Who), true
	}
	sl := stageFrontTurnByLabel(item)
	return stageFrontWithCallsign(sl, item.Callsign), sl != "" && sl != "Cog"
}

// stageFrontWithCallsign adds a line's callsign to its seat's label. The seat
// stays in front: the callsign is only a name the node's list gives, and what
// Cog is told of its own words goes by the seat.
func stageFrontWithCallsign(label, callsign string) string {
	if label == "" || callsign == "" {
		return label
	}
	return label + ", callsign " + callsign
}

// stageFrontCallsignNote explains callsigns in the catch-up's heading, when a
// line there has one.
const stageFrontCallsignNote = ". The one exception is a Cog seat with a callsign after it: the callsign names the " +
	"interface on that seat the line was written from, and a person may have written it, so do not take it for your own"

// stageFrontCatchup is Room._unseen_catchup, with callsigns and approval
// outcomes (stage_front_approvals.go) added.
func stageFrontCatchup(in stageFrontPromptIn, mark string) string {
	idx := stageFrontLineIndex(in.History, mark)
	if idx < 0 {
		return ""
	}
	trig := in.Item.MessageID
	callsigns := ""
	var lines []string
	for _, h := range in.History[idx+1:] {
		if trig != "" && h.ID == trig {
			continue
		}
		if h.Kind != "me" && !stageFrontIsApprovalLine(h) {
			continue
		}
		txt := stageFrontDefang(h.Text)
		if txt == "" {
			continue
		}
		if h.Callsign != "" {
			callsigns = stageFrontCallsignNote
		}
		lines = append(lines, "- ["+stageFrontWithCallsign(stageFrontSpeakerLabel(in.People, h), h.Callsign)+"] "+stageFrontTrunc(txt, stageFrontCatchupLine))
	}
	if len(lines) == 0 {
		return ""
	}
	kept := stageFrontNewestWithin(lines, stageFrontCatchupBudget)
	body := ""
	if omitted := len(lines) - len(kept); omitted > 0 {
		body = fmt.Sprintf("- […%d earlier line(s) omitted]\n", omitted)
	}
	body += strings.Join(kept, "\n")
	return "[Said in this room since your last turn — context, already recorded here, not necessarily " +
		"addressed to you. Each line is prefixed with its speaker. ONLY lines labelled with a Cog seat " +
		"(Cog, " + stageFrontCogSeatNames + ") are YOUR OWN earlier words from another seat; EVERY other " +
		"label (a person, a collaborator, a guest agent like Rook) is a DIFFERENT speaker, not you" + callsigns + ":]\n" +
		body + "\n\n"
}

// stageFrontNewestWithin is the newest run of lines that fits budget runes (at
// least one line), oldest first.
func stageFrontNewestWithin(lines []string, budget int) []string {
	used := 0
	for i := len(lines) - 1; i >= 0; i-- {
		used += len([]rune(lines[i])) + 1
		if used > budget && i < len(lines)-1 {
			return lines[i+1:]
		}
	}
	return lines
}

// stageFrontSeed tells a fresh session what was said in the room before it
// opened: the last lines people and Cog wrote, up to the turn's own line. It is
// rotation.py's seed with the catch-up's labels, limits and defanging, for the
// times the kernel has to open a new session on a room that already has a
// conversation (its session would not load, or no saved state names one).
//
// People's lines after the mark are left out, since the catch-up carries exactly
// those, and nothing from before the room's last /reset or /new comes back.
func stageFrontSeed(in stageFrontPromptIn, mark string) string {
	hist := in.History
	markAt := stageFrontLineIndex(hist, mark)
	if i := stageFrontLineIndex(hist, in.Item.MessageID); i >= 0 {
		hist = hist[:i]
	}
	var lines []string
	callsigns := ""
	for i, h := range hist {
		if h.Kind != "me" && h.Kind != "cog" {
			continue
		}
		if h.Kind == "me" && stageFrontIsReset(h.Text) {
			lines, callsigns = nil, ""
			continue
		}
		if h.Kind == "me" && markAt >= 0 && i > markAt {
			continue
		}
		txt := stageFrontDefang(h.Text)
		if txt == "" {
			continue
		}
		label := "you"
		if h.Kind == "me" {
			label = stageFrontWithCallsign(stageFrontSpeakerLabel(in.People, h), h.Callsign)
			if h.Callsign != "" {
				callsigns = stageFrontCallsignNote
			}
		}
		cut := stageFrontTrunc(txt, stageFrontCatchupLine)
		if cut != txt {
			cut += "…"
		}
		lines = append(lines, "- ["+label+"] "+cut)
	}
	if len(lines) == 0 {
		return ""
	}
	if len(lines) > stageFrontSeedLines {
		lines = lines[len(lines)-stageFrontSeedLines:]
	}
	return "[session restarted] The stage started you a fresh session for this room, so you have no memory of its " +
		"earlier conversation beyond the last lines of it below. They are already recorded here and are context, not " +
		"new requests. Each line is prefixed with its speaker. \"you\" is your own earlier reply here, and a line " +
		"labelled with a Cog seat (Cog, " + stageFrontCogSeatNames + ") is YOUR OWN words from another seat; EVERY other " +
		"label is a DIFFERENT speaker, not you" + callsigns + ":\n" +
		strings.Join(stageFrontNewestWithin(lines, stageFrontCatchupBudget), "\n") + "\n\n"
}

// stageFrontSpeakerLabel is Room._speaker_label.
func stageFrontSpeakerLabel(people StageFrontPeople, h StageFrontLine) string {
	if h.Kind == "cog" || h.Kind == "room" {
		return "Cog"
	}
	if h.Kind == "sys" {
		return "Stage"
	}
	if o := h.Origin; o != nil {
		if label, ok := stageFrontShareLinkLabel(o); ok {
			return label
		}
		if label, ok := stageFrontGuestAgent(o); ok {
			return label
		}
		name := stageFrontFirst(stageFrontOStr(o, "person"), stageFrontOStr(o, "login"), stageFrontSeats[stageFrontOStr(o, "actor")],
			stageFrontOStr(o, "label"), stageFrontSeats[h.By])
		if name == "" && h.By != "" {
			name = stageFrontPersonName(people, h.By)
		}
		if name != "" {
			return name
		}
	}
	who := stageFrontFirst(h.Who, h.By)
	if who != "" {
		if n, ok := people.Lookup(who); ok {
			return n
		}
	}
	return stageFrontUnknownAuthor
}

// stageFrontShareLinkLabel labels a line a share key wrote (origin.kind
// "share-link", stageKeyAttribution) as a share link's, with its actor and
// its link id: never as the owner, a Cog seat or a person, whatever
// the people map says of the actor.
func stageFrontShareLinkLabel(o map[string]any) (string, bool) {
	if o == nil || o["kind"] != stageKeyOriginKind {
		return "", false
	}
	label := "share link"
	if a := stageFrontTrunc(stageFrontPyStrip(stageFrontOStr(o, "label")), 40); a != "" {
		label += " " + a
	}
	if id := stageFrontTrunc(stageFrontPyStrip(stageFrontOStr(o, "link")), 40); id != "" {
		label += " (" + id + ")"
	}
	return label, true
}

// stageFrontTurnByLabel is rooms._turn_by_label for an item with an origin.
func stageFrontTurnByLabel(item StageTurnItem) string {
	o := item.Origin
	if o == nil {
		return ""
	}
	if label, ok := stageFrontShareLinkLabel(o); ok {
		return label
	}
	return stageFrontFirst(stageFrontOStr(o, "person"), stageFrontOStr(o, "login"), stageFrontSeats[stageFrontOStr(o, "actor")],
		stageFrontOriginLabel(o))
}

// stageFrontOriginLabel is frontloop.origin_label.
func stageFrontOriginLabel(o map[string]any) string {
	if l := stageFrontPyStrip(stageFrontOStr(o, "label")); l != "" {
		return stageFrontTrunc(l, 60)
	}
	if cid := stageFrontOStr(o, "client_id"); strings.HasPrefix(cid, "https://") {
		host := cid[len("https://"):]
		if i := strings.IndexByte(host, '/'); i >= 0 {
			host = host[:i]
		}
		if host = stageFrontTrunc(host, 60); host != "" {
			return host
		}
	}
	return "connector"
}

// stageFrontGuestAgent: a guest connector naming a distinct agent (Rook
// under vroku) is labelled as the agent.
func stageFrontGuestAgent(o map[string]any) (string, bool) {
	if o == nil || o["kind"] != "guest-connector" {
		return "", false
	}
	actor, ok := o["actor"].(string)
	if !ok {
		return "", false
	}
	if p, ok := o["principal"].(string); ok && p == actor {
		return "", false
	}
	label, ok := o["label"].(string)
	return label, ok
}

func stageFrontPersonName(people StageFrontPeople, id string) string {
	if n, ok := people.Lookup(id); ok {
		return n
	}
	return id // people.name echoes an unknown id
}

func stageFrontOStr(o map[string]any, k string) string {
	s, _ := o[k].(string)
	return s
}

func stageFrontFirst(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// stageFrontIsHuman is frontloop.is_human.
func stageFrontIsHuman(item StageTurnItem) bool {
	src := item.Source
	if src == "" {
		src = "pad"
	}
	return !stageFrontMachineSources[src]
}

// stageFrontBoardBlock is BoardMixin.board_block.
func stageFrontBoardBlock(items []StageFrontBoardItem) string {
	var open []StageFrontBoardItem
	for _, it := range items {
		if it.State != "done" && it.State != "answered" {
			open = append(open, it)
		}
	}
	if len(open) == 0 {
		return ""
	}
	return "[room board] This room's shared board (what's in play; you and Chaz both write on it with the " +
		"board tool):\n" + stageFrontBoardText(open, stageFrontBoardLimit) + "\n\n"
}

var stageFrontBoardMarks = map[string]string{"queued": "·", "running": "▶", "done": "✓", "blocked": "⛔", "open": "?", "answered": "✓",
	"reported": "◉", "processed": "✓", "waiting": "⏸", "stalled": "⚠", "killed": "✗"}

// stageFrontBoardText is board.board_text(markdown=False).
func stageFrontBoardText(items []StageFrontBoardItem, limit int) string {
	var out []string
	for _, sec := range [][2]string{{"tasks", "Tasks"}, {"questions", "Open questions"}, {"decisions", "Decisions"}, {"pinned", "Pinned"}} {
		var rows []StageFrontBoardItem
		for _, it := range items {
			s := it.Section
			if s == "" {
				s = "tasks"
			}
			if s == sec[0] {
				rows = append(rows, it)
			}
		}
		switch sec[0] {
		case "tasks":
			var live, done []StageFrontBoardItem
			for _, it := range rows {
				if it.State == "done" {
					done = append(done, it)
				} else {
					live = append(live, it)
				}
			}
			if len(done) > 5 {
				done = done[len(done)-5:]
			}
			rows = append(live, done...)
		case "questions":
			var keep []StageFrontBoardItem
			for _, it := range rows {
				if it.State != "answered" {
					keep = append(keep, it)
				}
			}
			rows = keep
		}
		if len(rows) == 0 {
			continue
		}
		out = append(out, sec[1])
		if len(rows) > 15 {
			rows = rows[len(rows)-15:]
		}
		for _, it := range rows {
			m, ok := stageFrontBoardMarks[it.State]
			if !ok {
				m = "–"
			}
			line := m + " " + it.Text
			if it.Author != "" && sec[0] == "decisions" {
				line += "  (" + it.Author + ")"
			}
			out = append(out, line)
		}
	}
	s := strings.Join(out, "\n")
	if s == "" {
		s = "(empty)"
	}
	if r := []rune(s); len(r) > limit {
		return string(r[:limit-1]) + "…"
	}
	return s
}

// ---------------------------------------------------------------- python string helpers

// stageFrontPyIsSpace is str.isspace for one rune: Go's White_Space plus the
// four ASCII separators Python also counts (\x1c-\x1f).
func stageFrontPyIsSpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

func stageFrontPyStrip(s string) string  { return strings.TrimFunc(s, stageFrontPyIsSpace) }
func stageFrontPyLStrip(s string) string { return strings.TrimLeftFunc(s, stageFrontPyIsSpace) }

func stageFrontTrunc(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// stageFrontDefang is rooms._defang_replay_text.
func stageFrontDefang(raw string) string {
	txt := strings.Join(strings.FieldsFunc(raw, stageFrontPyIsSpace), " ")
	prev := "\x00"
	for txt != prev {
		prev = txt
		txt = strings.TrimLeft(txt, "-* \t\u200b\ufeff")
		if strings.HasPrefix(txt, "[") {
			txt = "(" + txt[1:]
		} else if strings.HasPrefix(txt, "［") {
			txt = "(" + txt[len("［"):]
		}
	}
	return stageFrontPyStrip(txt)
}

// stageFrontMediaSub is common.MEDIA_RE.sub("", s):
//
//	MEDIA:(/[^\n`'"<>]+?\.[A-Za-z0-9]{1,5})(?=[\s`'"<>)\],.;:!?]|$)
//
// hand-matched because RE2 has no lookahead; the backtracking order (lazy
// path, greedy extension) is Python's.
func stageFrontMediaSub(s string) string {
	r := []rune(s)
	var b strings.Builder
	for i := 0; i < len(r); {
		if end := stageFrontMediaAt(r, i); end > 0 {
			i = end
			continue
		}
		b.WriteRune(r[i])
		i++
	}
	return b.String()
}

// stageFrontMediaAt returns the end of a MEDIA_RE match at i, or -1.
func stageFrontMediaAt(r []rune, i int) int {
	const lit = "MEDIA:/"
	if i+len(lit) > len(r) || string(r[i:i+len(lit)]) != lit {
		return -1
	}
	pathOK := func(c rune) bool { return c != '\n' && c != '`' && c != '\'' && c != '"' && c != '<' && c != '>' }
	alnum := func(c rune) bool {
		return c < 128 && (c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9')
	}
	look := func(j int) bool {
		if j == len(r) {
			return true
		}
		c := r[j]
		return stageFrontPyIsSpace(c) || strings.ContainsRune("`'\"<>)],.;:!?", c)
	}
	start := i + len(lit)
	// lazy part r[start:p], at least one rune, every rune pathOK; then '.' at p.
	for p := start + 1; p < len(r); p++ {
		if !pathOK(r[p-1]) {
			return -1
		}
		if r[p] != '.' {
			continue
		}
		n := 0
		for n < 5 && p+1+n < len(r) && alnum(r[p+1+n]) {
			n++
		}
		for ; n >= 1; n-- {
			if look(p + 1 + n) {
				return p + 1 + n
			}
		}
	}
	return -1
}
