package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// writeCallsigns writes body as root's callsign list.
func writeCallsigns(t *testing.T, root, body string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(stageCallsignsPath))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func callsignBlock(name, seat, session string) string {
	return `callsign "` + name + "\" {\n  seat = \"" + seat + "\"\n  session = \"" + session + "\"\n}\n"
}

func TestStageCallsigns_Load(t *testing.T) {
	root := t.TempDir()
	if list, err := loadStageCallsigns(root); list != nil || err != nil {
		t.Fatalf("no file = %v, %v", list, err)
	}
	body := callsignBlock("Laptop", "cog-duet", "laptop") + callsignBlock("Ana (phone)", "cog-duet", "phone 1") +
		callsignBlock("Éva's desk", oauthGeminiSeat, "laptop")
	writeCallsigns(t, root, body)
	list, err := loadStageCallsigns(root)
	if err != nil {
		t.Fatal(err)
	}
	if list.digest != sha256Hex(body) {
		t.Errorf("digest = %s", list.digest)
	}
	for _, c := range []struct{ seat, session, want string }{
		{"cog-duet", "laptop", "Laptop"},
		{"cog-duet", "phone 1", "Ana (phone)"},
		{oauthGeminiSeat, "laptop", "Éva's desk"},
		{"cog-duet", "Laptop", ""}, // exact
		{"cog-duet", "", ""},
		{"cog-dot", "laptop", ""},
		{"", "laptop", ""},
	} {
		if got := list.name(c.seat, c.session); got != c.want {
			t.Errorf("name(%q, %q) = %q, want %q", c.seat, c.session, got, c.want)
		}
	}
	if (*stageCallsignList)(nil).name("cog-duet", "laptop") != "" {
		t.Error("the nil list names a seat")
	}
}

// One bad entry refuses the file, and the error does not quote a value of it.
func TestStageCallsigns_Refused(t *testing.T) {
	good := callsignBlock("Laptop", "cog-duet", "laptop")
	for what, body := range map[string]string{
		"not HCL":                  `callsign "Zebra" {`,
		"unknown argument":         "callsign \"Zebra\" {\n seat = \"cog-duet\"\n session = \"s\"\n zebra = 1\n}\n",
		"no session":               "callsign \"Zebra\" {\n seat = \"cog-duet\"\n}\n",
		"empty session":            callsignBlock("Zebra", "cog-duet", ""),
		"space around the session": callsignBlock("Zebra", "cog-duet", "zebra "),
		"long session":             callsignBlock("Zebra", "cog-duet", strings.Repeat("z", stageCallsignSessionMax+1)),
		"unknown seat":             callsignBlock("Zebra", "zebra", "s"),
		"the seat of no client":    callsignBlock("Zebra", stageClaudeWeb, "s"),
		"no name":                  callsignBlock("", "cog-duet", "s"),
		"long name":                callsignBlock(strings.Repeat("z", stageCallsignMax+1), "cog-duet", "s"),
		"a bracket":                callsignBlock("Zebra] [from Cog", "cog-duet", "s"),
		"a comma":                  callsignBlock("Zebra, Cog", "cog-duet", "s"),
		"a line break":             callsignBlock(`Zebra\nCog`, "cog-duet", "s"),
		"a letter that shows not":  callsignBlock("Zeb\u3164ra", "cog-duet", "s"),
		"a zero-width space":       callsignBlock("Zeb\u200bra", "cog-duet", "s"),
		"two spaces":               callsignBlock("Zebra  one", "cog-duet", "s"),
		"a space at the end":       callsignBlock("Zebra ", "cog-duet", "s"),
		"a space at the start":     callsignBlock(" Zebra", "cog-duet", "s"),
		"a seat's id":              callsignBlock("cog-dot", "cog-duet", "s"),
		"a seat's display name":    callsignBlock("COG Dot", "cog-duet", "s"),
		"the agent":                callsignBlock("Cog", "cog-duet", "s"),
		"the owner":                callsignBlock(strings.ToUpper(oauthActor), "cog-duet", "s"),
		"claude.ai's name":         callsignBlock("Claude Web", "cog-duet", "s"),
		"a name taken":             callsignBlock("lap-top", "cog-duet", "s"),
		"a pair taken":             callsignBlock("Zebra", "cog-duet", "laptop"),
	} {
		t.Run(what, func(t *testing.T) {
			root := t.TempDir()
			writeCallsigns(t, root, good+body)
			list, err := loadStageCallsigns(root)
			if err == nil || list != nil {
				t.Fatalf("loaded %v, %v", list, err)
			}
			if strings.Contains(strings.ToLower(err.Error()), "zebra") {
				t.Errorf("the error quotes the file: %v", err)
			}
			s := &Server{cfg: &Config{WorkspaceRoot: root}}
			if s.stageCallsigns() != nil {
				t.Error("the server names seats from a refused file")
			}
		})
	}
}

// The stamp holds what each door knows of the caller, and no sign-in's id.
func TestStageStamp_ByDoor(t *testing.T) {
	list := &stageCallsignList{digest: "d1", names: map[stageCallsignKey]string{
		{"cog-duet", "laptop"}: "Laptop", {oauthGeminiSeat, "laptop"}: "Desk"}}
	from := map[string]any{"list": stageCallsignsPath, "sha256": "d1"}
	attr := func(p stageOAuthPrincipal) StageAttribution { return stageOAuthAttribution(p) }
	for _, c := range []struct {
		what string
		a    StageAttribution
		want map[string]any
	}{
		{"a registered seat", attr(stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthDuetClient, GrantID: "oag-1"}),
			map[string]any{"door": "oauth", "principal": oauthActor, "seat": "cog-duet", "sign_in": sha256Hex("oag-1")[:16],
				"session": "laptop", "callsign": "Laptop", "callsign_from": from}},
		{"claude.ai's client", attr(stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthClaudeAIClient, GrantID: "oag-2"}),
			map[string]any{"door": "oauth", "principal": oauthActor, "sign_in": sha256Hex("oag-2")[:16], "session": "laptop"}},
		{"Gemini, whose client id is its user's", attr(stageOAuthPrincipal{Actor: oauthActor, ClientID: "google-user-secret", GrantID: "oag-3", Gemini: true}),
			map[string]any{"door": "oauth", "principal": oauthActor, "seat": oauthGeminiSeat, "sign_in": sha256Hex("oag-3")[:16],
				"session": "laptop", "callsign": "Desk", "callsign_from": from}},
		{"a sign-in with no grant", attr(stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthDotClient}),
			map[string]any{"door": "oauth", "principal": oauthActor, "seat": "cog-dot", "session": "laptop"}},
		{"a share link", stageKeyAttribution(stageKeyScope{LinkID: "link-1", Actor: "helper"}),
			map[string]any{"door": "share-link", "actor": "helper", "link": "link-1", "session": "laptop"}},
		{"a guest", StageAttribution{Guest: "sam"}, map[string]any{"door": "guest", "actor": "sam", "session": "laptop"}},
	} {
		if got := c.a.stageStamp("laptop", list); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %v\nwant %v", c.what, got, c.want)
		}
	}
	if stageStampCallsign("x") != "" {
		t.Error("a line with no stamp has a callsign")
	}
}

// Two interfaces on one seat are told apart in every read of what they wrote,
// a third that is not listed reads as before, and a renamed or lost list does
// not change what is already written.
func TestStageCallsigns_ThroughTheTools(t *testing.T) {
	f := newPresenceFixture(t)
	f.setTransfer(newRoomMetaStore(""), NewBlobStore(t.TempDir()))
	root := t.TempDir()
	s := &Server{cfg: &Config{WorkspaceRoot: root}}
	b := *f.m.stageWiring().Load().b
	b.Callsigns = s.stageCallsigns
	f.m.SetStageBackend(&b)
	writeCallsigns(t, root, callsignBlock("Laptop", "cog-duet", "laptop")+callsignBlock("Handset", "cog-duet", "phone"))

	ctx := oauthSeat(stageOAuthDuetClient)
	bind := func(session string) (id string, out map[string]any) {
		t.Helper()
		out = okObj(t, "attach_room", f.attach(ctx, map[string]any{"room": syncPyRoom, "session": session}))
		return out["binding_id"].(string), out
	}
	laptop, out := bind(" laptop ")
	if out["callsign"] != "Laptop" {
		t.Errorf("attach_room = %v", out)
	}
	phone, _ := bind("phone")
	other, out := bind("tablet")
	if _, has := out["callsign"]; has {
		t.Errorf("a session that is not listed attached as %v", out)
	}
	post := func(binding, text string) string {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"binding_id": binding, "text": text, "turn": "none"})
		in, err := stagePostArgs(raw)
		if err != nil {
			t.Fatal(err)
		}
		return okObj(t, "post_message", f.m.stagePostMessageText(ctx, in))["message_id"].(string)
	}
	said := map[string]string{post(laptop, "from the laptop"): "Laptop", post(phone, "from the phone"): "Handset", post(other, "from neither"): ""}
	up := okObj(t, "upload_file", f.uploadFile(ctx, map[string]any{"binding_id": laptop, "name": "n.txt", "content": "n"}))
	said[up["message_id"].(string)] = "Laptop"
	add := func(binding, text string) string {
		t.Helper()
		return okObj(t, "write_board", f.writeBoard(ctx, map[string]any{"binding_id": binding, "op": "add",
			"board_rev": f.boardRev(ctx, binding), "text": text}))["item_id"].(string)
	}
	card := add(laptop, "a card")

	check := func(when string) {
		t.Helper()
		seen := 0
		for _, line := range decodeSync(t, f.sync(ctx, map[string]any{"binding_id": laptop, "limit": 50})).Inbox {
			want, ours := said[line["id"].(string)]
			if !ours {
				continue
			}
			seen++
			origin := line["origin"].(map[string]any)
			if got, has := origin["callsign"]; has != (want != "") || (has && got != want) || origin["actor"] != "cog-duet" {
				t.Errorf("%s: stage_sync shows %v, want the callsign %q", when, origin, want)
			}
			raw := f.fetchMessage(ctx, laptop, line["id"].(string))
			stamp, _ := okObj(t, "fetch_message", raw)["stamp"].(map[string]any)
			if got, _ := stamp["callsign"].(string); got != want || stamp["seat"] != "cog-duet" || stamp["door"] != "oauth" ||
				stamp["principal"] != oauthActor || (want == "") != (stamp["callsign_from"] == nil) {
				t.Errorf("%s: fetch_message has the stamp %v, want the callsign %q", when, stamp, want)
			}
			if stamp["sign_in"] != sha256Hex("grant-secret")[:16] || strings.Contains(raw, "grant-secret") {
				t.Errorf("%s: fetch_message names the sign-in as %s", when, raw)
			}
		}
		if seen != len(said) {
			t.Errorf("%s: stage_sync shows %d of %d lines", when, seen, len(said))
		}
		raw := f.readBoard(ctx, map[string]any{"binding_id": laptop, "item_id": card})
		item := okObj(t, "read_board", raw)["item"].(map[string]any)
		if stamp, _ := item["stamp"].(map[string]any); stamp["callsign"] != "Laptop" || stamp["session"] != "laptop" || strings.Contains(raw, "grant-secret") {
			t.Errorf("%s: the card is %s", when, raw)
		}
		files := okObj(t, "list_files", f.listFiles(ctx, map[string]any{"binding_id": laptop}))["files"].([]any)
		if o, _ := files[0].(map[string]any)["origin"].(map[string]any); o["callsign"] != "Laptop" {
			t.Errorf("%s: list_files = %v", when, files)
		}
	}
	check("as written")
	if got := f.presence(ctx, laptop); !strings.Contains(got, `{"seat": "cog-duet", "callsigns": ["Handset", "Laptop"], "last_active_ts": `) || strings.Contains(got, "tablet") {
		t.Errorf("read_presence = %s", got)
	}

	// The log keeps the version of the list, and nothing the tools do not show.
	list, err := loadStageCallsigns(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range f.rooms.LineBodies(f.kroom) {
		if said[stagePyStr(l.Body["mid"])] == "" {
			continue
		}
		stamp, _ := l.Body["stamp"].(map[string]any)
		from, _ := stamp["callsign_from"].(map[string]any)
		if stamp["sign_in"] != sha256Hex("grant-secret")[:16] || from["sha256"] != list.digest || from["list"] != stageCallsignsPath {
			t.Errorf("the log has the stamp %v", stamp)
		}
	}
	if raw, _ := json.Marshal(f.rooms.entriesForTest(f.kroom)); strings.Contains(string(raw), "grant-secret") {
		t.Error("the room's log holds the grant's id, which every reader of the room would get")
	}
	// Each change of a card is stamped too, with who made that change.
	change := func(binding, callsign, item string, args map[string]any) {
		t.Helper()
		args["binding_id"], args["item_id"], args["board_rev"] = binding, item, f.boardRev(ctx, binding)
		okObj(t, "write_board", f.writeBoard(ctx, args))
		entries := f.rooms.entriesForTest(f.kroom)
		raw, _ := entries[len(entries)-1].Body["stamp"].(string)
		var stamp map[string]any
		if err := json.Unmarshal([]byte(raw), &stamp); err != nil || stamp["callsign"] != callsign {
			t.Errorf("%v has the stamp %q, want the callsign %s", args, raw, callsign)
		}
	}
	change(phone, "Handset", card, map[string]any{"op": "set", "text": "reworded"})
	extra := add(phone, "another card")
	change(laptop, "Laptop", extra, map[string]any{"op": "set", "state": "running"})
	change(phone, "Handset", extra, map[string]any{"op": "done"})
	change(laptop, "Laptop", extra, map[string]any{"op": "remove"})

	// A search finds what a callsign wrote, and no other part of a stamp.
	kept := add(phone, "a card that stays")
	var found []string
	for _, e := range f.observe(ctx, map[string]any{"query": "HANDSET", "limit": 100}).Events {
		if m, ok := e.Event["message"].(map[string]any); ok {
			found = append(found, m["text"].(string))
		} else if it, ok := e.Event["item"].(map[string]any); ok {
			found = append(found, it["id"].(string))
		}
	}
	if !slices.Equal(found, []string{"from the phone", kept}) {
		t.Errorf("a search for Handset finds %v", found)
	}
	for _, q := range []string{sha256Hex("grant-secret")[:16], list.digest, "stage-callsigns"} {
		if got := f.observe(ctx, map[string]any{"query": q}); got.Total != 0 {
			t.Errorf("a search for %q in the stamps = %+v", q, got)
		}
	}

	// A rename holds from the next line on, with no restart.
	writeCallsigns(t, root, callsignBlock("Workbench", "cog-duet", "laptop"))
	check("after a rename")
	said[post(laptop, "renamed")] = "Workbench"
	said[post(phone, "no longer listed")] = ""
	check("after the rename's lines")
	// A list that does not validate names nobody, and loses no line.
	writeCallsigns(t, root, "callsign {")
	said[post(laptop, "with a broken list")] = ""
	check("with a broken list")
}

// Cog reads a callsign after its seat, in a turn's label and in the catch-up,
// and a line that has none exactly as before.
func TestStageCallsigns_InCogsPrompt(t *testing.T) {
	origin := stageOAuthAttribution(stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthDuetClient}).Origin
	in := stageFrontPromptIn{Item: StageTurnItem{MessageID: "m-3", Text: "hello", Origin: origin, Callsign: "Laptop"}, People: stageFrontOwnerPeople,
		History: []StageFrontLine{{ID: "m-1", Kind: "me", Text: "a"}, {ID: "m-2", Kind: "me", Text: "b", Origin: origin, By: "connector"}, {ID: "m-3", Kind: "me"}}}
	prompt := func() string {
		return stageFrontPrompt(in, &StageFrontTurnState{Primed: true, Caps: 99, BubbleUsed: true, CtxLastMID: "m-1", SeatsTold: stageFrontCogSeatNames}).Text
	}
	got := prompt()
	for _, want := range []string{"[from Cog Duet, callsign Laptop] hello", "- [Cog Duet] b\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("the prompt lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, stageFrontCallsignNote) {
		t.Errorf("the heading explains callsigns that no line has:\n%s", got)
	}
	in.Item.Callsign, in.History[1].Callsign = "", "Phone"
	got = prompt()
	for _, want := range []string{"[from Cog Duet] hello", "- [Cog Duet, callsign Phone] b\n", stageFrontCallsignNote + ":]"} {
		if !strings.Contains(got, want) {
			t.Errorf("the prompt lacks %q:\n%s", want, got)
		}
	}
	run := &Run{Brief: "count", Stage: &RunStage{Origin: origin, Stamp: map[string]any{"callsign": "Laptop"}}}
	if got := stageWorkPrompt(run); got != "[from Cog Duet, callsign Laptop] count" {
		t.Errorf("a worker's prompt = %q", got)
	}
}

// The callsign on a posted line's stamp reaches the turn it starts, and the
// history Cog is told in a later one.
func TestStageCallsigns_ReachCogsTurn(t *testing.T) {
	f := newStagePostFixture(t, true)
	a := stageOAuthAttribution(stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthDuetClient, GrantID: "grant-secret"})
	f.attr.Store(&a)
	b := *f.m.stageWiring().Load().b
	b.Callsigns = func() *stageCallsignList {
		return &stageCallsignList{names: map[stageCallsignKey]string{{"cog-duet", "sess-1"}: "Laptop"}}
	}
	f.m.SetStageBackend(&b)
	f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "hello"})
	if q := f.turner.queued(); len(q) != 1 || q[0].Callsign != "Laptop" {
		t.Errorf("queued = %+v", q)
	}
	h, err := (&stageFrontRoomSource{rooms: f.rooms, now: time.Now}).FrontHistory(f.roomID)
	if err != nil || len(h) != 1 || h[0].Callsign != "Laptop" {
		t.Errorf("history = %+v, %v", h, err)
	}
}

// read_presence takes the sessions of live bindings on that room alone.
func TestStageCallsigns_PresenceIsOfLiveBindingsOnTheRoom(t *testing.T) {
	f := newPresenceFixture(t)
	mint := func(room, session string) {
		t.Helper()
		if _, _, err := f.table().Mint(room, session, ConnectorBindingCaller{Seat: "client:x", ClientID: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	mint(syncPyRoom, "lapsed")
	f.advance(ConnectorBindingTTL + time.Minute)
	mint(syncPyRoom, "phone")
	mint(syncPyRoom, "laptop")
	mint(syncPyRoom, "phone")
	mint(syncPyRoom, "")
	mint("aaaa01", "elsewhere")
	if got, want := f.table().LiveMintedSessions(syncPyRoom), map[string][]string{"client:x": {"laptop", "phone"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("sessions = %v, want %v", got, want)
	}
}

// attach_room says the callsign though the brief's turn did not start.
func TestStageCallsigns_AttachWithABriefThatFails(t *testing.T) {
	f := newPresenceFixture(t)
	b := *f.m.stageWiring().Load().b
	b.Callsigns = func() *stageCallsignList {
		return &stageCallsignList{names: map[stageCallsignKey]string{{"cog-duet", "laptop"}: "Laptop"}}
	}
	b.Turner = &fakeTurner{err: errors.New("no turner")}
	f.m.SetStageBackend(&b)
	out := okObj(t, "attach_room", f.attach(oauthSeat(stageOAuthDuetClient), map[string]any{"room": syncPyRoom, "session": "laptop", "brief": "hello"}))
	if s, _ := out["summary"].(string); !strings.Contains(s, "the brief turn failed") || out["callsign"] != "Laptop" || out["binding_id"] == nil {
		t.Errorf("attach_room = %v", out)
	}
}

// A worker's card and result line carry the stamp of who started it, as it
// stood then.
func TestStageCallsigns_OnAWorkersCardAndLine(t *testing.T) {
	f := newWorkFixture(t, nil)
	b := *f.m.stageWiring().Load().b
	name := "Laptop"
	b.Callsigns = func() *stageCallsignList {
		return &stageCallsignList{digest: "d1", names: map[stageCallsignKey]string{{"cog-duet", "laptop"}: name}}
	}
	f.m.SetStageBackend(&b)
	ctx := oauthSeat(stageOAuthDuetClient)
	bid := okObj(t, "attach_room", f.attach(ctx, map[string]any{"room": "aaaa01", "session": "laptop"}))["binding_id"].(string)
	id := okObj(t, "delegate_task", f.delegate(ctx, map[string]any{"binding_id": bid, "task": "count lines"}))["run_id"].(string)
	name = "Workbench"
	waitRunEnd(t, f.runs, id)
	f.k.deliverEnded(context.Background())
	r, _ := f.runs.Get(id)
	want := map[string]any{"door": "oauth", "principal": oauthActor, "seat": "cog-duet", "sign_in": sha256Hex("grant-secret")[:16],
		"session": "laptop", "callsign": "Laptop", "callsign_from": map[string]any{"list": stageCallsignsPath, "sha256": "d1"}}
	line := okObj(t, "fetch_message", f.fetchMessage(ctx, bid, "m-"+stageWorkKey(r)))
	if !reflect.DeepEqual(line["stamp"], want) {
		t.Errorf("the result line has the stamp %v\nwant %v", line["stamp"], want)
	}
	card := okObj(t, "read_board", f.readBoard(ctx, map[string]any{"binding_id": bid, "item_id": stageWorkCardID(r)}))["item"].(map[string]any)
	if !reflect.DeepEqual(card["stamp"], want) {
		t.Errorf("the card has the stamp %v\nwant %v", card["stamp"], want)
	}
	// Every member of the room can read the run, over the kernel's own routes.
	if raw, err := json.Marshal(r); err != nil || strings.Contains(string(raw), "grant-secret") {
		t.Errorf("the run is %s, %v", raw, err)
	}

	// So does a run read back from the ledger.
	f.reboot()
	if back, ok := f.runs.Get(id); !ok || !reflect.DeepEqual(back.Stage.Stamp, want) {
		t.Errorf("after a restart the run is %+v", back)
	}
	if _, has := (StageAttribution{}).stageLineBody("m-1", "x", "", nil)["stamp"]; has {
		t.Error("a line with no stamp has an empty one")
	}
}
