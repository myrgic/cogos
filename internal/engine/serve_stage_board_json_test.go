package engine

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
)

// boardJSONFixture is a server whose room board holds one mirrored Stage room
// ("a1b2c3") with items written the way board_sync.py writes them, keys
// imported the way keys_sync.py imports them, and the Stage listener in front
// of a stub Python Stage with the board reads owned.
type boardJSONFixture struct {
	srv  *Server
	h    http.Handler
	g    *stageGuard
	hits func() int64
	ids  map[string]string // stage id -> kernel id
	room string            // kernel room id
}

const (
	boardOwnerKey  = "owner-key-a1b2c3"
	boardMemberKey = "member-key-a1b2c3"
	boardHomeKey   = "home-key-owner"
	boardOrphanKey = "owner-key-abc999" // a held key whose room is not in the kernel
	boardDeviceKey = "device-key-1"
)

func newBoardJSONFixture(t *testing.T, owned []string) *boardJSONFixture {
	t.Helper()
	srv := newTestServer(t)
	f := newRoomStoreFixture(t)
	if err := srv.roomBoard.ConfigureNodeKey(f.certDir); err != nil {
		t.Fatalf("ConfigureNodeKey: %v", err)
	}
	roomID, _, err := srv.roomBoard.CreateRoom("a1b2c3", "Test room", RoomCaller{Actor: "chaz"})
	if err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}
	fx := &boardJSONFixture{srv: srv, ids: map[string]string{}, room: roomID}

	// Items in the Stage's insertion order, encoded as board_sync.encode_item
	// does: strings as is, everything else as JSON text, empty values dropped.
	fx.create(t, "b-aaa111", map[string]any{
		"section": "tasks", "text": "first task", "stage_author": "cog", "state": "queued",
		"ts": "1733700000", "created": "1733700000",
		"by": `{"role":"front","session":"s1"}`, "turn": "7",
		"executor": `["claude","haiku"]`, "brief": "do the thing",
	})
	fx.create(t, "b-bbb222", map[string]any{
		"section": "tasks", "text": "reported, not read", "stage_author": "cog", "state": "reported",
		"ts": "1733700100", "created": "1733700100",
	})
	fx.create(t, "b-ccc333", map[string]any{
		"section": "tasks", "text": "reported and read", "stage_author": "cog", "state": "reported",
		"ts": "1733700200", "created": "1733700200", "collected": "1733700300", "collected_by": "front",
	})
	fx.create(t, "b-ddd444", map[string]any{
		"section": "questions", "text": "a question?", "stage_author": "cog", "state": "open",
		"ts": "1733700400", "options": `["yes","no"]`, "unread": "true", "level": "warn",
	})
	fx.create(t, "b-eee555", map[string]any{
		"section": "notes", "text": "[draft] not json", "author": "dropped by the kernel", "ts": "1733700500",
		"notes": "not json at all",
	})
	fx.create(t, "b-fff666", map[string]any{
		"section": "tasks", "text": "removed", "stage_author": "cog", "state": "done", "ts": "1733700600",
	})
	// A set after create (board_sync's set op sends only the changed fields;
	// "" clears one) and an archive (remove / clear-done).
	fx.op(t, "set", "b-aaa111", map[string]any{"state": "running", "brief": ""})
	fx.op(t, "archive", "b-fff666", map[string]any{"closure": "done"})

	links := srv.shareLinks
	imp := func(token, surface, roomID, actor string) {
		t.Helper()
		in := ShareLinkImport{
			Kind: ShareLinkKindShare, Surface: surface, Actor: actor, Role: "owner",
			Room: roomID, Scope: []string{"stage:room:" + roomID}, IntegrityHash: sha256Hex(token),
			Confessed: "pre-B0",
		}
		if roomID == "" {
			in.Scope = []string{"stage:home"}
		}
		if _, err := links.Import(in, ""); err != nil {
			t.Fatalf("import %s: %v", surface, err)
		}
	}
	imp(boardOwnerKey, "stage/room/a1b2c3/owner", "a1b2c3", "chaz")
	imp(boardMemberKey, "stage/room/a1b2c3/member/guest1", "a1b2c3", "guest1")
	imp(boardHomeKey, "stage/home/chaz", "", "chaz")
	imp(boardOrphanKey, "stage/room/abc999/owner", "abc999", "chaz")

	up, hits := ownedUpstream(t)
	h, g, err := newStageUIHandlerG(StageUIConfig{
		Upstream:     up.URL,
		ownedSet:     newStageUIOwnedSet(owned),
		kernelRoutes: srv.stageUIKernelRoutes(),
	})
	if err != nil {
		t.Fatalf("newStageUIHandlerG: %v", err)
	}
	srv.stageUIMu.Lock()
	srv.stageUIGuard = g
	srv.stageUIMu.Unlock()
	fx.h, fx.g, fx.hits = h, g, hits.Load
	return fx
}

func (fx *boardJSONFixture) create(t *testing.T, stageID string, fields map[string]any) {
	t.Helper()
	fields[stageBoardStageIDField] = stageID
	_, it, err := fx.srv.roomBoard.ApplyOp(fx.room, "create", "", fields, RoomCaller{Admin: true})
	if err != nil {
		t.Fatalf("create %s: %v", stageID, err)
	}
	fx.ids[stageID] = it.ID
}

// op writes a set (one item.set entry per field, as the kernel admits them)
// or an archive on a Stage item.
func (fx *boardJSONFixture) op(t *testing.T, op, stageID string, fields map[string]any) {
	t.Helper()
	bodies := []map[string]any{fields}
	if op == "set" {
		bodies = nil
		for k, v := range fields {
			bodies = append(bodies, map[string]any{"field": k, "value": v})
		}
	}
	for _, b := range bodies {
		if _, _, err := fx.srv.roomBoard.ApplyOp(fx.room, op, fx.ids[stageID], b, RoomCaller{Admin: true}); err != nil {
			t.Fatalf("%s %s: %v", op, stageID, err)
		}
	}
}

var boardJSONOwned = []string{"/r/*/board.json", "/k/*/board.json"}

func decodeBoardJSON(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode: %v (%q)", err, body)
	}
	return out
}

// The answer is the Python Stage's board.json for the same cache: the live
// items in insertion order, fields decoded as the Stage stored them, the Stage
// id as id, the tasks counts, the room title.
func TestStageBoardJSONMatchesStageShape(t *testing.T) {
	fx := newBoardJSONFixture(t, boardJSONOwned)
	rec := ownedRequest(t, fx.h, http.MethodGet, "/r/"+boardOwnerKey+"/board.json", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
	if ct, cc := rec.Header().Get("Content-Type"), rec.Header().Get("Cache-Control"); ct != "application/json" || cc != "no-store" {
		t.Fatalf("headers: content-type %q cache-control %q", ct, cc)
	}
	if fx.hits() != 0 {
		t.Fatalf("the Python Stage was asked %d times; want the kernel to answer", fx.hits())
	}
	got := decodeBoardJSON(t, rec.Body.Bytes())

	want := decodeBoardJSON(t, []byte(`{
	  "title": "Test room",
	  "ok": true,
	  "items": [
	    {"id": "b-aaa111", "section": "tasks", "text": "first task", "author": "cog", "state": "running",
	     "ts": 1733700000, "created": 1733700000, "by": {"role": "front", "session": "s1"}, "turn": 7,
	     "executor": ["claude", "haiku"]},
	    {"id": "b-bbb222", "section": "tasks", "text": "reported, not read", "author": "cog", "state": "reported",
	     "ts": 1733700100, "created": 1733700100},
	    {"id": "b-ccc333", "section": "tasks", "text": "reported and read", "author": "cog", "state": "reported",
	     "ts": 1733700200, "created": 1733700200, "collected": 1733700300, "collected_by": "front"},
	    {"id": "b-ddd444", "section": "questions", "text": "a question?", "author": "cog", "state": "open",
	     "ts": 1733700400, "options": ["yes", "no"], "unread": true, "level": "warn"},
	    {"id": "b-eee555", "section": "notes", "text": "[draft] not json", "ts": 1733700500,
	     "notes": "not json at all"}
	  ],
	  "counts": {"queued": 0, "running": 1, "done": 0, "blocked": 0, "reported": 1, "processed": 0,
	             "waiting": 0, "stalled": 0, "killed": 0}
	}`))
	if !reflect.DeepEqual(got, want) {
		gb, _ := json.MarshalIndent(got, "", " ")
		t.Fatalf("board.json differs from the Stage's shape:\n%s", gb)
	}
	// Top-level key order follows the Stage's (title, ok, items, counts).
	if b := rec.Body.String(); len(b) < 9 || b[:9] != `{"title":` {
		t.Fatalf("body starts %q; want the title first", b[:min(len(b), 20)])
	}
}

// A member's own key opens the room as the owner's does, and /k/ is the same
// read as /r/.
func TestStageBoardJSONMemberKeyAndKClass(t *testing.T) {
	fx := newBoardJSONFixture(t, boardJSONOwned)
	a := ownedRequest(t, fx.h, http.MethodGet, "/r/"+boardOwnerKey+"/board.json", nil)
	for _, p := range []string{"/r/" + boardMemberKey + "/board.json", "/k/" + boardOwnerKey + "/board.json"} {
		b := ownedRequest(t, fx.h, http.MethodGet, p, nil)
		if b.Code != http.StatusOK || b.Body.String() != a.Body.String() {
			t.Fatalf("%s: got %d, body differs from the owner's /r/ read", p, b.Code)
		}
	}
}

// Every key that does not open a room gets the Stage's own 404, and only a
// guess counts toward the lockout (a home key does not, K07).
func TestStageBoardJSONRefusals(t *testing.T) {
	fx := newBoardJSONFixture(t, boardJSONOwned)
	tunnel := map[string]string{"Cf-Connecting-Ip": "203.0.113.9"}
	for _, tc := range []struct {
		key   string
		count bool
	}{
		{"no-such-key", true},
		{"a1b2c3", true}, // a room id is not a key
		{boardDeviceKey, true},
		{boardHomeKey, false},
	} {
		before := boardMisses(fx.g, "203.0.113.9")
		rec := ownedRequest(t, fx.h, http.MethodGet, "/r/"+tc.key+"/board.json", tunnel)
		if rec.Code != http.StatusNotFound || rec.Body.String() != "not found" {
			t.Fatalf("%s: got %d %q; want the Stage's 404", tc.key, rec.Code, rec.Body.String())
		}
		after := boardMisses(fx.g, "203.0.113.9")
		if counted := after > before; counted != tc.count {
			t.Fatalf("%s: counted toward the lockout = %v; want %v", tc.key, counted, tc.count)
		}
	}
	if fx.hits() != 0 {
		t.Fatalf("a refused key reached the Python Stage %d times", fx.hits())
	}
}

// A self caller's miss never counts.
func TestStageBoardJSONSelfMissNotCounted(t *testing.T) {
	fx := newBoardJSONFixture(t, boardJSONOwned)
	ownedRequest(t, fx.h, http.MethodGet, "/r/no-such-key/board.json", nil)
	if n := boardMisses(fx.g, "127.0.0.1"); n != 0 {
		t.Fatalf("self miss counted %d times", n)
	}
}

// A held key whose room the kernel does not have answers 503, loud, and is
// not a guess.
func TestStageBoardJSONRoomNotInKernel(t *testing.T) {
	fx := newBoardJSONFixture(t, boardJSONOwned)
	rec := ownedRequest(t, fx.h, http.MethodGet, "/r/"+boardOrphanKey+"/board.json",
		map[string]string{"Cf-Connecting-Ip": "203.0.113.9"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d %q; want 503", rec.Code, rec.Body.String())
	}
	if n := boardMisses(fx.g, "203.0.113.9"); n != 0 {
		t.Fatalf("a held key counted toward the lockout (%d)", n)
	}
}

// Registering the routes changes nothing: until the paths are owned, the
// Python Stage answers. Owning one keyed route does not take any other /r/
// path from Python.
func TestStageBoardJSONOnlyWhenOwned(t *testing.T) {
	fx := newBoardJSONFixture(t, nil)
	rec := ownedRequest(t, fx.h, http.MethodGet, "/r/"+boardOwnerKey+"/board.json", nil)
	if rec.Body.String() != ownedUpstreamBody {
		t.Fatalf("unowned: got %d %q; want the Python Stage", rec.Code, rec.Body.String())
	}
	fx = newBoardJSONFixture(t, boardJSONOwned)
	for _, p := range []string{"/r/" + boardOwnerKey + "/", "/r/" + boardOwnerKey + "/views.json", "/h/" + boardHomeKey + "/board.json"} {
		if rec := ownedRequest(t, fx.h, http.MethodGet, p, nil); rec.Body.String() != ownedUpstreamBody {
			t.Fatalf("%s: got %d %q; want the Python Stage", p, rec.Code, rec.Body.String())
		}
	}
}

// The value decoding follows board_sync.py decode_value, with the Stage's other
// JSON-valued fields added.
func TestStageBoardValue(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   any
		want any
		keep bool
	}{
		{"text", "hello", "hello", true},
		{"text", "", nil, false},
		{"text", nil, nil, false},
		{"text", "true", "true", true}, // a string field stays a string
		{"ts", "12", json.Number("12"), true},
		{"ts", "null", nil, false},
		{"notes", "not json", "not json", true},
		{"notes", `{"a":1} trailing`, `{"a":1} trailing`, true},
		{"unread", "true", true, true},
		{"acked_at", "1733700000", json.Number("1733700000"), true},
		{"executor", "claude", "claude", true},
		{"executor", `["a","b"]`, []any{"a", "b"}, true},
		{"executor", "[not json", "[not json", true},
		{"text", 42.0, 42.0, true}, // a non-string value passes through
	} {
		got, keep := stageBoardValue(tc.name, tc.in)
		if keep != tc.keep || !reflect.DeepEqual(got, tc.want) {
			t.Errorf("stageBoardValue(%q, %#v) = %#v, %v; want %#v, %v", tc.name, tc.in, got, keep, tc.want, tc.keep)
		}
	}
}

func boardMisses(g *stageGuard, ip string) int {
	_, misses := g.snapshot()
	return misses[ip]
}

// A revoked key stops opening the board at once.
func TestStageBoardJSONRevokedKey(t *testing.T) {
	fx := newBoardJSONFixture(t, boardJSONOwned)
	p := "/r/" + boardMemberKey + "/board.json"
	if rec := ownedRequest(t, fx.h, http.MethodGet, p, nil); rec.Code != http.StatusOK {
		t.Fatalf("before revoke: got %d", rec.Code)
	}
	l, ok := fx.srv.shareLinks.Resolve(boardMemberKey)
	if !ok {
		t.Fatal("member key not held")
	}
	if _, err := fx.srv.shareLinks.Revoke(l.LinkID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if rec := ownedRequest(t, fx.h, http.MethodGet, p, nil); rec.Code != http.StatusNotFound || rec.Body.String() != "not found" {
		t.Fatalf("after revoke: got %d %q; want the Stage's 404", rec.Code, rec.Body.String())
	}
}
