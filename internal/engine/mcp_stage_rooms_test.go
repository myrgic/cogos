// mcp_stage_rooms_test.go — native list_rooms: the same visibility as
// attach_room, archived rooms only on request, the limit cap, refusals at
// the door and the scope as for every other stage tool, and its tools/list
// entry.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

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
	f.rm = NewStageRoomMap(t.TempDir())
	if err := f.rm.WriteWithAccess(testAttemptA, entries, access, "test"); err != nil {
		t.Fatal(err)
	}
	f.m.SetStageBackend(&StageBackend{
		Rooms:          f.rooms,
		Bindings:       &stageMappedBindings{bindings: f.table, roomMap: f.rm, rooms: f.rooms, mayWrite: f.own.KernelMayWrite, now: f.clock},
		Attribute:      stageAttributionFromContext,
		KernelMayWrite: f.own.KernelMayWrite,
		Now:            f.clock,
	})
	tbl := f.table()
	if _, err := tbl.Import(ConnectorBindingImport{IDHash: tbl.IDHash("CW-AA01"), Room: "aaaa01", LastUsedAt: f.clock()}); err != nil {
		t.Fatal(err)
	}
	return f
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

// Archived rooms are left out by default. include_archived adds those the
// same rule admits (a public one, a private one handed to this caller) and
// never a private archived room the caller was not handed.
func TestStageListRooms_ArchivedOnlyOnRequest(t *testing.T) {
	f := newListRoomsFixture(t)
	web := seat("link-web")
	for _, args := range []map[string]any{{}, {"include_archived": false}, {"include_archived": "no"}} {
		if ids := listedIDs(decodeListRooms(t, f.listRooms(web, args))); ids != "cccc03,aaaa01,iiii09" {
			t.Errorf("args %v: %s, want no archived room", args, ids)
		}
	}
	for _, args := range []map[string]any{{"include_archived": true}, {"include_archived": "true"}, {"include_archived": 1}} {
		got := f.listRooms(web, args)
		o := decodeListRooms(t, got)
		if ids := listedIDs(o); ids != "hhhh08,eeee05,cccc03,aaaa01,iiii09" {
			t.Errorf("args %v: %s, want hhhh08,eeee05,cccc03,aaaa01,iiii09", args, ids)
		}
		for _, r := range o.Rooms {
			if want := r.ID == "hhhh08" || r.ID == "eeee05"; r.Archived != want {
				t.Errorf("%s archived = %v", r.ID, r.Archived)
			}
		}
		for _, hidden := range []string{"gggg07", "bbbb02", "ffff06", "dddd04"} {
			if strings.Contains(got, hidden) {
				t.Errorf("include_archived leaks %s: %s", hidden, got)
			}
		}
	}
	// Dot is handed neither archived private room.
	if ids := listedIDs(decodeListRooms(t, f.listRooms(dotSeat(), map[string]any{"include_archived": true}))); ids != "eeee05,dddd04,aaaa01,iiii09" {
		t.Errorf("Dot with archived: %s", ids)
	}
	// Archived rooms still cannot be attached.
	if got := f.attach(web, map[string]any{"room": "eeee05"}); !strings.Contains(got, "no room with id 'eeee05'") {
		t.Errorf("attach to a listed archived room = %s", got)
	}
}

// bound is true only for a live KB- binding minted for this caller's own
// seat; an imported CW- id (a bearer no seat owns) and another seat's binding
// are not. Listing writes nothing: no binding, line or slide.
func TestStageListRooms_BoundAndReadOnly(t *testing.T) {
	f := newListRoomsFixture(t)
	web := seat("link-web")
	tbl := f.table()
	lines := len(f.rooms.LineBodies(f.rm.mustLookup(t, "aaaa01")))
	before := tbl.Len()
	for i := 0; i < 3; i++ {
		f.listRooms(web, map[string]any{"include_archived": true})
		f.listRooms(dotSeat(), map[string]any{})
	}
	if tbl.Len() != before || len(f.rooms.LineBodies(f.rm.mustLookup(t, "aaaa01"))) != lines {
		t.Fatal("list_rooms changed the binding table or a room")
	}
	if o := decodeListRooms(t, f.listRooms(web, map[string]any{})); o.Rooms[1].ID != "aaaa01" || o.Rooms[1].Bound {
		t.Errorf("an imported CW- binding must not read as this seat's: %+v", o.Rooms[1])
	}

	f.flip()
	if got := f.attach(dotSeat(), map[string]any{"room": "aaaa01"}); !kbIDRe.MatchString(got) {
		t.Fatalf("Dot attach = %s", got)
	}
	bound := func(ctx context.Context) map[string]bool {
		out := map[string]bool{}
		for _, r := range decodeListRooms(t, f.listRooms(ctx, map[string]any{})).Rooms {
			out[r.ID] = r.Bound
		}
		return out
	}
	if b := bound(dotSeat()); !b["aaaa01"] || b["dddd04"] || b["iiii09"] {
		t.Errorf("Dot bound = %v, want only aaaa01", b)
	}
	if b := bound(web); b["aaaa01"] || b["cccc03"] {
		t.Errorf("claude-web bound = %v, want none (Dot's binding is not its)", b)
	}
	// The binding lapses after 24 idle hours; it is then not live.
	f.advance(ConnectorBindingTTL + 1)
	if b := bound(dotSeat()); b["aaaa01"] {
		t.Errorf("an expired binding reads as live: %v", b)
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
	f.rm = NewStageRoomMap(t.TempDir())
	if err := f.rm.WriteWithAccess(testAttemptA, entries, access, "test"); err != nil {
		t.Fatal(err)
	}
	f.m.SetStageBackend(&StageBackend{
		Rooms:          f.rooms,
		Bindings:       &stageMappedBindings{bindings: f.table, roomMap: f.rm, rooms: f.rooms, mayWrite: f.own.KernelMayWrite, now: f.clock},
		Attribute:      stageAttributionFromContext,
		KernelMayWrite: f.own.KernelMayWrite,
	})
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
	if got := f.listRooms(seat("link-web"), map[string]any{"include_archived": true}); got != `{"count": 0, "total": 0, "truncated": false, "rooms": []}` {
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
	if want := `{"properties":{"include_archived":{"default":false,"title":"Include Archived","type":"boolean"},"limit":{"default":50,"title":"Limit","type":"integer"}},"title":"list_roomsArguments","type":"object"}`; string(b) != want {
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
