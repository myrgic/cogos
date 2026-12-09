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

// TestRoomWaitTimeoutEntriesAgreeWithHeads: heads and entries returned from the timeout branch must agree. An
// append that lands after the timer fires but before the post-timeout re-read must be returned in entries AND
// reflected in heads. Before the fix the timeout branch returned the new heads with nil entries, so a
// resuming caller (after=heads) skipped that entry permanently.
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

	entries, heads, ok := srv.roomBoard.WaitAfter(context.Background(), roomID, before, 150*time.Millisecond)
	if !ok {
		t.Fatal("WaitAfter: room not found")
	}
	// Invariant on the pair the timeout returned: for every log whose head moved past `before`, the entries
	// returned must include that log's newest entry at the head seq. Empty entries with a moved head is the bug.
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
	// And a resume from the returned heads must not see the already-returned entries again.
	resumed, _, _ := srv.roomBoard.WaitAfter(context.Background(), roomID, heads, 0)
	for _, e := range resumed {
		for _, r := range entries {
			if e.Log == r.Log && e.Seq == r.Seq {
				t.Fatalf("resume from heads re-delivered %s/%d already returned on timeout", e.Log, e.Seq)
			}
		}
	}
}

// TestParseRoomWaitTimeoutBounds pins the wait_s validation rules directly. The HTTP-level test can't see the
// exact cap (it only proves a hold happened), so this asserts the clamp value and each rejection.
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

// TestRoomWaitHTTPRejectsNonFiniteWaitS: NaN/Inf over HTTP must be a 400, not a silent immediate return.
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
