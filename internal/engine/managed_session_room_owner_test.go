package engine

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// roomFromOwner reads only the exact "stage:room:<room>" form with a valid
// room id; anything else names no room.
func TestRoomFromOwner_StrictForm(t *testing.T) {
	for owner, want := range map[string]string{
		"stage:room:21e93e":                     "21e93e",
		"stage:room:a":                          "a",
		"stage:room:lab-2":                      "lab-2",
		"":                                      "",
		"stage:room:":                           "",
		"stage:room:Lab":                        "",
		"stage:room:lab x":                      "",
		"stage:room:lab/x":                      "",
		"stage:room:lab\n":                      "",
		"stage:room:-lab":                       "",
		"stage:room:" + strings.Repeat("a", 65): "",
		"Stage:room:lab":                        "",
		"stage:rooms:lab":                       "",
		" stage:room:lab":                       "",
		"x stage:room:lab":                      "",
		"stage:room:stage:room:lab":             "",
		"claude-web":                            "",
		"lab":                                   "",
	} {
		if got := roomFromOwner(owner); got != want {
			t.Errorf("roomFromOwner(%q) = %q, want %q", owner, got, want)
		}
	}
	// A kernel room id: 64 lowercase hex, the form the Stage front turner
	// puts in its owner label.
	const kernelRoom = "f660337da351db539ef44e119f0bc4bfdf0bfc5d13385d01e75a15a1db422d57"
	if got := roomFromOwner("stage:room:" + kernelRoom); got != kernelRoom {
		t.Errorf("kernel room id = %q", got)
	}
	if !validRoomID(kernelRoom) || validRoomID(kernelRoom+"0") || validRoomID(strings.ToUpper(kernelRoom)) {
		t.Error("validRoomID must take a 64-hex kernel room id and nothing longer or upper-case")
	}
}

// A fresh create with no room takes the room its owner label names; an
// explicit room wins; a malformed label gives no room; the room is recorded,
// so a cold load after a restart comes back in it, and a later lease that
// moves the owner does not move the room.
func TestManagedSession_RoomFromOwnerOnCreate(t *testing.T) {
	rec := t.TempDir()
	d1, _ := classDriverAt(t, rec)
	ctx := context.Background()
	mk := func(o HermesACPOpts) *HermesACPSession {
		t.Helper()
		o.Class, o.Cwd = "chat", t.TempDir()
		s, err := d1.Create(ctx, o)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	derived := mk(HermesACPOpts{Owner: "stage:room:21e93e"})
	if got := derived.Info().Room; got != "21e93e" {
		t.Fatalf("derived room = %q, want 21e93e", got)
	}
	if got := mk(HermesACPOpts{Owner: "stage:room:21e93e", Room: "home"}).Info().Room; got != "home" {
		t.Fatalf("explicit room = %q, want home", got)
	}
	for _, o := range []string{"stage:room:Bad", "stage:room:", "stage:room:a/b", "claude-web", ""} {
		if got := mk(HermesACPOpts{Owner: o}).Info().Room; got != "" {
			t.Fatalf("owner %q gave room %q, want none", o, got)
		}
	}
	// A bad explicit room is still refused, label or not.
	if _, err := d1.Create(ctx, HermesACPOpts{Class: "chat", Cwd: t.TempDir(), Owner: "stage:room:lab", Room: "Bad"}); !errors.Is(err, ErrInvalidManagedSession) {
		t.Fatalf("bad explicit room: err = %v", err)
	}
	// A lease that moves the owner leaves the room as it was.
	if err := derived.RenewLease("stage:room:other", time.Minute, false, false); err != nil {
		t.Fatal(err)
	}
	if got := derived.Info().Room; got != "21e93e" {
		t.Fatalf("room after lease move = %q", got)
	}
	// A live attach naming another owner does not move the room either.
	if s, err := d1.Create(ctx, HermesACPOpts{Load: derived.ID(), Owner: "stage:room:zzz"}); err != nil || s.Info().Room != "21e93e" {
		t.Fatalf("live attach: room %q err %v", s.Info().Room, err)
	}
	id := derived.ID()
	d1.Close()

	d2, _ := classDriverAt(t, rec)
	allow := func(string) bool { return true }
	s2, err := d2.Create(ctx, HermesACPOpts{Load: id, Owner: "stage:room:zzz", AllowClass: allow})
	if err != nil {
		t.Fatal(err)
	}
	if got := s2.Info().Room; got != "21e93e" {
		t.Fatalf("cold load of a recorded room = %q, want 21e93e (the label cannot move it)", got)
	}
}

// A record with no room (written before rooms, or by a roomless create)
// takes the owner label's room on a cold load, as it would take an explicit
// one; an explicit room still wins, and a malformed label leaves it roomless.
func TestManagedSession_RoomFromOwnerOnColdLoad(t *testing.T) {
	rec := t.TempDir()
	d1, _ := classDriverAt(t, rec)
	ctx := context.Background()
	var ids []string
	for i := 0; i < 3; i++ {
		s, err := d1.Create(ctx, HermesACPOpts{Class: "chat", Cwd: t.TempDir(), Owner: "claude-web"})
		if err != nil {
			t.Fatal(err)
		}
		if s.Info().Room != "" {
			t.Fatalf("roomless create got room %q", s.Info().Room)
		}
		ids = append(ids, s.ID())
	}
	d1.Close()
	d2, _ := classDriverAt(t, rec)
	allow := func(string) bool { return true }
	for i, tc := range []struct {
		owner, room, want string
	}{
		{"stage:room:lab", "", "lab"},
		{"stage:room:lab", "home", "home"},
		{"stage:room:LAB", "", ""},
	} {
		s, err := d2.Create(ctx, HermesACPOpts{Load: ids[i], Owner: tc.owner, Room: tc.room, AllowClass: allow})
		if err != nil {
			t.Fatal(err)
		}
		if got := s.Info().Room; got != tc.want {
			t.Fatalf("cold load %d (owner %q room %q) = %q, want %q", i, tc.owner, tc.room, got, tc.want)
		}
	}
	// The derived room is recorded: the next restart keeps it with no label.
	d2.Close()
	d3, _ := classDriverAt(t, rec)
	s, err := d3.Create(ctx, HermesACPOpts{Load: ids[0], AllowClass: allow})
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Info().Room; got != "lab" {
		t.Fatalf("second restart room = %q, want lab", got)
	}
}

// A fork inherits its parent's room, whatever its owner label says.
func TestManagedSession_ForkIgnoresOwnerRoom(t *testing.T) {
	d, _ := classDriver(t)
	ctx := context.Background()
	p, err := d.Create(ctx, HermesACPOpts{Class: "chat", Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	f, err := d.Create(ctx, HermesACPOpts{ForkOf: p.ID(), Owner: "stage:room:lab"})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.Info().Room; got != "" {
		t.Fatalf("fork of a roomless parent got room %q", got)
	}
}

// End to end on the approval side: a session whose room came from its owner
// label is listed in the YOLO panel, a grant switched on covers it (the room
// the hold path passes is the session's own), a session that starts later in
// that room is not covered, a malformed label is never covered (not even by
// developer mode's every-room grant), and expiry and turning off end it.
func TestApprovalAutonomy_OwnerDerivedRoom(t *testing.T) {
	e := newApprovalDoorEnv(t)
	d, _ := classDriver(t)
	e.s.managedSessions = d
	b := e.s.ApprovalBroker()
	st := e.s.approvalState()
	ctx := context.Background()
	mk := func(owner string) *HermesACPSession {
		t.Helper()
		s, err := d.Create(ctx, HermesACPOpts{Class: "chat", Cwd: t.TempDir(), Owner: owner})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	front := mk("stage:room:lab")
	bad := mk("stage:room:Lab")
	if rooms := autonomyGet(t, e).Autonomy.Rooms; !slices.Contains(rooms, "lab") || slices.Contains(rooms, "Lab") || slices.Contains(rooms, "") {
		t.Fatalf("panel rooms = %v, want lab only", rooms)
	}
	if code, out := autonomyPost(t, e, map[string]any{"action": "yolo_on", "room": "lab", "minutes": 15}); code != http.StatusOK {
		t.Fatalf("yolo_on lab = %d %s", code, out)
	}
	if by := e.s.approvalOnHeld(front.ID(), front.Info().Room, raiseFor(t, b, "a", `{"command":"ls"}`, "")); !strings.HasPrefix(by, "standing:") {
		t.Fatalf("derived-room session answered by %q, want the grant", by)
	}
	late := mk("stage:room:lab")
	if by := e.s.approvalOnHeld(late.ID(), late.Info().Room, raiseFor(t, b, "b", `{"command":"ls"}`, "")); by != "" {
		t.Fatalf("session started after the grant answered by %q", by)
	}
	if by := e.s.approvalOnHeld(bad.ID(), bad.Info().Room, raiseFor(t, b, "c", `{"command":"ls"}`, "")); by != "" {
		t.Fatalf("malformed label answered by %q", by)
	}
	// Turning it off ends cover.
	autonomyPost(t, e, map[string]any{"action": "yolo_off", "room": "lab"})
	if by := e.s.approvalOnHeld(front.ID(), front.Info().Room, raiseFor(t, b, "d", `{"command":"ls"}`, "")); by != "" {
		t.Fatalf("after yolo_off answered by %q", by)
	}
	// On again, then past its time: ends at its time.
	autonomyPost(t, e, map[string]any{"action": "yolo_on", "room": "lab", "minutes": 15})
	base := time.Now()
	st.now = func() time.Time { return base.Add(20 * time.Minute) }
	defer func() { st.now = time.Now }()
	if by := e.s.approvalOnHeld(front.ID(), front.Info().Room, raiseFor(t, b, "e", `{"command":"ls"}`, "")); by != "" {
		t.Fatalf("expired grant answered by %q", by)
	}
	st.now = time.Now
	// Developer mode's every-room grant still skips a roomless session.
	autonomyPost(t, e, map[string]any{"action": "developer_on"})
	autonomyPost(t, e, map[string]any{"action": "yolo_on", "room": "*", "minutes": 0})
	if by := e.s.approvalOnHeld(bad.ID(), bad.Info().Room, raiseFor(t, b, "f", `{"command":"ls"}`, "")); by != "" {
		t.Fatalf("every-room grant answered a roomless session by %q", by)
	}
	if by := e.s.approvalOnHeld(late.ID(), late.Info().Room, raiseFor(t, b, "g", `{"command":"ls"}`, "")); !strings.HasPrefix(by, "standing:") {
		t.Fatalf("every-room grant on a derived room answered by %q", by)
	}
}

// The Stage front turner names its room explicitly when the id is valid; a
// kernel room id (64 hex) must pass, so its sessions are in their room.
func TestManagedSession_KernelRoomIDIsARoom(t *testing.T) {
	d, _ := classDriver(t)
	const kernelRoom = "f660337da351db539ef44e119f0bc4bfdf0bfc5d13385d01e75a15a1db422d57"
	s, err := d.Create(context.Background(), HermesACPOpts{Class: "chat", Cwd: t.TempDir(), Owner: "stage:room:" + kernelRoom, Room: kernelRoom})
	if err != nil {
		t.Fatalf("64-hex room refused: %v", err)
	}
	if got := s.Info().Room; got != kernelRoom {
		t.Fatalf("room = %q", got)
	}
	if _, err := d.Create(context.Background(), HermesACPOpts{Class: "chat", Cwd: t.TempDir(), Room: kernelRoom + "0"}); !errors.Is(err, ErrInvalidManagedSession) {
		t.Fatalf("65-char room: err = %v", err)
	}
}
