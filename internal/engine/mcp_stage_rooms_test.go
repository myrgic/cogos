// mcp_stage_rooms_test.go — native list_rooms: the same visibility as
// attach_room, archived rooms only for a caller already bound to them, bound
// by seat, a read that slides and writes nothing, the limit cap, refusals at
// the door and the scope as for every other stage tool, a real door caller's
// rooms, and its tools/list entry.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// listRoomsRooms is the fixture's Python rooms: each visibility record the
// importer can write (or none), with a last line ts (0: no line). The hidden
// ones carry the newest lines, so ordering by activity cannot hide a leak.
var listRoomsRooms = []struct {
	py, title string
	acc       *StageRoomAccess
	ts        int64
}{
	{"aaaa01", "Open room", &StageRoomAccess{}, 100},
	{"bbbb02", "Chaz private", &StageRoomAccess{Private: true}, 900},
	{"cccc03", "Made by claude-web", &StageRoomAccess{Private: true, CreatedBy: stageClaudeWeb}, 300},
	{"dddd04", "Made by Dot", &StageRoomAccess{Private: true, CreatedBy: "https://chatgpt.com/cog-dot"}, 400},
	{"eeee05", "Archived room", &StageRoomAccess{Archived: true}, 500},
	{"ffff06", "No record", nil, 800},
	{"gggg07", "Archived Chaz private", &StageRoomAccess{Archived: true, Private: true}, 600},
	{"hhhh08", "Archived by claude-web", &StageRoomAccess{Archived: true, Private: true, CreatedBy: stageClaudeWeb}, 700},
	{"iiii09", "", &StageRoomAccess{}, 0},
}

// newListRoomsFixture replaces the sync fixture's map with listRoomsRooms
// and imports one CW- binding on aaaa01 (a bearer id no seat owns).
func newListRoomsFixture(t *testing.T) *syncFixture {
	t.Helper()
	f := newSyncFixture(t)
	entries := map[string]string{}
	access := map[string]StageRoomAccess{}
	for _, r := range listRoomsRooms {
		k, _, err := f.rooms.CreateRoom("lr-"+r.py, r.title, RoomCaller{Actor: "chaz"})
		if err != nil {
			t.Fatal(err)
		}
		if r.ts != 0 {
			lines := []map[string]any{
				{"id": "m-1", "rev": 1, "kind": "me", "by": "chaz", "text": "older", "ts": r.ts - 50},
				{"id": "m-2", "rev": 2, "kind": "cog", "text": "newest", "ts": r.ts},
				{"id": "m-0", "rev": 3, "kind": "sys", "text": "logged late, stamped early", "ts": r.ts - 90},
			}
			if _, err := f.rooms.AppendLines(k, lines, RoomCaller{Admin: true}); err != nil {
				t.Fatal(err)
			}
		}
		entries[r.py] = k
		if r.acc != nil {
			access[r.py] = *r.acc
		}
	}
	f.useRoomMap(entries, access)
	tbl := f.table()
	if _, err := tbl.Import(ConnectorBindingImport{IDHash: tbl.IDHash("CW-AA01"), Room: "aaaa01", LastUsedAt: f.clock()}); err != nil {
		t.Fatal(err)
	}
	return f
}

// useRoomMap writes a fresh room map and wires the backend to it, as
// newSyncFixture does for its one room.
func (f *syncFixture) useRoomMap(entries map[string]string, access map[string]StageRoomAccess) {
	f.t.Helper()
	f.rm = NewStageRoomMap(f.t.TempDir())
	if err := f.rm.WriteWithAccess(testAttemptA, entries, access, "test"); err != nil {
		f.t.Fatal(err)
	}
	f.m.SetStageBackend(&StageBackend{
		Rooms:          f.rooms,
		Bindings:       &stageMappedBindings{bindings: f.table, roomMap: f.rm, rooms: f.rooms, mayWrite: f.own.KernelMayWrite, now: f.clock},
		Attribute:      stageAttributionFromContext,
		KernelMayWrite: f.own.KernelMayWrite,
		Now:            f.clock,
	})
}

func (f *syncFixture) listRooms(ctx context.Context, args map[string]any) string {
	f.t.Helper()
	raw, _ := json.Marshal(args)
	in, err := stageListRoomsArgs(raw)
	if err != nil {
		f.t.Fatalf("list_rooms args %s: %v", raw, err)
	}
	return f.m.stageListRoomsText(ctx, in)
}

type listRoomsOut struct {
	Count     int  `json:"count"`
	Total     int  `json:"total"`
	Truncated bool `json:"truncated"`
	Offset    int  `json:"offset"`
	More      bool `json:"more"`
	Rooms     []struct {
		ID       string `json:"id"`
		Title    string `json:"title"`
		Archived bool   `json:"archived"`
		Bound    bool   `json:"bound"`
		LastTS   *int64 `json:"last_activity_ts"`
	} `json:"rooms"`
	Error string `json:"error"`
}

func decodeListRooms(t *testing.T, s string) listRoomsOut {
	t.Helper()
	var o listRoomsOut
	if err := json.Unmarshal([]byte(s), &o); err != nil {
		t.Fatalf("list_rooms output is not JSON: %v\n%s", err, s)
	}
	if o.Error != "" {
		t.Fatalf("list_rooms refused: %s", s)
	}
	return o
}

// boundOf is each listed room's bound flag for ctx.
func (f *syncFixture) boundOf(ctx context.Context) map[string]bool {
	f.t.Helper()
	out := map[string]bool{}
	for _, r := range decodeListRooms(f.t, f.listRooms(ctx, map[string]any{"include_archived": true})).Rooms {
		out[r.ID] = r.Bound
	}
	return out
}

func listedIDs(o listRoomsOut) string {
	ids := make([]string, 0, len(o.Rooms))
	for _, r := range o.Rooms {
		ids = append(ids, r.ID)
	}
	return strings.Join(ids, ",")
}

// A private room the caller was not handed, and a room with no record, are
// absent from the text entirely, ids and titles included, and not counted.
// What is listed is exactly what attach_room lists, newest activity first.
func TestStageListRooms_VisibleVsHiddenPrivate(t *testing.T) {
	f := newListRoomsFixture(t)
	web := seat("link-web")
	got := f.listRooms(web, map[string]any{})
	o := decodeListRooms(t, got)
	if ids := listedIDs(o); ids != "cccc03,aaaa01,iiii09" {
		t.Fatalf("claude-web sees %s, want cccc03,aaaa01,iiii09\n%s", ids, got)
	}
	if o.Count != 3 || o.Total != 3 || o.Truncated {
		t.Errorf("counts = %+v", o)
	}
	for _, hidden := range []string{"bbbb02", "Chaz private", "dddd04", "Made by Dot", "ffff06", "No record", "gggg07", "eeee05", "hhhh08"} {
		if strings.Contains(got, hidden) {
			t.Errorf("claude-web's list mentions hidden %q: %s", hidden, got)
		}
	}
	if r := o.Rooms[0]; r.Title != "Made by claude-web" || r.Archived || r.Bound || r.LastTS == nil || *r.LastTS != 300 {
		t.Errorf("cccc03 = %+v (want the newest line's ts, 300, even though a later-logged line is older)", r)
	}
	if r := o.Rooms[2]; r.Title != "untitled" || r.LastTS != nil {
		t.Errorf("iiii09 (no title, no lines) = %+v", r)
	}
	if !strings.Contains(got, `"last_activity_ts": null`) {
		t.Errorf("a room with no line must say null: %s", got)
	}

	// The same set attach_room offers.
	attach := f.attach(web, map[string]any{})
	for _, r := range o.Rooms {
		if !strings.Contains(attach, `"id": "`+r.ID+`"`) {
			t.Errorf("list_rooms shows %s, attach_room does not: %s", r.ID, attach)
		}
	}
	if n := strings.Count(attach, `"id": "`); n != len(o.Rooms) {
		t.Errorf("attach_room lists %d rooms, list_rooms %d", n, len(o.Rooms))
	}

	// Dot was handed dddd04, not cccc03.
	if ids := listedIDs(decodeListRooms(t, f.listRooms(dotSeat(), map[string]any{}))); ids != "dddd04,aaaa01,iiii09" {
		t.Errorf("Dot sees %s", ids)
	}
	// A guest, and a caller no door attributed, see nothing, archived or not.
	guest := withStageAttribution(context.Background(), StageAttribution{Guest: "vroku", By: "vroku"})
	for name, ctx := range map[string]context.Context{"guest": guest, "unattributed": context.Background()} {
		for _, arch := range []bool{false, true} {
			if o := decodeListRooms(t, f.listRooms(ctx, map[string]any{"include_archived": arch})); len(o.Rooms) != 0 || o.Total != 0 {
				t.Errorf("%s (include_archived=%v) sees %s", name, arch, listedIDs(o))
			}
		}
	}
}

// withArchived is include_archived=true as FastMCP accepts it.
var withArchived = []map[string]any{{"include_archived": true}, {"include_archived": "true"}, {"include_archived": 1}}

// Archived rooms are left out by default, and include_archived alone adds
// none: an archived room is listed only to a caller that already holds a live
// binding the kernel minted for its own seat on that room (the caller
// stage_sync tells "archived"), and only when the room would be visible to
// that caller unarchived. The binding is required in addition to visibility.
// Once the binding lapses, the room is hidden again.
func TestStageListRooms_ArchivedOnlyForABoundCaller(t *testing.T) {
	f := newListRoomsFixture(t)
	web := seat("link-web")
	archivedNames := []string{"eeee05", "Archived room", "gggg07", "Archived Chaz private", "hhhh08", "Archived by claude-web"}
	noneArchived := func(when string, callers map[string]context.Context) {
		t.Helper()
		for name, ctx := range callers {
			for _, args := range append([]map[string]any{{}, {"include_archived": false}, {"include_archived": "no"}}, withArchived...) {
				got := f.listRooms(ctx, args)
				for _, hidden := range archivedNames {
					if strings.Contains(got, hidden) {
						t.Errorf("%s: %s (args %v) is shown archived %q: %s", when, name, args, hidden, got)
					}
				}
			}
		}
	}
	// No binding: no archived room, whatever the caller or the flag. Dot, with
	// no binding, does not see the archived public room eeee05.
	noneArchived("unbound", map[string]context.Context{"claude-web": web, "Dot": dotSeat(), "claude.ai oauth": claudeOAuthSeat()})
	if ids := listedIDs(decodeListRooms(t, f.listRooms(dotSeat(), map[string]any{"include_archived": true}))); ids != "dddd04,aaaa01,iiii09" {
		t.Errorf("unbound Dot with include_archived: %s, want dddd04,aaaa01,iiii09", ids)
	}

	// claude-web's own seat holds a live minted binding on each archived room
	// (minted while it was live; the room was archived after).
	tbl := f.table()
	ids := map[string]string{}
	for _, py := range []string{"eeee05", "gggg07", "hhhh08"} {
		id, _, err := tbl.Mint(py, "sess-"+py, stageBindingCaller(web))
		if err != nil {
			t.Fatal(err)
		}
		ids[py] = id
	}
	// The default is unchanged.
	if got := listedIDs(decodeListRooms(t, f.listRooms(web, map[string]any{}))); got != "cccc03,aaaa01,iiii09" {
		t.Errorf("bound claude-web, default: %s, want no archived room", got)
	}
	for _, args := range withArchived {
		got := f.listRooms(web, args)
		o := decodeListRooms(t, got)
		if l := listedIDs(o); l != "hhhh08,eeee05,cccc03,aaaa01,iiii09" {
			t.Errorf("bound claude-web, args %v: %s, want hhhh08,eeee05,cccc03,aaaa01,iiii09", args, l)
		}
		for _, r := range o.Rooms {
			want := r.ID == "hhhh08" || r.ID == "eeee05"
			if r.Archived != want || r.Bound != want {
				t.Errorf("%s: archived %v bound %v, want both %v", r.ID, r.Archived, r.Bound, want)
			}
		}
		// gggg07 is Chaz's private room, not handed to claude-web: a binding
		// on it does not make it visible.
		for _, hidden := range []string{"gggg07", "Archived Chaz private", "bbbb02", "ffff06", "dddd04"} {
			if strings.Contains(got, hidden) {
				t.Errorf("a binding admits %s past visibility: %s", hidden, got)
			}
		}
	}
	// These are the callers stage_sync already tells "archived".
	for _, py := range []string{"eeee05", "hhhh08"} {
		if got := f.sync(web, map[string]any{"binding_id": ids[py]}); !strings.Contains(got, "room "+py+" is archived") {
			t.Errorf("stage_sync on %s's binding = %s, want the archived text", py, got)
		}
	}
	// Another seat holds none of those bindings: still nothing archived.
	noneArchived("other seats", map[string]context.Context{"link-b": seat("link-b"), "Dot": dotSeat(), "claude.ai oauth": claudeOAuthSeat()})
	// Archived rooms still cannot be attached.
	if got := f.attach(web, map[string]any{"room": "eeee05"}); !strings.Contains(got, "no room with id 'eeee05'") {
		t.Errorf("attach to a listed archived room = %s", got)
	}
	// The bindings lapse after 24 idle hours: the rooms are hidden again.
	f.advance(ConnectorBindingTTL + time.Second)
	noneArchived("after expiry", map[string]context.Context{"claude-web": web})
}

// bound is true only for a live KB- binding minted for this caller's own
// seat. Two share-link seats with the same legacy claude-web attribution and
// an empty ClientID differ only by seat, and only the one that attached reads
// as bound; the claude.ai OAuth seat (the same attribution, no key link) does
// not, nor Dot. An imported CW- id (a bearer no seat owns) is not anyone's.
func TestStageListRooms_BoundBySeatOnly(t *testing.T) {
	f := newListRoomsFixture(t)
	a, b, oauth := seat("link-a"), seat("link-b"), claudeOAuthSeat()
	ca, cb, co := stageBindingCaller(a), stageBindingCaller(b), stageBindingCaller(oauth)
	if ca.ClientID != "" || cb.ClientID != "" || co.ClientID != "" || ca.Seat == cb.Seat || ca.Seat == co.Seat {
		t.Fatalf("fixture: callers %+v %+v %+v, want empty ClientIDs and distinct seats", ca, cb, co)
	}
	for name, ctx := range map[string]context.Context{"link-a": a, "link-b": b, "claude.ai oauth": oauth} {
		if m := f.boundOf(ctx); m["aaaa01"] {
			t.Errorf("%s: the imported CW- binding on aaaa01 reads as its own", name)
		}
	}

	f.flip()
	if got := f.attach(a, map[string]any{"room": "aaaa01"}); !kbIDRe.MatchString(got) {
		t.Fatalf("link-a attach = %s", got)
	}
	if m := f.boundOf(a); !m["aaaa01"] || m["cccc03"] || m["iiii09"] {
		t.Errorf("link-a bound = %v, want only aaaa01", m)
	}
	for name, ctx := range map[string]context.Context{"link-b": b, "claude.ai oauth": oauth, "Dot": dotSeat()} {
		if m := f.boundOf(ctx); m["aaaa01"] {
			t.Errorf("%s reads link-a's binding as bound: %v", name, m)
		}
	}
}

// list_rooms is a read: called part-way through a binding's TTL it does not
// slide the binding (which then lapses on the TTL counted from the attach),
// and it mints nothing, writes no line and appends no ledger event.
func TestStageListRooms_ReadOnly(t *testing.T) {
	f := newListRoomsFixture(t)
	tbl := f.table()
	// The fixture's table is in memory; give it a ledger handle that counts
	// what it would append.
	events := 0
	tbl.workspaceRoot = t.TempDir()
	tbl.appendEvent = func(string, string, *EventEnvelope) error { events++; return nil }
	lineCounts := func() map[string]int {
		out := map[string]int{}
		for _, py := range f.rm.PythonRoomIDs() {
			k, _ := f.rm.Lookup(py)
			out[py] = len(f.rooms.LineBodies(k))
		}
		return out
	}

	web := seat("link-web")
	f.flip()
	m := kbIDRe.FindStringSubmatch(f.attach(web, map[string]any{"room": "aaaa01"}))
	if m == nil {
		t.Fatal("attach minted no binding")
	}
	id := m[1]
	if events == 0 {
		t.Fatal("the mint appended no ledger event: the counting handle is not wired")
	}
	evBefore, rowsBefore, linesBefore := events, tbl.Len(), lineCounts()

	// Part-way through the TTL, every kind of caller lists, repeatedly.
	f.advance(ConnectorBindingTTL / 2)
	callers := []context.Context{web, seat("link-b"), dotSeat(), claudeOAuthSeat(), context.Background()}
	for i := 0; i < 3; i++ {
		for _, ctx := range callers {
			f.listRooms(ctx, map[string]any{})
			f.listRooms(ctx, map[string]any{"include_archived": true})
		}
	}
	if !f.boundOf(web)["aaaa01"] {
		t.Fatal("the binding is not live half-way through its TTL")
	}
	if events != evBefore || tbl.Len() != rowsBefore {
		t.Fatalf("list_rooms wrote: ledger events %d -> %d, rows %d -> %d", evBefore, events, rowsBefore, tbl.Len())
	}
	if got := lineCounts(); fmt.Sprint(got) != fmt.Sprint(linesBefore) {
		t.Fatalf("list_rooms changed a room's lines: %v -> %v", linesBefore, got)
	}

	// Past the TTL counted from the attach. Had list_rooms slid the binding,
	// it would still be live.
	f.advance(ConnectorBindingTTL/2 + time.Second)
	if b, why := tbl.Explain(id, stageBindingCaller(web)); b != nil || why.Reason != ConnectorBindingRefusedExpired {
		t.Errorf("binding after the TTL from attach: %+v %+v, want expired (list_rooms must not slide it)", b, why)
	}
	if f.boundOf(web)["aaaa01"] {
		t.Error("an expired binding reads as bound")
	}
	if events != evBefore {
		t.Errorf("list_rooms appended %d ledger events", events-evBefore)
	}
}

// A mapped room whose kernel room is missing (no Spec) is skipped without an
// error; the rest are listed and counted as usual.
func TestStageListRooms_MissingKernelRoomSkipped(t *testing.T) {
	f := newSyncFixture(t)
	k, _, err := f.rooms.CreateRoom("ms-here", "Still here", RoomCaller{Actor: "chaz"})
	if err != nil {
		t.Fatal(err)
	}
	const gone = "no-such-kernel-room"
	if _, ok := f.rooms.Spec(gone); ok {
		t.Fatalf("fixture: %s exists", gone)
	}
	f.useRoomMap(map[string]string{"aaaa11": k, "bbbb22": gone}, map[string]StageRoomAccess{"aaaa11": {}, "bbbb22": {}})
	for _, args := range []map[string]any{{}, {"include_archived": true}} {
		got := f.listRooms(seat("link-web"), args)
		o := decodeListRooms(t, got)
		if listedIDs(o) != "aaaa11" || o.Total != 1 || o.Count != 1 || strings.Contains(got, "bbbb22") {
			t.Errorf("args %v: %s, want aaaa11 alone", args, got)
		}
	}
}

// A line's ts is read as stageLineRev reads a rev: a fractional value is no
// ts, rather than being cut to whole seconds.
func TestStageLineTS_MatchesStageLineRev(t *testing.T) {
	for _, tc := range []struct {
		v    any
		want int64
		ok   bool
	}{
		{1794180000, 1794180000, true}, {int64(7), 7, true}, {1794180000.0, 1794180000, true},
		{json.Number("1794180000"), 1794180000, true}, {json.Number("1794180000.0"), 1794180000, true},
		{1794180000.5, 0, false}, {json.Number("1794180000.5"), 0, false},
		{math.NaN(), 0, false}, {math.Inf(1), 0, false}, {"1794180000", 0, false}, {nil, 0, false},
	} {
		got, ok := stageLineTS(tc.v)
		if got != tc.want || ok != tc.ok {
			t.Errorf("stageLineTS(%#v) = %d %v, want %d %v", tc.v, got, ok, tc.want, tc.ok)
		}
		if _, isNum := tc.v.(string); !isNum && tc.v != nil {
			if _, revOK := stageLineRev(tc.v); revOK != ok {
				t.Errorf("%#v: stageLineTS ok %v, stageLineRev ok %v", tc.v, ok, revOK)
			}
		}
	}
}

func (m *StageRoomMap) mustLookup(t *testing.T, py string) string {
	t.Helper()
	k, ok := m.Lookup(py)
	if !ok {
		t.Fatalf("room %s is not mapped", py)
	}
	return k
}

// limit defaults to 50 and is capped at 50; total and truncated say what was
// cut. Arguments are read the way FastMCP reads them.
func TestStageListRooms_LimitCap(t *testing.T) {
	f := newSyncFixture(t)
	const n = stageListRoomsMax + 5
	entries := map[string]string{}
	access := map[string]StageRoomAccess{}
	for i := 0; i < n; i++ {
		py := fmt.Sprintf("cap%03d", i)
		k, _, err := f.rooms.CreateRoom("cap-"+py, "Room "+py, RoomCaller{Actor: "chaz"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.rooms.AppendLines(k, []map[string]any{{"id": "m-1", "rev": 1, "kind": "me", "text": "x", "ts": 1000 + i}}, RoomCaller{Admin: true}); err != nil {
			t.Fatal(err)
		}
		entries[py], access[py] = k, StageRoomAccess{}
	}
	f.useRoomMap(entries, access)
	web := seat("link-web")
	for _, tc := range []struct {
		limit any
		want  int
	}{
		{nil, stageListRoomsMax}, {1000, stageListRoomsMax}, {"1_000", stageListRoomsMax}, {"10**30", -1},
		{0, stageListRoomsMax}, {3, 3}, {"2", 2}, {-4, 1}, {true, 1}, {2.0, 2},
	} {
		args := map[string]any{}
		if tc.limit != nil {
			args["limit"] = tc.limit
		}
		raw, _ := json.Marshal(args)
		in, err := stageListRoomsArgs(raw)
		if tc.want < 0 {
			if err == nil {
				t.Errorf("limit %v accepted", tc.limit)
			}
			continue
		}
		if err != nil {
			t.Errorf("limit %v: %v", tc.limit, err)
			continue
		}
		o := decodeListRooms(t, f.m.stageListRoomsText(web, in))
		if o.Count != tc.want || len(o.Rooms) != tc.want || o.Total != n || o.Truncated != (tc.want < n) {
			t.Errorf("limit %v: count %d rooms %d total %d truncated %v, want %d of %d", tc.limit, o.Count, len(o.Rooms), o.Total, o.Truncated, tc.want, n)
		}
		if len(o.Rooms) > 0 && o.Rooms[0].ID != fmt.Sprintf("cap%03d", n-1) {
			t.Errorf("limit %v: first room %s, want the newest", tc.limit, o.Rooms[0].ID)
		}
	}
	for _, bad := range []string{`{"include_archived": "maybe"}`, `{"include_archived": null}`, `{"limit": 1.5}`, `{"limit": null}`, `[1]`} {
		if _, err := stageListRoomsArgs(json.RawMessage(bad)); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// Paged by offset, list_rooms gives every room the caller may see once, in one
// order (newest activity first, ties by id) that is the same on every walk and
// at every page size, and never a hidden one. Most rooms here share a ts, or
// have no line, so an order left to chance would repeat or lose one.
func TestStageListRooms_OffsetPagesReachEveryRoomOnce(t *testing.T) {
	f := newSyncFixture(t)
	const n = 2*stageListRoomsMax + 7
	entries := map[string]string{}
	access := map[string]StageRoomAccess{}
	var byTS [3][]string // rooms by ts: 2000, 1000, none
	add := func(py string, acc StageRoomAccess, ts int) {
		k, _, err := f.rooms.CreateRoom("pg-"+py, "Room "+py, RoomCaller{Actor: "chaz"})
		if err != nil {
			t.Fatal(err)
		}
		if ts != 0 {
			if _, err := f.rooms.AppendLines(k, []map[string]any{{"id": "m-1", "rev": 1, "kind": "me", "text": "x", "ts": ts}}, RoomCaller{Admin: true}); err != nil {
				t.Fatal(err)
			}
		}
		entries[py], access[py] = k, acc
	}
	for i := 0; i < n; i++ {
		py, b := fmt.Sprintf("pg%03d", i), i%3
		add(py, StageRoomAccess{}, []int{2000, 1000, 0}[b])
		byTS[b] = append(byTS[b], py)
	}
	// Hidden rooms with the newest lines: they must not take a place in a page.
	add("hidden-private", StageRoomAccess{Private: true}, 9000)
	add("hidden-archived", StageRoomAccess{Archived: true}, 9001)
	f.useRoomMap(entries, access)
	want := strings.Join(append(append(append([]string{}, byTS[0]...), byTS[1]...), byTS[2]...), ",")

	web := seat("link-web")
	for _, limit := range []int{0, 50, 13, 1} { // 0 is the default, 50
		var ids []string
		for offset, pages := 0, 0; ; pages++ {
			if pages > n {
				t.Fatalf("limit %d: no last page", limit)
			}
			got := f.listRooms(web, map[string]any{"limit": limit, "offset": offset})
			o := decodeListRooms(t, got)
			if strings.Contains(got, "hidden-") {
				t.Fatalf("limit %d offset %d shows a hidden room: %s", limit, offset, got)
			}
			if o.Total != n || o.Offset != offset || o.Count != len(o.Rooms) || o.Truncated != (o.Count < n) || o.More != (offset+o.Count < n) {
				t.Fatalf("limit %d offset %d: count %d of %d, total %d offset %d truncated %v more %v",
					limit, offset, o.Count, len(o.Rooms), o.Total, o.Offset, o.Truncated, o.More)
			}
			for _, r := range o.Rooms {
				ids = append(ids, r.ID)
			}
			offset += o.Count
			if !o.More {
				break
			}
		}
		if got := strings.Join(ids, ","); got != want {
			t.Errorf("limit %d walks\n%s\nwant\n%s", limit, got, want)
		}
	}
	// Past the end: an empty page, not an error.
	if o := decodeListRooms(t, f.listRooms(web, map[string]any{"offset": 100000})); o.Count != 0 || len(o.Rooms) != 0 || o.More || o.Offset != n || o.Total != n {
		t.Errorf("past the end = %+v", o)
	}
	// A guest and an unattributed caller page through nothing.
	guest := withStageAttribution(context.Background(), StageAttribution{Guest: "guest", By: "guest"})
	for name, ctx := range map[string]context.Context{"guest": guest, "unattributed": context.Background()} {
		if o := decodeListRooms(t, f.listRooms(ctx, map[string]any{"offset": 3})); o.Total != 0 || o.Count != 0 || o.More || o.Offset != 0 {
			t.Errorf("%s = %+v", name, o)
		}
	}
	// offset is read as list_files reads it.
	for raw, want := range map[string]int{`{}`: 0, `{"offset": -4}`: 0, `{"offset": "60"}`: 60, `{"offset": 51.0}`: 51, `{"offset": 1e9}`: maxRoomMetaFiles} {
		if in, err := stageListRoomsArgs(json.RawMessage(raw)); err != nil || in.Offset != want || in.Limit != stageListRoomsMax {
			t.Errorf("args %s = %+v, %v; want offset %d", raw, in, err, want)
		}
	}
	for _, bad := range []string{`{"offset": null}`, `{"offset": 1.5}`, `{"offset": "next"}`} {
		if _, err := stageListRoomsArgs(json.RawMessage(bad)); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// Unwired, list_rooms answers the not-ready text as attach_room does; with
// no map written it lists no room.
func TestStageListRooms_NotReadyAndEmpty(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	in, _ := stageListRoomsArgs(nil)
	if got := m.stageListRoomsText(seat("link-web"), in); got != stageErr(stageNotReady, true) {
		t.Errorf("unwired list_rooms = %s", got)
	}
	f := newSyncFixture(t)
	f.rm = NewStageRoomMap(t.TempDir())
	f.m.SetStageBackend(&StageBackend{
		Rooms: f.rooms, Bindings: &stageMappedBindings{bindings: f.table, roomMap: f.rm, rooms: f.rooms},
		Attribute: stageAttributionFromContext, KernelMayWrite: f.own.KernelMayWrite,
	})
	if got := f.listRooms(seat("link-web"), map[string]any{"include_archived": true}); got != `{"count": 0, "total": 0, "truncated": false, "offset": 0, "more": false, "rooms": []}` {
		t.Errorf("list_rooms with no map = %s", got)
	}
}

// A caller outside the stage set (an unknown set name) cannot reach
// list_rooms, and is told so exactly as for attach_room.
func TestStageListRooms_WrongScopeRefusedLikeOtherTools(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	for _, set := range []string{"bogus", "operator"} {
		sess := connectAs(t, srv.URL, strp(set))
		_, errList := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_rooms", Arguments: map[string]any{}})
		_, errAttach := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "attach_room", Arguments: map[string]any{}})
		if errList == nil || errAttach == nil {
			t.Fatalf("set %q: list_rooms err %v, attach_room err %v; want both refused", set, errList, errAttach)
		}
		if !strings.Contains(errList.Error(), "unknown tool") ||
			strings.ReplaceAll(errList.Error(), "list_rooms", "TOOL") != strings.ReplaceAll(errAttach.Error(), "attach_room", "TOOL") {
			t.Errorf("set %q: list_rooms refused as %q, attach_room as %q", set, errList, errAttach)
		}
	}
}

// On the OAuth door, a call with no token, a dead token or a token without
// the mcp:connector scope is refused before any tool runs, byte for byte as
// for attach_room; a good token reaches list_rooms.
func TestStageListRooms_DoorRefusesLikeOtherTools(t *testing.T) {
	e := newOAuthDoorEnv(t, nil)
	good := e.signIn(stageOAuthDotClient, doorChatGPTCB, testVerifier)
	g, err := e.s.oauth.CreateGrant(OAuthGrantInput{ClientID: stageOAuthDotClient, Resource: doorResource, Scope: []string{"other:scope"},
		Actor: oauthActor, Delegate: oauthDelegate,
		Consent: OAuthConsent{RequestID: "req-door", ApprovedVia: OAuthApprovedViaPairedDevice, ApproverDevice: sha256Hex(doorDeviceCook)}})
	if err != nil {
		t.Fatal(err)
	}
	p, err := e.s.oauth.IssueTokens(g.GrantID)
	if err != nil {
		t.Fatal(err)
	}
	call := func(tool string) string {
		return `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"` + tool + `","arguments":{}}}`
	}
	for _, tc := range []struct {
		name, auth string
		code       int
	}{
		{"no token", "", 401},
		{"unknown token", "Bearer cgat_Zq9XvK2mLw7RtB4nYc8HdP3sFg6JaE1uVo5TiN0xQzW", 401},
		{"no mcp:connector scope", "Bearer " + p.AccessToken, 403},
	} {
		hdr := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
		if tc.auth != "" {
			hdr["Authorization"] = tc.auth
		}
		lc, lb, lh := e.do("POST", "/mcp", hdr, call("list_rooms"))
		ac, ab, ah := e.do("POST", "/mcp", hdr, call("attach_room"))
		if lc != tc.code || lc != ac || lb != ab || lh.Get("WWW-Authenticate") != ah.Get("WWW-Authenticate") {
			t.Errorf("%s: list_rooms %d %q %q; attach_room %d %q %q; want both %d", tc.name,
				lc, lb, lh.Get("WWW-Authenticate"), ac, ab, ah.Get("WWW-Authenticate"), tc.code)
		}
	}
	sess, tools := e.connect(good.AccessToken)
	if !hasTool(tools, "list_rooms") {
		t.Fatalf("list_rooms is not on the OAuth door's catalog")
	}
	res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_rooms", Arguments: map[string]any{}})
	if err != nil || res.IsError || len(res.Content) != 1 {
		t.Fatalf("list_rooms through the door: %v %+v", err, res)
	}
	if txt := res.Content[0].(*mcp.TextContent).Text; !strings.Contains(txt, `"rooms": []`) {
		t.Errorf("list_rooms with no map = %s", txt)
	}
}

// Through the real OAuth door, with a room map written into the server's own
// map and rooms in its own board (the production backend, not a test one),
// each signed-in client is listed exactly the rooms its attribution admits:
// Dot its own private room, claude.ai the one made by claude-web, both the
// public room, and neither Chaz's private room or the archived one.
func TestStageListRooms_OAuthDoorListsTheCallersRooms(t *testing.T) {
	e := newOAuthDoorEnv(t, nil)
	rb := e.s.roomBoard
	if err := rb.ConfigureNodeKey(newRoomStoreFixture(t).certDir); err != nil {
		t.Fatal(err)
	}
	entries := map[string]string{}
	access := map[string]StageRoomAccess{}
	for _, r := range []struct {
		py, title string
		acc       StageRoomAccess
	}{
		{"d0a001", "Door open", StageRoomAccess{}},
		{"d0a002", "Door Dot private", StageRoomAccess{Private: true, CreatedBy: stageOAuthDotClient}},
		{"d0a003", "Door claude-web private", StageRoomAccess{Private: true, CreatedBy: stageClaudeWeb}},
		{"d0a004", "Door Chaz private", StageRoomAccess{Private: true}},
		{"d0a005", "Door archived", StageRoomAccess{Archived: true}},
	} {
		k, _, err := rb.CreateRoom("door-"+r.py, r.title, RoomCaller{Actor: "chaz"})
		if err != nil {
			t.Fatal(err)
		}
		entries[r.py], access[r.py] = k, r.acc
	}
	if err := e.s.StageRoomMap().WriteWithAccess(testAttemptA, entries, access, "test"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, client, redirect, verifier, want string
	}{
		{"Cog Dot", stageOAuthDotClient, doorChatGPTCB, testVerifier, "d0a001,d0a002"},
		{"claude.ai", stageOAuthClaudeAIClient, doorClaudeCB, doorVerifierAlt, "d0a001,d0a003"},
	} {
		tok := e.signIn(tc.client, tc.redirect, tc.verifier)
		sess, _ := e.connect(tok.AccessToken)
		for _, arch := range []bool{false, true} {
			res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_rooms", Arguments: map[string]any{"include_archived": arch}})
			if err != nil || res.IsError || len(res.Content) != 1 {
				t.Fatalf("%s: list_rooms through the door: %v %+v", tc.name, err, res)
			}
			txt := res.Content[0].(*mcp.TextContent).Text
			if got := listedIDs(decodeListRooms(t, txt)); got != tc.want {
				t.Errorf("%s (include_archived=%v): %s, want %s\n%s", tc.name, arch, got, tc.want, txt)
			}
			for _, hidden := range []string{"d0a004", "Door Chaz private", "d0a005", "Door archived"} {
				if strings.Contains(txt, hidden) {
					t.Errorf("%s (include_archived=%v) is shown %q: %s", tc.name, arch, hidden, txt)
				}
			}
		}
	}
}

// tools/list shows list_rooms on the stage set, read-only, with its schema.
func TestStageListRooms_ToolsList(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	var tool *mcp.Tool
	for _, tl := range listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))) {
		if tl.Name == "list_rooms" {
			tool = tl
		}
	}
	if tool == nil {
		t.Fatal("list_rooms is not listed for the stage set")
	}
	a := tool.Annotations
	if a == nil || !a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint || a.Title != "List stage rooms" || tool.Title != "List stage rooms" {
		t.Errorf("annotations = %+v", a)
	}
	got := asJSONValue(t, tool)
	b, _ := json.Marshal(got.(map[string]any)["inputSchema"])
	if want := `{"properties":{"include_archived":{"default":false,"title":"Include Archived","type":"boolean"},"limit":{"default":50,"title":"Limit","type":"integer"},"offset":{"default":0,"title":"Offset","type":"integer"}},"title":"list_roomsArguments","type":"object"}`; string(b) != want {
		t.Errorf("inputSchema = %s\nwant %s", b, want)
	}
	b, _ = json.Marshal(got.(map[string]any)["outputSchema"])
	if want := `{"properties":{"result":{"title":"Result","type":"string"}},"required":["result"],"title":"list_roomsOutput","type":"object"}`; string(b) != want {
		t.Errorf("outputSchema = %s", b)
	}
	if !strings.Contains(tool.Description, "Read-only") || !strings.Contains(tool.Description, "include_archived") {
		t.Errorf("description = %q", tool.Description)
	}
}
