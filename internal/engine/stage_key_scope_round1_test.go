// stage_key_scope_round1_test.go — the share-key scoping defaults of review
// round 1 (stage_key_scope.go, serve_stage_ui_native_doors.go,
// serve_stage_ui_connector.go, stage_front_turner.go): node-wide reads are
// owner-only, tools/list offers a key only what it may call, a connector_actor
// naming the owner admits no key, every line a key writes carries its link id,
// and the edge check with no upstream has no default actor. Loopback and fakes
// only.
package engine

import (
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stageKeyNodeReads are the reads that range over the node, not a room.
var stageKeyNodeReads = []string{"memory_search", "research_search", "read_cogdoc"}

// stageKeyListedNames is the stage set a share key is offered, sorted: every
// stage tool stageKeyToolRefusal does not refuse.
func stageKeyListedNames() []string {
	var out []string
	for _, n := range stageToolNames {
		if stageKeyToolRefusal(n) == "" {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

func keyScopeToolNames(tools []*mcp.Tool) []string {
	var out []string
	for _, tl := range tools {
		out = append(out, tl.Name)
	}
	slices.Sort(out)
	return out
}

// A room key and a home key are refused each node-wide read with a clear
// error, before the handler runs; the owner's OAuth door still runs them.
func TestKeyDoor_NodeReadsAreOwnerOnly(t *testing.T) {
	f := newKeyScopeFixture(t)
	f.kernelWrites()
	args := map[string]map[string]any{
		"memory_search":   {"query": "anything"},
		"research_search": {"query": "anything"},
		"read_cogdoc":     {"uri": "cog://mem/semantic/anything.md"},
	}
	for _, key := range []string{keyScopeRoomKey, nativeKeyWeb} {
		sess := f.connect(key)
		for _, name := range stageKeyNodeReads {
			got, isErr := f.callRes(sess, name, args[name])
			want := name + " is not available on a share-key connector: only the owner's signed-in connector (the /mcp door) may use it; nothing was done"
			if !isErr || got != want {
				t.Errorf("key %.8s: %s = %q (error %v), want %q", key, name, got, isErr, want)
			}
		}
	}
	for _, name := range stageKeyNodeReads {
		if p := stageToolPolicies[name]; p.class != stageToolOwnerOnly || p.key != stageKeyClosed {
			t.Errorf("%s is classified %+v, want owner-only and closed to share keys", name, p)
		}
	}

	e := newOAuthDoorEnv(t, nil)
	sess, tools := e.connect(e.signIn(stageOAuthDuetClient, doorClaudeCB, testVerifier).AccessToken)
	for _, name := range stageKeyNodeReads {
		if !hasTool(tools, name) {
			t.Errorf("owner OAuth: %s is not listed", name)
		}
		res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args[name]})
		if err != nil {
			t.Fatalf("owner OAuth: %s: %v", name, err)
		}
		if got := probeResultText(res); strings.Contains(got, "share-key connector") {
			t.Errorf("owner OAuth: %s was refused as a share key: %s", name, got)
		}
	}
}

// tools/list offers a share key exactly the tools it may call; the owner's
// OAuth door still lists every stage tool, and the tools/call gate still
// refuses a refused tool that a client names without listing.
func TestKeyDoor_ToolsListOffersOnlyCallableTools(t *testing.T) {
	f := newKeyScopeFixture(t)
	want := stageKeyListedNames()
	for _, name := range []string{"delegate_task", "stop_work", "create_room", "revoke_keys", "restart_kernel", "kernel_restart_status", "review_sign_ins", "irc_sync", "irc_send", "memory_search", "research_search", "read_cogdoc"} {
		if slices.Contains(want, name) {
			t.Fatalf("%s would be offered to a share key", name)
		}
	}
	for _, key := range []string{keyScopeRoomKey, nativeKeyWeb} {
		sess := f.connect(key)
		res, err := sess.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := keyScopeToolNames(res.Tools); !slices.Equal(got, want) {
			t.Errorf("key %.8s: tools/list = %v, want %v", key, got, want)
		}
		if got, isErr := f.callRes(sess, "delegate_task", map[string]any{"binding_id": "CW-1A2B", "task": "x"}); !isErr || !strings.Contains(got, "is not available on a share-key connector") {
			t.Errorf("key %.8s: unlisted delegate_task called anyway = %q (error %v), want the gate's refusal", key, got, isErr)
		}
	}
	e := newOAuthDoorEnv(t, nil)
	_, tools := e.connect(e.signIn(stageOAuthDuetClient, doorClaudeCB, testVerifier).AccessToken)
	all := slices.Clone(stageToolNames)
	slices.Sort(all)
	if got := keyScopeToolNames(tools); !slices.Equal(got, all) {
		t.Errorf("owner OAuth tools/list = %v, want the whole stage set %v", got, all)
	}
}

// A connector_actor that names the owner (the OAuth door's actor or the
// Python Stage's relay person) admits no key on the native key door, even a
// live key of that actor, and the refusal is logged.
func TestNativeDoors_ConnectorActorOwnerRefused(t *testing.T) {
	for _, actor := range []string{oauthActor, stageRelayPerson, " " + oauthActor + " ", strings.ToUpper(oauthActor)} {
		logs := captureSlog(t)
		f := newNativeFixtureWith(t, StageUIUpstreamNone, true, func(c *StageUIConfig) { c.ConnectorActor = actor })
		if f.native == nil || f.native.actor != "" {
			t.Fatalf("connector_actor %q: the door kept an actor (%v)", actor, f.native)
		}
		if !strings.Contains(logs.String(), "connector_actor names the owner") {
			t.Errorf("connector_actor %q: the refusal was not logged: %s", actor, logs.String())
		}
		tok := "NATIVEOWNERHOMEKEY000001"
		if _, err := f.links.Import(ShareLinkImport{Kind: ShareLinkKindShare, Surface: "stage/home/" + oauthActor, Actor: oauthActor, Role: "owner",
			Scope: []string{"stage:home"}, IntegrityHash: sha256Hex(tok)}, ""); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{tok, nativeKeyWeb} {
			code, body, _ := f.raw("POST", "/mcp-connector/"+key+"/mcp",
				map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}, keyScopeInit)
			if code != 403 || body != string(stageConnectorKeyRefusal) {
				t.Errorf("connector_actor %q, key %.8s: %d %.120q, want the Stage's 403", actor, key, code, body)
			}
		}
	}
	if !stageConnectorActorIsOwner(oauthActor) || !stageConnectorActorIsOwner(stageRelayPerson) || stageConnectorActorIsOwner(DefaultStageConnectorActor) || stageConnectorActorIsOwner("") {
		t.Error("stageConnectorActorIsOwner gives the wrong answer")
	}
}

// The stage_ui_listeners builder refuses an entry's owner connector_actor:
// it logs it with the entry's name, and the entry's key door (native and
// edge) admits no key, while the entry still starts.
func TestStageUIListeners_ConnectorActorOwnerRefused(t *testing.T) {
	logs := captureSlog(t)
	f := newNativeFixtureWithEntries(t, func(c *Config) {
		c.StageUI = StageUIConfig{Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone, PublicHost: k5PublicHost}
		c.StageUIListeners = []StageUIListenerConfig{{Name: "stage-next", UpstreamSet: true, StageUI: StageUIConfig{
			Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone, PublicHost: k5PublicHost, NativeDoors: true,
			ConnectorAuth: StageUIConnectorAuthEnforce, ConnectorActor: oauthActor,
		}}}
	})
	next := f.s.stageUIListenerAddr("stage-next")
	if next == "" {
		t.Fatal("stage-next did not start")
	}
	logged := false
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "listener's key door admits no key: connector_actor names the owner") && strings.Contains(line, "listener=stage-next") {
			logged = true
		}
	}
	if !logged {
		t.Errorf("the builder did not log the refusal with the entry's name: %s", logs.String())
	}
	f.s.stageUIMu.Lock()
	g := f.s.stageUIListeners["stage-next"].guard
	f.s.stageUIMu.Unlock()
	if g.connector == nil || !g.connector.closed {
		t.Fatalf("stage-next's edge check is not closed: %+v", g.connector)
	}
	tok := "NATIVEOWNERHOMEKEY000002"
	if _, err := f.links.Import(ShareLinkImport{Kind: ShareLinkKindShare, Surface: "stage/home/" + oauthActor, Actor: oauthActor, Role: "owner",
		Scope: []string{"stage:home"}, IntegrityHash: sha256Hex(tok)}, ""); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{tok, nativeKeyWeb} {
		code, body := hostDo(t, next, k5PublicHost, "POST", "/mcp-connector/"+key+"/mcp", keyScopeInit)
		if code != 403 || body != string(stageConnectorKeyRefusal) {
			t.Errorf("stage-next, key %.8s: %d %.120q, want the Stage's 403", key, code, body)
		}
	}
	if g.connector.stats().Refused == 0 {
		t.Error("the edge check refused nothing: the refusals came from somewhere else")
	}
}

// Every line a key writes carries its link id in origin.link, so two links of
// the same actor are told apart in the ledger and in what the tools show; and
// Cog's catch-up labels such a line as a share link's, never as the owner,
// even with a people map that names the actor.
func TestKeyDoor_LinesCarryLinkAndCatchupLabelsThem(t *testing.T) {
	f := newKeyScopeFixture(t)
	f.kernelWrites()
	roomLink, _ := f.links.Resolve(keyScopeRoomKey)
	homeLink, _ := f.links.Resolve(nativeKeyWeb)
	if roomLink.Actor != homeLink.Actor || roomLink.LinkID == homeLink.LinkID {
		t.Fatalf("the fixture needs two links of one actor: %+v %+v", roomLink, homeLink)
	}
	roomSess, homeSess := f.connect(keyScopeRoomKey), f.connect(nativeKeyWeb)
	post := func(sess *mcp.ClientSession, text string) {
		t.Helper()
		if got := f.call(sess, "post_message", map[string]any{"binding_id": "CW-1A2B", "text": text, "turn": "none"}); !strings.Contains(got, `"message_id"`) {
			t.Fatalf("post %q = %s", text, got)
		}
	}
	post(roomSess, "first, seen")
	post(roomSess, "from the room key")
	post(homeSess, "from the home key")

	src := &stageFrontRoomSource{rooms: f.rooms}
	hist, err := src.FrontHistory(f.roomA)
	if err != nil {
		t.Fatal(err)
	}
	links := map[string]string{}
	var mark string
	for _, h := range hist {
		if h.Origin == nil || h.Origin["kind"] != stageKeyOriginKind {
			continue
		}
		link, _ := h.Origin["link"].(string)
		links[h.Text] = link
		if h.Text == "first, seen" {
			mark = h.ID
		}
	}
	if links["from the room key"] != roomLink.LinkID || links["from the home key"] != homeLink.LinkID {
		t.Fatalf("origin.link in the ledger = %v, want the room key's %s and the home key's %s", links, roomLink.LinkID, homeLink.LinkID)
	}
	// What the tools show carries it too.
	if got := f.call(homeSess, "stage_sync", map[string]any{"binding_id": "CW-1A2B"}); !strings.Contains(got, roomLink.LinkID) || !strings.Contains(got, homeLink.LinkID) {
		t.Errorf("stage_sync does not show the two link ids: %.600s", got)
	}

	people := StageFrontPeopleMap{oauthActor: "Chaz", roomLink.Actor: "Chaz"}
	in := stageFrontPromptIn{RoomID: f.roomA, History: hist, People: people}
	got := stageFrontCatchup(in, mark)
	for _, want := range []string{
		"- [share link " + roomLink.Actor + " (" + roomLink.LinkID + ")] from the room key",
		"- [share link " + homeLink.Actor + " (" + homeLink.LinkID + ")] from the home key",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("catch-up has no line %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "[Chaz]") {
		t.Errorf("catch-up labels a key's line as the owner:\n%s", got)
	}
	// A forged-looking origin naming the owner as label is still a share link.
	if l := stageFrontSpeakerLabel(people, StageFrontLine{Kind: "me", Who: oauthActor, By: oauthActor,
		Origin: map[string]any{"kind": stageKeyOriginKind, "label": oauthActor, "link": "link-x"}}); l != "share link "+oauthActor+" (link-x)" {
		t.Errorf("speaker label = %q, want the share-link label", l)
	}
	if l, ok := stageFrontFromLabel(people, StageTurnItem{Who: oauthActor, Origin: map[string]any{"kind": stageKeyOriginKind, "label": "claude-web", "link": "link-y"}}); !ok || l != "share link claude-web (link-y)" {
		t.Errorf("turn from-label = %q %v, want the share-link label", l, ok)
	}
}

// LiveRoomsOf keeps to the one actor: another actor's room key adds nothing to
// a home key's scope, in the store and through the door.
func TestLiveRoomsOf_OtherActorsRoomsExcluded(t *testing.T) {
	links := NewShareLinkStoreWithLedger("")
	links.appendEvent = func(string, string, *EventEnvelope) error { return nil }
	for _, in := range []ShareLinkImport{
		{Kind: ShareLinkKindShare, Surface: "stage/room/r1/member/p1", Actor: "p1", Role: "guest", Room: "r1", Scope: []string{"stage:room:r1"}, IntegrityHash: sha256Hex("lr1")},
		{Kind: ShareLinkKindShare, Surface: "stage/room/r2/member/p2", Actor: "p2", Role: "guest", Room: "r2", Scope: []string{"stage:room:r2"}, IntegrityHash: sha256Hex("lr2")},
		{Kind: ShareLinkKindShare, Surface: "stage/room/r3/owner", Actor: "p2", Role: "owner", Room: "r3", Scope: []string{"stage:room:r3"}, IntegrityHash: sha256Hex("lr3")},
	} {
		if _, err := links.Import(in, ""); err != nil {
			t.Fatal(err)
		}
	}
	if got := links.LiveRoomsOf("p1"); len(got) != 1 || !got["r1"] {
		t.Errorf("LiveRoomsOf(p1) = %v, want {r1}", got)
	}
	if got := links.LiveRoomsOf("p2"); len(got) != 2 || !got["r2"] || !got["r3"] {
		t.Errorf("LiveRoomsOf(p2) = %v, want {r2, r3}", got)
	}

	// Through the door: vroku holds a member key on r-two; claude-web's home
	// key still sees r-one alone, and vroku's home key does not see r-one.
	f := newKeyScopeFixture(t)
	f.memberKey("vroku", "r-two")
	if got := roomIDs(t, f.call(f.connect(nativeKeyWeb), "list_rooms", map[string]any{})); !slices.Equal(got, []string{"r-one"}) {
		t.Errorf("claude-web's home key with vroku holding r-two: list_rooms = %v, want only r-one", got)
	}
}

// The edge check's default matches the native door's where it fronts no
// upstream: an unset or malformed connector_actor refuses every key. A
// listener that proxies to the Python Stage keeps the Stage's own default.
func TestEdgeCheck_NoUpstreamFailsClosed(t *testing.T) {
	none := func() *ShareLinkStore { return nil }
	for _, tc := range []struct {
		actor     string
		noDefault bool
		closed    bool
		want      string
	}{
		{"", false, false, DefaultStageConnectorActor},
		{"  ", false, false, DefaultStageConnectorActor},
		{"", true, true, ""},
		{"*", true, true, ""},
		{"claude web", true, true, ""},
		{DefaultStageConnectorActor, true, false, DefaultStageConnectorActor},
		{"vroku", false, false, "vroku"},
		{oauthActor, false, true, ""},
		{stageRelayPerson, true, true, ""},
	} {
		c := newConnectorAuth(StageUIConnectorAuthEnforce, tc.actor, tc.noDefault, tc.noDefault, none, nil, nil)
		if c.closed != tc.closed || c.actor != tc.want {
			t.Errorf("actor %q noDefault %v: closed %v actor %q, want closed %v actor %q", tc.actor, tc.noDefault, c.closed, c.actor, tc.closed, tc.want)
		}
	}

	// Through a listener with no upstream and connector_auth enforce, with no
	// connector_actor: the edge refuses a live claude-web key itself.
	f := newNativeFixtureWith(t, StageUIUpstreamNone, true, func(c *StageUIConfig) {
		c.ConnectorActor = ""
		c.ConnectorAuth = StageUIConnectorAuthEnforce
	})
	f.s.stageUIMu.Lock()
	g := f.s.stageUIGuard
	f.s.stageUIMu.Unlock()
	if g == nil || g.connector == nil || !g.connector.closed {
		t.Fatal("the edge check with no upstream and no connector_actor is not closed")
	}
	code, body, _ := f.raw("POST", "/mcp-connector/"+nativeKeyWeb+"/mcp",
		map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}, keyScopeInit)
	if code != 403 || body != string(stageConnectorKeyRefusal) {
		t.Errorf("live claude-web key: %d %.120q, want the Stage's 403", code, body)
	}
	if g.connector.stats().Refused != 1 {
		t.Errorf("edge refusals = %d, want 1 (the edge, not the door, refused it)", g.connector.stats().Refused)
	}
}

// An entry that proxies to an upstream and whose connector_actor names the
// owner admits no key at the edge, an IRC seat key included: the edge check
// answers the Stage's 403 and the upstream never sees the request. The IRC
// seat-key branch belongs to the native door alone (no upstream).
func TestStageUIListeners_ConnectorActorOwnerRefusedWithUpstreamRefusesIRCKey(t *testing.T) {
	py, pyHits := stubUpstream(t, "python")
	f := newNativeFixtureWithEntries(t, func(c *Config) {
		c.StageUI = StageUIConfig{Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone, PublicHost: k5PublicHost}
		c.StageUIListeners = []StageUIListenerConfig{{Name: "stage-up", UpstreamSet: true, StageUI: StageUIConfig{
			Addr: "127.0.0.1:0", Upstream: py.URL, PublicHost: k5PublicHost,
			ConnectorAuth: StageUIConnectorAuthEnforce, ConnectorActor: oauthActor,
		}}}
	})
	up := f.s.stageUIListenerAddr("stage-up")
	if up == "" {
		t.Fatal("stage-up did not start")
	}
	f.s.stageUIMu.Lock()
	g := f.s.stageUIListeners["stage-up"].guard
	f.s.stageUIMu.Unlock()
	if g.connector == nil || !g.connector.closed {
		t.Fatalf("stage-up's edge check is not closed: %+v", g.connector)
	}
	if g.connector.native {
		t.Error("stage-up's edge check runs the native door's IRC seat-key branch, with an upstream")
	}
	const key = "IRCSEATKEYBEHINDUPSTREAM0001"
	if _, err := f.links.Import(ircLink("stage/irc/Vroku", "vroku", key), ""); err != nil {
		t.Fatal(err)
	}
	if l, ok := f.links.Resolve(key); !ok || !isStageIRCLink(l) {
		t.Fatalf("the fixture's key is not an IRC seat key: %+v", l)
	}
	before := pyHits.Load()
	code, body := hostDo(t, up, k5PublicHost, "POST", "/mcp-connector/"+key+"/mcp", keyScopeInit)
	if code != 403 || body != string(stageConnectorKeyRefusal) {
		t.Errorf("stage-up, IRC seat key: %d %.120q, want the Stage's 403", code, body)
	}
	if n := pyHits.Load() - before; n != 0 {
		t.Errorf("the upstream saw %d request(s) for a refused IRC seat key", n)
	}
}
