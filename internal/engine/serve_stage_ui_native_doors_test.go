// serve_stage_ui_native_doors_test.go — step 4 of the cutover: the kernel Stage
// is up, and empty (amendment two-tracks §5.5). Each test starts a real stage_ui
// listener through Server.startStageUI and talks to it over HTTP, the way a
// connector seat does through the tunnel.
//
// Not parallel: TestNativeDoors_EmptyStage swaps http.DefaultTransport for a
// counting one, like TestStageUIUpstreamNone_NoProxyNoDial.
package engine

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"
)

const (
	nativeKeyWeb   = "NATIVECLAUDEWEBHOMEKEY01"
	nativeKeyWebB  = "NATIVECLAUDEWEBHOMEKEY02" // a second live claude-web key
	nativeKeyOther = "NATIVEOTHERPERSONHOMEKY1"
	nativeKeyGuest = "gk_NATIVEGUESTKEY000000001"
	nativeKeyBad   = "NATIVENOTAKEY000000000000"
	nativeDevCook  = "native-device-cookie-1"
)

type nativeFixture struct {
	t     *testing.T
	root  string
	s     *Server
	m     *MCPServer
	rooms *RoomBoardStore
	links *ShareLinkStore
	own   *StageOwnershipStore
	addr  string
	roomA string // a generic-store room (also: an inert import attempt's alias)
	roomB string
	base  map[string]int // each room's entry count before any call (its creation entry)
	live  string         // a live cgat_ access token on this kernel's authorization server
	// native is the listener's door set (nil when the listener serves none).
	native *stageNativeDoors
}

// newNativeFixture builds a Server with a real stage_ui listener. upstream is
// the stage_ui.upstream string; native is stage_ui.native_doors.
func newNativeFixture(t *testing.T, upstream string, native bool) *nativeFixture {
	t.Helper()
	return newNativeFixtureWith(t, upstream, native, nil)
}

// newNativeFixtureWith is newNativeFixture with a hook on the listener's
// config (for example to turn the edge check to enforce).
func newNativeFixtureWith(t *testing.T, upstream string, native bool, tune func(*StageUIConfig)) *nativeFixture {
	t.Helper()
	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	// connector_actor set as a deployment sets it: the native key door has no
	// default (TestNativeDoors_ConnectorActorFailsClosed).
	cfg.StageUI = StageUIConfig{Addr: "127.0.0.1:0", Upstream: upstream, PublicHost: k5PublicHost, NativeDoors: native,
		ConnectorActor: DefaultStageConnectorActor}
	if tune != nil {
		tune(&cfg.StageUI)
	}
	nuc := makeNucleus("Cog", "tester")
	m := NewMCPServer(cfg, nuc, NewProcess(cfg, nuc))

	rooms := NewRoomBoardStore("")
	if err := rooms.ConfigureNodeKey(newRoomStoreFixture(t).certDir); err != nil {
		t.Fatal(err)
	}
	// Rooms in the kernel's generic store: what an inert import attempt
	// leaves behind. They must stay invisible while no map names them.
	roomA, _, err := rooms.CreateRoom("a1b2c3", "Imported room A", RoomCaller{Actor: "chaz"})
	if err != nil {
		t.Fatal(err)
	}
	roomB, _, err := rooms.CreateRoom("att1-d4e5f6", "Imported room B", RoomCaller{Actor: "chaz"})
	if err != nil {
		t.Fatal(err)
	}

	links := NewShareLinkStoreWithLedger("")
	links.appendEvent = func(string, string, *EventEnvelope) error { return nil }
	imp := func(kind, surface, actor, tok string) {
		if _, err := links.Import(ShareLinkImport{Kind: kind, Surface: surface, Actor: actor, Role: "guest",
			Scope: []string{"stage:home"}, IntegrityHash: sha256Hex(tok)}, ""); err != nil {
			t.Fatal(err)
		}
	}
	imp(ShareLinkKindShare, "stage/home/claude-web", "claude-web", nativeKeyWeb)
	imp(ShareLinkKindShare, "stage/home/claude-web-b", "claude-web", nativeKeyWebB)
	imp(ShareLinkKindShare, "stage/home/vroku", "vroku", nativeKeyOther)
	imp(ShareLinkKindDevice, "stage/device/d1", "chaz", nativeDevCook)
	imp(ShareLinkKindConnector, "stage/guest/vroku", "vroku", nativeKeyGuest)

	oauth, _ := newClockedOAuthStore("")
	oauth.appendEvent = func(string, string, *EventEnvelope) error { return nil }
	in := oauthTestInput()
	in.Consent.ApproverDevice = sha256Hex(nativeDevCook)
	g, err := oauth.CreateGrant(in)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := oauth.IssueTokens(g.GrantID)
	if err != nil {
		t.Fatal(err)
	}

	own, err := OpenStageOwnershipStore("")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: cfg, mcpServer: m, roomBoard: rooms, shareLinks: links, stageOwnership: own, oauth: oauth}
	if nativeFixtureServerTune != nil {
		nativeFixtureServerTune(s)
	}
	var doorSet *stageNativeDoors
	stageNativeDoorsTestHook = func(d *stageNativeDoors) { doorSet = d }
	addr := startListener(t, s)
	stageNativeDoorsTestHook = nil
	base := map[string]int{roomA: len(rooms.Entries(roomA)), roomB: len(rooms.Entries(roomB))}
	return &nativeFixture{t: t, base: base, root: root, s: s, m: m, rooms: rooms, links: links, own: own, addr: addr,
		roomA: roomA, roomB: roomB, live: pair.AccessToken, native: doorSet}
}

// publicRT sends every request the way the tunnel does: the public Host and a
// Cf-Connecting-Ip, so the guard treats it as a remote seat.
type publicRT struct{ base http.RoundTripper }

func (p publicRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Host = k5PublicHost
	r.Header.Set("Cf-Connecting-Ip", "203.0.113.20")
	return p.base.RoundTrip(r)
}

func (f *nativeFixture) client() *http.Client {
	return &http.Client{Transport: publicRT{base: &http.Transport{DisableKeepAlives: true}}}
}

// raw sends one request through the listener and returns status, body and headers.
func (f *nativeFixture) raw(method, p string, hdr map[string]string, body string) (int, string, http.Header) {
	f.t.Helper()
	req, err := http.NewRequest(method, "http://"+f.addr+p, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := f.client().Do(req)
	if err != nil {
		f.t.Fatalf("%s %s: %v", method, p, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header
}

func (f *nativeFixture) connect(key string) *mcp.ClientSession {
	f.t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "native-doors-test", Version: "1"}, nil)
	sess, err := c.Connect(f.t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   "http://" + f.addr + "/mcp-connector/" + key + "/mcp",
		HTTPClient: f.client(),
	}, nil)
	if err != nil {
		f.t.Fatalf("connect on the key door: %v", err)
	}
	f.t.Cleanup(func() { _ = sess.Close() })
	return sess
}

func (f *nativeFixture) call(sess *mcp.ClientSession, tool string, args map[string]any) string {
	f.t.Helper()
	res, err := sess.CallTool(f.t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		f.t.Fatalf("%s: %v", tool, err)
	}
	return probeResultText(res)
}

func (f *nativeFixture) upstreamTotal() int64 { return f.s.stageUpstreamCounter().snapshot().Total }

// memberKey issues actor a member key on the Python room room, which puts that
// room in the scope of actor's home key (stage_key_scope.go). It returns the
// key.
func (f *nativeFixture) memberKey(actor, room string) string {
	f.t.Helper()
	tok := "NATIVEMEMBERKEY-" + actor + "-" + room
	if _, err := f.links.Import(ShareLinkImport{Kind: ShareLinkKindShare, Surface: "stage/room/" + room + "/member/" + actor,
		Actor: actor, Role: "guest", Room: room, Scope: []string{"stage:room:" + room}, IntegrityHash: sha256Hex(tok)}, ""); err != nil {
		f.t.Fatal(err)
	}
	return tok
}

func hasTool(tools []*mcp.Tool, name string) bool {
	return slices.ContainsFunc(tools, func(t *mcp.Tool) bool { return t.Name == name })
}

// The core proof. A no-proxy listener with native doors: the key door answers
// initialize and tools/list; the catalog is exactly the stage set and shows no
// operator tool; every room-scoped call refuses as an unknown binding while
// rooms sit in the generic store and no map exists; nothing is written;
// nothing dialled.
func TestNativeDoors_EmptyStage(t *testing.T) {
	f := newNativeFixture(t, StageUIUpstreamNone, true)

	rt := &countingRT{}
	orig := http.DefaultTransport
	http.DefaultTransport = rt
	t.Cleanup(func() { http.DefaultTransport = orig })

	if f.s.StageRoomMap().Written() || len(f.s.StageRoomMap().PythonRoomIDs()) != 0 {
		t.Fatal("a fresh kernel must have no room map")
	}
	// The rooms really are in the generic store (the test is not vacuous).
	if got := len(f.rooms.List(RoomCaller{Admin: true})); got != 2 {
		t.Fatalf("generic store holds %d rooms, want 2", got)
	}

	sess := f.connect(nativeKeyWeb)
	res, err := sess.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	want := stageKeyListedNames()
	if !slices.Equal(names, want) {
		t.Fatalf("key-door catalog = %v, want exactly the stage set a share key may call %v", names, want)
	}
	for _, p := range operatorProbes(f.root) {
		if hasTool(res.Tools, p.name) {
			t.Errorf("operator tool %s is in the key door's catalog", p.name)
		}
	}
	// attach_room and stage_sync are native (mcp_stage_sync.go); the other
	// room tools are not yet. With no map attach_room lists no room.
	if got := f.call(sess, "attach_room", map[string]any{}); !strings.Contains(got, `"rooms": []`) {
		t.Errorf("attach_room on an empty Stage = %s, want no room to pick", got)
	}
	if got := f.call(sess, "stage_sync", map[string]any{"binding_id": "CW-1A2B"}); got != stageErr(StageUnknownBinding("CW-1A2B"), false) {
		t.Errorf("stage_sync on an empty Stage = %s, want the unknown-binding refusal", got)
	}
	// list_rooms is native (mcp_stage_rooms.go); with no map it lists none.
	if got := f.call(sess, "list_rooms", map[string]any{}); !strings.Contains(got, `"rooms": []`) {
		t.Errorf("list_rooms on an empty Stage = %s, want no room", got)
	}
	// observatory_read is native (mcp_stage_observatory.go) and covers those rooms.
	if got := f.call(sess, "observatory_read", map[string]any{}); !strings.Contains(got, `"total": 0`) {
		t.Errorf("observatory_read on an empty Stage = %s, want no event", got)
	}
	// create_room is native (mcp_stage_create_room.go); it makes no room
	// beside a missing map.
	// A share key may not create a room at all (stage_key_scope.go).
	if got := f.call(sess, "create_room", map[string]any{"title": "t"}); !strings.Contains(got, "not available on a share-key connector") {
		t.Errorf("create_room on an empty Stage = %s, want a refusal", got)
	}
	// read_board and write_board are native (mcp_stage_board.go); with no
	// map every binding is unknown, and the board write is refused at the
	// binding, before the write fence (the room-entry check below holds).
	for _, id := range []string{"CW-1A2B", "KB-0000"} {
		if got := f.call(sess, "read_board", map[string]any{"binding_id": id}); got != stageErr(StageUnknownBinding(id), false) {
			t.Errorf("read_board(%q) on an empty Stage = %s, want the unknown-binding refusal", id, got)
		}
		// fetch_message is native (mcp_stage_message.go): refused at the binding too.
		if got := f.call(sess, "fetch_message", map[string]any{"binding_id": id, "message_id": "m-1"}); got != stageErr(StageUnknownBinding(id), false) {
			t.Errorf("fetch_message(%q) on an empty Stage = %s, want the unknown-binding refusal", id, got)
		}
		// room_events is native (mcp_stage_events.go): refused at the binding too.
		if got := f.call(sess, "room_events", map[string]any{"binding_id": id}); got != stageErr(StageUnknownBinding(id), false) {
			t.Errorf("room_events(%q) on an empty Stage = %s, want the unknown-binding refusal", id, got)
		}
		// read_presence is native (mcp_stage_presence.go): refused at the binding too.
		if got := f.call(sess, "read_presence", map[string]any{"binding_id": id}); got != stageErr(StageUnknownBinding(id), false) {
			t.Errorf("read_presence(%q) on an empty Stage = %s, want the unknown-binding refusal", id, got)
		}
		if got := f.call(sess, "write_board", map[string]any{"binding_id": id, "op": "add", "board_rev": "x", "text": "t"}); got != stageErr(StageUnknownBinding(id), false) {
			t.Errorf("write_board(%q) on an empty Stage = %s, want the unknown-binding refusal", id, got)
		}
		// list_files is native (mcp_stage_files.go): refused at the binding too.
		if got := f.call(sess, "list_files", map[string]any{"binding_id": id}); got != stageErr(StageUnknownBinding(id), false) {
			t.Errorf("list_files(%q) on an empty Stage = %s, want the unknown-binding refusal", id, got)
		}
		// fetch_attachment and upload_file are native
		// (mcp_stage_file_transfer.go): refused at the binding too.
		if got := f.call(sess, "fetch_attachment", map[string]any{"binding_id": id, "digest": "sha256:" + sha256Hex("x")}); got != stageErr(StageUnknownBinding(id), false) {
			t.Errorf("fetch_attachment(%q) on an empty Stage = %s, want the unknown-binding refusal", id, got)
		}
		if got := f.call(sess, "upload_file", map[string]any{"binding_id": id, "name": "a.txt", "content": "x"}); got != stageErr(StageUnknownBinding(id), false) {
			t.Errorf("upload_file(%q) on an empty Stage = %s, want the unknown-binding refusal", id, got)
		}
	}

	// Every room-scoped call: the frozen unknown-binding answer, for a made-up
	// id and for an id that looks like a real CW- one.
	for _, id := range []string{"CW-1A2B", "KB-0000", ""} {
		post := f.call(sess, "post_message", map[string]any{"binding_id": id, "text": "hello", "turn": "none"})
		if !strings.Contains(post, "unknown binding") || !strings.Contains(post, "call attach_room first") {
			t.Errorf("post_message(%q) = %s, want the unknown-binding refusal", id, post)
		}
		aw := f.call(sess, "await_run", map[string]any{"binding_id": id, "run_id": "r-1", "timeout_s": 0.1})
		if !strings.Contains(aw, "unknown binding") {
			t.Errorf("await_run(%q) = %s, want the unknown-binding refusal", id, aw)
		}
	}
	if strings.Contains(f.call(sess, "post_message", map[string]any{"binding_id": "CW-1A2B", "text": "x", "turn": "none"}), stageImportInProcess) {
		t.Error("with no map the call is refused at the binding, before the write fence")
	}
	for _, id := range []string{f.roomA, f.roomB} {
		if n := len(f.rooms.Entries(id)); n != f.base[id] {
			t.Errorf("room %s holds %d entries, had %d: an empty Stage wrote into the generic store", id, n, f.base[id])
		}
	}

	// Not a room tool, and a node-wide read: refused to a share key by
	// default, map or no map (stage_key_scope.go).
	if mem := f.call(sess, "memory_search", map[string]any{"query": "nothing"}); !strings.Contains(mem, "memory_search is not available on a share-key connector") {
		t.Errorf("memory_search on a key = %s, want the share-key refusal", mem)
	}

	// Refusals on the key door are the Stage's own 403 body.
	for _, key := range []string{nativeKeyBad, nativeKeyOther, nativeDevCook, nativeKeyGuest} {
		code, body, _ := f.raw("POST", "/mcp-connector/"+key+"/mcp", map[string]string{"Content-Type": "application/json"}, "{}")
		if code != 403 || body != string(stageConnectorKeyRefusal) {
			t.Errorf("key %q = %d %q, want the Stage's 403", key, code, body)
		}
	}
	// The guest and enroll doors are not served natively: the listener's 404.
	for _, p := range []string{"/mcp-connector/guest/mcp", "/mcp-connector/enroll/tok/mcp"} {
		if code, body, _ := f.raw("POST", p, nil, "{}"); code != 404 || body != "not found" {
			t.Errorf("%s = %d %q, want 404", p, code, body)
		}
	}
	// /mcp: the challenge with the metadata URL for no token and a bad one,
	// and, for a live token issued for another resource, the OAuth door's
	// audience refusal (serve_stage_ui_oauth_door.go).
	code, body, hdr := f.raw("POST", "/mcp", nil, "{}")
	if code != 401 || !strings.Contains(hdr.Get("WWW-Authenticate"), `resource_metadata="https://`+k5PublicHost+`/.well-known/oauth-protected-resource/mcp"`) ||
		body != string(stageOAuthRefusalBody("unauthorized: bearer token required")) {
		t.Errorf("/mcp without a token = %d %q %v", code, body, hdr)
	}
	code, _, hdr = f.raw("POST", "/mcp", map[string]string{"Authorization": "Bearer cgat_nope"}, "{}")
	if code != 401 || !strings.Contains(hdr.Get("WWW-Authenticate"), `error="invalid_token"`) {
		t.Errorf("/mcp with a bad token = %d %v", code, hdr)
	}
	if code, body, _ := f.raw("POST", "/mcp", map[string]string{"Authorization": "Bearer " + f.live}, "{}"); code != 401 ||
		body != string(stageOAuthRefusalBody("unauthorized: token not issued for this resource")) {
		t.Errorf("/mcp with a live token for another resource = %d %q, want the audience 401", code, body)
	}
	// Anything else the listener does not serve is the 404 of upstream: none.
	if code, _, _ := f.raw("GET", "/v1/rooms", nil, ""); code != 404 {
		t.Errorf("/v1/rooms = %d, want 404", code)
	}

	// Nothing dialled, and the counter did not move.
	if n := rt.n.Load(); n != 0 {
		t.Errorf("%d round trips reached the default transport", n)
	}
	if n := f.upstreamTotal(); n != 0 {
		t.Errorf("G3-P upstream counter = %d, want 0", n)
	}
	// The stats body never carries a key.
	_, stats, _ := f.raw("GET", "/v1/stage-ui/stats", nil, "")
	for _, key := range []string{nativeKeyWeb, nativeKeyBad, nativeKeyOther} {
		if strings.Contains(stats, key) {
			t.Errorf("stats body carries a key: %s", stats)
		}
	}
}

// After a map is written for one room, only that room is reachable. Rooms the
// map does not name stay invisible although they exist in the generic store;
// a write is refused with the import-in-progress text while group:stage-writes
// is python, and lands in the mapped room only once the kernel owns it.
func TestNativeDoors_MapNamesOnlyItsRooms(t *testing.T) {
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
	// Same backend as production, with a binding table the test owns (the
	// server constructs none yet).
	f.m.SetStageBackend(&StageBackend{
		Rooms:          f.rooms,
		Bindings:       &stageMappedBindings{bindings: func() *ConnectorBindingStore { return tbl }, roomMap: f.s.StageRoomMap(), rooms: f.rooms},
		Attribute:      stageAttributionFromContext,
		KernelMayWrite: f.own.KernelMayWrite,
	})
	// The home key reaches the rooms its actor holds a room key for.
	for _, r := range []string{"r-one", "r-two", "r-three"} {
		f.memberKey("claude-web", r)
	}
	sess := f.connect(nativeKeyWeb)
	post := func(id string) string {
		return f.call(sess, "post_message", map[string]any{"binding_id": id, "text": "hello", "turn": "none"})
	}

	// A valid imported binding, before any map: unknown.
	if got := post("CW-1A2B"); !strings.Contains(got, "unknown binding") {
		t.Fatalf("before the map: %s, want the unknown-binding refusal", got)
	}

	// The map names r-one (-> roomA) and r-three (-> a kernel room that does not exist).
	if err := f.s.StageRoomMap().WriteWithAccess(testAttemptA, map[string]string{"r-one": f.roomA, "r-three": "no-such-room"},
		map[string]StageRoomAccess{"r-one": {}, "r-three": {}}, "test"); err != nil {
		t.Fatal(err)
	}
	if got := post("CW-1A2B"); !strings.Contains(got, stageImportInProcess) {
		t.Errorf("mapped room, fenced: %s, want the import-in-progress text", got)
	}
	if got := post("CW-3C4D"); !strings.Contains(got, "room r-two is gone; re-attach") {
		t.Errorf("unmapped room (exists in the generic store as %s): %s, want 'gone'", f.roomB, got)
	}
	if got := post("CW-5E6F"); !strings.Contains(got, "room r-three is gone; re-attach") {
		t.Errorf("mapped to a missing kernel room: %s, want 'gone'", got)
	}
	if got := post("CW-FFFF"); !strings.Contains(got, "unknown binding") {
		t.Errorf("unknown binding: %s", got)
	}
	for _, id := range []string{f.roomA, f.roomB} {
		if n := len(f.rooms.Entries(id)); n != f.base[id] {
			t.Fatalf("fenced writes landed in %s (%d entries, had %d)", id, n, f.base[id])
		}
	}

	// Positive control: the refusals above were the fence and the map, not a
	// broken wire. With group:stage-writes kernel the same call lands in the
	// mapped room, and in no other.
	if _, err := f.own.Set(StageWritesSubject, StageOwnerKernel, 0, "test", "positive control"); err != nil {
		t.Fatal(err)
	}
	if got := post("CW-1A2B"); !strings.Contains(got, `"message_id"`) {
		t.Fatalf("write with the kernel owning stage writes: %s", got)
	}
	if a, b := len(f.rooms.Entries(f.roomA)), len(f.rooms.Entries(f.roomB)); a != f.base[f.roomA]+1 || b != f.base[f.roomB] {
		t.Errorf("entries: mapped room %d (want %d), unmapped room %d (want %d)", a, f.base[f.roomA]+1, b, f.base[f.roomB])
	}
	if got := post("CW-3C4D"); !strings.Contains(got, "gone") || len(f.rooms.Entries(f.roomB)) != f.base[f.roomB] {
		t.Errorf("unmapped room stays closed to writes: %s", got)
	}
}

// With today's production config nothing changes: the flag defaults off, an
// off listener does not serve the doors or wire the tools, and a listener that
// proxies to the Python Stage ignores the flag and answers exactly as it does
// without it.
func TestNativeDoors_OffByDefaultAndNeverOnAProxyingListener(t *testing.T) {
	// A block as production writes it: no native_doors key.
	var sec stageUISection
	if err := yaml.Unmarshal([]byte("addr: 127.0.0.1:7873\nupstream: http://127.0.0.1:7872\npublic_host: stage.myrgic.com\nkeys: enforce\nconnector_auth: enforce\n"), &sec); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{}
	applyStageUISection(cfg, &sec)
	if cfg.StageUI.NativeDoors {
		t.Fatal("native_doors must default to off")
	}
	on := &Config{}
	applyStageUISection(on, &stageUISection{NativeDoors: true})
	if !on.StageUI.NativeDoors {
		t.Fatal("native_doors: true is not read")
	}

	// A none listener without the flag: the key door is the plain 404, the
	// tools stay unwired.
	off := newNativeFixture(t, StageUIUpstreamNone, false)
	if code, body, _ := off.raw("POST", "/mcp-connector/"+nativeKeyWeb+"/mcp", nil, "{}"); code != 404 || body != "not found" {
		t.Errorf("flag off, key door = %d %q, want 404", code, body)
	}
	if code, _, _ := off.raw("POST", "/mcp", nil, "{}"); code != 404 {
		t.Errorf("flag off, /mcp = %d, want 404", code)
	}
	if off.m.stageWiring().Load() != nil {
		t.Error("flag off: the stage backend was wired")
	}

	// A proxying listener, flag on and flag off, against the same stub Python.
	var hits atomic.Int64
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("X-Stub", "python")
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("python:" + r.Method + ":" + r.URL.Path))
	}))
	t.Cleanup(stub.Close)
	probes := []struct{ method, path string }{
		{"POST", "/mcp-connector/" + nativeKeyWeb + "/mcp"},
		{"POST", "/mcp-connector/guest/mcp"},
		{"POST", "/mcp"},
		{"GET", "/v1/rooms"},
	}
	type answer struct {
		code int
		body string
		hdr  http.Header
	}
	run := func(native bool) ([]answer, *nativeFixture) {
		f := newNativeFixture(t, stub.URL, native)
		var out []answer
		for _, p := range probes {
			code, body, hdr := f.raw(p.method, p.path, nil, "{}")
			hdr = hdr.Clone()
			hdr.Del("Date")
			out = append(out, answer{code, body, hdr})
		}
		return out, f
	}
	base, _ := run(false)
	hitsBase := hits.Swap(0)
	flagged, ff := run(true)
	hitsFlag := hits.Swap(0)
	if hitsBase != int64(len(probes)) || hitsFlag != hitsBase {
		t.Fatalf("stub saw %d requests without the flag and %d with it, want %d each", hitsBase, hitsFlag, len(probes))
	}
	for i, p := range probes {
		a, b := base[i], flagged[i]
		if a.code != b.code || a.body != b.body || !headersEqual(a.hdr, b.hdr) || a.code != http.StatusTeapot {
			t.Errorf("%s %s differs with native_doors on a proxying listener: %d %q %v vs %d %q %v",
				p.method, p.path, a.code, a.body, a.hdr, b.code, b.body, b.hdr)
		}
	}
	if ff.m.stageWiring().Load() != nil {
		t.Error("a proxying listener wired the stage backend")
	}
	if ff.s.StageRoomMap().Written() {
		t.Error("room map written on a proxying listener")
	}
}

func headersEqual(a, b http.Header) bool {
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		if !slices.Equal(av, b[k]) {
			return false
		}
	}
	return true
}

// The handler alone (no Server) also refuses to turn the doors on for a
// proxying listener, so the rule does not depend on startStageUI's check.
func TestNativeDoors_HandlerRefusesOnProxyingListener(t *testing.T) {
	var hits atomic.Int64
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("python"))
	}))
	t.Cleanup(stub.Close)
	links := NewShareLinkStoreWithLedger("")
	links.appendEvent = func(string, string, *EventEnvelope) error { return nil }
	if _, err := links.Import(ShareLinkImport{Kind: ShareLinkKindShare, Surface: "stage/home/claude-web", Actor: "claude-web",
		Role: "guest", Scope: []string{"stage:home"}, IntegrityHash: sha256Hex(nativeKeyWeb)}, ""); err != nil {
		t.Fatal(err)
	}
	c := StageUIConfig{Upstream: stub.URL, NativeDoors: true,
		nativeMCP: func() *MCPServer { t.Error("the proxying listener reached the native MCP server"); return nil }}
	c.shareLinks = func() *ShareLinkStore { return links }
	h := stageUIHandlerOf(t, c)
	rec := ownedRequest(t, h, http.MethodPost, "/mcp-connector/"+nativeKeyWeb+"/mcp", nil)
	if rec.Body.String() != "python" || hits.Load() != 1 {
		t.Fatalf("proxying listener with native_doors = %d %q (stub hits %d), want the stub's answer", rec.Code, rec.Body.String(), hits.Load())
	}
}

// ─── the room map ─────────────────────────────────────────────────────────

func TestStageRoomMap_WriteOnceAndReplay(t *testing.T) {
	root := t.TempDir()
	m := NewStageRoomMap(root)
	if m.Written() || m.Len() != 0 {
		t.Fatal("a new map is not written")
	}
	if _, ok := m.Lookup("r-one"); ok {
		t.Fatal("lookup before the write must miss")
	}
	for name, entries := range map[string]map[string]string{
		"empty":         {},
		"empty id":      {"": "k1"},
		"padded id":     {" r": "k1"},
		"duplicate dst": {"a": "k1", "b": "k1"},
	} {
		if err := m.Write(testAttemptA, entries, "t"); err == nil {
			t.Errorf("%s: invalid map accepted", name)
		}
	}
	if m.Written() {
		t.Fatal("an invalid write left the map written")
	}
	entries := map[string]string{"r-one": "kernel-1", "r-two": "kernel-2"}
	if err := m.Write(testAttemptA, entries, "test"); err != nil {
		t.Fatal(err)
	}
	entries["r-three"] = "kernel-3" // the caller's map is not aliased
	if m.Len() != 2 {
		t.Fatalf("map aliased the caller's: len %d", m.Len())
	}
	if err := m.Write(testAttemptA, map[string]string{"x": "y"}, "again"); err != ErrStageRoomMapAlreadyWritten {
		t.Fatalf("second write = %v, want ErrStageRoomMapAlreadyWritten", err)
	}
	if k, ok := m.Lookup("r-two"); !ok || k != "kernel-2" {
		t.Fatalf("lookup r-two = %q %v", k, ok)
	}
	if _, ok := m.Lookup("r-three"); ok {
		t.Fatal("an unmapped id resolved")
	}

	re, err := OpenStageRoomMap(root)
	if err != nil {
		t.Fatal(err)
	}
	if !re.Written() || !slices.Equal(re.PythonRoomIDs(), []string{"r-one", "r-two"}) {
		t.Fatalf("replay: written %v ids %v", re.Written(), re.PythonRoomIDs())
	}
	var nilMap *StageRoomMap
	if nilMap.Written() || nilMap.Len() != 0 {
		t.Fatal("a nil map reads as no map")
	}
	if _, ok := nilMap.Lookup("r-one"); ok {
		t.Fatal("a nil map resolved a room")
	}
}

// A bucket nobody can vouch for leaves the Stage empty and refuses new writes.
func TestStageRoomMap_BadBucketFailsClosed(t *testing.T) {
	root := t.TempDir()
	good := NewStageRoomMap(root)
	if err := good.Write(testAttemptA, map[string]string{"r-one": "kernel-1"}, "test"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".cog", "ledger", StageRoomMapLedgerBucket, "events.jsonl")
	line, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// Two writes in the bucket (only a tamperer can make one).
	if err := os.WriteFile(path, append(line, line...), 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := OpenStageRoomMap(root)
	if err == nil || m.Written() {
		t.Fatalf("a bucket with two writes: err %v written %v, want an error and no map", err, m.Written())
	}
	if werr := m.Write(testAttemptA, map[string]string{"r-two": "kernel-2"}, "t"); werr == nil {
		t.Error("a map replayed from a bad bucket accepted a write")
	}

	// A torn line.
	if err := os.WriteFile(path, []byte("{not json\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if m, err := OpenStageRoomMap(root); err == nil || m.Written() {
		t.Fatalf("a bucket with a torn line: err %v written %v", err, m.Written())
	}
}

// Only the map's own path writes its bucket.
func TestStageRoomMap_BucketIsReserved(t *testing.T) {
	root := t.TempDir()
	env := &EventEnvelope{HashedPayload: EventPayload{Type: StageRoomMapEventType, Timestamp: time.Now().Format(time.RFC3339),
		SessionID: StageRoomMapLedgerBucket, Data: map[string]interface{}{"entries": map[string]interface{}{"x": "y"}}}}
	if err := AppendEvent(root, StageRoomMapLedgerBucket, env); err == nil {
		t.Fatal("AppendEvent wrote the reserved stage-room-map bucket")
	}
}
