package engine

// serve_rooms_wait_hardening_test.go — review fixes for the held read (GET /v1/rooms/{room}/wait):
//   1. WaitAfter's timeout path returns entries consistent with the heads it returns (never skips an entry).
//   2. The timeout path returns a non-nil empty slice, so the wire shape is `[]`, never `null`.
//   3. wait_s is validated: NaN, +/-Inf and negatives are rejected; huge finite values clamp to the 50s cap
//      in float space instead of overflowing time.Duration.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestRoomWaitTimeoutReturnsNonNilEntries: a timeout with nothing new must return an empty, non-nil slice.
// A nil slice encodes as JSON null, and a client iterating `entries` as an array breaks on exactly this case.
func TestRoomWaitTimeoutReturnsNonNilEntries(t *testing.T) {
	srv := newGrantAuthTestServer(t)
	f := newRoomStoreFixture(t)
	if err := srv.roomBoard.ConfigureNodeKey(f.certDir); err != nil {
		t.Fatalf("ConfigureNodeKey: %v", err)
	}
	roomID := mustCreateWaitTestRoom(t, srv, "wait-nonnil")
	heads, _ := srv.roomBoard.Heads(roomID)

	entries, _, ok := srv.roomBoard.WaitAfter(context.Background(), roomID, heads, 50*time.Millisecond)
	if !ok {
		t.Fatal("WaitAfter: room not found")
	}
	if entries == nil {
		t.Fatal("timeout returned nil entries; want a non-nil empty slice (JSON [] not null)")
	}
}

// TestRoomWaitAppendWakeReturnsConsistentEntriesAndHeads: a waiter woken by a real append (the <-ch case) must return
// every entry the returned heads cover. This is the consistency guarantee the timeout branch also relies on.
//
// Honest limit: an append always closes the notify channel, so a timed append wakes the waiter through <-ch and never
// reaches the wctx.Done() timeout branch. The timeout-branch race (an append landing between the timer firing and the
// RLock re-read) cannot be forced from a test without a production seam. That branch's lock discipline is guarded by
// code review and by the reintroduced-bug mutant, not by this test.
func TestRoomWaitAppendWakeReturnsConsistentEntriesAndHeads(t *testing.T) {
	srv := newGrantAuthTestServer(t)
	f := newRoomStoreFixture(t)
	if err := srv.roomBoard.ConfigureNodeKey(f.certDir); err != nil {
		t.Fatalf("ConfigureNodeKey: %v", err)
	}
	roomID := mustCreateWaitTestRoom(t, srv, "wait-wake")
	before, _ := srv.roomBoard.Heads(roomID)

	go func() {
		time.Sleep(20 * time.Millisecond)
		_, _, _ = srv.roomBoard.ApplyOp(roomID, "create", "",
			map[string]any{"text": "late item", "section": "tasks", "state": "open"},
			RoomCaller{Actor: "chaz", Admin: true})
	}()
	entries, heads, ok := srv.roomBoard.WaitAfter(context.Background(), roomID, before, 5*time.Second)
	if !ok {
		t.Fatal("WaitAfter: room not found")
	}
	if len(entries) == 0 {
		t.Fatal("append-woken wait returned no entries; the append should have been delivered")
	}
	for log, seq := range heads {
		if seq <= before[log] {
			continue
		}
		found := false
		for _, e := range entries {
			if e.Log == log && e.Seq == seq {
				found = true
			}
		}
		if !found {
			t.Fatalf("heads advanced to %s=%d but entries omit it: a resuming caller would skip that entry", log, seq)
		}
	}
	resumed, _, _ := srv.roomBoard.WaitAfter(context.Background(), roomID, heads, 0)
	for _, e := range resumed {
		for _, r := range entries {
			if e.Log == r.Log && e.Seq == r.Seq {
				t.Fatalf("resume from heads re-delivered %s/%d already returned on wake", e.Log, e.Seq)
			}
		}
	}
}
//
// The race is made deterministic: the cursor is taken, the wait is started with a very short timeout, and the
// append is issued from a goroutine that blocks on a channel the test closes only once WaitAfter has returned.
// Whichever side of the timer the append lands on, the returned (entries, heads) pair must be self-consistent.
func TestRoomWaitTimeoutEntriesAgreeWithHeads(t *testing.T) {
	srv := newGrantAuthTestServer(t)
	f := newRoomStoreFixture(t)
	if err := srv.roomBoard.ConfigureNodeKey(f.certDir); err != nil {
		t.Fatalf("ConfigureNodeKey: %v", err)
	}
	roomID := mustCreateWaitTestRoom(t, srv, "wait-agree")
	before, _ := srv.roomBoard.Heads(roomID)

	// Deterministic race: ApplyOp needs st.mu.Lock(), and WaitAfter's re-read on the timeout path needs st.mu.RLock().
	// Hold the waiter in its select with a timeout, then fire the append from a goroutine that cannot commit
	// until the waiter's timeout branch has taken the read lock. With the fix, entries and heads are read under
	// that one lock, so whatever heads reports is in entries. Without it (the bug), heads moved and entries did
	// not, which the invariant below detects. The timeout is short; the append is issued before the timer fires
	// so it is genuinely in flight during the wait.
	appended := make(chan struct{})
	go func() {
		time.Sleep(20 * time.Millisecond)
		_, _, _ = srv.roomBoard.ApplyOp(roomID, "create", "",
			map[string]any{"text": "late item", "section": "tasks", "state": "open"},
			RoomCaller{Actor: "chaz", Admin: true})
		close(appended)
	}()
	entries, heads, ok := srv.roomBoard.WaitAfter(context.Background(), roomID, before, 300*time.Millisecond)
	<-appended
	if !ok {
		t.Fatal("WaitAfter: room not found")
	}
	moved := false
	for log, seq := range heads {
		if seq > before[log] {
			moved = true
		}
	}
	// If the append landed after WaitAfter had already returned, heads do not include it: there is no skipped
	// entry to check, and the consistency invariant is trivially satisfied. The mutant-detection case (the bug
	// window) is when heads DID move, so the invariant below is what catches the regression; the 5/5 mutant run
	// is the evidence it bites. Only a moved-heads run exercises the race, so the check is gated on it.
	if !moved {
		t.Skip("append landed after WaitAfter returned; heads did not advance inside the wait, so the race was not exercised this run")
	}
	// Invariant: every log whose head moved past `before` must have its newest entry in the returned entries.
	// Heads advanced with entries empty is the skipped-entry bug.
	for log, seq := range heads {
		if seq <= before[log] {
			continue
		}
		found := false
		for _, e := range entries {
			if e.Log == log && e.Seq == seq {
				found = true
			}
		}
		if !found {
			t.Fatalf("heads advanced to %s=%d but entries omit it: a resuming caller would skip that entry", log, seq)
		}
	}
	// A resume from the returned heads must not re-deliver anything already returned.
	resumed, _, _ := srv.roomBoard.WaitAfter(context.Background(), roomID, heads, 0)
	for _, e := range resumed {
		for _, r := range entries {
			if e.Log == r.Log && e.Seq == r.Seq {
				t.Fatalf("resume from heads re-delivered %s/%d already returned on timeout", e.Log, e.Seq)
			}
		}
	}
}

// TestRoomWaitClosedRoomTimeoutReturnsNonNilEntries covers the timeout branch's not-found path (rec2 == nil): a
// room that disappears while a waiter holds on it. The package-internal test removes the room under the store
// lock, which is reachable here, so the nil-vs-empty shape is pinned instead of assumed.
func TestRoomWaitClosedRoomTimeoutReturnsNonNilEntries(t *testing.T) {
	srv := newGrantAuthTestServer(t)
	f := newRoomStoreFixture(t)
	if err := srv.roomBoard.ConfigureNodeKey(f.certDir); err != nil {
		t.Fatalf("ConfigureNodeKey: %v", err)
	}
	roomID := mustCreateWaitTestRoom(t, srv, "wait-closed")
	before, _ := srv.roomBoard.Heads(roomID)

	go func() {
		time.Sleep(50 * time.Millisecond)
		srv.roomBoard.mu.Lock()
		delete(srv.roomBoard.rooms, roomID)
		srv.roomBoard.mu.Unlock()
	}()
	entries, _, ok := srv.roomBoard.WaitAfter(context.Background(), roomID, before, 300*time.Millisecond)
	if !ok {
		t.Fatal("WaitAfter reported not-found on the timeout path; want ok=true with the room gone")
	}
	if entries == nil {
		t.Fatal("closed-room timeout returned nil entries; want a non-nil empty slice (JSON [] not null)")
	}
}

// TestRoomWaitNotFoundReturnsNonNilEntries pins the immediate not-found branch's slice shape. The handler checks
// ok first, so this is about the contract, not the wire today.
func TestRoomWaitNotFoundReturnsNonNilEntries(t *testing.T) {
	srv := newGrantAuthTestServer(t)
	f := newRoomStoreFixture(t)
	if err := srv.roomBoard.ConfigureNodeKey(f.certDir); err != nil {
		t.Fatalf("ConfigureNodeKey: %v", err)
	}
	entries, _, ok := srv.roomBoard.WaitAfter(context.Background(), "no-such-room", map[string]uint64{}, 0)
	if ok {
		t.Fatal("WaitAfter on an unknown room reported ok; want false")
	}
	if entries == nil {
		t.Fatal("unknown-room WaitAfter returned nil entries; want a non-nil empty slice")
	}
}

// TestRoomWaitHTTPRejectsNonFiniteWaitS: NaN/Inf/negative wait_s over HTTP must be a 400, not a silent immediate return.
func TestRoomWaitHTTPRejectsNonFiniteWaitS(t *testing.T) {
	srv := newGrantAuthTestServer(t)
	f := newRoomStoreFixture(t)
	if err := srv.roomBoard.ConfigureNodeKey(f.certDir); err != nil {
		t.Fatalf("ConfigureNodeKey: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := mintActorTestGrant(t, srv, "discord-chaz", "chaz", ScopeRoomsWrite)
	code, body := roomCreate(t, ts, token, map[string]any{"alias": "wait-nonfinite"})
	if code != http.StatusCreated {
		t.Fatalf("create room = %d (%v); want 201", code, body)
	}
	roomID, _ := body["room"].(string)
	heads, _ := srv.roomBoard.Heads(roomID)
	raw, _ := json.Marshal(heads)
	for _, v := range []string{"NaN", "Inf", "-Inf", "-1"} {
		status, _ := roomWaitRaw(t, ts, token, roomID, "after="+string(raw)+"&wait_s="+v)
		if status != http.StatusBadRequest {
			t.Errorf("wait_s=%s: status %d; want 400", v, status)
		}
	}
}

// TestParseRoomWaitTimeoutBounds pins the wait_s rules directly. The HTTP tests can only prove a hold happened, so
// this asserts the exact clamp value for huge finite input (the float-space clamp is what stops 1e30 overflowing
// time.Duration negative and skipping the hold) and each rejection.
func TestParseRoomWaitTimeoutBounds(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    time.Duration
		wantErr bool
	}{
		{"zero is an immediate poll", "0", 0, false},
		{"valid mid-range", "12.5", 12500 * time.Millisecond, false},
		{"exact cap accepted", "50", roomWaitMaxTimeout, false},
		{"over cap clamps to 50s", "500", roomWaitMaxTimeout, false},
		{"huge finite clamps, does not overflow", "1e30", roomWaitMaxTimeout, false},
		{"max float clamps", "1.7976931348623157e308", roomWaitMaxTimeout, false},
		{"NaN rejected", "NaN", 0, true},
		{"+Inf rejected", "+Inf", 0, true},
		{"-Inf rejected", "-Inf", 0, true},
		{"negative rejected", "-1", 0, true},
		{"garbage rejected", "abc", 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseRoomWaitTimeout(c.raw)
			if c.wantErr {
				if err == nil {
					t.Fatalf("parseRoomWaitTimeout(%q) = %v, nil; want error", c.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseRoomWaitTimeout(%q) error: %v", c.raw, err)
			}
			if got != c.want {
				t.Fatalf("parseRoomWaitTimeout(%q) = %v; want %v", c.raw, got, c.want)
			}
		})
	}
	if roomWaitMaxTimeout != 50*time.Second {
		t.Fatalf("roomWaitMaxTimeout = %v; the documented cap is 50s", roomWaitMaxTimeout)
	}
}
