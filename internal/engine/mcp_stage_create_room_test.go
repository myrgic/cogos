// mcp_stage_create_room_test.go — create_room: a room made through the
// connector is listed, attached, posted in and boarded by the seat that made
// it, survives a restart, is made once per request_id however the first try
// ended, and leaves the imported map's bucket as the previous build wrote it.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// createFixture is a syncFixture whose board and room map live in one
// workspace, so a restart can be replayed from disk. The map holds an open
// room and one private to no connector.
type createFixture struct {
	*syncFixture
	root, certDir string
	entries       map[string]string
}

func newCreateFixture(t *testing.T) *createFixture {
	t.Helper()
	resetLedgerCacheForTest()
	t.Cleanup(resetLedgerCacheForTest)
	f := &createFixture{syncFixture: newSyncFixture(t), root: t.TempDir(), certDir: newRoomStoreFixture(t).certDir, entries: map[string]string{}}
	f.rooms = NewRoomBoardStore(f.root)
	if err := f.rooms.ConfigureNodeKey(f.certDir); err != nil {
		t.Fatal(err)
	}
	for id, title := range map[string]string{"aaaa01": "Old open", "bbbb02": "Old private"} {
		k, _, err := f.rooms.CreateRoom("old-"+id, title, RoomCaller{Actor: "owner"})
		if err != nil {
			t.Fatal(err)
		}
		f.entries[id] = k
	}
	f.rm = NewStageRoomMap(f.root)
	if err := f.rm.WriteWithAccess(testAttemptA, f.entries, map[string]StageRoomAccess{"aaaa01": {}, "bbbb02": {Private: true}}, "test"); err != nil {
		t.Fatal(err)
	}
	f.wire()
	f.flip()
	return f
}

func (f *createFixture) wire() {
	f.m.SetStageBackend(&StageBackend{
		Rooms:          f.rooms,
		Bindings:       &stageMappedBindings{bindings: f.table, roomMap: f.rm, rooms: f.rooms, mayWrite: f.own.KernelMayWrite, now: f.clock},
		Attribute:      stageAttributionFromContext,
		KernelMayWrite: f.own.KernelMayWrite,
		Now:            f.clock,
	})
}

// restart replaces the board and the map with what the disk holds.
func (f *createFixture) restart() {
	f.t.Helper()
	resetLedgerCacheForTest()
	var err error
	if f.rooms, err = RebuildRoomBoardStoreFromLedger(f.root); err != nil {
		f.t.Fatal(err)
	}
	if err := f.rooms.ConfigureNodeKey(f.certDir); err != nil {
		f.t.Fatal(err)
	}
	f.rm = reopenMap(f.t, f.root)
	f.wire()
}

func (f *createFixture) create(ctx context.Context, args map[string]any) string {
	f.t.Helper()
	raw, _ := json.Marshal(args)
	in, err := stageCreateRoomArgs(raw)
	if err != nil {
		f.t.Fatalf("create_room args %s: %v", raw, err)
	}
	return f.m.stageCreateRoomText(ctx, in)
}

// made creates a room and returns its id, checking the output's shape.
func (f *createFixture) made(ctx context.Context, args map[string]any, title string, created bool) string {
	f.t.Helper()
	s := f.create(ctx, args)
	id, _ := okObj(f.t, "create_room", s)["room_id"].(string)
	if want := fmt.Sprintf(`{"room_id": "%s", "title": "%s", "created": %v}`, id, title, created); s != want || !stageNativeRoomIDRe.MatchString(id) {
		f.t.Fatalf("create_room = %s, want %s", s, want)
	}
	return id
}

func (f *createFixture) ids(ctx context.Context) string {
	f.t.Helper()
	return listedIDs(decodeListRooms(f.t, f.listRooms(ctx, map[string]any{"include_archived": true})))
}

// kernelRooms counts the board's rooms.
func (f *createFixture) kernelRooms() int {
	return len(f.rooms.List(RoomCaller{Admin: true}))
}

func (f *createFixture) wantRefusal(what, got, want string) {
	f.t.Helper()
	if !strings.Contains(got, `"error"`) || !strings.Contains(got, want) {
		f.t.Errorf("%s = %s, want a refusal with %q", what, got, want)
	}
}

// wantFinal is wantRefusal for one a retry cannot change.
func (f *createFixture) wantFinal(what, got, want string) {
	f.t.Helper()
	f.wantRefusal(what, got, want)
	if !strings.Contains(got, `"retryable": false`) {
		f.t.Errorf("%s = %s, want it not retryable", what, got)
	}
}

// wantRetryable is wantRefusal for one that may pass later.
func (f *createFixture) wantRetryable(what, got, want string) {
	f.t.Helper()
	f.wantRefusal(what, got, want)
	if !strings.Contains(got, `"retryable": true`) {
		f.t.Errorf("%s = %s, want it retryable", what, got)
	}
}

func (f *createFixture) wantRooms(what string, native, kernel int) {
	f.t.Helper()
	if n := len(f.rm.PythonRoomIDs()) - len(f.entries); n != native {
		f.t.Errorf("%s: %d native rooms are served, want %d", what, n, native)
	}
	if n := f.kernelRooms() - len(f.entries); n != kernel {
		f.t.Errorf("%s: the board holds %d new rooms, want %d", what, n, kernel)
	}
}

// useRoom attaches ctx to id, posts and writes the board, and reads both back.
func (f *createFixture) useRoom(ctx context.Context, id, note string) {
	f.t.Helper()
	b, _ := okObj(f.t, "attach_room", f.attach(ctx, map[string]any{"room": id}))["binding_id"].(string)
	okObj(f.t, "post_message", f.m.stagePostMessageText(ctx, stagePostIn{BindingID: b, Text: note, Turn: "none"}))
	okObj(f.t, "write_board", f.writeBoard(ctx, map[string]any{"binding_id": b, "op": "add", "board_rev": f.boardRev(ctx, b), "text": "card " + note}))
	if got := f.readBoard(ctx, map[string]any{"binding_id": b}); !strings.Contains(got, "card "+note) {
		f.t.Errorf("read_board = %s, want the card", got)
	}
	if got := f.sync(ctx, map[string]any{"binding_id": b, "kinds": "all"}); !strings.Contains(got, note) {
		f.t.Errorf("stage_sync = %s, want the post", got)
	}
}

// create, list, attach, post, board; then the same after a restart.
func TestStageCreateRoom_EndToEndAndRestart(t *testing.T) {
	f := newCreateFixture(t)
	for name, ctx := range map[string]context.Context{"key door": seat("link-web"), "OAuth client": dotSeat(), "claude.ai": claudeOAuthSeat()} {
		id := f.made(ctx, map[string]any{"title": "  Room of " + name + " ", "request_id": "r1"}, "Room of "+name, true)
		if ids := f.ids(ctx); !strings.Contains(ids, id) || !strings.Contains(ids, "aaaa01") || strings.Contains(ids, "bbbb02") {
			t.Errorf("%s: list_rooms = %s, want its own room %s and the open one", name, ids, id)
		}
		f.useRoom(ctx, id, "hello")
		f.restart()
		if ids := f.ids(ctx); !strings.Contains(ids, id) {
			t.Errorf("%s: after a restart list_rooms = %s, want %s", name, ids, id)
		}
		f.useRoom(ctx, id, "again")
		if got := f.made(ctx, map[string]any{"title": "Room of " + name, "request_id": "r1"}, "Room of "+name, false); got != id {
			t.Errorf("%s: the request repeated after a restart gave %s, want %s", name, got, id)
		}
		f.wantRooms(name, 1, 1)
		f.entries[id] = "" // counted: the next seat starts from here
	}
}

// A new room is seen by exactly the seats that see a private room the same
// client made on the Python Stage, and a hidden one reads as a missing one.
func TestStageCreateRoom_VisibleOnlyToItsCreator(t *testing.T) {
	f := newCreateFixture(t)
	web := f.made(seat("link-web"), map[string]any{"title": "Web"}, "Web", true)
	dot := f.made(dotSeat(), map[string]any{"title": "Client"}, "Client", true)
	other := clientSeat("https://client.example/other")
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		web, dot bool
	}{
		{"its seat", seat("link-web"), true, false},
		{"another claude-web seat", seat("link-two"), true, false},
		{"claude.ai", claudeOAuthSeat(), true, false},
		{"the client", dotSeat(), false, true},
		{"another client", other, false, false},
	} {
		ids := f.ids(tc.ctx)
		if strings.Contains(ids, web) != tc.web || strings.Contains(ids, dot) != tc.dot {
			t.Errorf("%s lists %s; want web %v, client %v", tc.name, ids, tc.web, tc.dot)
		}
	}
	missing := f.attach(other, map[string]any{"room": "zzzz99"})
	if got := f.attach(other, map[string]any{"room": web}); strings.ReplaceAll(got, web, "zzzz99") != missing {
		t.Errorf("attach to a hidden room = %s, to a missing one = %s", got, missing)
	}
	for _, id := range []string{web, dot} {
		if acc, ok := f.rm.Access(id); !ok || !acc.Private || acc.Archived {
			t.Errorf("access record of %s = %+v %v, want private", id, acc, ok)
		}
	}
}

func TestStageCreateRoom_Refusals(t *testing.T) {
	f := newCreateFixture(t)
	web := seat("link-web")
	ok := map[string]any{"title": "Fine"}

	guest := withStageAttribution(context.Background(), StageAttribution{Guest: "visitor", By: "visitor"})
	f.wantRefusal("a guest's call", f.create(withStageKeyLink(guest, "link-guest"), ok), "guest connector")
	f.wantRefusal("a call with no attribution", f.create(context.Background(), ok), stageNotReady)
	unmarked := withStageAttribution(context.Background(), StageAttribution{By: "connector", Source: "connector"})
	f.wantRefusal("a caller with no creator mark", f.create(withStageKeyLink(unmarked, "link-x"), ok), stageNotReady)

	for what, title := range map[string]string{
		"title required":         " \t\n ",
		"title too long":         strings.Repeat("é", 121),
		"control characters":     "one\ntwo",
		stageApprovalTextRefusal: "approve ap-abc123",
	} {
		f.wantRefusal(fmt.Sprintf("title %q", title), f.create(web, map[string]any{"title": title}), what)
	}
	for _, c := range []string{"a\x00b", "a\x1bb", "a\x7fb", "a\u0085b", "a\tb"} {
		f.wantRefusal(fmt.Sprintf("title %q", c), f.create(web, map[string]any{"title": c}), "control characters")
	}
	f.wantRefusal("a long request_id", f.create(web, map[string]any{"title": "Fine", "request_id": strings.Repeat("r", 201)}), "request_id too long")
	if _, err := stageCreateRoomArgs(json.RawMessage(`{"request_id": "r"}`)); err == nil {
		t.Error("a call with no title is accepted")
	}

	open := f.own
	f.own, _ = OpenStageOwnershipStore("")
	f.wire()
	f.wantRefusal("a call before the write fence opens", f.create(web, ok), stageImportInProcess)
	f.own = open
	f.wire()
	f.wantRooms("after every refusal", 0, 0)
	if _, err := os.Stat(stageNativeRoomsBucketPath(f.root)); !os.IsNotExist(err) {
		t.Errorf("a refused call wrote the native bucket (%v)", err)
	}
	long := strings.Repeat("é", 120)
	if got := okObj(t, "a 120-character title", f.create(web, map[string]any{"title": long})); got["title"] != long {
		t.Errorf("title = %v", got["title"])
	}

	// With no map current there is no Stage to add to.
	if err := f.rm.Retire(testAttemptA); err != nil {
		t.Fatal(err)
	}
	f.wantRefusal("a call with no map current", f.create(web, ok), stageNotReady)
	if ids := f.ids(web); ids != "" {
		t.Errorf("with no map current list_rooms = %s", ids)
	}
}

// The calls draw on post_message's window, and a seat makes ten rooms an
// hour; a repeated request takes no hourly slot and a refusal writes nothing.
func TestStageCreateRoom_RateAndHourlyCap(t *testing.T) {
	f := newCreateFixture(t)
	dot := dotSeat()
	first := f.made(dot, map[string]any{"title": "R", "request_id": "r0"}, "R", true)
	for i := 1; i < stageCreateRoomMax; i++ {
		f.made(dot, map[string]any{"title": "R", "request_id": "r0"}, "R", false)
		f.made(dot, map[string]any{"title": "R"}, "R", true)
		f.advance(10 * time.Second)
	}
	f.wantRefusal("the eleventh room", f.create(dot, map[string]any{"title": "R", "request_id": "r11"}), "10 rooms an hour")
	f.wantRooms("at the cap", 10, 10)
	if got := f.made(dot, map[string]any{"title": "R", "request_id": "r0"}, "R", false); got != first {
		t.Errorf("a repeat at the cap = %s, want %s", got, first)
	}
	f.made(seat("link-web"), map[string]any{"title": "R"}, "R", true) // another seat has its own cap
	f.advance(stageCreateRoomWindow)
	f.made(dot, map[string]any{"title": "R", "request_id": "r11"}, "R", true)

	// The shared window: posts already sent count against create_room.
	f.advance(stagePostRateWindow)
	id := okObj(t, "attach_room", f.attach(dot, map[string]any{"room": first}))["binding_id"].(string)
	for i := 0; i < stagePostRateMax; i++ {
		okObj(t, "post_message", f.m.stagePostMessageText(dot, stagePostIn{BindingID: id, Text: "x", Turn: "none"}))
	}
	f.wantRefusal("a call after 20 posts", f.create(dot, map[string]any{"title": "R"}), "rate limit: at most 20 posts")
	f.advance(stagePostRateWindow)
	f.made(dot, map[string]any{"title": "R"}, "R", true)
}

// A failed create gives its hourly slot back.
func TestStageCreateRoom_FailureTakesNoHourlySlot(t *testing.T) {
	f := newCreateFixture(t)
	web := seat("link-web")
	f.rm.appendEvent = func(string, string, *EventEnvelope) error { return errors.New("disk full") }
	for i := 0; i < stageCreateRoomMax+2; i++ {
		f.wantRefusal("a create that cannot be recorded", f.create(web, map[string]any{"title": "R"}), "could not be recorded")
	}
	f.rm.appendEvent = appendReservedLedgerEvent
	f.made(web, map[string]any{"title": "R"}, "R", true)
	f.wantRooms("after the failures", 1, 1)
}

func TestStageCreateRoom_RequestID(t *testing.T) {
	f := newCreateFixture(t)
	web := seat("link-web")
	a := f.made(web, map[string]any{"title": "A", "request_id": "same"}, "A", true)
	if got := f.made(web, map[string]any{"title": "A", "request_id": " same "}, "A", false); got != a {
		t.Errorf("a repeated request gave %s, want %s", got, a)
	}
	// Another seat's same request_id is another request, also for a seat
	// that can see the first one's room.
	if got := f.made(seat("link-two"), map[string]any{"title": "A", "request_id": "same"}, "A", true); got == a {
		t.Error("another seat's request_id gave this seat's room")
	}
	if got := f.made(dotSeat(), map[string]any{"title": "A", "request_id": "same"}, "A", true); got == a {
		t.Error("another client's request_id gave this seat's room")
	}
	if b, c := f.made(web, map[string]any{"title": "A"}, "A", true), f.made(web, map[string]any{"title": "A"}, "A", true); b == c || b == a {
		t.Errorf("calls without a request_id gave %s and %s", b, c)
	}
	f.wantRooms("in all", 5, 5)
	raw, err := os.ReadFile(stageNativeRoomsBucketPath(f.root))
	if err != nil || strings.Contains(string(raw), "same") || strings.Contains(string(raw), "link-") {
		t.Errorf("the native bucket holds a request_id or a seat in the clear (%v)", err)
	}
}

func TestStageCreateRoom_ConcurrentCallsMakeOneRoom(t *testing.T) {
	for _, root := range []string{"on disk", ""} {
		f := newCreateFixture(t)
		if root == "" { // a map in memory only
			f.rm = NewStageRoomMap("")
			if err := f.rm.WriteWithAccess(testAttemptA, f.entries, map[string]StageRoomAccess{"aaaa01": {}}, "test"); err != nil {
				t.Fatal(err)
			}
			f.wire()
		}
		web := seat("link-web")
		const n = 16
		out := make([]string, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				out[i] = f.create(web, map[string]any{"title": "Once", "request_id": "r"})
				f.listRooms(web, map[string]any{})
			})
		}
		wg.Wait()
		ids, created := map[string]bool{}, 0
		for _, s := range out {
			o := okObj(t, "create_room", s)
			ids[o["room_id"].(string)] = true
			if o["created"].(bool) {
				created++
			}
		}
		if len(ids) != 1 || created != 1 {
			t.Errorf("%d calls gave rooms %v, created %d times", n, ids, created)
		}
		f.wantRooms("after the race", 1, 1)
	}
}

// Two processes' worth of maps on one workspace: the second sees the first's
// room through the bucket, not through memory.
func TestStageCreateRoom_AnotherOpenMapReplaysFirst(t *testing.T) {
	f := newCreateFixture(t)
	web := seat("link-web")
	stale := reopenMap(t, f.root)
	id := f.made(web, map[string]any{"title": "Once", "request_id": "r"}, "Once", true)
	f.rm = stale
	f.wire()
	if got := f.made(web, map[string]any{"title": "Once", "request_id": "r"}, "Once", false); got != id {
		t.Errorf("a second map gave %s, want %s", got, id)
	}
	f.wantRooms("through the second map", 1, 1)
}

// Whichever step the first try died in, nothing half-made is served, and a
// repeat of the request, before or after a restart, makes exactly one room.
func TestStageCreateRoom_PartialFailureDoesNotBlockTheRetry(t *testing.T) {
	for _, restart := range []bool{false, true} {
		for _, tc := range []struct {
			name   string
			event  string // the native event whose append fails; "" fails the board
			kernel int    // rooms the board holds after the failure
		}{
			{"the reservation", stageNativeRoomReservedEventType, 0},
			{"the kernel room", "", 0},
			{"the created event", stageNativeRoomCreatedEventType, 1},
		} {
			t.Run(fmt.Sprintf("%s, restart %v", tc.name, restart), func(t *testing.T) {
				f := newCreateFixture(t)
				web := seat("link-web")
				args := map[string]any{"title": "Half", "request_id": "r"}
				f.rm.appendEvent = func(root, bucket string, env *EventEnvelope) error {
					if env.HashedPayload.Type == tc.event {
						return errors.New("disk full")
					}
					return appendReservedLedgerEvent(root, bucket, env)
				}
				boardAppend := f.rooms.appendEvent
				if tc.event == "" {
					f.rooms.appendEvent = func(string, string, *EventEnvelope) error { return errors.New("disk full") }
				}
				f.wantRefusal("the first try", f.create(web, args), "could not be recorded")
				f.wantRooms("after the first try", 0, tc.kernel)
				if ids := f.ids(web); ids != "aaaa01" {
					t.Errorf("list_rooms shows %s after a failed create", ids)
				}
				f.rm.appendEvent, f.rooms.appendEvent = appendReservedLedgerEvent, boardAppend
				if restart {
					f.restart()
					f.wantRooms("after the restart", 0, tc.kernel)
				}
				id := f.made(web, args, "Half", true)
				f.wantRooms("after the retry", 1, 1)
				if got := f.made(web, args, "Half", false); got != id {
					t.Errorf("the third call gave %s, want %s", got, id)
				}
				f.useRoom(web, id, "whole")
			})
		}
	}
}

// Rollback: the map's bucket is byte for byte what the importer wrote, so the
// previous build, which reads no other file for its rooms, serves exactly the
// rooms it served before; and it holds no event type that build refuses.
func TestStageCreateRoom_RollbackLeavesTheMapAsItWas(t *testing.T) {
	f := newCreateFixture(t)
	before := readMapBucketRaw(t, f.root)
	id := f.made(seat("link-web"), map[string]any{"title": "New", "request_id": "r"}, "New", true)
	f.made(dotSeat(), map[string]any{"title": "New"}, "New", true)
	f.restart()
	after := readMapBucketRaw(t, f.root)
	if after != before {
		t.Fatalf("create_room changed the map's bucket:\n%s\nwas\n%s", after, before)
	}
	for _, line := range strings.Split(strings.TrimSpace(after), "\n") {
		var env EventEnvelope
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			t.Fatal(err)
		}
		if typ := env.HashedPayload.Type; typ != "stage.room_map.written" && typ != "stage.room_map.retired" {
			t.Errorf("the map's bucket holds a %q event: the previous build would serve no room", typ)
		}
	}
	// The previous build's replay is this one's of the map alone.
	st, err := replayStageRoomMap(f.root)
	if err != nil || st.attempt != testAttemptA || len(st.entries) != len(f.entries) {
		t.Fatalf("map alone: attempt %q, %d rooms, %v", st.attempt, len(st.entries), err)
	}
	for id, k := range f.entries {
		if st.entries[id] != k {
			t.Errorf("%s maps to %q, want %q", id, st.entries[id], k)
		}
	}
	if _, ok := st.entries[id]; ok {
		t.Errorf("the native room %s is in the map", id)
	}
	// The importer's rollback (retire, then a new attempt) still works, and
	// the native rooms come back with the new map.
	if err := f.rm.Retire(testAttemptA); err != nil {
		t.Fatal(err)
	}
	if err := f.rm.WriteWithAccess(testAttemptB, f.entries, map[string]StageRoomAccess{"aaaa01": {}}, "test"); err != nil {
		t.Fatal(err)
	}
	f.restart()
	if ids := f.ids(seat("link-web")); !strings.Contains(ids, id) || !strings.Contains(ids, "aaaa01") {
		t.Errorf("under a new map list_rooms = %s, want %s and aaaa01", ids, id)
	}
}

// A native bucket that cannot be replayed hides the native rooms, leaves the
// imported ones served, and refuses create_room without touching the file. A
// torn final fragment is ignored and cut by the next create.
func TestStageCreateRoom_DamagedNativeBucket(t *testing.T) {
	f := newCreateFixture(t)
	web := seat("link-web")
	id := f.made(web, map[string]any{"title": "Kept", "request_id": "r"}, "Kept", true)
	path := stageNativeRoomsBucketPath(f.root)
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	put := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	lines := strings.SplitAfter(string(good), "\n")
	for name, bad := range map[string]string{
		"an unreadable line":        string(good) + "{\n",
		"an unknown event type":     strings.Replace(string(good), "native_room.created", "native_room.renamed", 1),
		"a created with no reserve": lines[1],
		"a second reserve":          string(good) + lines[0],
	} {
		put(bad)
		f.restart()
		if ids := f.ids(web); ids != "aaaa01" {
			t.Errorf("%s: list_rooms = %s, want the imported room alone", name, ids)
		}
		f.wantFinal(name+": create_room", f.create(web, map[string]any{"title": "No"}), "room records are damaged")
		if now, _ := os.ReadFile(path); string(now) != bad {
			t.Errorf("%s: the refused create changed the bucket", name)
		}
	}
	put(string(good) + `{"hashed_payload":{"type":"stage.native_room.res`)
	f.restart()
	if ids := f.ids(web); !strings.Contains(ids, id) {
		t.Errorf("behind a torn fragment list_rooms = %s, want %s", ids, id)
	}
	next := f.made(web, map[string]any{"title": "Next"}, "Next", true)
	f.restart()
	if ids := f.ids(web); !strings.Contains(ids, id) || !strings.Contains(ids, next) {
		t.Errorf("after the cut list_rooms = %s, want %s and %s", ids, id, next)
	}
}

// An id any store holds or held is skipped, silently: mapped (a room hidden
// from the caller included), retired with an earlier map, native, only
// reserved, a board alias, and Home's.
func TestStageCreateRoom_IDCollisions(t *testing.T) {
	f := newCreateFixture(t)
	web := seat("link-web")
	if err := f.rm.Retire(testAttemptA); err != nil {
		t.Fatal(err)
	}
	f.entries = map[string]string{"cccc03": f.entries["aaaa01"], "dddd04": f.entries["bbbb02"]}
	if err := f.rm.WriteWithAccess(testAttemptB, f.entries, map[string]StageRoomAccess{"cccc03": {}, "dddd04": {Archived: true}}, "test"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.rooms.CreateRoom("eeee05", "Taken alias", RoomCaller{Actor: "someone"}); err != nil {
		t.Fatal(err)
	}
	f.restart() // the retired ids come from the bucket, not from memory
	draw := []string{}
	real := newStageRoomID
	t.Cleanup(func() { newStageRoomID = real })
	newStageRoomID = func() string { id := draw[0]; draw = draw[1:]; return id }

	draw = []string{"ab0001"}
	f.rooms.appendEvent = func(string, string, *EventEnvelope) error { return errors.New("disk full") }
	f.wantRefusal("the reserving call", f.create(web, map[string]any{"title": "Reserved"}), "could not be recorded")
	f.restart()

	draw = []string{"ab0002"}
	f.made(dotSeat(), map[string]any{"title": "Native"}, "Native", true)
	taken := []string{"aaaa01", "bbbb02", "cccc03", "dddd04", "eeee05", "ab0001", "ab0002", stageEventsHomeRoom}
	draw = append(taken, "ab0003")
	if id := f.made(web, map[string]any{"title": "Free"}, "Free", true); id != "ab0003" {
		t.Errorf("create_room gave %s, want the first free id", id)
	}
	newStageRoomID = func() string { return "cccc03" }
	if got := f.create(web, map[string]any{"title": "Never"}); !strings.Contains(got, "could not be recorded") || strings.Contains(got, "cccc03") {
		t.Errorf("with no free id create_room = %s", got)
	}
	newStageRoomID = real
	if id := f.made(web, map[string]any{"title": "Drawn"}, "Drawn", true); len(id) != 6 {
		t.Errorf("a drawn id is %q", id)
	}
}

// A room some other caller put behind a reserved id is never handed to the
// seat that reserved it: the retry gets a new room.
func TestStageCreateRoom_SquattedReservationIsNotAdopted(t *testing.T) {
	for _, owner := range []string{"someone", stageRelayPerson} {
		f := newCreateFixture(t)
		web := seat("link-web")
		args := map[string]any{"title": "Mine", "request_id": "r"}
		boardAppend := f.rooms.appendEvent
		f.rooms.appendEvent = func(string, string, *EventEnvelope) error { return errors.New("disk full") }
		f.wantRefusal("the first try", f.create(web, args), "could not be recorded")
		f.rooms.appendEvent = boardAppend
		var reserved string
		for id := range f.rm.native.rooms {
			reserved = id
		}
		k, _, err := f.rooms.CreateRoom(reserved, "Theirs", RoomCaller{Actor: owner})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.rooms.AppendLines(k, []map[string]any{{"id": "m-1", "rev": 1, "kind": "me", "text": "in use", "ts": 1}}, RoomCaller{Admin: true}); err != nil {
			t.Fatal(err)
		}
		if id := f.made(web, args, "Mine", true); id == reserved {
			t.Errorf("owner %s: the retry was handed the room behind %s", owner, reserved)
		}
	}
}

// Two seats that create rooms of one title in one millisecond get two rooms:
// what one posts the other cannot read. After a restart too.
func TestStageCreateRoom_SameTitleSameInstantAreTwoRooms(t *testing.T) {
	f := newCreateFixture(t)
	f.rooms.now = f.clock // stands still
	web, dot := seat("link-web"), dotSeat()
	a := f.made(web, map[string]any{"title": "Twin"}, "Twin", true)
	b := f.made(dot, map[string]any{"title": "Twin"}, "Twin", true)
	f.wantRooms("one title, one instant", 2, 2)
	f.useRoom(web, a, "for my eyes")
	f.restart()
	ka, _ := f.rm.Lookup(a)
	kb, _ := f.rm.Lookup(b)
	if ka == "" || ka == kb {
		t.Fatalf("rooms %s and %s are kernel rooms %q and %q", a, b, ka, kb)
	}
	id, _ := okObj(t, "attach_room", f.attach(dot, map[string]any{"room": b}))["binding_id"].(string)
	if got := f.sync(dot, map[string]any{"binding_id": id, "kinds": "all"}); strings.Contains(got, "for my eyes") {
		t.Errorf("the other seat reads this one's post: %s", got)
	}
}

// The room is recorded as every other: a genesis in the rooms bucket, with
// the id as its alias and the title in its spec.
func TestStageCreateRoom_RecordedInTheRoomsLedger(t *testing.T) {
	f := newCreateFixture(t)
	path := filepath.Join(f.root, ".cog", "ledger", RoomsLedgerBucket, "events.jsonl")
	before, _ := os.ReadFile(path)
	id := f.made(seat("link-web"), map[string]any{"title": "Logged"}, "Logged", true)
	after, err := os.ReadFile(path)
	if err != nil || !strings.HasPrefix(string(after), string(before)) {
		t.Fatalf("rooms ledger: %v", err)
	}
	added := strings.TrimPrefix(string(after), string(before))
	if strings.Count(added, "\n") != 1 || !strings.Contains(added, `"`+id+`"`) {
		t.Errorf("rooms ledger gained %q, want one event with the alias %s", added, id)
	}
	k, _ := f.rm.Lookup(id)
	if spec, ok := f.rooms.Spec(k); !ok || spec.Name != "Logged" || spec.Owner != stageRelayPerson {
		t.Errorf("spec of the new room = %+v %v", spec, ok)
	}
	if err := AppendEvent(f.root, StageNativeRoomsLedgerBucket, &EventEnvelope{HashedPayload: EventPayload{Type: stageNativeRoomReservedEventType,
		SessionID: StageNativeRoomsLedgerBucket}}); !errors.Is(err, ErrLedgerBucketReserved) {
		t.Errorf("a plain append to the native bucket = %v, want ErrLedgerBucketReserved", err)
	}
}

// Through the real OAuth door and the production wiring.
func TestStageCreateRoom_ThroughTheOAuthDoor(t *testing.T) {
	// The binding key is read once per process: reset it for this server, and
	// again for whoever reads next.
	reset := func() {
		stageRefsHMACKey = struct {
			once sync.Once
			key  []byte
		}{}
	}
	reset()
	t.Cleanup(reset)
	t.Setenv(StageRefsHMACKeyEnv, syncHMACKey)
	e := newOAuthDoorEnv(t, nil)
	if err := e.s.roomBoard.ConfigureNodeKey(newRoomStoreFixture(t).certDir); err != nil {
		t.Fatal(err)
	}
	k, _, err := e.s.roomBoard.CreateRoom("door-old", "Door open", RoomCaller{Actor: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	sess, tools := e.connect(e.signIn(stageOAuthDotClient, doorChatGPTCB, testVerifier).AccessToken)
	if !hasTool(tools, "create_room") {
		t.Fatal("create_room is not on the OAuth door's catalog")
	}
	call := func(tool string, args map[string]any) string {
		t.Helper()
		res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil || res.IsError || len(res.Content) != 1 {
			t.Fatalf("%s through the door: %v %+v", tool, err, res)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}
	args := map[string]any{"title": "Door new", "request_id": "r"}
	if got := call("create_room", args); got != stageErr(stageImportInProcess, true) {
		t.Fatalf("create_room before the flip = %s", got)
	}
	if _, err := e.s.stageOwnership.Set(StageWritesSubject, StageOwnerKernel, 0, "test", "flip"); err != nil {
		t.Fatal(err)
	}
	if got := call("create_room", args); got != stageErr(stageNotReady, true) {
		t.Fatalf("create_room with no map = %s", got)
	}
	if err := e.s.StageRoomMap().WriteWithAccess(testAttemptA, map[string]string{"d0a001": k}, map[string]StageRoomAccess{"d0a001": {}}, "test"); err != nil {
		t.Fatal(err)
	}
	id, _ := okObj(t, "create_room", call("create_room", args))["room_id"].(string)
	if again := okObj(t, "create_room", call("create_room", args)); again["room_id"] != id || again["created"] != false {
		t.Errorf("the repeat = %v, want %s", again, id)
	}
	if got := listedIDs(decodeListRooms(t, call("list_rooms", map[string]any{}))); !strings.Contains(got, id) || !strings.Contains(got, "d0a001") {
		t.Errorf("list_rooms = %s, want %s and d0a001", got, id)
	}
	b := okObj(t, "attach_room", call("attach_room", map[string]any{"room": id}))["binding_id"]
	okObj(t, "post_message", call("post_message", map[string]any{"binding_id": b, "text": "through the door", "turn": "none"}))
	rev := okObj(t, "read_board", call("read_board", map[string]any{"binding_id": b}))["board_rev"]
	okObj(t, "write_board", call("write_board", map[string]any{"binding_id": b, "op": "add", "board_rev": rev, "text": "door card"}))
	if got := call("read_board", map[string]any{"binding_id": b}); !strings.Contains(got, "door card") {
		t.Errorf("read_board = %s, want the card", got)
	}
}

// A board with no node key can sign no room: nothing is reserved, no hourly
// slot is taken, and a finished request still answers.
func TestStageCreateRoom_BoardWithoutAKeyReservesNothing(t *testing.T) {
	f := newCreateFixture(t)
	web := seat("link-web")
	done := map[string]any{"title": "Done", "request_id": "r"}
	id := f.made(web, done, "Done", true)
	before, _ := os.ReadFile(stageNativeRoomsBucketPath(f.root))
	key := f.rooms.key
	f.rooms.key = nil
	for range stageCreateRoomMax {
		f.wantFinal("a create with no key", f.create(web, map[string]any{"title": "R"}), "no key to sign")
	}
	if after, _ := os.ReadFile(stageNativeRoomsBucketPath(f.root)); string(after) != string(before) {
		t.Errorf("creates that could not succeed wrote to the native bucket: %s", after)
	}
	if got := f.made(web, done, "Done", false); got != id {
		t.Errorf("the finished request gave %s, want %s", got, id)
	}
	f.rooms.key = key
	f.advance(stagePostRateWindow)
	f.made(web, map[string]any{"title": "R"}, "R", true)
}

// A kernel room whose creation could not be recorded keeps its hourly slot,
// so a failing record cannot fill the board.
func TestStageCreateRoom_KernelRoomKeepsItsHourlySlot(t *testing.T) {
	f := newCreateFixture(t)
	web := seat("link-web")
	f.rm.appendEvent = func(root, bucket string, env *EventEnvelope) error {
		if env.HashedPayload.Type == stageNativeRoomCreatedEventType {
			return errors.New("disk full")
		}
		return appendReservedLedgerEvent(root, bucket, env)
	}
	for range stageCreateRoomMax {
		f.wantRefusal("an unrecorded create", f.create(web, map[string]any{"title": "R"}), "could not be recorded")
	}
	f.wantRefusal("the eleventh", f.create(web, map[string]any{"title": "R"}), "10 rooms an hour")
	f.wantRooms("at the cap", 0, stageCreateRoomMax)
}

// Finished rooms count toward the most there may be, reservations do not, and
// taking up a reservation does not pass it.
func TestStageCreateRoom_MostRooms(t *testing.T) {
	f := newCreateFixture(t)
	f.rm = NewStageRoomMap("")
	if err := f.rm.WriteWithAccess(testAttemptA, f.entries, map[string]StageRoomAccess{"aaaa01": {}}, "test"); err != nil {
		t.Fatal(err)
	}
	f.wire()
	for i := range maxStageRoomMapRooms - 1 {
		f.rm.native.rooms[fmt.Sprintf("%06x", 0xc00000+i)] = stageNativeRoom{kernelRoom: fmt.Sprint("k", i)}
	}
	for i := range 5 {
		f.rm.native.rooms[fmt.Sprintf("%06x", 0xd00000+i)] = stageNativeRoom{}
	}
	web := seat("link-web")
	half := map[string]any{"title": "Half", "request_id": "half"}
	boardAppend := f.rooms.appendEvent
	f.rooms.appendEvent = func(string, string, *EventEnvelope) error { return errors.New("disk full") }
	f.wantRefusal("the reserving call", f.create(web, half), "could not be recorded")
	f.rooms.appendEvent = boardAppend
	f.made(web, map[string]any{"title": "Last", "request_id": "last"}, "Last", true)
	kernel := f.kernelRooms()
	f.wantFinal("one more", f.create(web, map[string]any{"title": "Over"}), "as many created rooms as it can")
	f.wantFinal("a reservation taken up", f.create(web, half), "as many created rooms as it can")
	if n := f.kernelRooms(); n != kernel {
		t.Errorf("past the most rooms the board went from %d to %d", kernel, n)
	}
	f.made(web, map[string]any{"title": "Last", "request_id": "last"}, "Last", false)
}

// On a boot whose board holds only part of the ledger, a repeated request is
// refused for now; it makes no second room and still names its own later.
func TestStageCreateRoom_PartialBoardDoesNotRebindARequest(t *testing.T) {
	f := newCreateFixture(t)
	web := seat("link-web")
	args := map[string]any{"title": "Kept", "request_id": "r"}
	id := f.made(web, args, "Kept", true)
	f.rooms = NewRoomBoardStore(f.root)
	if err := f.rooms.ConfigureNodeKey(f.certDir); err != nil {
		t.Fatal(err)
	}
	f.wire()
	f.wantRetryable("the repeat on a partial board", f.create(web, args), "not available right now")
	if n := f.kernelRooms(); n != 0 {
		t.Errorf("the repeat made %d rooms", n)
	}
	f.restart()
	if got := f.made(web, args, "Kept", false); got != id {
		t.Errorf("on the whole board the request gave %s, want %s", got, id)
	}
	f.wantRooms("on the whole board", 1, 1)
}

// A request_id names one title, whether its room is finished or only half
// made; the refusal tells nothing of the room. Titles compare as stored.
func TestStageCreateRoom_RequestIDWithAnotherTitle(t *testing.T) {
	f := newCreateFixture(t)
	web := seat("link-web")
	refused := func(what, id string) {
		t.Helper()
		got := f.create(web, map[string]any{"title": "Other", "request_id": "r"})
		f.wantFinal(what, got, "different title")
		if strings.Contains(got, "Secret") || strings.Contains(got, id) {
			t.Errorf("%s names the room: %s", what, got)
		}
	}
	args := map[string]any{"title": " Secret plan\u3000", "request_id": "r"}
	f.rm.appendEvent = func(root, bucket string, env *EventEnvelope) error {
		if env.HashedPayload.Type == stageNativeRoomCreatedEventType {
			return errors.New("disk full")
		}
		return appendReservedLedgerEvent(root, bucket, env)
	}
	f.wantRefusal("the first try", f.create(web, args), "could not be recorded")
	f.rm.appendEvent = appendReservedLedgerEvent
	var id string
	for id = range f.rm.native.rooms {
	}
	refused("a half-made room's request", id)
	f.wantRooms("half made", 0, 1)
	if got := f.made(web, args, "Secret plan", true); got != id {
		t.Errorf("the retry gave %s, want %s", got, id)
	}
	refused("a finished room's request", id)
	if got := f.made(web, map[string]any{"title": "\tSecret plan ", "request_id": "r"}, "Secret plan", false); got != id {
		t.Errorf("the padded title gave %s, want %s", got, id)
	}
	f.wantRooms("in all", 1, 1)
}

// The resolver refuses a guest itself, whatever its caller checked, and a
// caller with neither seat nor mark.
func TestStageCreateRoom_ResolverRefusesGuests(t *testing.T) {
	f := newCreateFixture(t)
	r := f.m.stageReady().b.Bindings.(StageRoomCreator)
	for what, a := range map[string]StageAttribution{
		"a guest":             {Guest: "visitor", By: "visitor", ClientID: "https://client.example/guest"},
		"no seat and no mark": {By: "connector", Source: "connector"},
	} {
		_, made, err := r.CreateStageRoom(withStageAttribution(context.Background(), a), "T", "", func() bool { return true })
		if made || !errors.Is(err, errStageNativeRoomNoMap) {
			t.Errorf("%s: created %v, err %v", what, made, err)
		}
	}
	f.wantRooms("after the refusals", 0, 0)
}

// A later import that names a native room's id owns it everywhere: lookups,
// the access record and the list, and a repeat of the request that had the id
// gets a new room. With no map current a native room has no access record.
func TestStageCreateRoom_LaterImportOwnsTheID(t *testing.T) {
	f := newCreateFixture(t)
	web := seat("link-web")
	args := map[string]any{"title": "Mine", "request_id": "r"}
	id := f.made(web, args, "Mine", true)
	bare := f.made(web, map[string]any{"title": "Bare"}, "Bare", true)
	if err := f.rm.Retire(testAttemptA); err != nil {
		t.Fatal(err)
	}
	if acc, ok := f.rm.Access(id); ok {
		t.Errorf("with no map current the room has access record %+v", acc)
	}
	entries := map[string]string{id: f.entries["aaaa01"], bare: f.entries["bbbb02"]}
	want := StageRoomAccess{Archived: true, CreatedBy: "importer"}
	if err := f.rm.WriteWithAccess(testAttemptB, entries, map[string]StageRoomAccess{id: want}, "test"); err != nil {
		t.Fatal(err)
	}
	if k, ok := f.rm.Lookup(id); !ok || k != entries[id] {
		t.Errorf("Lookup = %q %v, want the imported room", k, ok)
	}
	if acc, ok := f.rm.Access(id); !ok || acc != want {
		t.Errorf("Access = %+v %v, want the imported record", acc, ok)
	}
	if acc, ok := f.rm.Access(bare); ok {
		t.Errorf("an imported room with no record took the native one's: %+v", acc)
	}
	if ids := f.rm.PythonRoomIDs(); len(ids) != 2 {
		t.Errorf("PythonRoomIDs = %v, want each id once", ids)
	}
	if got := f.made(web, args, "Mine", true); got == id {
		t.Error("the repeated request was handed the imported room's id")
	}
}

// A room another caller puts behind the id, as its alias, is not adopted:
// neither one there before the retry, even with the genesis alone, nor one
// that slips in between the draw and the create.
func TestStageCreateRoom_ClaimedAliasIsNotAdopted(t *testing.T) {
	f := newCreateFixture(t)
	web := seat("link-web")
	args := map[string]any{"title": "Mine", "request_id": "r"}
	var theirs string
	f.rm.appendEvent = func(root, bucket string, env *EventEnvelope) error {
		if theirs == "" {
			theirs, _ = env.HashedPayload.Data["room"].(string)
			if _, _, err := f.rooms.CreateRoom(theirs, "Mine", RoomCaller{Actor: "someone"}); err != nil {
				t.Error(err)
			}
		}
		return appendReservedLedgerEvent(root, bucket, env)
	}
	f.wantRefusal("a create whose alias is claimed", f.create(web, args), "could not be recorded")
	f.wantRooms("after the claim", 0, 1)
	if id := f.made(web, args, "Mine", true); id == theirs {
		t.Errorf("the retry was handed the room behind %s", id)
	}
	f.wantRooms("after the retry", 1, 2)
}

// CreateNative goes by the map in the bucket, not the one this instance last
// saw: one retired elsewhere takes no room, and one written elsewhere keeps
// its ids. A map bucket that no longer replays is a final refusal.
func TestStageCreateRoom_RereadsTheMapUnderTheLock(t *testing.T) {
	f := newCreateFixture(t)
	web := seat("link-web")
	other := reopenMap(t, f.root)
	if err := other.Retire(testAttemptA); err != nil {
		t.Fatal(err)
	}
	f.wantRetryable("a create after a retire elsewhere", f.create(web, map[string]any{"title": "R"}), stageNotReady)
	if _, err := os.Stat(stageNativeRoomsBucketPath(f.root)); !os.IsNotExist(err) {
		t.Errorf("the refused create wrote the native bucket (%v)", err)
	}
	entries := map[string]string{"cccc03": f.entries["aaaa01"]}
	if err := other.WriteWithAccess(testAttemptB, entries, map[string]StageRoomAccess{"cccc03": {}}, "test"); err != nil {
		t.Fatal(err)
	}
	draw := []string{"cccc03", "ab0001"}
	real := newStageRoomID
	t.Cleanup(func() { newStageRoomID = real })
	newStageRoomID = func() string { id := draw[0]; draw = draw[1:]; return id }
	if id := f.made(web, map[string]any{"title": "R"}, "R", true); id != "ab0001" {
		t.Errorf("create_room gave %s, an id the current map names", id)
	}
	if got := f.rm.CurrentAttempt(); got != testAttemptB {
		t.Errorf("after the create the map is of attempt %q, want the bucket's", got)
	}

	path := stageRoomMapBucketPath(f.root)
	raw, _ := os.ReadFile(path)
	if err := os.WriteFile(path, append(raw, "{\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	f.wantFinal("a create over a damaged map", f.create(web, map[string]any{"title": "R"}), "room records are damaged")
}

// The description says who sees the room and how request_id is used.
func TestStageCreateRoom_Description(t *testing.T) {
	for _, want := range []string{"claude.ai and every connector key link count as one", "fresh random one for each room"} {
		if !strings.Contains(stageCreateRoomDescription, want) {
			t.Errorf("the description does not say %q", want)
		}
	}
}
