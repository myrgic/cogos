// mcp_stage_presence_test.go — native read_presence: stage_sync's visibility
// and refusals, the room spec's members, the seats holding a live binding by
// name only, last_active_ts left out when uses are not recorded, a read that
// writes nothing, and the tools/list entry.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/room"
)

func (f *syncFixture) presence(ctx context.Context, id string) string {
	f.t.Helper()
	raw, _ := json.Marshal(map[string]any{"binding_id": id})
	in, err := stageReadPresenceArgs(raw)
	if err != nil {
		f.t.Fatalf("read_presence args %s: %v", raw, err)
	}
	return f.m.stageReadPresenceText(ctx, in)
}

// bind attaches ctx's seat to room through attach_room and returns the KB- id.
func (f *syncFixture) bind(ctx context.Context, room string) string {
	f.t.Helper()
	got := f.attach(ctx, map[string]any{"room": room, "session": "sess-secret"})
	m := kbIDRe.FindStringSubmatch(got)
	if m == nil {
		f.t.Fatalf("attach = %s", got)
	}
	return m[1]
}

// oauthSeat is the context the OAuth door gives a registered client.
func oauthSeat(client string) context.Context {
	return withStageAttribution(context.Background(), stageOAuthAttribution(stageOAuthPrincipal{Actor: oauthActor, ClientID: client, GrantID: "grant-secret"}))
}

// newPresenceFixture is the sync fixture on a room whose spec names three
// people (one by an address) and two agents, on two nodes, with the writes
// flipped to the kernel.
func newPresenceFixture(t *testing.T) *syncFixture {
	t.Helper()
	f := newSyncFixtureRoom(t, func(st *RoomBoardStore, rf *roomStoreFixture) string {
		body := rf.genesisBody("Presence")
		body["owner"] = "pat"
		body["members"] = map[string]any{
			"pat":             map[string]any{"type": "person", "role": "owner", "homes": []any{"node-a"}, "discord": "discord-secret"},
			"sam":             map[string]any{"type": "person", "role": "collaborator", "homes": []any{"node-b"}},
			"jo@mail.example": map[string]any{"type": "person", "role": "guest", "homes": []any{"node-b"}},
			"helper@node-a":   map[string]any{"type": "agent", "role": "agent", "node": "node-a", "class": "class-secret"},
			"scout@node-b":    map[string]any{"type": "agent", "role": "agent", "node": "node-b"},
		}
		body["dispatch"] = map[string]any{"node": "node-a"}
		body["floor"] = map[string]any{}
		g, err := room.NewAppender("", rf.key.DeviceID(), rf.key.priv).Genesis(room.Actor{Person: "pat"}, body, rf.hlc())
		if err != nil {
			t.Fatal(err)
		}
		id, err := g.ID()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.Append(id, roomJSON(t, g), nil, RoomCaller{Actor: "pat"}); err != nil {
			t.Fatal(err)
		}
		return id
	})
	f.flip()
	return f
}

const presenceMembers = `"members": [{"id": "helper", "type": "agent", "role": "agent"}, {"id": "jo", "type": "person", "role": "guest"}, ` +
	`{"id": "pat", "type": "person", "role": "owner"}, {"id": "sam", "type": "person", "role": "collaborator"}, ` +
	`{"id": "scout", "type": "agent", "role": "agent"}]`

// Every binding is answered as stage_sync answers it: the same refusal byte
// for byte, or that room's presence.
func TestStageReadPresence_VisibilityMatchesStageSync(t *testing.T) {
	v := newVisFixture(t)
	callers := map[string]context.Context{
		"claude-web": seat("link-web"), "oauth client": dotSeat(), "claude.ai oauth": claudeOAuthSeat(),
		"guest":        withStageAttribution(context.Background(), StageAttribution{Guest: "guest", By: "guest"}),
		"unattributed": context.Background(),
	}
	ids := map[string]string{"CW-9999": "", "KB-0000": "", "": ""}
	for py := range visRooms {
		ids[visBinding(py)] = py
	}
	check := func(when string, want int) {
		t.Helper()
		served := 0
		for name, ctx := range callers {
			for binding, py := range ids {
				// Keep each seat under the refusal throttle's threshold.
				v.advance(stageBindingRefusalWindow)
				s, p := v.sync(ctx, map[string]any{"binding_id": binding}), v.presence(ctx, binding)
				if _, refused := decodeObj(t, s)["error"]; refused {
					if p != s {
						t.Errorf("%s: %s on %q: read_presence %s, stage_sync %s", when, name, binding, p, s)
					}
					continue
				}
				served++
				if want := `{"room_id": "` + py + `", "members": [{"id": "chaz", "type": "person", "role": "owner"}], "attached": []}`; p != want {
					t.Errorf("%s: %s on %s: %s\nwant %s", when, name, binding, p, want)
				}
			}
		}
		if served != want {
			t.Errorf("%s: %d bindings served, want %d", when, served, want)
		}
	}
	check("pre-flip", 6)
	v.flip()
	check("post-flip", 6)
	if got := v.presence(seat("link-web"), visBinding("eeee05")); !strings.Contains(got, "room eeee05 is archived") {
		t.Errorf("archived = %s", got)
	}
	v.advance(2 * ConnectorBindingTTL)
	check("expired", 0)
}

// The members are the spec's, and each attached seat is there once, by the
// name its messages carry, with its newest last use. A binding on another
// room, a lapsed one, an imported CW- one, a guest's and an unregistered
// client's are not there.
func TestStageReadPresence_MembersAndSeats(t *testing.T) {
	f := newPresenceFixture(t)
	other, _, err := f.rooms.CreateRoom("pr-other", "Other", RoomCaller{Actor: "pat"})
	if err != nil {
		t.Fatal(err)
	}
	f.useRoomMap(map[string]string{syncPyRoom: f.kroom, "aaaa01": other}, map[string]StageRoomAccess{syncPyRoom: {}, "aaaa01": {}})
	web, dot, duet, codex := seat("link-a"), oauthSeat(stageOAuthDotClient), oauthSeat(stageOAuthDuetClient), oauthSeat(stageOAuthCodexClient)
	f.bind(codex, syncPyRoom)
	f.advance(20 * time.Hour)
	f.bind(duet, "aaaa01") // still live below, so only its room keeps it out
	f.importCW(syncBinding, time.Hour, "")
	first := f.bind(web, syncPyRoom)
	f.bind(dot, syncPyRoom)
	dotAt := f.clock().Unix()
	f.advance(time.Hour)
	// claude-web again, by a second link and by claude.ai's client: one seat.
	f.bind(seat("link-b"), syncPyRoom)
	f.bind(claudeOAuthSeat(), syncPyRoom)
	f.advance(4 * time.Hour) // codex, 25 h idle, has lapsed
	f.sync(web, map[string]any{"binding_id": first})
	webAt := f.clock().Unix()
	f.advance(time.Minute)
	// The newest uses of all, and live: were either row taken for a named seat
	// it would show as a seat or as a later last_active_ts.
	for _, c := range []ConnectorBindingCaller{
		{Seat: "guest:guest-secret", GuestPID: "guest-secret"},
		{Seat: "client:https://unregistered.example/c.json", ClientID: "https://unregistered.example/c.json"},
	} {
		if _, _, err := f.table().Mint(syncPyRoom, "", c); err != nil {
			t.Fatal(err)
		}
	}

	want := fmt.Sprintf(`{"room_id": "%s", %s, "attached": [{"seat": "claude-web", "last_active_ts": %d}, {"seat": "cog-dot", "last_active_ts": %d}]}`,
		syncPyRoom, presenceMembers, webAt, dotAt)
	for name, id := range map[string]string{"KB-": first, "CW-": syncBinding} {
		if got := f.presence(web, id); got != want {
			t.Errorf("on a %s binding:\n got %s\nwant %s", name, got, want)
		}
	}
	// Uses no longer recorded for the room: the time is left out.
	if _, err := f.own.Set(StageWritesSubject, StageOwnerPython, 1, "test", "back"); err != nil {
		t.Fatal(err)
	}
	if got, want := f.presence(web, first), `"attached": [{"seat": "claude-web"}, {"seat": "cog-dot"}]}`; !strings.HasSuffix(got, want) {
		t.Errorf("uses not recorded: %s\nwant the end %s", got, want)
	}
}

// A seat whose binding is live but that the room is no longer visible to
// (stageRoomVisible, the rule attach_room and stage_sync apply) is not there.
func TestStageReadPresence_SeatsTheRoomIsHiddenFrom(t *testing.T) {
	f := newPresenceFixture(t)
	web, dot := seat("link-a"), oauthSeat(stageOAuthDotClient)
	webID, dotID := f.bind(web, syncPyRoom), f.bind(dot, syncPyRoom)
	f.bind(claudeOAuthSeat(), syncPyRoom)
	for _, tc := range []struct {
		createdBy          string
		ctx, hidden        context.Context
		id, hiddenID, seat string
	}{
		{stageClaudeWeb, web, dot, webID, dotID, "claude-web"},
		{stageOAuthDotClient, dot, web, dotID, webID, "cog-dot"},
	} {
		f.useRoomMap(map[string]string{syncPyRoom: f.kroom}, map[string]StageRoomAccess{syncPyRoom: {Private: true, CreatedBy: tc.createdBy}})
		if got := f.sync(tc.hidden, map[string]any{"binding_id": tc.hiddenID}); !strings.Contains(got, "is gone; re-attach") {
			t.Fatalf("private to %s: the other seat still syncs: %s", tc.seat, got)
		}
		want := fmt.Sprintf(`"attached": [{"seat": "%s", "last_active_ts": %d}]}`, tc.seat, f.clock().Unix())
		if got := f.presence(tc.ctx, tc.id); !strings.HasSuffix(got, want) {
			t.Errorf("private to %s: %s\nwant the end %s", tc.seat, got, want)
		}
	}
}

// A seat whose sign-in was revoked is not there, though its binding is live: a
// revoked share link, a client with no live grant left, and a client whose
// approving device was revoked. The production backend is wired to check it.
func TestStageReadPresence_RevokedSignInIsNotListed(t *testing.T) {
	f := newPresenceFixture(t)
	s := &Server{cfg: &Config{WorkspaceRoot: t.TempDir()}, shareLinks: NewShareLinkStoreWithLedger(""), oauth: NewOAuthStoreWithLedger("")}
	if r := s.newStageEmptyBackend().Bindings.(*stageMappedBindings); r.liveSeats == nil {
		t.Error("the production backend does not check sign-ins")
	}
	f.m.stageReady().b.Bindings.(*stageMappedBindings).liveSeats = s.stageLiveSeats
	link := func(kind, surface, token string) *ShareLink {
		t.Helper()
		l, err := s.shareLinks.Import(ShareLinkImport{Kind: kind, Surface: surface, Actor: oauthActor, Role: "owner",
			Scope: []string{"stage:x"}, IntegrityHash: sha256Hex(token)}, "")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	grant := func(client string) string {
		t.Helper()
		g, err := s.oauth.CreateGrant(OAuthGrantInput{ClientID: client, Actor: oauthActor, Delegate: oauthDelegate,
			Scope: []string{OAuthScopeMCPConnector}, Resource: doorResource,
			Consent: OAuthConsent{RequestID: "req", ApprovedVia: OAuthApprovedViaPairedDevice, ApproverDevice: sha256Hex("device")}})
		if err != nil {
			t.Fatal(err)
		}
		return g.GrantID
	}
	revoke := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	device := link(ShareLinkKindDevice, stageSurfacePrefix+"device-a", "device")
	key := link(ShareLinkKindShare, stageSurfacePrefix+"key-a", "key")
	grant(stageOAuthDuetClient)
	dot1, dot2, claude := grant(stageOAuthDotClient), grant(stageOAuthDotClient), grant(stageOAuthClaudeAIClient)
	duet := oauthSeat(stageOAuthDuetClient)
	id := f.bind(duet, syncPyRoom)
	f.bind(seat(key.LinkID), syncPyRoom)
	f.bind(oauthSeat(stageOAuthDotClient), syncPyRoom)
	f.bind(claudeOAuthSeat(), syncPyRoom)
	check := func(when string, want ...string) {
		t.Helper()
		var o struct {
			Attached []struct{ Seat string }
		}
		if err := json.Unmarshal([]byte(f.presence(duet, id)), &o); err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, a := range o.Attached {
			got = append(got, a.Seat)
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: attached %v, want %v", when, got, want)
		}
	}
	check("all live", "claude-web", "cog-dot", "cog-duet")
	_, err := s.oauth.Revoke(claude, "test", "")
	revoke(err)
	check("claude.ai's grant revoked, the key link live", "claude-web", "cog-dot", "cog-duet")
	_, err = s.shareLinks.Revoke(key.LinkID)
	revoke(err)
	check("the key link revoked too", "cog-dot", "cog-duet")
	_, err = s.oauth.Revoke(dot1, "test", "")
	revoke(err)
	check("one of two grants revoked", "cog-dot", "cog-duet")
	_, err = s.oauth.Revoke(dot2, "test", "")
	revoke(err)
	check("both grants revoked", "cog-duet")
	_, err = s.shareLinks.Revoke(device.LinkID)
	revoke(err)
	check("the approving device revoked")
}

// Nothing that identifies a binding, client, link, grant, session, node or
// key is in the output, nor an address a member id holds.
func TestStageReadPresence_NothingSecret(t *testing.T) {
	f := newPresenceFixture(t)
	ids := []string{f.bind(seat("link-secret"), syncPyRoom), f.bind(oauthSeat(stageOAuthDotClient), syncPyRoom)}
	got := f.presence(seat("link-secret"), ids[0])
	if !strings.Contains(got, `"seat": "claude-web"`) || !strings.Contains(got, `"seat": "cog-dot"`) {
		t.Fatalf("both seats should be attached: %s", got)
	}
	bad := []string{"KB-", "CW-", "secret", "chatgpt", "http", "client", "oauth", "link", "@", "example", "node-a", "node-b", f.kroom}
	for _, id := range ids {
		bad = append(bad, f.table().IDHash(id)[:12], id[3:15])
	}
	spec, _ := f.rooms.Spec(f.kroom)
	for _, dev := range spec.Nodes {
		bad = append(bad, dev[:7])
	}
	for _, s := range bad {
		if strings.Contains(got, s) {
			t.Errorf("the output holds %q: %s", s, got)
		}
	}
	// Only these keys, at any depth.
	for _, k := range regexp.MustCompile(`"([a-z_]+)": `).FindAllStringSubmatch(got, -1) {
		if !strings.Contains(" room_id members id type role attached seat last_active_ts ", " "+k[1]+" ") {
			t.Errorf("unexpected key %q: %s", k[1], got)
		}
	}
}

// read_presence writes nothing: it slides no binding, its own or another
// seat's, mints and evicts none, and appends no entry or ledger event.
func TestStageReadPresence_WritesNothing(t *testing.T) {
	f := newPresenceFixture(t)
	web, dot := seat("link-a"), oauthSeat(stageOAuthDotClient)
	id, dotID := f.bind(web, syncPyRoom), f.bind(dot, syncPyRoom)
	f.importCW(syncBinding, ConnectorBindingTTL-time.Hour, "")
	var rooms boardLedger
	rooms.wire(t, f.rooms)
	tbl := f.table()
	tblEvents := 0
	tbl.workspaceRoot = t.TempDir()
	tbl.appendEvent = func(string, string, *EventEnvelope) error { tblEvents++; return nil }
	snapshot := func() map[string]ConnectorBinding {
		out := map[string]ConnectorBinding{}
		for h, b := range tbl.byHash {
			out[h] = *b
		}
		return out
	}
	before, entries, hash := fmt.Sprint(snapshot()), len(f.rooms.Entries(f.kroom)), f.foldHash()

	f.advance(2 * time.Hour) // the CW- row has lapsed; a read must not evict it
	for i := 0; i < 3; i++ {
		okObj(t, "read_presence", f.presence(web, id))
		okObj(t, "read_presence", f.presence(dot, dotID))
		f.presence(web, syncBinding)
	}
	if after := fmt.Sprint(snapshot()); after != before {
		t.Errorf("read_presence changed the binding table:\n%s\n%s", before, after)
	}
	if rooms.len() != 0 || tblEvents != 0 || len(f.rooms.Entries(f.kroom)) != entries || f.foldHash() != hash {
		t.Errorf("read_presence wrote: room events %d, table events %d, entries %d -> %d", rooms.len(), tblEvents, entries, len(f.rooms.Entries(f.kroom)))
	}
	// The counters are wired: stage_sync, a reader that slides, moves them.
	f.sync(web, map[string]any{"binding_id": id})
	if tblEvents == 0 || fmt.Sprint(snapshot()) == before {
		t.Error("stage_sync moved nothing; the checks above prove nothing")
	}
}

// tools/list shows the tool on the stage set, read-only, and its description
// says what attached does not prove. Unwired, it answers the not-ready text.
func TestStageReadPresence_ToolsListAndArguments(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	if got := m.stageReadPresenceText(seat("link-web"), "x"); got != stageErr(stageNotReady, true) {
		t.Errorf("unwired read_presence = %s", got)
	}
	srv := serveWithToolSets(t, m)
	var tool *mcp.Tool
	for _, tl := range listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))) {
		if tl.Name == "read_presence" {
			tool = tl
		}
	}
	if tool == nil {
		t.Fatal("read_presence is not listed for the stage set")
	}
	if a := tool.Annotations; a == nil || !a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint {
		t.Errorf("annotations = %+v, want read-only", tool.Annotations)
	}
	b, _ := json.Marshal(asJSONValue(t, tool).(map[string]any)["inputSchema"])
	if want := `{"properties":{"binding_id":{"title":"Binding Id","type":"string"}},"required":["binding_id"],"title":"read_presenceArguments","type":"object"}`; string(b) != want {
		t.Errorf("inputSchema = %s\nwant %s", b, want)
	}
	if !strings.Contains(tool.Description, "NOT prove that anyone is watching") {
		t.Errorf("description = %q", tool.Description)
	}
	for _, raw := range []string{`{}`, `{"binding_id":1}`, `{"binding_id":null}`, `[1]`} {
		if _, err := stageReadPresenceArgs(json.RawMessage(raw)); err == nil {
			t.Errorf("args %s were accepted", raw)
		}
	}
}
