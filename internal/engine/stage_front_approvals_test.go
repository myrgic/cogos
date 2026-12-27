package engine

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"github.com/myrgic/cogos/internal/approval"
)

// The lines come from the events the driver itself writes: an unanswered
// request, a cancelled one, and one the owner answered either way.
func TestStageFrontApprovals_FromTheDriversEvents(t *testing.T) {
	lines := func(s *HermesACPSession) (out []string) {
		evs, _ := s.Events().Since(0)
		var a stageFrontApprovals
		for _, ev := range evs {
			if line := a.observe(ev); line != "" {
				out = append(out, line)
			}
		}
		return out
	}
	answer := func(option string) func(*testing.T, *HermesACPSession, *approval.Broker, parkedPerm) {
		return func(t *testing.T, _ *HermesACPSession, b *approval.Broker, p parkedPerm) {
			if _, err := b.Answer(approval.Response{HoldID: approval.HoldID(p.HoldID), ContentHash: p.ContentHash,
				OptionID: acp.PermissionOptionId(option), Principal: approvalTestOwner, Source: approval.SourcePairedDevicePage}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		wait time.Duration
		do   func(*testing.T, *HermesACPSession, *approval.Broker, parkedPerm)
		want []string
	}{
		"nobody answers": {50 * time.Millisecond, nil, []string{stageFrontApprovalTimedOut}},
		"cancelled": {0, func(t *testing.T, s *HermesACPSession, _ *approval.Broker, p parkedPerm) {
			if err := s.ResolvePermission(p.RequestID, ""); err != nil {
				t.Fatal(err)
			}
		}, []string{stageFrontApprovalWithdrawn}},
		"turn cancelled": {0, func(t *testing.T, s *HermesACPSession, _ *approval.Broker, _ parkedPerm) {
			if err := s.Cancel(); err != nil {
				t.Fatal(err)
			}
		}, []string{stageFrontApprovalWithdrawn}},
		"allowed":  {0, answer("allow"), nil},
		"declined": {0, answer("deny"), []string{stageFrontApprovalDeclined}},
	} {
		t.Run(name, func(t *testing.T) {
			d, b := typedApprovalDriver(t, tc.wait)
			s, req, p := promptForPermission(t, d)
			if tc.do != nil {
				tc.do(t, s, b, p)
			}
			waitEvent(t, s, req.Seq, kind(MSEventPermissionResolved))
			if got := lines(s); !slices.Equal(got, tc.want) {
				t.Errorf("lines = %q, want %q", got, tc.want)
			}
		})
	}
}

// The room gets the line while the turn runs, before Cog's reply, and nothing
// of what was asked.
func TestStageFrontTurn_SaysARequestTimedOut(t *testing.T) {
	tr, rooms, _, _ := newTestFrontTurner(t, nil)
	tr.cfg.sessions.(*fakeFrontSessions).sess.onPrompt = func(s *fakeFrontSession, _ string) (string, error) {
		s.ring.Append(MSEventPermissionRequest, map[string]any{"request_id": "perm-1", "hold_id": "ap-0a1b2c",
			"params": map[string]any{"toolCall": map[string]any{"title": "Approve edit: secret-plan.txt"}}})
		s.ring.Append(MSEventPermissionResolved, map[string]any{"request_id": "perm-1", "outcome": "cancelled", "by": "timeout", "hold_id": "ap-0a1b2c"})
		go func() {
			deadline := time.Now().Add(5 * time.Second)
			for n := 0; n == 0 && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				rooms.mu.Lock()
				n = len(rooms.sys)
				rooms.mu.Unlock()
			}
			s.say("The write was denied.")
			s.end("", "")
		}()
		return "", nil
	}
	start := time.Now()
	if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{RoomID: "a1b2c3", MessageID: "m-1", Text: "x"}); err != nil {
		t.Fatal(err)
	}
	waitFrontIdle(t, tr, "a1b2c3")
	rooms.mu.Lock()
	defer rooms.mu.Unlock()
	if !slices.Equal(rooms.sys, []string{stageFrontApprovalTimedOut}) || len(rooms.replies) != 1 || time.Since(start) > 4*time.Second {
		t.Fatalf("sys %q, replies %q", rooms.sys, rooms.replies)
	}
	if s := rooms.sys[0]; strings.Contains(s, "ap-") || strings.Contains(s, "secret") {
		t.Errorf("the room is told what was asked: %q", s)
	}
}

// The agent's own time limit can be the shorter one: it gives up, tells the
// kernel nothing and ends its turn with the request open. The kernel's later
// timeout belongs to no turn, so the next one does not tell it again.
func TestStageFrontTurn_SaysARequestWasLeftOpen(t *testing.T) {
	tr, rooms, _, _ := newTestFrontTurner(t, nil)
	turn := 0
	tr.cfg.sessions.(*fakeFrontSessions).sess.onPrompt = func(s *fakeFrontSession, _ string) (string, error) {
		if turn++; turn == 1 {
			s.ring.Append(MSEventPermissionRequest, map[string]any{"request_id": "perm-1", "hold_id": "ap-0a1b2c"})
		} else {
			s.ring.Append(MSEventPermissionResolved, map[string]any{"request_id": "perm-1", "outcome": "cancelled", "by": "timeout"})
		}
		go func() {
			s.say("done")
			s.end("", "")
		}()
		return "", nil
	}
	for _, id := range []string{"m-1", "m-2"} {
		if err := tr.QueueFrontTurn(context.Background(), StageTurnItem{RoomID: "a1b2c3", MessageID: id, Text: "x"}); err != nil {
			t.Fatal(err)
		}
		waitFrontIdle(t, tr, "a1b2c3")
	}
	rooms.mu.Lock()
	defer rooms.mu.Unlock()
	if !slices.Equal(rooms.sys, []string{stageFrontApprovalTimedOut}) || len(rooms.replies) != 2 {
		t.Fatalf("sys %q, replies %q", rooms.sys, rooms.replies)
	}
}

// With no hold (approval.native is off) nobody can allow the request, so the
// room is not told to ask again.
func TestStageFrontApprovals_NoHold(t *testing.T) {
	var a stageFrontApprovals
	ring := NewEventRing("s", 16)
	req := ring.Append(MSEventPermissionRequest, map[string]any{"request_id": "perm-1"})
	a.observe(req)
	if got := a.observe(ring.Append(MSEventPermissionResolved, map[string]any{"request_id": "perm-1", "outcome": "cancelled", "by": "timeout"})); got != stageFrontApprovalUnholdable {
		t.Errorf("timed out: %q", got)
	}
	a.observe(req)
	if got := a.turnEnded(); !slices.Equal(got, []string{stageFrontApprovalUnholdable}) {
		t.Errorf("left open: %q", got)
	}
}

// Cog hears of it in its next turn's catch-up; other sys lines stay out. And
// stage_sync's kinds="final" keeps the line.
func TestStageFrontApprovalLine_ReachesCogAndFinal(t *testing.T) {
	in := stageFrontPromptIn{People: stageFrontTestPeople, Item: StageTurnItem{MessageID: "m-3"}, History: []StageFrontLine{
		{ID: "m-1", Kind: "me", Text: "write it"},
		{ID: "m-2a", Kind: "sys", Text: stageFrontApprovalTimedOut},
		{ID: "m-2b", Kind: "sys", Text: "error: something else"},
		{ID: "m-3", Kind: "me", Text: "well?"},
	}}
	got := stageFrontCatchup(in, "m-1")
	if !strings.Contains(got, "- [Stage] "+stageFrontApprovalTimedOut) || strings.Contains(got, "something else") {
		t.Errorf("catch-up = %q", got)
	}
	for _, line := range []string{stageFrontApprovalTimedOut, stageFrontApprovalDeclined, stageFrontApprovalWithdrawn, stageFrontApprovalUnholdable} {
		if !stageSysKeep.MatchString(line) || !stageFrontIsApprovalLine(StageFrontLine{Kind: "sys", Text: line}) {
			t.Errorf("%q is dropped", line)
		}
		if len([]rune(line)) > stageFrontCatchupLine {
			t.Errorf("%q is cut in the catch-up", line)
		}
	}
	if stageFrontIsApprovalLine(StageFrontLine{Kind: "me", Text: stageFrontApprovalDeclined}) {
		t.Error("a person's line passes for the Stage's")
	}
}
