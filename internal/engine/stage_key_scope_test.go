// stage_key_scope_test.go — the native key door attributes each caller to its
// own link and scope, and serves no run-starting tool to it
// (stage_key_scope.go). Every door test here goes through the real listener
// and door handlers (nativeFixture, oauthDoorEnv), on loopback, with fakes.
package engine

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	keyScopeRoomKey   = "KEYSCOPEROOMKEYFORRONE000001"
	keyScopeNoScope   = "KEYSCOPELINKWITHNOSCOPE00001"
	keyScopeOtherKind = "KEYSCOPECONNECTORKINDLINK001"
)

// keyScopeFixture is a native listener whose map names three rooms: r-one
// (private, made by someone else), r-two and r-three. claude-web holds a room
// key on r-one only; its home key therefore reaches r-one only. A binding
// table with one imported binding per room, and the server's real backend
// shape.
type keyScopeFixture struct {
	*nativeFixture
	tbl *ConnectorBindingStore
}

func newKeyScopeFixture(t *testing.T) *keyScopeFixture {
	t.Helper()
	f := newNativeFixture(t, StageUIUpstreamNone, true)
	tbl, err := NewConnectorBindingStore("", []byte("synthetic-binding-hmac-key-0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	for id, room := range map[string]string{"CW-1A2B": "r-one", "CW-3C4D": "r-two", "CW-5E6F": "r-three"} {
		if _, err := tbl.Import(ConnectorBindingImport{IDHash: tbl.IDHash(id), Room: room, LastUsedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	roomC, _, err := f.rooms.CreateRoom("c7c7c7", "Room three", RoomCaller{Actor: oauthActor})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.StageRoomMap().WriteWithAccess(testAttemptA,
		map[string]string{"r-one": f.roomA, "r-two": f.roomB, "r-three": roomC},
		map[string]StageRoomAccess{"r-one": {Private: true, CreatedBy: "someone-else"}, "r-two": {}, "r-three": {}}, "test"); err != nil {
		t.Fatal(err)
	}
	f.base[roomC] = len(f.rooms.Entries(roomC))
	f.m.SetStageBackend(&StageBackend{
		Rooms: f.rooms,
		Bindings: &stageMappedBindings{bindings: func() *ConnectorBindingStore { return tbl }, roomMap: f.s.StageRoomMap(),
			rooms: f.rooms, mayWrite: f.own.KernelMayWrite},
		Attribute:      stageAttributionFromContext,
		KernelMayWrite: f.own.KernelMayWrite,
	})
	imp := func(in ShareLinkImport, tok string) {
		in.IntegrityHash = sha256Hex(tok)
		if _, err := f.links.Import(in, ""); err != nil {
			t.Fatal(err)
		}
	}
	imp(ShareLinkImport{Kind: ShareLinkKindShare, Surface: "stage/room/r-one/member/claude-web", Actor: "claude-web", Role: "guest",
		Room: "r-one", Scope: []string{"stage:room:r-one"}}, keyScopeRoomKey)
	// A share link of the admitted actor with no room and no home scope.
	imp(ShareLinkImport{Kind: ShareLinkKindShare, Surface: "stage/other/claude-web", Actor: "claude-web", Role: "guest",
		Scope: []string{"stage:home"}}, keyScopeNoScope)
	// The admitted actor's connector-kind link (the guest connector's kind).
	imp(ShareLinkImport{Kind: ShareLinkKindConnector, Surface: "stage/guest/claude-web", Actor: "claude-web", Role: "guest",
		Scope: []string{"stage:guest"}}, keyScopeOtherKind)
	return &keyScopeFixture{nativeFixture: f, tbl: tbl}
}

func (f *keyScopeFixture) kernelWrites() {
	f.t.Helper()
	if _, err := f.own.Set(StageWritesSubject, StageOwnerKernel, 0, "test", "key scope test"); err != nil {
		f.t.Fatal(err)
	}
}

// callRes is call with the whole result, so an error result can be told apart.
func (f *keyScopeFixture) callRes(sess *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	f.t.Helper()
	res, err := sess.CallTool(f.t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		f.t.Fatalf("%s: %v", tool, err)
	}
	return probeResultText(res), res.IsError
}

func (f *keyScopeFixture) entriesUnchanged(what string) {
	f.t.Helper()
	for id, n := range f.base {
		if got := len(f.rooms.Entries(id)); got != n {
			f.t.Fatalf("%s: room %s has %d entries, had %d", what, id, got, n)
		}
	}
}

func (f *keyScopeFixture) keyRefused(status int, body string, what string) {
	f.t.Helper()
	if status != 403 || body != string(stageConnectorKeyRefusal) {
		f.t.Errorf("%s: %d %.200q, want the Stage's 403", what, status, body)
	}
}

var keyScopeInit = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

func (f *keyScopeFixture) initialize(key string) (int, string) {
	code, body, _ := f.raw("POST", "/mcp-connector/"+key+"/mcp",
		map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}, keyScopeInit)
	return code, body
}

func roomIDs(t *testing.T, listing string) []string {
	t.Helper()
	var ids []string
	for _, part := range strings.Split(listing, `"id": "`)[1:] {
		ids = append(ids, part[:strings.IndexByte(part, '"')])
	}
	slices.Sort(ids)
	return ids
}

// A room key sees its own room (private or not) and no other, by every tool
// that takes a room; a home key sees the rooms its actor holds a room key for.
func TestKeyDoor_RoomKeySeesOnlyItsRoom(t *testing.T) {
	f := newKeyScopeFixture(t)
	f.kernelWrites()
	for _, key := range []string{keyScopeRoomKey, nativeKeyWeb} {
		sess := f.connect(key)
		if got := roomIDs(t, f.call(sess, "list_rooms", map[string]any{})); !slices.Equal(got, []string{"r-one"}) {
			t.Errorf("key %.8s: list_rooms = %v, want only r-one", key, got)
		}
		if got := f.call(sess, "attach_room", map[string]any{"room": "r-two"}); !strings.Contains(got, "no room with id 'r-two'") {
			t.Errorf("key %.8s: attach_room r-two = %s, want no such room", key, got)
		}
		if got := f.call(sess, "attach_room", map[string]any{}); !strings.Contains(got, `"binding_id"`) {
			t.Errorf("key %.8s: attach_room with one room in scope = %s, want a binding", key, got)
		}
		for _, id := range []string{"CW-3C4D", "CW-5E6F"} {
			for _, tool := range []string{"stage_sync", "read_board", "list_files", "read_presence", "list_runs"} {
				if got := f.call(sess, tool, map[string]any{"binding_id": id}); !strings.Contains(got, "is gone; re-attach") {
					t.Errorf("key %.8s: %s on a room outside the scope (%s) = %.200s, want gone", key, tool, id, got)
				}
			}
			if got := f.call(sess, "post_message", map[string]any{"binding_id": id, "text": "hi", "turn": "none"}); !strings.Contains(got, "is gone; re-attach") {
				t.Errorf("key %.8s: post_message outside the scope = %s", key, got)
			}
		}
		if got := f.call(sess, "post_message", map[string]any{"binding_id": "CW-1A2B", "text": "hello", "turn": "none"}); !strings.Contains(got, `"message_id"`) {
			t.Errorf("key %.8s: post_message turn=none in scope = %s", key, got)
		}
		if got := f.call(sess, "observatory_read", map[string]any{}); strings.Contains(got, "r-two") || strings.Contains(got, "r-three") {
			t.Errorf("key %.8s: observatory_read shows a room outside the scope: %.300s", key, got)
		}
	}
	// Only r-one took the two lines.
	if got := len(f.rooms.Entries(f.roomA)); got != f.base[f.roomA]+2 {
		t.Errorf("r-one has %d entries, want %d", got, f.base[f.roomA]+2)
	}
	if got := len(f.rooms.Entries(f.roomB)); got != f.base[f.roomB] {
		t.Errorf("r-two took a write")
	}

	// A home key's scope is read live: revoking the room key takes r-one out.
	l, _ := f.links.Resolve(keyScopeRoomKey)
	if _, err := f.links.Revoke(l.LinkID); err != nil {
		t.Fatal(err)
	}
	if got := f.call(f.connect(nativeKeyWeb), "list_rooms", map[string]any{}); len(roomIDs(t, got)) != 0 {
		t.Errorf("home key after its actor's room key was revoked: list_rooms = %s, want none", got)
	}
}

// A share key may not start, resume or steer a run, a turn or a seat: each is
// refused with a clear error and writes nothing. The stage-writes fence still
// stands in front of what a share key may write.
func TestKeyDoor_RoomKeyCannotStartRuns(t *testing.T) {
	f := newKeyScopeFixture(t)
	sess := f.connect(keyScopeRoomKey)

	// The fence, as before: group:stage-writes is python.
	if got := f.call(sess, "post_message", map[string]any{"binding_id": "CW-1A2B", "text": "hello", "turn": "none"}); !strings.Contains(got, stageImportInProcess) {
		t.Errorf("post turn=none under the fence = %s, want the import-in-progress text", got)
	}
	if got := f.call(sess, "attach_room", map[string]any{"room": "r-one"}); !strings.Contains(got, stageImportInProcess) {
		t.Errorf("attach_room under the fence = %s, want the import-in-progress text", got)
	}
	f.entriesUnchanged("under the fence")
	f.kernelWrites()

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"delegate_task", map[string]any{"binding_id": "CW-1A2B", "task": "do a thing"}},
		{"stop_work", map[string]any{"binding_id": "CW-1A2B", "run_id": "rl-1"}},
		{"create_room", map[string]any{"title": "mine"}},
		{"revoke_keys", map[string]any{"dry_run": true}},
		{"restart_kernel", map[string]any{}},
		{"kernel_restart_status", map[string]any{}},
		{"review_sign_ins", map[string]any{}},
		{"irc_sync", map[string]any{"channel": "#myrgic"}},
		{"irc_send", map[string]any{"channel": "#myrgic", "text": "hi"}},
		{"irc_status", map[string]any{}},
		{"irc_channels", map[string]any{}},
		{"irc_members", map[string]any{"channel": "#myrgic"}},
		{"irc_whois", map[string]any{"nick": "Rook"}},
		{"irc_join", map[string]any{"channel": "#myrgic"}},
		{"irc_part", map[string]any{"channel": "#myrgic"}},
		{"irc_topic", map[string]any{"channel": "#myrgic", "topic": "hi"}},
		{"irc_away", map[string]any{}},
		{"discord_channels", map[string]any{}},
		{"discord_read", map[string]any{"channel": "200000000000000001"}},
		{"discord_send", map[string]any{"channel": "200000000000000001", "request_id": "0123456789abcdef", "text": "hi"}},
		{"repo_list", map[string]any{}},
		{"repo_read", map[string]any{"repo": "myrgic/cogos", "ref": "main"}},
		{"repo_pull", map[string]any{"repo": "myrgic/cogos", "pr": 1}},
		{"repo_open_pull", map[string]any{"repo": "myrgic/cogos", "head": "a", "base": "main", "title": "t", "text": "t"}},
		{"repo_review", map[string]any{"repo": "myrgic/cogos", "pr": 1, "commit": "c", "verdict": "pass", "text": "t"}},
	} {
		got, isErr := f.callRes(sess, tc.tool, tc.args)
		if !isErr || !strings.Contains(got, tc.tool+" is not available on a share-key connector") {
			t.Errorf("%s on a room key = %q (error %v), want the share-key refusal", tc.tool, got, isErr)
		}
	}
	if got, _ := f.callRes(sess, "delegate_task", map[string]any{"binding_id": "CW-1A2B", "task": "x"}); !strings.Contains(got, "nothing was started") {
		t.Errorf("delegate_task refusal does not say nothing was started: %s", got)
	}

	for _, tc := range []struct {
		what string
		args map[string]any
		want string
	}{
		{"a reply turn", map[string]any{"turn": "reply"}, stageKeyTurnRefusal},
		{"the default turn (reply)", map[string]any{}, stageKeyTurnRefusal},
		{"a seat to wake", map[string]any{"turn": "none", "to": []string{"cog-duet"}}, stageKeyToRefusal},
		{"a command line", map[string]any{"turn": "none", "text": "/stop"}, stageKeyCommandRefusal},
	} {
		args := map[string]any{"binding_id": "CW-1A2B", "text": "wake up"}
		maps.Copy(args, tc.args)
		if got := f.call(sess, "post_message", args); got != stageErr(tc.want, false) {
			t.Errorf("post_message with %s = %s, want %s", tc.what, got, stageErr(tc.want, false))
		}
	}
	bindings := f.tbl.Len()
	if got := f.call(sess, "attach_room", map[string]any{"room": "r-one", "brief": "start working"}); got != stageErr(stageKeyBriefRefusal, false) {
		t.Errorf("attach_room with a brief = %s", got)
	}
	if f.tbl.Len() != bindings {
		t.Errorf("attach_room with a brief minted a binding")
	}
	f.entriesUnchanged("after the refusals")

	// Positive control: the same key writes a plain line once writes are kernel.
	if got := f.call(sess, "post_message", map[string]any{"binding_id": "CW-1A2B", "text": "a note", "turn": "none"}); !strings.Contains(got, `"message_id"`) {
		t.Errorf("post turn=none = %s", got)
	}
}

// A link with no room or home scope, a connector-kind link and the guest path
// open nothing on the key door.
func TestKeyDoor_NoScopeAndGuestKindRefused(t *testing.T) {
	f := newKeyScopeFixture(t)
	code, body := f.initialize(keyScopeNoScope)
	f.keyRefused(code, body, "share link with no scope")
	code, body = f.initialize(keyScopeOtherKind)
	f.keyRefused(code, body, "connector-kind link of the admitted actor")
	code, body = f.initialize(nativeKeyGuest)
	f.keyRefused(code, body, "the guest connector key")
	if code, body := f.initialize("guest"); code != 404 || body != "not found" {
		t.Errorf("/mcp-connector/guest/mcp = %d %q, want the Stage's 404", code, body)
	}
	// Positive control: a scoped key of the same actor opens.
	if code, _ := f.initialize(keyScopeRoomKey); code != 200 {
		t.Errorf("room key initialize = %d, want 200", code)
	}
}

// The key door has no default actor: unset, empty, blank and wildcard
// connector_actor values admit no key, and a link with an empty actor never
// matches.
func TestNativeDoors_ConnectorActorFailsClosed(t *testing.T) {
	for _, actor := range []string{"", "   ", "*", "claude web"} {
		f := newNativeFixtureWith(t, StageUIUpstreamNone, true, func(c *StageUIConfig) { c.ConnectorActor = actor })
		for _, key := range []string{nativeKeyWeb, nativeKeyOther} {
			code, body, _ := f.raw("POST", "/mcp-connector/"+key+"/mcp",
				map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}, keyScopeInit)
			if code != 403 || body != string(stageConnectorKeyRefusal) {
				t.Errorf("connector_actor %q, key %.8s: %d %.120q, want the Stage's 403", actor, key, code, body)
			}
		}
	}
	// Unset in kernel.yaml: applyStageUISection leaves it empty, which the
	// door reads as no actor.
	var cfg Config
	applyStageUISection(&cfg, &stageUISection{NativeDoors: true})
	if cfg.StageUI.ConnectorActor != "" {
		t.Fatalf("an unset connector_actor reads as %q", cfg.StageUI.ConnectorActor)
	}
	if d := newStageNativeDoors(cfg.StageUI, nil); d.actor != "" {
		t.Errorf("an unset connector_actor gives the door the actor %q, want none", d.actor)
	}
	for _, tc := range []struct {
		linkActor, doorActor string
	}{{"", ""}, {"", "claude-web"}, {"claude-web", ""}, {"*", "*"}} {
		l := &ShareLink{LinkID: "link-x", Kind: ShareLinkKindShare, Surface: "stage/home/x", Actor: tc.linkActor}
		if _, ok := stageNativeToolSetFor(l, tc.doorActor); ok {
			t.Errorf("link actor %q admitted by door actor %q", tc.linkActor, tc.doorActor)
		}
	}
	if _, ok := stageNativeToolSetFor(&ShareLink{LinkID: "link-x", Kind: ShareLinkKindShare, Surface: "stage/home/x", Actor: "claude-web"}, "claude-web"); !ok {
		t.Error("positive control: a matching actor is not admitted")
	}
}

// The owner's OAuth sessions keep every tool, run-starting ones included:
// none is refused by the share-key gate.
func TestOAuthDoor_OwnerKeepsEveryTool(t *testing.T) {
	e := newOAuthDoorEnv(t, nil)
	for _, client := range []struct{ id, cb string }{{stageOAuthDuetClient, doorClaudeCB}, {stageOAuthClaudeAIClient, doorClaudeCB}} {
		sess, tools := e.connect(e.signIn(client.id, client.cb, testVerifier).AccessToken)
		for _, name := range stageToolNames {
			if !hasTool(tools, name) {
				t.Errorf("%s: %s is not listed", client.id, name)
				continue
			}
			res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
			if err != nil {
				t.Fatalf("%s: %s: %v", client.id, name, err)
			}
			if got := probeResultText(res); strings.Contains(got, "share-key connector") {
				t.Errorf("%s: %s was refused as a share key: %s", client.id, name, got)
			}
		}
	}
}

// Every tool a stage tool set can serve is classified; a new tool that is not
// fails here, and until it is classified it is refused to every share key.
func TestStageToolPolicies_Complete(t *testing.T) {
	cfg := makeConfig(t, makeWorkspace(t))
	nuc := makeNucleus("Cog", "tester")
	m := NewMCPServer(cfg, nuc, NewProcess(cfg, nuc))
	served := map[string]bool{stageAppTool: true} // registered only with stage_ui.app
	m.scopes.mu.Lock()
	for set, allow := range m.scopes.allow {
		if set != MCPToolSetStage && set != MCPToolSetStageApp {
			continue
		}
		for name := range allow {
			served[name] = true
		}
	}
	for name := range m.scopes.scoped {
		served[name] = true
	}
	m.scopes.mu.Unlock()
	for _, name := range stageToolNames {
		served[name] = true
	}
	for name := range served {
		p, ok := stageToolPolicies[name]
		if !ok {
			t.Errorf("tool %s is not classified in stageToolPolicies (stage_key_scope.go): say whether it reads, writes a room or starts a run", name)
			continue
		}
		switch p.class {
		case stageToolRead, stageToolRoomWrite, stageToolRunStarting, stageToolOwnerOnly:
		default:
			t.Errorf("tool %s has the unknown class %q", name, p.class)
		}
		if (p.class == stageToolRunStarting || p.class == stageToolOwnerOnly) && p.key != stageKeyClosed {
			t.Errorf("tool %s is %s but open to share keys", name, p.class)
		}
	}
	for name := range stageToolPolicies {
		if !served[name] {
			t.Errorf("stageToolPolicies classifies %s, which no stage tool set serves", name)
		}
	}
	// The gate's fallback for an unclassified tool is a refusal.
	if stageKeyToolRefusal("some_new_tool") == "" {
		t.Error("an unclassified tool is not refused to a share key")
	}
	for name, p := range stageToolPolicies {
		if refused := stageKeyToolRefusal(name) != ""; refused != (p.key == stageKeyClosed) {
			t.Errorf("%s: refused %v, policy %q", name, refused, p.key)
		}
	}
}

// stageKeyScopeOf reads the scope from the link's own fields, and fails
// closed on any other shape.
func TestStageKeyScopeOf(t *testing.T) {
	links := NewShareLinkStoreWithLedger("")
	links.appendEvent = func(string, string, *EventEnvelope) error { return nil }
	if _, err := links.Import(ShareLinkImport{Kind: ShareLinkKindShare, Surface: "stage/room/r1/member/p1", Actor: "p1", Role: "guest",
		Room: "r1", Scope: []string{"stage:room:r1"}, IntegrityHash: sha256Hex("t1")}, ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		l    ShareLink
		ok   bool
		home bool
		room string
	}{
		{ShareLink{LinkID: "a", Kind: ShareLinkKindShare, Surface: "stage/room/r1/owner", Actor: "p1", Room: "r1"}, true, false, "r1"},
		{ShareLink{LinkID: "b", Kind: ShareLinkKindShare, Surface: "stage/home/p1", Actor: "p1"}, true, true, ""},
		{ShareLink{LinkID: "c", Kind: ShareLinkKindShare, Surface: "stage/room/r1", Actor: "p1", Room: "r1"}, false, false, ""},
		{ShareLink{LinkID: "d", Kind: ShareLinkKindShare, Surface: "stage/room/r2/owner", Actor: "p1", Room: "r1"}, false, false, ""},
		{ShareLink{LinkID: "e", Kind: ShareLinkKindShare, Surface: "stage/room/r1/owner", Actor: "p1"}, false, false, ""},
		{ShareLink{LinkID: "f", Kind: ShareLinkKindShare, Surface: "stage/home/p1", Actor: "p1", Room: "r1"}, false, false, ""},
		{ShareLink{LinkID: "g", Kind: ShareLinkKindShare, Surface: "stage/home/", Actor: "p1"}, false, false, ""},
		{ShareLink{LinkID: "h", Kind: ShareLinkKindShare, Surface: "stage/device/x", Actor: "p1"}, false, false, ""},
		{ShareLink{LinkID: "i", Kind: ShareLinkKindDevice, Surface: "stage/home/p1", Actor: "p1"}, false, false, ""},
		{ShareLink{LinkID: "j", Kind: ShareLinkKindShare, Surface: "stage/home/p1", Actor: ""}, false, false, ""},
		{ShareLink{LinkID: "", Kind: ShareLinkKindShare, Surface: "stage/home/p1", Actor: "p1"}, false, false, ""},
	} {
		s, ok := stageKeyScopeOf(&tc.l, links)
		if ok != tc.ok || s.Home != tc.home || s.Room != tc.room {
			t.Errorf("link %s (%s, room %q): scope %+v ok %v, want ok %v home %v room %q", tc.l.LinkID, tc.l.Surface, tc.l.Room, s, ok, tc.ok, tc.home, tc.room)
			continue
		}
		if ok && tc.home && (!s.reaches("r1") || s.reaches("r2")) {
			t.Errorf("home key of p1 reaches r1 %v, r2 %v; want r1 only", s.reaches("r1"), s.reaches("r2"))
		}
		if ok && !tc.home && (!s.reaches(tc.room) || s.reaches("r2") || s.reaches("")) {
			t.Errorf("room key on %s reaches the wrong rooms", tc.room)
		}
	}
	if _, ok := stageKeyScopeOf(nil, links); ok {
		t.Error("a nil link has a scope")
	}
}
