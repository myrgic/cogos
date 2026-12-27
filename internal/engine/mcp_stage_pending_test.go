// mcp_stage_pending_test.go — native list_pending: a typed approval is listed
// only to the stage-web seat acting for its owner (never to a model seat),
// only in rooms list_rooms shows that caller, never once answered, cancelled or expired, by a read that writes
// nothing, with the limit cap, refusals at the door and the scope as for
// every other stage tool, its tools/list entry, and no argument that could
// answer anything.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/myrgic/cogos/internal/approval"
)

const pendingPageBase = "https://stage.example.test"

// pendingStageWebCB is stage-web's built-in loopback callback (the document
// serve_oauth_clients.go serves), and pendingStageWebVerifier a third PKCE
// verifier for its door sign-in beside Dot's and claude.ai's.
const (
	pendingStageWebCB       = "http://127.0.0.1:4300/oauth/callback"
	pendingStageWebVerifier = "Qw7-fakeVerifierForTheStageWebSeat_9876543210zyxwvu"
)

var pendingOwner = approval.Principal{Kind: approval.PrincipalPerson, ID: oauthActor, Role: "owner"}

// pendingRooms is the fixture's rooms: each visibility record (or none) and
// the front session the turner opened for it ("" for none).
var pendingRooms = []struct {
	py, title, front string
	acc              *StageRoomAccess
}{
	{"a00001", "Open room", "sess-open", &StageRoomAccess{}},
	{"a00002", "Stage-web private", "sess-web", &StageRoomAccess{Private: true, CreatedBy: stageOAuthStageWebClient}},
	{"a00003", "Dot private", "sess-dot", &StageRoomAccess{Private: true, CreatedBy: stageOAuthDotClient}},
	{"a00004", "Chaz private", "sess-chaz", &StageRoomAccess{Private: true}},
	{"a00005", "Archived room", "sess-arch", &StageRoomAccess{Archived: true}},
	{"a00006", "No record", "sess-norec", nil},
	{"a00007", "Quiet room", "sess-quiet", &StageRoomAccess{}},
	{"a00008", "No front", "", &StageRoomAccess{}},
}

// pendingHolds is raised in this order, one minute apart. raisedAs is the
// ACP session id the request names; parkedBy the session that parked it.
// "spoof" is parked by the quiet room's front but names another session, so
// it belongs to no room. "http" is a managed session no room fronts.
var pendingHolds = []struct{ label, raisedAs, parkedBy, title string }{
	{"open", "sess-open", "sess-open", "Edit the open room notes"},
	{"web", "sess-web", "sess-web", "Run the stage-web build"},
	{"dot", "sess-dot", "sess-dot", "Write in Dot's room"},
	{"chaz", "sess-chaz", "sess-chaz", "Hidden Chaz private request"},
	{"arch", "sess-arch", "sess-arch", "Hidden archived request"},
	{"norec", "sess-norec", "sess-norec", "Hidden unrecorded request"},
	{"http", "sess-http", "sess-http", "Hidden http session request"},
	{"spoof", "sess-http", "sess-quiet", "Hidden spoofed request"},
	{"open2", "sess-open", "sess-open", "Delete the scratch branch"},
}

// pendingHidden is every label no caller may ever be shown.
var pendingHidden = []string{"chaz", "arch", "norec", "http", "spoof"}

type pendingClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *pendingClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *pendingClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type pendingFixture struct {
	*syncFixture
	broker  *approval.Broker
	clk     *pendingClock
	evMu    sync.Mutex
	events  []approval.Event
	turner  *KernelStageFrontTurner
	driver  *HermesACPDriver
	source  *stageKernelPending
	holds   map[string]approval.Hold // label -> hold
	kernels map[string]string        // py -> kernel room
}

func (f *pendingFixture) brokerEvents() int {
	f.evMu.Lock()
	defer f.evMu.Unlock()
	return len(f.events)
}

// newPendingFixture builds the rooms, the room map, a real broker, a real
// front turner record and real managed sessions (no process) holding the
// parked permissions, and wires list_pending to them through the production
// source.
func newPendingFixture(t *testing.T) *pendingFixture {
	t.Helper()
	f := &pendingFixture{syncFixture: newSyncFixture(t), holds: map[string]approval.Hold{}, kernels: map[string]string{}}
	f.clk = &pendingClock{t: time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)}
	f.broker = approval.NewBroker(approval.Config{Owner: pendingOwner, TTL: time.Hour, Now: f.clk.now,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Recorder: approval.RecorderFunc(func(e approval.Event) error {
			f.evMu.Lock()
			defer f.evMu.Unlock()
			f.events = append(f.events, e)
			return nil
		})})
	f.turner = &KernelStageFrontTurner{}
	f.driver = &HermesACPDriver{sessions: map[string]*HermesACPSession{}}
	entries := map[string]string{}
	access := map[string]StageRoomAccess{}
	for _, r := range pendingRooms {
		k, _, err := f.rooms.CreateRoom("pd-"+r.py, r.title, RoomCaller{Actor: "chaz"})
		if err != nil {
			t.Fatal(err)
		}
		entries[r.py], f.kernels[r.py] = k, k
		if r.acc != nil {
			access[r.py] = *r.acc
		}
		if r.front != "" {
			f.turner.noteFront(k, r.front)
		}
	}
	for _, h := range pendingHolds {
		f.raise(h.label, h.raisedAs, h.parkedBy, h.title)
		f.clk.add(time.Minute)
	}
	f.useRoomMap(entries, access)
	f.source = &stageKernelPending{broker: f.broker, frontSession: f.turner.FrontSession,
		sessionHolds: f.driver.heldApprovalIDs, pageBase: pendingPageBase}
	f.wirePending(f.source)
	return f
}

// wirePending sets the backend's Pending (keeping the rest useRoomMap wired).
func (f *pendingFixture) wirePending(src StagePendingSource) {
	f.t.Helper()
	w := f.m.stageWiring().Load()
	b := *w.b
	b.Pending = src
	f.m.SetStageBackend(&b)
}

// raise holds a request in the broker and parks it on parkedBy, as
// parkPermission does.
func (f *pendingFixture) raise(label, raisedAs, parkedBy, title string) approval.Hold {
	f.t.Helper()
	req := fmt.Sprintf(`{"sessionId":%q,"toolCall":{"toolCallId":"tc-%s","title":%q},`+
		`"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"},{"optionId":"deny","name":"Deny","kind":"reject_once"}]}`,
		raisedAs, label, title)
	h, err := f.broker.Raise(json.RawMessage(req))
	if err != nil {
		f.t.Fatal(err)
	}
	f.driver.mu.Lock()
	s := f.driver.sessions[parkedBy]
	if s == nil {
		s = &HermesACPSession{id: parkedBy}
		f.driver.sessions[parkedBy] = s
	}
	f.driver.mu.Unlock()
	s.mu.Lock()
	if s.perms == nil {
		s.perms = map[string]*pendingPermission{}
	}
	s.perms["perm-"+label] = &pendingPermission{ID: "perm-" + label, Params: json.RawMessage(req), HoldID: string(h.ID), ContentHash: h.ContentHash}
	s.mu.Unlock()
	f.holds[label] = h
	return h
}

func (f *pendingFixture) listPending(ctx context.Context, args map[string]any) string {
	f.t.Helper()
	raw, _ := json.Marshal(args)
	in, err := stageListPendingArgs(raw)
	if err != nil {
		f.t.Fatalf("list_pending args %s: %v", raw, err)
	}
	return f.m.stageListPendingText(ctx, in)
}

type listPendingOut struct {
	Count     int  `json:"count"`
	Total     int  `json:"total"`
	Truncated bool `json:"truncated"`
	Items     []struct {
		ID          string  `json:"id"`
		Kind        string  `json:"kind"`
		Room        string  `json:"room"`
		Title       string  `json:"title"`
		CreatedTS   int64   `json:"created_ts"`
		ExpiresTS   int64   `json:"expires_ts"`
		ApprovalID  string  `json:"approval_id"`
		ApprovalURL *string `json:"approval_url"`
	} `json:"items"`
	Error string `json:"error"`
}

func decodeListPending(t *testing.T, s string) listPendingOut {
	t.Helper()
	var o listPendingOut
	if err := json.Unmarshal([]byte(s), &o); err != nil {
		t.Fatalf("list_pending output is not JSON: %v\n%s", err, s)
	}
	if o.Error != "" {
		t.Fatalf("list_pending refused: %s", s)
	}
	return o
}

// labelsOf maps a listing back to the fixture's labels, in order.
func (f *pendingFixture) labelsOf(o listPendingOut) string {
	byID := map[string]string{}
	for l, h := range f.holds {
		byID[string(h.ID)] = l
	}
	out := make([]string, 0, len(o.Items))
	for _, it := range o.Items {
		l, ok := byID[it.ApprovalID]
		if !ok {
			l = "?" + it.ApprovalID
		}
		out = append(out, l)
	}
	return strings.Join(out, ",")
}

// ownerSeat is a registered OAuth seat acting for the owner, attributed by
// the production function the OAuth door uses.
func ownerSeat(clientID string) context.Context {
	return withStageAttribution(context.Background(), stageOAuthAttribution(stageOAuthPrincipal{Actor: oauthActor, ClientID: clientID, GrantID: "grant-" + clientID}))
}

// pendingEmpty is list_pending's answer when nothing is pending.
const pendingEmpty = `{"count": 0, "total": 0, "truncated": false, "items": []}`

// The owner's stage-web seat sees its pending approvals, newest first, in the
// rooms list_rooms shows it, with each typed field and the approvals-page
// link. Nothing from a hidden room, from a session no room fronts, or from a
// session that names another, appears, ids and titles included. The owner's
// model seats (Dot, Codex, Duet) see nothing, even in rooms they may attach.
func TestStageListPending_OwnerSeesTheirApproval(t *testing.T) {
	f := newPendingFixture(t)
	web := ownerSeat(stageOAuthStageWebClient)
	got := f.listPending(web, map[string]any{})
	o := decodeListPending(t, got)
	if l := f.labelsOf(o); l != "open2,web,open" {
		t.Fatalf("stage-web sees %s, want open2,web,open\n%s", l, got)
	}
	if o.Count != 3 || o.Total != 3 || o.Truncated {
		t.Errorf("counts = %+v", o)
	}
	want := map[string]string{"open2": "a00001", "web": "a00002", "open": "a00001"}
	for _, it := range o.Items {
		var label string
		for k, h := range f.holds {
			if string(h.ID) == it.ApprovalID {
				label = k
			}
		}
		h := f.holds[label]
		if it.ID != "approval:"+string(h.ID) || it.Kind != "approval" || it.Room != want[label] {
			t.Errorf("%s: %+v", label, it)
		}
		if it.CreatedTS != h.CreatedAt.Unix() || it.ExpiresTS != h.ExpiresAt.Unix() {
			t.Errorf("%s times: %+v, want %d %d", label, it, h.CreatedAt.Unix(), h.ExpiresAt.Unix())
		}
		if it.ApprovalURL == nil || *it.ApprovalURL != pendingPageBase+"/approvals/"+string(h.ID) {
			t.Errorf("%s approval_url = %v", label, it.ApprovalURL)
		}
		if it.Title != h.Title {
			t.Errorf("%s title = %q, want %q", label, it.Title, h.Title)
		}
	}
	// Never the request body, the content hash, the options or the ACP session.
	for _, leak := range []string{"sha256:", "allow_once", "optionId", "toolCallId", "sess-", "content_hash"} {
		if strings.Contains(got, leak) {
			t.Errorf("list_pending shows %q: %s", leak, got)
		}
	}
	f.assertNoneHidden(got, "stage-web")
	// Every listed room is one list_rooms shows the same caller.
	rooms := listedIDs(decodeListRooms(t, f.listRooms(web, map[string]any{})))
	for _, it := range o.Items {
		if !slices.Contains(strings.Split(rooms, ","), it.Room) {
			t.Errorf("list_pending shows room %s, list_rooms (%s) does not", it.Room, rooms)
		}
	}

	// Dot, Codex and Duet act for the owner too, but they are model seats:
	// each is answered byte for byte as a caller with nothing pending, though
	// list_rooms shows them the open room (and Dot its own private room).
	for name, cid := range map[string]string{"Dot": stageOAuthDotClient, "Codex": stageOAuthCodexClient, "Duet": stageOAuthDuetClient} {
		ctx := ownerSeat(cid)
		if rooms := listedIDs(decodeListRooms(t, f.listRooms(ctx, map[string]any{}))); !strings.Contains(rooms, "a00001") {
			t.Fatalf("%s's list_rooms (%s) lacks the open room: the fixture is broken", name, rooms)
		}
		if got := f.listPending(ctx, map[string]any{}); got != pendingEmpty {
			t.Errorf("%s: list_pending = %s, want %s", name, got, pendingEmpty)
		}
	}
	// The open room holds approvals for stage-web; they are not Dot's to see.
	if got := f.listPending(ownerSeat(stageOAuthDotClient), map[string]any{}); strings.Contains(got, "ap-") {
		t.Errorf("Dot is shown an approval id: %s", got)
	}
}

// assertNoneHidden fails if got mentions any always-hidden hold.
func (f *pendingFixture) assertNoneHidden(got, who string) {
	f.t.Helper()
	for _, l := range pendingHidden {
		h := f.holds[l]
		if strings.Contains(got, string(h.ID)) || strings.Contains(got, h.Title) {
			f.t.Errorf("%s is shown hidden %s (%s): %s", who, l, h.ID, got)
		}
	}
	for _, py := range []string{"a00004", "a00005", "a00006"} {
		if strings.Contains(got, py) {
			f.t.Errorf("%s is shown hidden room %s: %s", who, py, got)
		}
	}
}

// A caller that is not the owner's stage-web seat, by the door's own record,
// sees no approval and no approval id, answered byte for byte as a caller
// with nothing pending: the owner's model seats (Dot, Codex, Duet), the key
// door and claude.ai (legacy claude-web, a relayed non-owner principal), a
// guest, a caller no door attributed, a client the door did not register, a
// registered client whose principal is not the owner, and an owner-named
// client the door marked legacy or non-owner.
func TestStageListPending_NonOwnerSeesNothing(t *testing.T) {
	f := newPendingFixture(t)
	bg := context.Background()
	webAttr := stageOAuthAttribution(stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthStageWebClient})
	otherPrincipal := webAttr
	otherPrincipal.Origin = map[string]any{"kind": "oauth-client", "client_id": stageOAuthStageWebClient, "actor": "stage-web", "principal": "vroku"}
	legacyNamed := webAttr
	legacyNamed.Legacy = true
	whoNamed := webAttr
	whoNamed.Who = "vroku"
	guestNamed := webAttr
	guestNamed.Guest = "vroku"
	unregistered := webAttr
	unregistered.ClientID = "https://evil.example/client.json"
	noPrincipal := webAttr
	noPrincipal.Origin = map[string]any{"kind": "oauth-client", "client_id": stageOAuthStageWebClient}
	callers := map[string]context.Context{
		"key door claude-web": seat("link-web"),
		"claude.ai oauth":     claudeOAuthSeat(),
		"unregistered Dot":    dotSeat(),
		"guest":               withStageAttribution(bg, StageAttribution{Guest: "vroku", By: "vroku"}),
		"unattributed":        bg,
		"other principal":     withStageAttribution(bg, otherPrincipal),
		"legacy flag":         withStageAttribution(bg, legacyNamed),
		"non-owner who":       withStageAttribution(bg, whoNamed),
		"guest flag":          withStageAttribution(bg, guestNamed),
		"unregistered client": withStageAttribution(bg, unregistered),
		"no principal":        withStageAttribution(bg, noPrincipal),
		"owner's Dot seat":    ownerSeat(stageOAuthDotClient),
		"owner's Codex seat":  ownerSeat(stageOAuthCodexClient),
		"owner's Duet seat":   ownerSeat(stageOAuthDuetClient),
	}
	for name, ctx := range callers {
		for _, args := range []map[string]any{{}, {"limit": 1}} {
			got := f.listPending(ctx, args)
			if got != pendingEmpty {
				t.Errorf("%s: list_pending = %s, want %s", name, got, pendingEmpty)
			}
			if strings.Contains(got, "ap-") {
				t.Errorf("%s: an approval id is shown: %s", name, got)
			}
		}
	}
	// The owner still sees them: the refusal above is the caller, not the store.
	if o := decodeListPending(t, f.listPending(ownerSeat(stageOAuthStageWebClient), map[string]any{})); o.Total == 0 {
		t.Fatal("the owner sees nothing: the fixture is broken")
	}
}

// A private room the caller was not handed, an archived room and a room with
// no access record contribute nothing, even to the owner's stage-web seat,
// though their front sessions hold approvals; nor does a room whose front is
// unknown. The model seats see no room's approvals at all.
func TestStageListPending_HiddenRoomsNeverAppear(t *testing.T) {
	f := newPendingFixture(t)
	for _, cid := range []string{stageOAuthStageWebClient, stageOAuthDotClient, stageOAuthCodexClient, stageOAuthDuetClient} {
		got := f.listPending(ownerSeat(cid), map[string]any{})
		f.assertNoneHidden(got, cid)
		for _, it := range decodeListPending(t, got).Items {
			if it.Room == "a00007" || it.Room == "a00008" {
				t.Errorf("%s: room %s has no item of its own: %s", cid, it.Room, got)
			}
		}
		if cid != stageOAuthStageWebClient && got != pendingEmpty {
			t.Errorf("model seat %s: list_pending = %s, want %s", cid, got, pendingEmpty)
		}
	}
	// Dot's private room is not stage-web's: its approval is shown to no one.
	if got := f.listPending(ownerSeat(stageOAuthStageWebClient), map[string]any{}); strings.Contains(got, string(f.holds["dot"].ID)) ||
		strings.Contains(got, "a00003") {
		t.Errorf("stage-web is shown Dot's private room: %s", got)
	}
	// The same approval stops appearing when its room is archived or loses its record.
	f.useRoomMap(map[string]string{"a00001": f.kernels["a00001"], "a00002": f.kernels["a00002"]},
		map[string]StageRoomAccess{"a00001": {Archived: true}})
	f.wirePending(f.source)
	if got := f.listPending(ownerSeat(stageOAuthStageWebClient), map[string]any{}); got != pendingEmpty {
		t.Errorf("after archive and record loss: %s", got)
	}
}

// Answered (consumed), cancelled and expired holds leave the list.
func TestStageListPending_AnsweredOrExpiredLeaveTheList(t *testing.T) {
	f := newPendingFixture(t)
	web := ownerSeat(stageOAuthStageWebClient)
	open := f.holds["open"]
	// The owner's typed answer, as the approvals page sends it (test only:
	// list_pending has no such path).
	if _, err := f.broker.Answer(approval.Response{HoldID: open.ID, ContentHash: open.ContentHash, OptionID: "allow",
		Principal: pendingOwner, Source: approval.SourcePairedDevicePage}); err != nil {
		t.Fatal(err)
	}
	if l := f.labelsOf(decodeListPending(t, f.listPending(web, map[string]any{}))); l != "open2,web" {
		t.Errorf("after an answer: %s, want open2,web", l)
	}
	f.broker.Cancel(f.holds["open2"].ID)
	if l := f.labelsOf(decodeListPending(t, f.listPending(web, map[string]any{}))); l != "web" {
		t.Errorf("after a cancel: %s, want web", l)
	}
	// web was raised at 09:01 with a one-hour TTL.
	f.clk.add(f.holds["web"].ExpiresAt.Sub(f.clk.now()) + time.Second)
	if got := f.listPending(web, map[string]any{}); got != pendingEmpty {
		t.Errorf("after expiry: %s", got)
	}
}

// list_pending writes nothing: no binding minted or slid, no ledger event,
// no room line, no broker event, no hold state change, even with arguments
// that name an answer, and a hold found past its expiry is not expired by it
// (the broker does that itself on its own next read).
func TestStageListPending_ReadOnly(t *testing.T) {
	f := newPendingFixture(t)
	tbl := f.table()
	ledger := 0
	tbl.workspaceRoot = t.TempDir()
	tbl.appendEvent = func(string, string, *EventEnvelope) error { ledger++; return nil }
	lineCounts := func() string {
		out := map[string]int{}
		for _, py := range f.rm.PythonRoomIDs() {
			k, _ := f.rm.Lookup(py)
			out[py] = len(f.rooms.LineBodies(k))
		}
		return fmt.Sprint(out)
	}
	held := func() string {
		var ids []string
		for l, h := range f.holds {
			if _, ok := f.broker.Held(h.ID); ok {
				ids = append(ids, l)
			}
		}
		slices.Sort(ids)
		return strings.Join(ids, ",")
	}
	lines, rows, evs, before := lineCounts(), tbl.Len(), f.brokerEvents(), held()
	answerish := map[string]any{"action": "approve", "decision": "allow", "answer": "yes", "approve": true,
		"option_id": "allow", "hold_id": string(f.holds["web"].ID), "content_hash": f.holds["web"].ContentHash}
	callers := []context.Context{ownerSeat(stageOAuthStageWebClient), ownerSeat(stageOAuthDotClient), seat("link-web"), claudeOAuthSeat(), context.Background()}
	for i := 0; i < 3; i++ {
		for _, ctx := range callers {
			f.listPending(ctx, map[string]any{})
			f.listPending(ctx, answerish)
		}
	}
	if ledger != 0 || tbl.Len() != rows {
		t.Errorf("list_pending wrote: %d ledger events, rows %d -> %d", ledger, rows, tbl.Len())
	}
	if got := lineCounts(); got != lines {
		t.Errorf("list_pending changed room lines: %s -> %s", lines, got)
	}
	if n := f.brokerEvents(); n != evs {
		t.Errorf("list_pending recorded %d broker events", n-evs)
	}
	if got := held(); got != before {
		t.Errorf("held holds %s -> %s", before, got)
	}

	// Past every hold's expiry: listed as nothing, but nothing is expired by
	// the listing.
	f.clk.add(2 * time.Hour)
	for _, ctx := range callers {
		if got := f.listPending(ctx, map[string]any{}); got != pendingEmpty {
			t.Errorf("past expiry: %s", got)
		}
	}
	if n := f.brokerEvents(); n != evs {
		t.Fatalf("list_pending expired holds itself: %d events", n-evs)
	}
	f.broker.Pending() // the broker's own read expires them
	if n := f.brokerEvents(); n == evs {
		t.Fatal("the fixture's holds were not left held for the broker to expire")
	}
}

// limit defaults to 50 and is capped at 50, read exactly as list_rooms reads
// it; total and truncated say what was cut; newest first.
func TestStageListPending_LimitCap(t *testing.T) {
	f := newPendingFixture(t)
	const extra = stageListPendingMax + 5
	var newest approval.Hold
	for i := 0; i < extra; i++ {
		newest = f.raise(fmt.Sprintf("cap%02d", i), "sess-open", "sess-open", fmt.Sprintf("Capped %02d", i))
		f.clk.add(time.Second)
	}
	web := ownerSeat(stageOAuthStageWebClient)
	n := extra + 3 // open, web, open2
	for _, tc := range []struct {
		limit any
		want  int
	}{
		{nil, stageListPendingMax}, {1000, stageListPendingMax}, {"1_000", stageListPendingMax}, {"10**30", -1},
		{0, stageListPendingMax}, {3, 3}, {"2", 2}, {-4, 1}, {true, 1}, {2.0, 2},
	} {
		args := map[string]any{}
		if tc.limit != nil {
			args["limit"] = tc.limit
		}
		raw, _ := json.Marshal(args)
		in, err := stageListPendingArgs(raw)
		roomsIn, roomsErr := stageListRoomsArgs(raw)
		if (err == nil) != (roomsErr == nil) || (err == nil && in.Limit != roomsIn.Limit) {
			t.Errorf("limit %v: list_pending reads %d (%v), list_rooms %d (%v)", tc.limit, in.Limit, err, roomsIn.Limit, roomsErr)
		}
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
		o := decodeListPending(t, f.m.stageListPendingText(web, in))
		if o.Count != tc.want || len(o.Items) != tc.want || o.Total != n || o.Truncated != (tc.want < n) {
			t.Errorf("limit %v: count %d items %d total %d truncated %v, want %d of %d", tc.limit, o.Count, len(o.Items), o.Total, o.Truncated, tc.want, n)
		}
		if len(o.Items) > 0 && o.Items[0].ApprovalID != string(newest.ID) {
			t.Errorf("limit %v: first item %s, want the newest %s", tc.limit, o.Items[0].ApprovalID, newest.ID)
		}
	}
	for _, bad := range []string{`{"limit": 1.5}`, `{"limit": null}`, `[1]`} {
		if _, err := stageListPendingArgs(json.RawMessage(bad)); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

// Unwired, list_pending answers the not-ready text as attach_room does; with
// no source, typed approvals off, no turner or no driver, it lists nothing;
// with no public base an item carries a null link.
func TestStageListPending_NotReadyAndOff(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	in, _ := stageListPendingArgs(nil)
	if got := m.stageListPendingText(ownerSeat(stageOAuthStageWebClient), in); got != stageErr(stageNotReady, true) {
		t.Errorf("unwired list_pending = %s", got)
	}
	f := newPendingFixture(t)
	web := ownerSeat(stageOAuthStageWebClient)
	for name, src := range map[string]StagePendingSource{
		"no source":    nil,
		"approval off": &stageKernelPending{frontSession: f.turner.FrontSession, sessionHolds: f.driver.heldApprovalIDs, pageBase: pendingPageBase},
		"no turner":    &stageKernelPending{broker: f.broker, sessionHolds: f.driver.heldApprovalIDs, pageBase: pendingPageBase},
		"no driver":    &stageKernelPending{broker: f.broker, frontSession: f.turner.FrontSession, pageBase: pendingPageBase},
		"nil turner":   &stageKernelPending{broker: f.broker, frontSession: (*KernelStageFrontTurner)(nil).FrontSession, sessionHolds: (*HermesACPDriver)(nil).heldApprovalIDs},
	} {
		f.wirePending(src)
		if got := f.listPending(web, map[string]any{}); got != pendingEmpty {
			t.Errorf("%s: %s", name, got)
		}
	}
	f.wirePending(&stageKernelPending{broker: f.broker, frontSession: f.turner.FrontSession, sessionHolds: f.driver.heldApprovalIDs})
	got := f.listPending(web, map[string]any{})
	if o := decodeListPending(t, got); o.Total != 3 || !strings.Contains(got, `"approval_url": null`) || strings.Contains(got, "https://") {
		t.Errorf("no public base: %s", got)
	}
}

// The approvals page's origin is the configured https issuer (or
// stage_ui.public_host), never the loopback fallback or anything that is not
// a bare origin; a link is built only for a hold id.
func TestStageApprovalPageBase(t *testing.T) {
	for in, want := range map[string]string{
		"https://stage.myrgic.com":   "https://stage.myrgic.com",
		"https://stage.myrgic.com/":  "https://stage.myrgic.com",
		" https://stage.myrgic.com ": "https://stage.myrgic.com",
		"http://127.0.0.1:6932":      "",
		"https://":                   "",
		"https://a.example/path":     "",
		"https://u@a.example":        "",
		"https://a.example?x=1":      "",
		"":                           "",
	} {
		if got := stageApprovalPageBase(in); got != want {
			t.Errorf("stageApprovalPageBase(%q) = %q, want %q", in, got, want)
		}
	}
	p := &stageKernelPending{pageBase: "https://stage.myrgic.com"}
	if got := p.ApprovalURL("ap-0a1b2c"); got != "https://stage.myrgic.com/approvals/ap-0a1b2c" {
		t.Errorf("ApprovalURL = %q", got)
	}
	for _, bad := range []string{"", "ap-0a1b2", "ap-0a1b2c/answer", "../x", "AP-0A1B2C"} {
		if got := p.ApprovalURL(bad); got != "" {
			t.Errorf("ApprovalURL(%q) = %q", bad, got)
		}
	}
	// Production wiring: the door env's issuer.
	s := &Server{cfg: &Config{OAuth: OAuthConfig{Issuer: "https://stage.myrgic.com/"}}}
	if got := s.newStageKernelPending(nil).pageBase; got != "https://stage.myrgic.com" {
		t.Errorf("wired page base = %q", got)
	}
	s = &Server{cfg: &Config{StageUI: StageUIConfig{PublicHost: "stage.example.test"}}}
	if got := s.newStageKernelPending(nil).pageBase; got != "https://stage.example.test" {
		t.Errorf("wired page base from public_host = %q", got)
	}
}

// A title is the typed tool-call title, cleaned and bounded, with no URL
// path, query or userinfo and no token-like run.
func TestStagePendingTitle(t *testing.T) {
	for in, want := range map[string]string{
		"write file":             "write file",
		"  edit\n\tthe   notes ": "edit the notes",
		"":                       "permission request",
		"\x00\x01":               "permission request",
		"Open https://login.example.com/cb?code=abc123&state=zz now":                   "Open https://login.example.com/… now",
		"Visit https://example.com":                                                    "Visit https://example.com",
		"Use key xx-FAKE-q7Rm2Vt9Kw4Lp8Ns3Hd6Jy1Bf5Gc0Xz7Ua4Ek2Wo":                     "Use key …",
		"curl -H Authorization: Bearer xx-FAKE-Tn3Qp8Lr5Mv1Ks9Wd4Hb7Yc2Gf6Jz0Xa8Ue3Vo": "curl -H Authorization: Bearer …",
		"Open https://login.example.com/cb?code=x":                                     "Open https://login.example.com/…",
		"fetch http://localhost:8080/healthz":                                          "fetch http://localhost:8080/…",
		"fetch http://[::1]:8080/cb?code=zz99":                                         "fetch http://[::1]:8080/…",
		"see (https://example.com/a)":                                                  "see (https://example.com/…",
		// A scheme counts wherever it starts in the word: after a '-', a
		// digit, a '.' or a '+', and the leftmost one is judged.
		"see -https://login.example.com/cb?code=abc123":           "see -https://login.example.com/…",
		"1.https://login.example.com/cb?code=abc123":              "1.https://login.example.com/…",
		"2https://login.example.com/cb?code=abc123":               "2https://login.example.com/…",
		"+https://login.example.com/cb?code=abc123":               "+https://login.example.com/…",
		"see -https://a.example.com/x?code=SECRET1,https://b.com": "see -https://a.example.com/…",
		// A browser reads http, https, ws, wss and ftp with no slash at all.
		"go https:login.example.com/cb?code=abc123": "go https://login.example.com/…",
		"go HTTPS:login.example.com/cb?code=abc123": "go HTTPS://login.example.com/…",
		"go x-https:login.example.com/cb?code=abc":  "go x-https://login.example.com/…",
		// Words that only end in a scheme name are not URL words.
		"Status: Views: 3 news: 2": "Status: Views: 3 news: 2",
		"Rows: 4 Shows:x":          "Rows: 4 Shows:x",
		"Use https: always":        "Use https: always",
		"via http: plain":          "via http: plain",
		// Prose punctuation right after a bare host keeps the host.
		"Visit https://example.com, then stop": "Visit https://example.com, then stop",
		"see (https://example.com)":            "see (https://example.com)",
		"at https://example.com:":              "at https://example.com:",
		"go to https://example.com.":           "go to https://example.com.",
		// A one-slash scheme is still a URL.
		"get https:/example.com/path?k=v": "get https://example.com/…",
		// At most "//" is skipped: the third slash of file:/// is not a host.
		"read file:///etc/passwd": "read file://…",
		// Anything but '/', '?', '#' or the end right after the host, or a
		// '\' or '@' anywhere in the word: no host is shown at all.
		"go https://example.com;jsessionid=Abc123xyz":    "go …",
		"go https://example.com&code=Abc123xyz":          "go …",
		"go https://example.com%2Fcb%3Fcode%3DAbC123xyz": "go …",
		"go https://example.com:8443x/cb":                "go …",
		`get https:/\evil.com/path?k=v`:                  "get …",
		`go https://good.com\@evil.com/path`:             "go …",
		"Fetch https://user:pw@api.example.com/v1":       "Fetch …",
		// A 16+ unbroken letters-and-digits run is elided; an AWS-shaped id.
		"use ZZZZ0123456789ABCDEF now": "use … now",
		"id=ZZ9xQ4mT7vB2nR5kW8 done":   "id=… done",
		// Left as they are: ordinary words, file names, short identifiers,
		// paths, module paths, package names, numbers.
		"write file README.md":                    "write file README.md",
		"Should I edit README.md?":                "Should I edit README.md?",
		"Delete main.go?":                         "Delete main.go?",
		"See notes.txt#L10":                       "See notes.txt#L10",
		"open index.html#section":                 "open index.html#section",
		"mail jane.doe@acme.com":                  "mail jane.doe@acme.com",
		"mail bob@example.com":                    "mail bob@example.com",
		"go get github.com/myrgic/cogos":          "go get github.com/myrgic/cogos",
		"import github.com/myrgic/cogos/engine":   "import github.com/myrgic/cogos/engine",
		"go get golang.org/x/tools@v0.20.0":       "go get golang.org/x/tools@v0.20.0",
		`open C:\Users\jane.doe\.config\app.toml`: `open C:\Users\jane.doe\.config\app.toml`,
		"open C:\\Users\\me\\notes.txt":           "open C:\\Users\\me\\notes.txt",
		"install gcc-x86_64-linux-gnu":            "install gcc-x86_64-linux-gnu",
		"pull linux-amd64-release":                "pull linux-amd64-release",
		"apt install python3-requests-oauthlib":   "apt install python3-requests-oauthlib",
		"run go test ./...":                       "run go test ./...",
		"edit internal/engine/v2/main.go":         "edit internal/engine/v2/main.go",
		"Enter code 123456":                       "Enter code 123456",
		"order 12345678901234567890":              "order 12345678901234567890",
		"rename stagePendingTitleHelper":          "rename stagePendingTitleHelper",
		"build go1.25.0 for sha256":               "build go1.25.0 for sha256",
		"dial localhost:8080":                     "dial localhost:8080",
		// Not caught, by design (best-effort; the approvals page has the
		// full title): no scheme, so not a URL word.
		"open localhost:8080/cb?code=zz99":          "open localhost:8080/cb?code=zz99",
		"open example.com/login?token=abcd1234efgh": "open example.com/login?token=abcd1234efgh",
		// A 32+ run is elided whatever it is (rule 3, as on main), a long
		// module path included.
		"edit github.com/myrgic/cogos/internal/engine": "edit …",
	} {
		if got := stagePendingTitle(in); got != want {
			t.Errorf("stagePendingTitle(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("word ", 100)
	if got := []rune(stagePendingTitle(long)); len(got) != stagePendingTitleMax || got[len(got)-1] != '…' {
		t.Errorf("long title = %q (%d runes)", string(got), len(got))
	}
}

// The kernel's own links: a room's front session is the one the turner
// opened for it, and a session's holds are the ones it parked.
func TestStageKernelPending_FrontAndParkedHolds(t *testing.T) {
	tr := &KernelStageFrontTurner{}
	if _, ok := tr.FrontSession("room-1"); ok {
		t.Fatal("a room with no front reads as fronted")
	}
	tr.noteFront("room-1", "sess-a")
	tr.noteFront("room-1", "sess-b") // a fresh session replaces the old
	if id, ok := tr.FrontSession("room-1"); !ok || id != "sess-b" {
		t.Errorf("FrontSession = %q %v", id, ok)
	}
	d := &HermesACPDriver{sessions: map[string]*HermesACPSession{
		"sess-b": {id: "sess-b", perms: map[string]*pendingPermission{
			"perm-1": {ID: "perm-1", HoldID: "ap-000001"},
			"perm-2": {ID: "perm-2"}, // approval.native off: no hold
		}},
	}}
	if got := d.heldApprovalIDs("sess-b"); len(got) != 1 || got[0] != "ap-000001" {
		t.Errorf("heldApprovalIDs = %v", got)
	}
	if got := d.heldApprovalIDs("sess-x"); got != nil {
		t.Errorf("unknown session's holds = %v", got)
	}
}

// A caller outside the stage set cannot reach list_pending, and is told so
// exactly as for attach_room.
func TestStageListPending_WrongScopeRefusedLikeOtherTools(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	for _, set := range []string{"bogus", "operator"} {
		sess := connectAs(t, srv.URL, strp(set))
		_, errList := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_pending", Arguments: map[string]any{}})
		_, errAttach := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "attach_room", Arguments: map[string]any{}})
		if errList == nil || errAttach == nil {
			t.Fatalf("set %q: list_pending err %v, attach_room err %v; want both refused", set, errList, errAttach)
		}
		if !strings.Contains(errList.Error(), "unknown tool") ||
			strings.ReplaceAll(errList.Error(), "list_pending", "TOOL") != strings.ReplaceAll(errAttach.Error(), "attach_room", "TOOL") {
			t.Errorf("set %q: list_pending refused as %q, attach_room as %q", set, errList, errAttach)
		}
	}
}

// On the OAuth door, no token, a dead token or a token without the
// mcp:connector scope is refused before any tool runs, byte for byte as for
// attach_room. Through the door, with typed approvals on and the production
// backend, the owner's stage-web seat is listed a pending approval in the open
// room with its link on the configured issuer; the owner's Dot seat (a model
// seat) and claude.ai (legacy claude-web) are listed nothing.
func TestStageListPending_DoorRefusesLikeOtherToolsAndListsTheOwners(t *testing.T) {
	e := newOAuthDoorEnv(t, func(c *Config) {
		c.ApprovalNative = true
		// stage-web's document names its built-in loopback callback; the
		// door's exact-match allowlist must carry it for the sign-in.
		c.OAuth.RedirectURIs = append(c.OAuth.RedirectURIs, pendingStageWebCB)
	})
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
		lc, lb, lh := e.do("POST", "/mcp", hdr, call("list_pending"))
		ac, ab, ah := e.do("POST", "/mcp", hdr, call("attach_room"))
		if lc != tc.code || lc != ac || lb != ab || lh.Get("WWW-Authenticate") != ah.Get("WWW-Authenticate") {
			t.Errorf("%s: list_pending %d %q %q; attach_room %d %q %q; want both %d", tc.name,
				lc, lb, lh.Get("WWW-Authenticate"), ac, ab, ah.Get("WWW-Authenticate"), tc.code)
		}
	}

	// The production wiring: a room in the server's board and map, its front
	// session recorded by the server's own turner, a managed session (no
	// process) that parked a hold in the server's own broker.
	rb := e.s.roomBoard
	if err := rb.ConfigureNodeKey(newRoomStoreFixture(t).certDir); err != nil {
		t.Fatal(err)
	}
	k, _, err := rb.CreateRoom("door-p00001", "Door open", RoomCaller{Actor: "chaz"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.StageRoomMap().WriteWithAccess(testAttemptA, map[string]string{"d0p001": k}, map[string]StageRoomAccess{"d0p001": {}}, "test"); err != nil {
		t.Fatal(err)
	}
	turner := e.s.stageFrontTurnerFor()
	broker := e.s.ApprovalBroker()
	if turner == nil || broker == nil || e.s.managedSessions == nil {
		t.Fatalf("production wiring missing: turner %v broker %v driver %v", turner != nil, broker != nil, e.s.managedSessions != nil)
	}
	const sid = "sess-door-front"
	req := `{"sessionId":"` + sid + `","toolCall":{"toolCallId":"tc-1","title":"Door write"},"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"}]}`
	h, err := broker.Raise(json.RawMessage(req))
	if err != nil {
		t.Fatal(err)
	}
	d := e.s.managedSessions
	d.mu.Lock()
	d.sessions[sid] = &HermesACPSession{id: sid, perms: map[string]*pendingPermission{"perm-1": {ID: "perm-1", HoldID: string(h.ID)}}}
	d.mu.Unlock()
	t.Cleanup(func() { d.mu.Lock(); delete(d.sessions, sid); d.mu.Unlock() })
	turner.noteFront(k, sid)

	listThroughDoor := func(who, token string) string {
		t.Helper()
		sess, tools := e.connect(token)
		if !hasTool(tools, "list_pending") {
			t.Fatalf("%s: list_pending is not on the OAuth door's catalog", who)
		}
		res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_pending", Arguments: map[string]any{}})
		if err != nil || res.IsError || len(res.Content) != 1 {
			t.Fatalf("%s: list_pending through the door: %v %+v", who, err, res)
		}
		return res.Content[0].(*mcp.TextContent).Text
	}

	web := e.signIn(stageOAuthStageWebClient, pendingStageWebCB, pendingStageWebVerifier)
	txt := listThroughDoor("stage-web", web.AccessToken)
	o := decodeListPending(t, txt)
	if len(o.Items) != 1 || o.Items[0].ApprovalID != string(h.ID) || o.Items[0].Room != "d0p001" || o.Items[0].Title != "Door write" ||
		o.Items[0].ApprovalURL == nil || *o.Items[0].ApprovalURL != doorIssuer+"/approvals/"+string(h.ID) {
		t.Errorf("stage-web through the door: %s", txt)
	}

	// Dot signed in through the same door for the same owner, and may attach
	// the open room, but it is a model seat: nothing is listed.
	if txt := listThroughDoor("Dot", good.AccessToken); txt != pendingEmpty {
		t.Errorf("Dot through the door: %s, want nothing", txt)
	}

	claude := e.signIn(stageOAuthClaudeAIClient, doorClaudeCB, doorVerifierAlt)
	if txt := listThroughDoor("claude.ai", claude.AccessToken); txt != pendingEmpty {
		t.Errorf("claude.ai through the door: %s, want nothing", txt)
	}
	if _, ok := broker.Held(h.ID); !ok {
		t.Error("listing through the door changed the hold")
	}
}

// tools/list shows list_pending on the stage set, read-only, with limit as
// its one argument: nothing that could name an action, a decision, an answer
// or an option, so there is no answer path.
func TestStageListPending_ToolsListHasNoAnswerPath(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	var tool *mcp.Tool
	for _, tl := range listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))) {
		if tl.Name == "list_pending" {
			tool = tl
		}
	}
	if tool == nil {
		t.Fatal("list_pending is not listed for the stage set")
	}
	a := tool.Annotations
	if a == nil || !a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint || a.Title != "List pending items" || tool.Title != "List pending items" {
		t.Errorf("annotations = %+v", a)
	}
	got := asJSONValue(t, tool)
	schema := got.(map[string]any)["inputSchema"].(map[string]any)
	b, _ := json.Marshal(schema)
	if want := `{"properties":{"limit":{"default":50,"title":"Limit","type":"integer"}},"title":"list_pendingArguments","type":"object"}`; string(b) != want {
		t.Errorf("inputSchema = %s\nwant %s", b, want)
	}
	props := schema["properties"].(map[string]any)
	for name := range props {
		if name != "limit" {
			t.Errorf("list_pending takes %q", name)
		}
	}
	lower := strings.ToLower(string(b))
	for _, banned := range []string{"action", "decision", "answer", "approve", "deny", "option", "claim", "hold", "content_hash", "csrf"} {
		if strings.Contains(lower, banned) {
			t.Errorf("list_pending's schema names %q: %s", banned, b)
		}
	}
	b, _ = json.Marshal(got.(map[string]any)["outputSchema"])
	if want := `{"properties":{"result":{"title":"Result","type":"string"}},"required":["result"],"title":"list_pendingOutput","type":"object"}`; string(b) != want {
		t.Errorf("outputSchema = %s", b)
	}
	if !strings.Contains(tool.Description, "Read-only") || !strings.Contains(tool.Description, "approvals page") {
		t.Errorf("description = %q", tool.Description)
	}
	// No tool on the stage set answers an approval.
	for _, tl := range listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))) {
		if n := strings.ToLower(tl.Name); strings.Contains(n, "approv") || strings.Contains(n, "answer") {
			t.Errorf("the stage set offers %q", tl.Name)
		}
	}
}
