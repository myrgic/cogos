// mcp_stage_events_test.go — native room_events: a replay equal to the
// recorded log across two node logs and a restart, "now", the held read, the
// cursor's refusals, stage_sync's visibility (also after a wait), and that no
// content comes back that stage_sync, read_board or fetch_message withhold.
package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/room"
)

func (f *syncFixture) roomEvents(ctx context.Context, args map[string]any) string {
	f.t.Helper()
	raw, _ := json.Marshal(args)
	in, err := stageRoomEventsArgs(raw)
	if err != nil {
		f.t.Fatalf("room_events args %s: %v", raw, err)
	}
	return f.m.stageRoomEventsText(ctx, in)
}

type eventOut struct {
	Log      string         `json:"log"`
	Seq      uint64         `json:"seq"`
	Kind     string         `json:"kind"`
	Actor    string         `json:"actor"`
	HLC      string         `json:"hlc"`
	Message  map[string]any `json:"message"`
	Item     map[string]any `json:"item"`
	Withheld bool           `json:"withheld"`
}

type eventsOut struct {
	RoomID string            `json:"room_id"`
	Cursor string            `json:"cursor"`
	Events []eventOut        `json:"events"`
	More   bool              `json:"more"`
	Gaps   map[string]uint64 `json:"gaps"`
	Error  string            `json:"error"`
}

func decodeEvents(t *testing.T, s string) eventsOut {
	t.Helper()
	var o eventsOut
	if err := json.Unmarshal([]byte(s), &o); err != nil {
		t.Fatalf("room_events output is not JSON: %v\n%s", err, s)
	}
	if o.Error != "" || o.Cursor == "" || o.Events == nil {
		t.Fatalf("room_events = %s, want a page with a cursor", s)
	}
	return o
}

// drain pages from cursor until more is false, checking each page's size.
func (f *syncFixture) drain(cursor string, limit int) (events []eventOut, next string) {
	f.t.Helper()
	for range 1000 {
		o := decodeEvents(f.t, f.roomEvents(seat("l"), map[string]any{"binding_id": syncBinding, "cursor": cursor, "limit": limit}))
		if len(o.Events) > limit || (o.More && len(o.Events) != limit) {
			f.t.Fatalf("a page of %d events with more=%v at limit %d", len(o.Events), o.More, limit)
		}
		events, cursor = append(events, o.Events...), o.Cursor
		if !o.More {
			return events, cursor
		}
	}
	f.t.Fatal("paging did not end")
	return nil, ""
}

// eventIDs is the events' positions, which name them.
func eventIDs(events []eventOut) []string {
	ids := []string{}
	for _, e := range events {
		ids = append(ids, fmt.Sprint(e.Log, "/", e.Seq))
	}
	return ids
}

// logIDs is the room's recorded log, entry positions in stored order.
func (f *syncFixture) logIDs() []string {
	ids := []string{}
	for _, v := range f.rooms.Entries(f.kroom) {
		ids = append(ids, fmt.Sprint(v.Log, "/", v.Seq))
	}
	return ids
}

var eventsAdmin = RoomCaller{Admin: true}

// eventsPeer writes on the second node's log of the fixture's room.
type eventsPeer struct {
	*syncFixture
	key *NodeDeviceKey
	app *room.Appender
	n   int
}

func (p *eventsPeer) line(body map[string]any) {
	p.t.Helper()
	p.entry(room.KindLine, body)
}

func (p *eventsPeer) entry(kind room.Kind, body map[string]any) {
	p.t.Helper()
	p.n++
	e, err := p.app.Next(kind, room.Actor{Agent: "sage@node-b"}, p.kroom, body, peerHLC(p.n))
	if err != nil {
		p.t.Fatal(err)
	}
	if _, err := p.rooms.Append(p.kroom, roomJSON(p.t, e), p.key.certDER, eventsAdmin); err != nil {
		p.t.Fatalf("append the peer's %s: %v", kind, err)
	}
}

func (f *syncFixture) kernelLine(text string) {
	f.t.Helper()
	if _, err := f.rooms.AppendStageLine(f.kroom, map[string]any{"mid": "m-" + text, "by": "claude-web", "text": text}, f.clock(), eventsAdmin); err != nil {
		f.t.Fatal(err)
	}
}

// newEventsFixture is a room two nodes write, their entries interleaved.
func newEventsFixture(t *testing.T) *eventsPeer {
	t.Helper()
	f, key, app := newPeerSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	p := &eventsPeer{syncFixture: f, key: key, app: app}
	for i := range 5 {
		p.line(map[string]any{"id": fmt.Sprintf("p-%d", i), "rev": 20 + i, "kind": "cog", "text": "peer"})
		if i%2 == 0 {
			f.kernelLine(fmt.Sprintf("k-%d", i))
			f.kernelLine(fmt.Sprintf("k-%d-b", i))
		}
	}
	return p
}

// A replay from the start is the recorded log, entry for entry, whatever the
// page size, with two nodes' logs interleaved; and what lands later on
// either log comes exactly once from any cursor handed out before.
func TestStageRoomEvents_ReplayIsTheLog(t *testing.T) {
	p := newEventsFixture(t)
	views := p.rooms.Entries(p.kroom)
	logs := map[string]int{}
	for _, v := range views {
		logs[v.Log]++
	}
	if len(logs) != 2 || len(views) < 15 {
		t.Fatalf("precondition: %d entries on logs %v, want two logs", len(views), logs)
	}
	for _, limit := range []int{1, 2, 3, 7, 200} {
		got, _ := p.drain("", limit)
		if !slices.Equal(eventIDs(got), p.logIDs()) {
			t.Fatalf("limit %d: replay = %v\nwant the log %v", limit, eventIDs(got), p.logIDs())
		}
		for i, e := range got {
			v := views[i]
			if e.Withheld != (v.Kind == string(room.KindGenesis)) {
				t.Errorf("event %d (%s) withheld = %v", i, v.Kind, e.Withheld)
			}
			if !e.Withheld && (e.Kind != v.Kind || e.Actor != v.Actor || e.HLC != v.HLC) {
				t.Errorf("event %d = %+v, want %+v", i, e, v)
			}
		}
	}

	// Every cursor a page by page replay hands out, resumed after more landed.
	cursors, cursor := []string{""}, ""
	for range views {
		o := decodeEvents(t, p.roomEvents(seat("l"), map[string]any{"binding_id": syncBinding, "cursor": cursor, "limit": 1}))
		cursor = o.Cursor
		cursors = append(cursors, cursor)
	}
	p.kernelLine("late-1")
	p.line(map[string]any{"id": "p-late", "rev": 90, "text": "peer"})
	p.kernelLine("late-2")
	want := p.logIDs()
	for i, c := range cursors {
		if got, _ := p.drain(c, 2); !slices.Equal(eventIDs(got), want[i:]) {
			t.Errorf("resumed after %d events: %v\nwant %v", i, eventIDs(got), want[i:])
		}
	}
}

// "now" returns no history and a cursor that yields only what lands after it.
func TestStageRoomEvents_Now(t *testing.T) {
	p := newEventsFixture(t)
	o := decodeEvents(t, p.roomEvents(seat("l"), map[string]any{"binding_id": syncBinding, "cursor": " now "}))
	if len(o.Events) != 0 || o.More || o.RoomID != syncPyRoom {
		t.Fatalf("now = %+v, want no event", o)
	}
	before := len(p.logIDs())
	p.line(map[string]any{"id": "p-new", "rev": 91, "text": "peer"})
	p.kernelLine("new")
	if got, _ := p.drain(o.Cursor, 1); !slices.Equal(eventIDs(got), p.logIDs()[before:]) {
		t.Errorf("after now: %v, want the two new entries %v", eventIDs(got), p.logIDs()[before:])
	}
}

// A held call ends when an entry lands, from a cursor and from "now", and at
// the timeout returns an empty page whose cursor goes on from there.
func TestStageRoomEvents_Wait(t *testing.T) {
	p := newEventsFixture(t)
	_, head := p.drain("", 200)
	for i, cursor := range []string{head, "now"} {
		done := make(chan string, 1)
		start := time.Now()
		go func() {
			done <- p.roomEvents(seat("l"), map[string]any{"binding_id": syncBinding, "cursor": cursor, "wait_s": 20})
		}()
		select {
		case s := <-done:
			t.Fatalf("the call did not hold: %s", s)
		case <-time.After(150 * time.Millisecond):
		}
		text := fmt.Sprintf("wake-%d", i)
		p.kernelLine(text)
		o := decodeEvents(t, <-done)
		if len(o.Events) != 1 || o.Events[0].Message["text"] != text {
			t.Errorf("woken call from %q = %+v", cursor, o.Events)
		}
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("woke after %s, not on the append", d)
		}
	}

	_, head = p.drain("", 200)
	start := time.Now()
	o := decodeEvents(t, p.roomEvents(seat("l"), map[string]any{"binding_id": syncBinding, "cursor": head, "wait_s": 0.2}))
	if len(o.Events) != 0 || o.More || o.Cursor != head || time.Since(start) < 200*time.Millisecond {
		t.Errorf("timed-out call after %s = %+v, want an empty page at the same cursor", time.Since(start), o)
	}
	p.kernelLine("after-timeout")
	if got, _ := p.drain(o.Cursor, 5); len(got) != 1 || got[0].Message["text"] != "after-timeout" {
		t.Errorf("resumed after a timeout: %+v", got)
	}

	ctx, cancel := context.WithCancel(seat("l"))
	cancel()
	start = time.Now()
	p.roomEvents(ctx, map[string]any{"binding_id": syncBinding, "cursor": "now", "wait_s": 20})
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("a cancelled call held for %s", d)
	}

	// Cancelled while it is held.
	ctx, cancel = context.WithCancel(seat("l"))
	defer cancel()
	done := make(chan string, 1)
	start = time.Now()
	go func() {
		done <- p.roomEvents(ctx, map[string]any{"binding_id": syncBinding, "cursor": "now", "wait_s": 20})
	}()
	select {
	case s := <-done:
		t.Fatalf("the call did not hold: %s", s)
	case <-time.After(150 * time.Millisecond):
	}
	cancel()
	<-done
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("a call cancelled while held went on for %s", d)
	}
}

// A binding that stops resolving while a call is held answers its refusal,
// byte for byte stage_sync's, and nothing of what landed meanwhile.
func TestStageRoomEvents_WaitRechecksTheBinding(t *testing.T) {
	for name, stop := range map[string]func(p *eventsPeer){
		"expired": func(p *eventsPeer) { p.advance(48 * time.Hour) },
		"archived": func(p *eventsPeer) {
			if err := p.rm.Retire(testAttemptA); err != nil {
				p.t.Fatal(err)
			}
			if err := p.rm.WriteWithAccess(testAttemptB, map[string]string{syncPyRoom: p.kroom},
				map[string]StageRoomAccess{syncPyRoom: {Archived: true}}, "test"); err != nil {
				p.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, lands := range []bool{true, false} {
				p := newEventsFixture(t)
				wait := 20.0
				if !lands {
					wait = 1
				}
				done := make(chan string, 1)
				go func() {
					done <- p.roomEvents(seat("l"), map[string]any{"binding_id": syncBinding, "cursor": "now", "wait_s": wait})
				}()
				time.Sleep(200 * time.Millisecond) // the call is held
				stop(p)
				if lands {
					p.kernelLine("after the stop")
				}
				got := <-done
				if want := p.sync(seat("l"), map[string]any{"binding_id": syncBinding}); got != want || !strings.Contains(got, `"error"`) {
					t.Errorf("entry landed %v: room_events = %s\nwant stage_sync's refusal %s", lands, got, want)
				}
			}
		})
	}
}

// A cursor that cannot be honoured is a refusal that says how to go on.
func TestStageRoomEvents_BadCursorsRefused(t *testing.T) {
	p := newEventsFixture(t)
	_, head := p.drain("", 200)
	mk := func(js string) string {
		return stageEventsCursorPrefix + base64.RawURLEncoding.EncodeToString([]byte(js))
	}
	tag := clipRunes(p.kroom, stageEventsRoomTag)
	own := p.rooms.key.DeviceID()
	heads, _ := p.rooms.Heads(p.kroom)
	ahead := func(log string, by uint64) string {
		h := map[string]uint64{}
		for l, s := range heads {
			h[l] = s
		}
		h[log] += by
		return stageEventsCursorText(p.kroom, h)
	}
	for name, c := range map[string]struct{ cursor, says string }{
		"stage_sync's":     {"r12", "not one room_events returned"},
		"another version":  {"e2." + strings.TrimPrefix(head, "e1."), "not one room_events returned"},
		"not base64":       {"e1.!!", "not one room_events returned"},
		"cut":              {head[:len(head)-3], "not one room_events returned"},
		"empty body":       {"e1.", "not one room_events returned"},
		"no vector":        {mk(`{"r":"` + tag + `"}`), "not one room_events returned"},
		"negative":         {mk(`{"r":"` + tag + `","h":{"` + own + `":-1}}`), "not one room_events returned"},
		"trailing":         {mk(`{"r":"` + tag + `","h":{}} {}`), "not one room_events returned"},
		"unknown key":      {mk(`{"r":"` + tag + `","h":{},"x":1}`), "not one room_events returned"},
		"oversized":        {stageEventsCursorPrefix + strings.Repeat("A", stageEventsCursorMax), "not one room_events returned"},
		"another room":     {stageEventsCursorText(strings.Repeat("0", 64), heads), "from another room"},
		"ahead":            {ahead(own, 1), "ahead of this room's log"},
		"ahead on peer":    {ahead(p.key.DeviceID(), 1), "ahead of this room's log"},
		"a log never seen": {ahead("NOT-A-LOG", 3), "ahead of this room's log"},
	} {
		// wait_s: a refusal must not hold.
		start := time.Now()
		o := decodeObj(t, p.roomEvents(seat("l"), map[string]any{"binding_id": syncBinding, "cursor": c.cursor, "wait_s": 20}))
		msg, _ := o["error"].(string)
		if !strings.Contains(msg, c.says) || !strings.Contains(msg, stageEventsResync) || o["retryable"] != false || len(o) != 2 {
			t.Errorf("%s: %v, want a non-retryable refusal saying %q and how to resync", name, o, c.says)
		}
		if time.Since(start) > 10*time.Second {
			t.Errorf("%s: the refusal was held", name)
		}
	}
}

// Every binding is answered as stage_sync answers it: the same refusal byte
// for byte, or that room's events.
func TestStageRoomEvents_VisibilityMatchesStageSync(t *testing.T) {
	v := newVisFixture(t)
	callers := map[string]context.Context{
		"claude-web": seat("link-web"), "oauth client": dotSeat(), "claude.ai oauth": claudeOAuthSeat(),
		"guest":        withStageAttribution(context.Background(), StageAttribution{Guest: "guest", By: "guest"}),
		"unattributed": context.Background(),
	}
	ids := map[string]string{"CW-9999": "", "KB-0000": ""}
	for py := range visRooms {
		ids[visBinding(py)] = "m-" + py
	}
	served := 0
	for name, ctx := range callers {
		for binding, id := range ids {
			// Keep each seat under the refusal throttle's threshold.
			v.advance(stageBindingRefusalWindow)
			s := v.sync(ctx, map[string]any{"binding_id": binding})
			r := v.roomEvents(ctx, map[string]any{"binding_id": binding})
			if _, refused := decodeObj(t, s)["error"]; refused {
				if r != s {
					t.Errorf("%s on %s: room_events %s, stage_sync %s", name, binding, r, s)
				}
				continue
			}
			served++
			o := decodeEvents(t, r)
			if len(o.Events) != 2 || o.Events[1].Message["id"] != id || o.RoomID != strings.TrimPrefix(id, "m-") {
				t.Errorf("%s on %s: %s", name, binding, r)
			}
		}
	}
	if served != 6 {
		t.Errorf("%d bindings served, want 6", served)
	}
	// One room's cursor does not read another, though one node wrote both.
	c := decodeEvents(t, v.roomEvents(seat("link-web"), map[string]any{"binding_id": visBinding("aaaa01")})).Cursor
	if got := v.roomEvents(seat("link-web"), map[string]any{"binding_id": visBinding("cccc03"), "cursor": c}); !strings.Contains(got, "from another room") {
		t.Errorf("a cursor of another room = %s", got)
	}
}

// A line is shown exactly as stage_sync's inbox shows it, cut at the same
// length, at every revision, and no key stage_sync leaves out is shown.
func TestStageRoomEvents_LinesAsStageSyncShowsThem(t *testing.T) {
	p := newEventsFixture(t)
	long := strings.Repeat("é漢🙂x", 1000)
	p.appendLines(
		map[string]any{"id": "m-long", "rev": 40, "kind": "me", "by": "claude-web", "text": long, "thread": "t-1", "ts": 5,
			"origin": map[string]any{"kind": "connector", "label": "Seat", "note": "SECRET-origin"},
			"files":  []any{map[string]any{"id": "f-1", "name": "a.png", "mime": "image/png", "size": 1, "path": "SECRET-path"}},
			"hidden": true, "private": "SECRET-private", "relay": map[string]any{"via": "SECRET-relay"}, "session": "SECRET-session"},
		map[string]any{"id": "m-e", "rev": 41, "kind": "cog", "text": "draft"},
		map[string]any{"id": "m-e", "rev": 42, "kind": "cog", "text": "final"},
	)
	p.line(map[string]any{"id": "p-to", "rev": 43, "kind": "cog", "text": "addressed", "to": []any{"cog@node-a"}, "note": "SECRET-note"})

	raw := p.roomEvents(seat("l"), map[string]any{"binding_id": syncBinding, "limit": 200})
	if strings.Contains(raw, "SECRET") || strings.Contains(raw, `"to"`) || strings.Contains(raw, `"hidden"`) {
		t.Errorf("a key stage_sync leaves out is shown: %s", raw)
	}
	got := map[string]map[string]any{}
	lines := 0
	for _, e := range decodeEvents(t, raw).Events {
		if (e.Kind == "line") != (e.Message != nil) || e.Withheld == (e.Message != nil) || e.Item != nil {
			t.Errorf("%s event has message %v, item %v", e.Kind, e.Message, e.Item)
		}
		if e.Kind == "line" {
			lines++
			got[fmt.Sprint(e.Message["id"], e.Message["rev"])] = e.Message
		}
	}
	inbox := decodeSync(t, p.sync(seat("l"), map[string]any{"binding_id": syncBinding, "limit": 50})).Inbox
	if len(inbox) != lines {
		t.Fatalf("%d lines, stage_sync shows %d", lines, len(inbox))
	}
	for _, m := range inbox {
		if e := got[fmt.Sprint(m["id"], m["rev"])]; !stagePyEq(e, m) {
			t.Errorf("message = %v\nstage_sync has %v", e, m)
		}
	}
	if m := got["m-long40"]; m["truncated"] != true || m["text"] != clipRunes(long, stageInboxTextCap) {
		t.Errorf("the long line = %v, want it cut and marked", m)
	}
	if got["m-e41"]["text"] != "draft" || got["m-e42"]["text"] != "final" {
		t.Errorf("the edited line = %v, %v", got["m-e41"], got["m-e42"])
	}
}

// Item entries show the live item under read_board's id and only the values
// read_board shows now; other kinds are metadata only.
func TestStageRoomEvents_ItemsAsReadBoardShowsThem(t *testing.T) {
	p := newEventsFixture(t)
	op := func(op, item string, fields map[string]any) string {
		t.Helper()
		_, it, err := p.rooms.ApplyOp(p.kroom, op, item, fields, eventsAdmin)
		if err != nil {
			t.Fatalf("%s: %v", op, err)
		}
		return it.ID
	}
	set := func(item, field string, value any) {
		op("set", item, map[string]any{"field": field, "value": value, "by": `{"role":"SECRET-by"}`})
	}
	long := strings.Repeat("字", stageInboxTextCap+1)
	live := op("create", "", map[string]any{"section": "tasks", "text": "SECRET-replaced", "state": "queued",
		"stage_id": "b-live01", "stage_author": "cog", "options": `["a", "b"]`, "model": "m-1"})
	set(live, "text", "the new text")
	set(live, "state", "running")
	set(live, "state", "done")
	set(live, "model", "")
	set(live, "brief", long)
	set(live, "args", `{"x": "`+strings.Repeat("y", stageInboxTextCap)+`"}`)
	op("append", live, map[string]any{"field": "comments", "value": "SECRET-comment"})
	gone := op("create", "", map[string]any{"section": "tasks", "text": "SECRET-archived", "stage_id": "b-SECRET"})
	set(gone, "text", "SECRET-archived too")
	op("archive", gone, map[string]any{"closure": "killed", "reason": "SECRET-reason"})
	p.entry(room.KindMark, map[string]any{"note": "SECRET-mark"})

	raw := p.roomEvents(seat("l"), map[string]any{"binding_id": syncBinding, "limit": 200})
	if strings.Contains(raw, "SECRET") {
		t.Errorf("content no stage tool shows: %s", raw)
	}
	var items []string
	withheld := 0
	replayed := map[string]any{}
	for _, e := range decodeEvents(t, raw).Events {
		if e.Withheld {
			withheld++
			if want := (eventOut{Log: e.Log, Seq: e.Seq, Withheld: true}); !reflect.DeepEqual(e, want) {
				t.Errorf("a withheld event says more than its position: %+v", e)
			}
		}
		if !strings.HasPrefix(e.Kind, "item.") {
			continue
		}
		b, _ := json.Marshal(e.Item)
		items = append(items, e.Kind+" "+string(b))
		fields, _ := e.Item["fields"].(map[string]any)
		for k, v := range fields {
			replayed[k] = v
		}
	}
	longJSON, _ := json.Marshal(clipRunes(long, stageInboxTextCap))
	want := []string{
		`item.create {"fields":{"author":"cog","options":["a","b"],"section":"tasks"},"id":"b-live01","op":"create","superseded":true}`,
		`item.set {"fields":{"text":"the new text"},"id":"b-live01","op":"set"}`,
		`item.set {"fields":{},"id":"b-live01","op":"set","superseded":true}`,
		`item.set {"fields":{"state":"done"},"id":"b-live01","op":"set"}`,
		`item.set {"fields":{"model":null},"id":"b-live01","op":"set"}`,
		`item.set {"fields":{"brief":` + string(longJSON) + `},"id":"b-live01","op":"set","truncated":true}`,
		`item.set {"fields":{},"id":"b-live01","op":"set","truncated":true}`,
		`item.append {"id":"b-live01","op":"append"}`,
	}
	if !slices.Equal(items, want) {
		t.Errorf("items =\n%s\nwant\n%s", strings.Join(items, "\n"), strings.Join(want, "\n"))
	}
	if withheld != 5 {
		t.Errorf("%d events withheld, want 5: the genesis, the archived item's three and the mark", withheld)
	}
	// No entry id: beside withheld content it would confirm a guess at it.
	for _, v := range p.rooms.Entries(p.kroom) {
		if strings.Contains(raw, v.ID) {
			t.Errorf("the entry id of a %s is shown", v.Kind)
		}
	}
	// Every field shown is read_board's own value for the item.
	shown := okObj(t, "read_board", p.readBoard(seat("l"), map[string]any{"binding_id": syncBinding, "item_id": "b-live01"}))["item"].(map[string]any)
	for k, v := range replayed {
		if k != "brief" && !stagePyEq(shown[k], v) {
			t.Errorf("field %s = %v, read_board has %v", k, v, shown[k])
		}
	}
	for k := range shown {
		if _, ok := replayed[k]; !ok && k != "id" && k != "args" {
			t.Errorf("read_board shows %s, which no event carried", k)
		}
	}
}

// Of a field two nodes set at once, only the value read_board shows (the
// first) is shown.
func TestStageRoomEvents_ConflictedFieldShowsReadBoardsValue(t *testing.T) {
	p := newEventsFixture(t)
	_, it, err := p.rooms.ApplyOp(p.kroom, "create", "", map[string]any{"text": "first", "section": "decisions"}, eventsAdmin)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range p.rooms.entriesForTest(p.kroom) {
		_ = p.app.Observe(e)
	}
	if _, _, err := p.rooms.ApplyOp(p.kroom, "set", it.ID, map[string]any{"field": "note", "value": "from a"}, eventsAdmin); err != nil {
		t.Fatal(err)
	}
	p.entry(room.KindItemSet, map[string]any{"item": it.ID, "field": "note", "value": "from b"})
	board, _, _ := p.rooms.BoardWithRev(p.kroom)
	if n := len(board.Items[it.ID].Fields["note"].Values); n != 2 {
		t.Fatalf("precondition: %d values, want a conflict", n)
	}
	// An entry the fold did not accept (not in the item's history) names no item.
	all := p.rooms.entriesForTest(p.kroom)
	other := *all[len(all)-1]
	other.HLC = "2026-12-20T00:00:00.000Z/0"
	if got := stageEventItem(board, stageItemHas, &other); got != nil {
		t.Errorf("an entry outside the fold shows %v", got)
	}
	shown := okObj(t, "read_board", p.readBoard(seat("l"), map[string]any{"binding_id": syncBinding, "item_id": it.ID}))["item"].(map[string]any)["note"]
	var notes []any
	events, _ := p.drain("", 200)
	for _, e := range events {
		if f, _ := e.Item["fields"].(map[string]any); f["note"] != nil {
			notes = append(notes, f["note"])
		}
	}
	if len(notes) != 1 || notes[0] != shown {
		t.Errorf("notes shown = %v, read_board shows only %v", notes, shown)
	}
}

// Cursors taken before a restart go on after it, on the store rebuilt from
// the ledger, across both logs.
func TestStageRoomEvents_CursorSurvivesRestart(t *testing.T) {
	root := t.TempDir()
	var certDir string
	f := newSyncFixtureRoom(t, func(st *RoomBoardStore, rf *roomStoreFixture) string {
		st.workspaceRoot, certDir = root, rf.certDir
		kroom := rf.declare("restart")
		if _, err := st.Append(kroom, rf.genesisJSON(kroom), nil, eventsAdmin); err != nil {
			t.Fatal(err)
		}
		return kroom
	})
	f.importCW(syncBinding, time.Hour, "")
	key, err := LoadNodeDeviceKey(filepath.Join(filepath.Dir(certDir), "node-b"))
	if err != nil {
		t.Fatal(err)
	}
	p := &eventsPeer{syncFixture: f, key: key, app: room.NewAppender(f.kroom, key.DeviceID(), key.priv)}
	p.line(map[string]any{"id": "p-1", "rev": 20, "text": "peer"})
	f.kernelLine("k-1")
	p.line(map[string]any{"id": "p-2", "rev": 22, "text": "peer"})
	want := f.logIDs()
	first := decodeEvents(t, f.roomEvents(seat("l"), map[string]any{"binding_id": syncBinding, "limit": len(want) - 2}))
	_, head := f.drain("", 200)

	st, err := RebuildRoomBoardStoreFromLedger(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ConfigureNodeKey(certDir); err != nil {
		t.Fatal(err)
	}
	f.rooms = st
	f.m.SetStageBackend(&StageBackend{
		Rooms:          st,
		Bindings:       &stageMappedBindings{bindings: f.table, roomMap: f.rm, rooms: st, mayWrite: f.own.KernelMayWrite, now: f.clock},
		Attribute:      stageAttributionFromContext,
		KernelMayWrite: f.own.KernelMayWrite,
		Now:            f.clock,
	})
	if got, _ := f.drain(head, 1); len(got) != 0 {
		t.Errorf("the head cursor repeats %v after a restart", eventIDs(got))
	}
	f.kernelLine("k-after")
	p.line(map[string]any{"id": "p-3", "rev": 30, "text": "peer"})
	want = f.logIDs()
	got, _ := f.drain(first.Cursor, 1)
	if all := append(eventIDs(first.Events), eventIDs(got)...); !slices.Equal(all, want) {
		t.Errorf("replay across the restart = %v\nwant %v", all, want)
	}
}

// pageAfter over logs as a damaged or merged ledger can leave them: stored
// out of seq order, with a gap, with two entries at one position. Each page
// is a contiguous run per log, so nothing is passed over when the late entry
// arrives.
func TestPageAfter_OutOfOrderGapAndTwin(t *testing.T) {
	mk := func(names ...string) []*room.Entry {
		var out []*room.Entry
		for _, n := range names { // "a3", or "a3x" for a second entry at a3
			out = append(out, &room.Entry{Log: n[:1], Seq: uint64(n[1] - '0'), HLC: n})
		}
		return out
	}
	page := func(entries []*room.Entry, limit int) string {
		after := map[string]uint64{}
		var got []string
		for {
			es, heads, gaps, more := pageAfter(entries, after, limit)
			for _, e := range es {
				if e.Seq != after[e.Log]+1 {
					t.Errorf("%s returned after %s%d", e.HLC, e.Log, after[e.Log])
				}
				after[e.Log] = e.Seq
				got = append(got, e.HLC)
			}
			if !more {
				for l, s := range heads {
					if after[l] != s {
						t.Errorf("read %s to %d, head %d", l, after[l], s)
					}
				}
				for _, l := range slices.Sorted(maps.Keys(gaps)) {
					got = append(got, fmt.Sprintf("!%s%d", l, gaps[l]))
				}
				return strings.Join(got, " ")
			}
			if len(es) != limit {
				t.Fatalf("a short page (%d of %d) with more", len(es), limit)
			}
		}
	}
	for _, c := range []struct {
		log  []string
		want string
	}{
		{[]string{"a1", "b1", "a2", "b2", "b3", "a3"}, "a1 b1 a2 b2 b3 a3"},
		{[]string{"a2", "a1", "b2", "a4", "b1", "a3"}, "a1 a2 b1 b2 a3 a4"},
		{[]string{"a1", "a3", "b1", "a4", "b2"}, "a1 b1 b2 !a2"},            // a2 is missing: a3, a4 wait
		{[]string{"a1", "a3", "b1", "a4", "b2", "a2"}, "a1 b1 b2 a2 a3 a4"}, // and come once it lands
		{[]string{"b2", "a1", "b3", "a3"}, "a1 !a2 !b1"},
		{[]string{"a1", "a2", "a2x", "a4", "a4x", "a3", "a1"}, "a1 a2 a3 a4"},
	} {
		for limit := 1; limit <= 7; limit++ {
			if got := page(mk(c.log...), limit); got != c.want {
				t.Errorf("%v at limit %d = %s, want %s", c.log, limit, got, c.want)
			}
		}
	}
}

// A room whose record lost an entry says where, on every page and after a
// wait, and still serves the other log.
func TestStageRoomEvents_SaysWhereALogIsBroken(t *testing.T) {
	p := newEventsFixture(t)
	if raw := p.roomEvents(seat("l"), map[string]any{"binding_id": syncBinding}); strings.Contains(raw, `"gaps"`) {
		t.Fatalf("a whole room reports a gap: %s", raw)
	}
	peerLog, all := p.app.Log, p.rooms.entriesForTest(p.kroom)
	p.rooms.mu.Lock()
	p.rooms.rooms[p.kroom].entries = slices.DeleteFunc(slices.Clone(all), func(e *room.Entry) bool {
		return e.Log == peerLog && e.Seq == 3
	})
	p.rooms.mu.Unlock()
	want := map[string]uint64{peerLog: 3}
	n, cursor := 0, ""
	for more := true; more; {
		o := decodeEvents(t, p.roomEvents(seat("l"), map[string]any{"binding_id": syncBinding, "cursor": cursor, "limit": 2}))
		if !maps.Equal(o.Gaps, want) {
			t.Errorf("gaps = %v, want %v", o.Gaps, want)
		}
		n, cursor, more = n+len(o.Events), o.Cursor, o.More
	}
	behind := 0
	for _, e := range all {
		if e.Log == peerLog && e.Seq >= 3 {
			behind++
		}
	}
	if n != len(all)-behind {
		t.Errorf("%d events served, want %d: all but those from the loss on", n, len(all)-behind)
	}
	if o := decodeEvents(t, p.roomEvents(seat("l"), map[string]any{"binding_id": syncBinding, "cursor": cursor, "wait_s": 0.05})); !maps.Equal(o.Gaps, want) || len(o.Events) != 0 {
		t.Errorf("an empty page = %+v, want the gap", o)
	}
}

// room_events writes nothing: it slides no binding, records no digest and
// appends no entry or ledger event.
func TestStageRoomEvents_WritesNothing(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	var rooms boardLedger
	rooms.wire(t, f.rooms)
	tbl := f.table()
	tblEvents := 0
	tbl.workspaceRoot = t.TempDir()
	tbl.appendEvent = func(string, string, *EventEnvelope) error { tblEvents++; return nil }
	before, _ := tbl.Resolve(syncBinding, ConnectorBindingCaller{})
	entries := len(f.logIDs())

	f.advance(time.Hour)
	f.drain("", 3)
	f.roomEvents(seat("l"), map[string]any{"binding_id": syncBinding, "cursor": "now", "wait_s": 0.05})
	after, _ := tbl.Resolve(syncBinding, ConnectorBindingCaller{})
	if !after.LastUsedAt.Equal(before.LastUsedAt) || after.BoardHash != before.BoardHash {
		t.Errorf("room_events moved the binding: %+v -> %+v", before, after)
	}
	if rooms.len() != 0 || tblEvents != 0 || len(f.logIDs()) != entries {
		t.Errorf("room_events wrote: room events %d, table events %d, entries %d -> %d", rooms.len(), tblEvents, entries, len(f.logIDs()))
	}
	// The counters are wired: stage_sync, a reader that slides, moves them.
	f.sync(seat("l"), map[string]any{"binding_id": syncBinding})
	if tblEvents == 0 {
		t.Error("stage_sync recorded no table event; the check above proves nothing")
	}
}

// tools/list shows the tool on the stage set, read-only; the arguments take
// their defaults and caps.
func TestStageRoomEvents_ToolsListAndArguments(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	var tool *mcp.Tool
	for _, tl := range listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))) {
		if tl.Name == "room_events" {
			tool = tl
		}
	}
	if tool == nil {
		t.Fatal("room_events is not listed for the stage set")
	}
	if a := tool.Annotations; a == nil || !a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint {
		t.Errorf("annotations = %+v, want read-only", tool.Annotations)
	}
	b, _ := json.Marshal(asJSONValue(t, tool).(map[string]any)["inputSchema"])
	if want := `{"properties":{"binding_id":{"title":"Binding Id","type":"string"},"cursor":{"default":"","title":"Cursor","type":"string"},"limit":{"default":50,"title":"Limit","type":"integer"},"wait_s":{"default":0,"title":"Wait S","type":"number"}},"required":["binding_id"],"title":"room_eventsArguments","type":"object"}`; string(b) != want {
		t.Errorf("inputSchema = %s\nwant %s", b, want)
	}
	for raw, want := range map[string]stageRoomEventsIn{
		`{"binding_id":"x"}`:                                    {BindingID: "x", Limit: 50},
		`{"binding_id":"x","limit":0,"wait_s":-3}`:              {BindingID: "x", Limit: 50},
		`{"binding_id":"x","limit":-4,"wait_s":"nan"}`:          {BindingID: "x", Limit: 1},
		`{"binding_id":"x","limit":"120","wait_s":1.5}`:         {BindingID: "x", Limit: 120, Wait: 1500 * time.Millisecond},
		`{"binding_id":"x","limit":1e9,"wait_s":1e30}`:          {BindingID: "x", Limit: 200, Wait: 25 * time.Second},
		`{"binding_id":"x","cursor":"now","wait_s":"Infinity"}`: {BindingID: "x", Cursor: "now", Limit: 50, Wait: 25 * time.Second},
	} {
		if got, err := stageRoomEventsArgs(json.RawMessage(raw)); err != nil || got != want {
			t.Errorf("args %s = %+v, %v; want %+v", raw, got, err, want)
		}
	}
	for _, raw := range []string{`{}`, `{"binding_id":1}`, `{"binding_id":"x","cursor":null}`, `{"binding_id":"x","limit":"many"}`, `{"binding_id":"x","wait_s":[]}`} {
		if _, err := stageRoomEventsArgs(json.RawMessage(raw)); err == nil {
			t.Errorf("args %s were accepted", raw)
		}
	}
}
