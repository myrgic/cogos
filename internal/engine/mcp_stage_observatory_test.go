// mcp_stage_observatory_test.go — native observatory_read: nothing comes back,
// counts or matches that the caller's other stage tools withhold, the room and
// run events equal those tools' own, and the bounds, pages and damage.
package engine

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/room"
)

type obsEvent struct {
	Source    string         `json:"source"`
	Stream    string         `json:"stream"`
	Event     map[string]any `json:"event"`
	Truncated bool           `json:"truncated"`
	Excerpt   string         `json:"excerpt"`
}

type obsOut struct {
	Mode       string     `json:"mode"`
	Total      int        `json:"total"`
	Returned   int        `json:"returned"`
	Truncated  bool       `json:"truncated"`
	Events     []obsEvent `json:"events"`
	Scanned    int        `json:"scanned"`
	Next       *string    `json:"next_before"`
	Incomplete []string   `json:"incomplete_rooms"`
}

func (f *syncFixture) observeText(ctx context.Context, args map[string]any, bounds stageObsBounds) string {
	f.t.Helper()
	raw, _ := json.Marshal(args)
	in, err := stageObservatoryArgs(raw)
	if err != nil {
		f.t.Fatalf("observatory_read args %s: %v", raw, err)
	}
	return f.m.stageObservatoryText(ctx, in, bounds)
}

func (f *syncFixture) observeIn(ctx context.Context, args map[string]any, bounds stageObsBounds) obsOut {
	f.t.Helper()
	s := f.observeText(ctx, args, bounds)
	okObj(f.t, "observatory_read", s)
	var o obsOut
	if err := json.Unmarshal([]byte(s), &o); err != nil {
		f.t.Fatal(err)
	}
	if o.Events == nil || o.Returned != len(o.Events) || o.Total < o.Returned || o.Scanned < o.Total || !utf8.ValidString(s) {
		f.t.Fatalf("observatory_read %v = %s", args, s)
	}
	return o
}

func (f *syncFixture) observe(ctx context.Context, args map[string]any) obsOut {
	f.t.Helper()
	return f.observeIn(ctx, args, stageObsDefaultBounds)
}

// observeAll pages back to the oldest event and returns them oldest first.
func (f *syncFixture) observeAll(ctx context.Context, args map[string]any, bounds stageObsBounds) (all []obsEvent) {
	f.t.Helper()
	args = maps.Clone(args)
	for range 1000 {
		o := f.observeIn(ctx, args, bounds)
		all = append(slices.Clone(o.Events), all...)
		if o.Next == nil {
			return all
		}
		args["before"] = *o.Next
	}
	f.t.Fatal("paging did not end")
	return nil
}

func obsNames(events []obsEvent) []string {
	out := []string{}
	for _, e := range events {
		if id := e.Event["run_id"]; id != nil {
			out = append(out, fmt.Sprint(id, "/", e.Event["kind"]))
			continue
		}
		out = append(out, fmt.Sprint(e.Event["room_id"], "/", e.Event["log"], "/", e.Event["seq"]))
	}
	return out
}

func obsStreams(events []obsEvent) []string {
	out := []string{}
	for _, e := range events {
		out = append(out, e.Stream)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// The tool is listed exactly where room_events is; the arguments take their defaults and caps.
func TestStageObservatory_ToolsListAndArguments(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	find := func(set *string) (tool *mcp.Tool, sibling bool) {
		for _, tl := range listToolsAs(t, srv.URL, set) {
			if tl.Name == "observatory_read" {
				tool = tl
			}
			sibling = sibling || tl.Name == "room_events"
		}
		return tool, sibling
	}
	for name, set := range map[string]*string{"no set": nil, "irc": strp(string(MCPToolSetIRC)), "stage": strp(string(MCPToolSetStage))} {
		if tool, sibling := find(set); (tool != nil) != sibling || sibling == (name == "irc") {
			t.Errorf("%s: observatory_read listed %v, room_events %v", name, tool != nil, sibling)
		}
	}
	tool, _ := find(strp(string(MCPToolSetStage)))
	if tool == nil {
		t.Fatal("observatory_read is not listed for the stage set")
	}
	if a := tool.Annotations; a == nil || !a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint {
		t.Errorf("annotations = %+v, want read-only", tool.Annotations)
	}
	b, _ := json.Marshal(asJSONValue(t, tool).(map[string]any)["inputSchema"])
	if want := `{"properties":{"before":{"default":"","title":"Before","type":"string"},"limit":{"default":10,"title":"Limit","type":"integer"},"query":{"default":"","title":"Query","type":"string"},"session_id":{"default":"","title":"Session Id","type":"string"}},"title":"observatory_readArguments","type":"object"}`; string(b) != want {
		t.Errorf("inputSchema = %s\nwant %s", b, want)
	}
	for raw, want := range map[string]stageObservatoryIn{
		`{}`: {Limit: 10},
		`{"query":" A b ","session_id":" x\n","before":" o1.z "}`: {Query: "A b", SessionID: "x", Before: "o1.z", Limit: 10},
		`{"limit":0}`:    {Limit: 10},
		`{"limit":-4}`:   {Limit: 1},
		`{"limit":"70"}`: {Limit: 70},
		`{"limit":1e9}`:  {Limit: 100},
	} {
		if got, err := stageObservatoryArgs(json.RawMessage(raw)); err != nil || got != want {
			t.Errorf("args %s = %+v, %v; want %+v", raw, got, err, want)
		}
	}
	for _, raw := range []string{`{"query":1}`, `{"session_id":null}`, `{"limit":"many"}`, `{"before":[]}`} {
		if _, err := stageObservatoryArgs(json.RawMessage(raw)); err == nil {
			t.Errorf("args %s were accepted", raw)
		}
	}
	// Unwired, it is not ready.
	if got := m.stageObservatoryText(seat("l"), stageObservatoryIn{Limit: 1}, stageObsDefaultBounds); got != stageErr(stageNotReady, true) {
		t.Errorf("unwired = %s", got)
	}
}

// Each caller gets the events of exactly the rooms attach_room lists it, and a
// room it cannot open, archived ones included, reads as one that never was:
// by id, by text and by count.
func TestStageObservatory_VisibilityMatchesAttachRoom(t *testing.T) {
	v := newVisFixture(t)
	if got := v.observeText(seat("link-web"), map[string]any{}, stageObsDefaultBounds); got != stageErr(stageImportInProcess, true) {
		t.Errorf("before the flip = %s, want the import refusal", got)
	}
	v.flip()
	served := 0
	for name, ctx := range map[string]context.Context{
		"claude-web": seat("link-web"), "oauth client": dotSeat(), "claude.ai oauth": claudeOAuthSeat(), "another client": oauthSeat("other"),
	} {
		want := []string{}
		for _, r := range decodeListRooms(t, v.listRooms(ctx, map[string]any{})).Rooms {
			want = append(want, r.ID)
		}
		slices.Sort(want)
		if attach := v.attach(ctx, map[string]any{}); len(want) == 0 || slices.ContainsFunc(want, func(id string) bool { return !strings.Contains(attach, id) }) {
			t.Fatalf("precondition: %s: attach_room = %s, list_rooms %v", name, attach, want)
		}
		none := v.observeText(ctx, map[string]any{"session_id": "abcdef"}, stageObsDefaultBounds)
		noText := v.observeText(ctx, map[string]any{"query": "hi abcdef"}, stageObsDefaultBounds)
		all := v.observe(ctx, map[string]any{"limit": 100})
		if got := obsStreams(all.Events); !slices.Equal(got, want) || all.Total != len(want) || all.Scanned != len(want) || all.Mode != "recent" {
			t.Errorf("%s: %+v, want one event of each of %v", name, all, want)
		}
		for py := range visRooms {
			byID := v.observeText(ctx, map[string]any{"session_id": py}, stageObsDefaultBounds)
			byText := v.observeText(ctx, map[string]any{"query": "HI " + py}, stageObsDefaultBounds)
			byKernelID := v.observeText(ctx, map[string]any{"session_id": v.ids[py]}, stageObsDefaultBounds)
			if byKernelID != none {
				t.Errorf("%s: the kernel's id of %s = %s", name, py, byKernelID)
			}
			if !slices.Contains(want, py) {
				if byID != none || byText != noText {
					t.Errorf("%s sees that %s is there:\n%s\n%s", name, py, byID, byText)
				}
				continue
			}
			served++
			for _, args := range []map[string]any{{"session_id": py}, {"query": "HI " + py}} {
				o := v.observe(ctx, args)
				if o.Total != 1 || o.Events[0].Stream != py || o.Events[0].Event["message"].(map[string]any)["id"] != "m-"+py {
					t.Errorf("%s: %v = %+v", name, args, o)
				}
			}
		}
	}
	if served != 7 {
		t.Errorf("%d rooms served, want 7", served)
	}
	guest := withStageAttribution(context.Background(), StageAttribution{Guest: "visitor", By: "visitor"})
	for _, args := range []map[string]any{{}, {"session_id": "aaaa01"}, {"query": "hi"}, {"before": "bad"}} {
		if got := v.observeText(guest, args, stageObsDefaultBounds); got != stageErr(stageObsGuestRefusal, false) {
			t.Errorf("guest %v = %s", args, got)
		}
		if got := v.observeText(context.Background(), args, stageObsDefaultBounds); got != stageErr(stageNotReady, true) {
			t.Errorf("unattributed %v = %s", args, got)
		}
	}
	// Archived later: gone from the next call, also with a cursor into it.
	c := stageObsCursor{stageObsKey: stageObsKey{Time: "9999", Stream: "aaaa01"}}.text()
	entries := maps.Clone(v.ids)
	v.useRoomMap(entries, map[string]StageRoomAccess{"aaaa01": {Archived: true}, "cccc03": {}})
	if o := v.observe(seat("link-web"), map[string]any{"before": c}); !slices.Equal(obsStreams(o.Events), []string{"cccc03"}) {
		t.Errorf("after aaaa01 was archived: %+v", o)
	}
}

// Without the global flip, only a room whose own writes were flipped is served.
func TestStageObservatory_RoomFence(t *testing.T) {
	v := newVisFixture(t)
	if _, err := v.own.Set("room:aaaa01", StageOwnerKernel, 0, "test", "flip one"); err != nil {
		t.Fatal(err)
	}
	if o := v.observe(seat("link-web"), map[string]any{}); !slices.Equal(obsStreams(o.Events), []string{"aaaa01"}) {
		t.Errorf("events = %+v, want aaaa01 alone", o)
	}
}

// The room's events are room_events' own, field for field, less the withheld
// ones, which no query finds and no count includes.
func TestStageObservatory_RoomEventsAsRoomEventsShowsThem(t *testing.T) {
	p := newEventsFixture(t)
	p.flip()
	long := strings.Repeat("é漢🙂x", 1000)
	p.appendLines(
		map[string]any{"id": "m-old", "rev": 40, "kind": "me", "by": "claude-web", "text": long + "NEEDLE-oldtail"},
		map[string]any{"id": "m-old", "rev": 41, "kind": "me", "by": "claude-web", "text": "rewritten", "private": "NEEDLE-private", "thread": "thread-9", "ts": "2026-12-01T00:00:00Z",
			"files":  []any{map[string]any{"id": "f-1", "name": "holiday.png", "mime": "image/png", "size": 3}},
			"origin": map[string]any{"kind": "connector", "label": "Seat label", "note": "NEEDLE-origin"}},
		map[string]any{"id": "m-long", "rev": 42, "kind": "me", "by": "claude-web", "text": long + "Tail-Word" + long})
	op := func(op, item string, fields map[string]any) string {
		t.Helper()
		_, it, err := p.rooms.ApplyOp(p.kroom, op, item, fields, eventsAdmin)
		if err != nil {
			t.Fatal(err)
		}
		return it.ID
	}
	live := op("create", "", map[string]any{"section": "tasks", "text": "NEEDLE-replaced", "stage_id": "b-live01"})
	op("set", live, map[string]any{"field": "text", "value": "card now"})
	gone := op("create", "", map[string]any{"section": "tasks", "text": "NEEDLE-archived"})
	op("archive", gone, map[string]any{"closure": "killed", "reason": "NEEDLE-reason"})
	p.entry(room.KindMark, map[string]any{"note": "NEEDLE-mark"})

	var want []eventOut
	withheld := 0
	events, _ := p.drain("", 200)
	for _, e := range events {
		if e.Withheld {
			withheld++
			continue
		}
		want = append(want, e)
	}
	slices.SortStableFunc(want, func(a, b eventOut) int {
		at, an, _ := strings.Cut(a.HLC, "/")
		bt, bn, _ := strings.Cut(b.HLC, "/")
		return cmp.Or(strings.Compare(at, bt), cmp.Compare(len(an), len(bn)), strings.Compare(an, bn), strings.Compare(a.Log, b.Log), cmp.Compare(a.Seq, b.Seq))
	})
	if withheld < 4 {
		t.Fatalf("precondition: %d withheld events", withheld)
	}
	got := p.observe(seat("l"), map[string]any{"limit": 100, "session_id": syncPyRoom})
	if got.Total != len(want) || got.Scanned != len(want) || got.Returned != len(want) || got.Next != nil || got.Mode != "session" {
		t.Fatalf("%d/%d/%d events, next %v; want %d", got.Total, got.Scanned, got.Returned, got.Next, len(want))
	}
	for i, e := range got.Events {
		b, _ := json.Marshal(e.Event)
		var o eventOut
		if err := json.Unmarshal(b, &o); err != nil || !reflect.DeepEqual(o, want[i]) || e.Event["room_id"] != syncPyRoom || e.Source != "ledger" || e.Stream != syncPyRoom {
			t.Errorf("event %d = %s\nwant %+v", i, b, want[i])
		}
	}
	raw := p.observeText(seat("l"), map[string]any{"limit": 100}, stageObsDefaultBounds)
	if strings.Contains(raw, "NEEDLE") {
		t.Errorf("withheld text came back: %s", raw)
	}
	none := p.observeText(seat("l"), map[string]any{"query": "no such text"}, stageObsDefaultBounds)
	entries := p.rooms.Entries(p.kroom)
	for _, q := range []string{"needle", "needle-oldtail", "needle-private", "needle-origin", "needle-replaced", "needle-archived", "needle-reason", "needle-mark",
		gone, entries[len(entries)-1].ID, p.kroom, "room_id", "truncated", "hlc",
		"item.", "create", "2026", "T0", "person:", "agent:", entries[0].Log, "thread-9", "connector", "image/png"} {
		if s := p.observeText(seat("l"), map[string]any{"query": q}, stageObsDefaultBounds); s != none {
			t.Errorf("query %q is told from one without a match: %s", q, s)
		}
	}
	for q, n := range map[string]int{"CARD NOW": 1, "REWRITTEN": 1, "PEER": 5, "b-LIVE01": 2, "M-Old": 2, "seat label": 1, "Holiday.PNG": 1,
		"SAGE@": 5, "LINE": 1, "TASKS": 1, syncPyRoom: len(want)} {
		if o := p.observe(seat("l"), map[string]any{"query": q}); o.Total != n || o.Mode != "search" {
			t.Errorf("query %q = %+v, want %d", q, o, n)
		}
	}
	// Text past the cut that fetch_message has: found, with its surroundings.
	o := p.observe(seat("l"), map[string]any{"query": "tail-word"})
	tail := []rune(long)
	tail = tail[len(tail)-stageObsExcerpt:]
	if o.Total != 1 || !o.Events[0].Truncated || !o.Truncated || o.Events[0].Excerpt != string(tail)+"Tail-Word"+string([]rune(long)[:stageObsExcerpt]) {
		t.Errorf("past the cut = %+v", o)
	}
	if msg := okObj(t, "fetch_message", p.fetchMessage(seat("l"), syncBinding, "m-long")); !strings.Contains(msg["text"].(string), "Tail-Word") {
		t.Error("fetch_message does not have the text the match was in")
	}
}

// A run is shown by its start and its end with the values list_runs and
// read_work_brief show, in the rooms the caller may open and to no other.
func TestStageObservatory_Runs(t *testing.T) {
	f := newWorkFixture(t, nil)
	r := f.ended("Count THE lines")
	raw, err := f.runs.Open(RunOpen{Title: "HTTPNEEDLE run", Brief: "HTTPNEEDLE", Owner: "work", Origin: RunOrigin{By: "HTTPNEEDLE"}, Room: f.entries["aaaa01"], Executor: RunExecutor{Kind: RunExecutorManual}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		o := f.observe(f.b, map[string]any{"session_id": r.ID})
		if o.Total != 2 || o.Events[0].Stream != r.ID || o.Events[0].Event["kind"] != "run.open" || o.Events[1].Event["kind"] != "run.end" {
			t.Fatalf("%s: %+v, want the run's start and end", when, o)
		}
		row := okObj(t, "list_runs", f.list(f.b, map[string]any{"binding_id": f.bb}))["runs"].([]any)[0].(map[string]any)
		brief := okObj(t, "read_work_brief", f.read(f.b, map[string]any{"binding_id": f.bb, "run_id": r.ID}))["content"]
		for _, e := range o.Events {
			for k, v := range e.Event {
				if w, ok := row[k]; ok && !reflect.DeepEqual(v, w) {
					t.Errorf("%s: %s = %v, list_runs has %v", when, k, v, w)
				}
			}
			if e.Event["room_id"] != "aaaa01" {
				t.Errorf("%s: event = %v", when, e.Event)
			}
		}
		if got := fmt.Sprint(o.Events[0].Event["task"], "\n\n", o.Events[1].Event["report"]); got != brief {
			t.Errorf("%s: task and report = %q, read_work_brief %q", when, got, brief)
		}
		if o := f.observe(f.b, map[string]any{"query": "count the", "limit": 100}); !slices.Contains(obsStreams(o.Events), r.ID) {
			t.Errorf("%s: search = %+v", when, o)
		}
		none := f.observeText(f.b, map[string]any{"query": "no such text"}, stageObsDefaultBounds)
		if s := f.observeText(f.b, map[string]any{"query": "httpneedle"}, stageObsDefaultBounds); s != none {
			t.Errorf("%s: a run the stage tools do not know: %s", when, s)
		}
		// What it is about and who started it are searched, its states and times are not.
		for _, q := range []string{r.ID, r.Title, r.Stage.By} {
			if o := f.observe(f.b, map[string]any{"query": strings.ToUpper(q), "session_id": r.ID}); q == "" || o.Total == 0 {
				t.Errorf("%s: query %q finds nothing", when, q)
			}
		}
		for _, q := range []string{"run.", "Z", stageWorkState(r)} {
			if o := f.observe(f.b, map[string]any{"query": q, "session_id": r.ID}); o.Total != 0 {
				t.Errorf("%s: query %q matches the run's metadata: %+v", when, q, o)
			}
		}
		noStream := f.observeText(f.b, map[string]any{"session_id": "nothing"}, stageObsDefaultBounds)
		if s := f.observeText(f.b, map[string]any{"session_id": raw.ID}, stageObsDefaultBounds); s != noStream {
			t.Errorf("%s: a run the stage tools do not know: %s", when, s)
		}
	}
	f.k.deliverEnded(context.Background())
	check("live")
	f.reboot()
	check("after a restart")

	// The room turns private: its runs go with it.
	noStream := f.observeText(f.b, map[string]any{"session_id": "nothing"}, stageObsDefaultBounds)
	if err := f.rm.Retire(testAttemptA); err != nil {
		t.Fatal(err)
	}
	if err := f.rm.WriteWithAccess(testAttemptB, f.entries, map[string]StageRoomAccess{"aaaa01": {Private: true}, "bbbb02": {}}, "test"); err != nil {
		t.Fatal(err)
	}
	if s := f.observeText(f.b, map[string]any{"session_id": r.ID}, stageObsDefaultBounds); s != noStream {
		t.Errorf("a run in a hidden room = %s", s)
	}
	if o := f.observe(f.b, map[string]any{"query": "count the"}); o.Total != 0 {
		t.Errorf("text of a hidden room's run = %+v", o)
	}
}

// What the ledger holds besides rooms and runs never comes back and never
// matches, to any seat, before or after a restart.
func TestStageObservatory_OtherLedgerRecordsAreAbsent(t *testing.T) {
	f := newCreateFixture(t)
	line := func(id, text string) {
		t.Helper()
		if _, err := f.rooms.AppendLines(f.entries[id], []map[string]any{{"id": "m-" + text, "rev": 1, "kind": "me", "by": "owner", "text": text}}, eventsAdmin); err != nil {
			t.Fatal(err)
		}
	}
	line("aaaa01", "seen")
	line("bbbb02", "NEEDLE-in-a-private-room")
	kinds := []string{"turn.completed", "tool.call", "tool.result", "approval.requested", "identity.grant.created", "cogblock.ingest", "process.start", "line", "room.entry", "run.entry"}
	for _, kind := range kinds {
		for _, bucket := range []string{"session-1", "aaaa01", "mcp-client"} {
			if err := AppendEvent(f.root, bucket, &EventEnvelope{HashedPayload: EventPayload{Type: kind, Timestamp: "2026-12-14T12:00:00Z", SessionID: bucket,
				Data: map[string]any{"prompt": "NEEDLE", "text": "NEEDLE", "room": f.entries["aaaa01"], "secret": "NEEDLE"}}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, when := range []string{"live", "after a restart"} {
		for name, ctx := range map[string]context.Context{"claude-web": seat("l"), "oauth client": dotSeat(), "claude.ai oauth": claudeOAuthSeat()} {
			if o := f.observe(ctx, map[string]any{"limit": 100}); o.Total != 1 || o.Scanned != 1 || o.Events[0].Event["message"].(map[string]any)["text"] != "seen" {
				t.Errorf("%s, %s: %+v, want the one line", when, name, o)
			}
			none := f.observeText(ctx, map[string]any{"query": "no such text"}, stageObsDefaultBounds)
			for _, q := range append([]string{"needle", "session-1", "NEEDLE-in-a-private-room"}, kinds[:7]...) {
				if s := f.observeText(ctx, map[string]any{"query": q}, stageObsDefaultBounds); s != none {
					t.Errorf("%s, %s: query %q = %s", when, name, q, s)
				}
			}
			none = f.observeText(ctx, map[string]any{"session_id": "nothing"}, stageObsDefaultBounds)
			for _, id := range []string{"session-1", "mcp-client", RoomsLedgerBucket, RunsLedgerBucket, "bbbb02"} {
				if s := f.observeText(ctx, map[string]any{"session_id": id}, stageObsDefaultBounds); s != none {
					t.Errorf("%s, %s: stream %q = %s", when, name, id, s)
				}
			}
		}
		f.restart()
	}
}

// Paging back returns every event once at any limit and bound, also while new
// ones land, and searching pages the same way.
func TestStageObservatory_PagesWithoutLossOrRepeat(t *testing.T) {
	p := newEventsFixture(t)
	p.flip()
	ctx := seat("l")
	// Withheld entries between visible ones.
	for i := range 6 {
		p.entry(room.KindMark, map[string]any{"note": fmt.Sprint(i)})
		p.kernelLine(fmt.Sprintf("tick-%d", i))
	}
	want := obsNames(p.observe(ctx, map[string]any{"limit": 100}).Events)
	wantTicks := obsNames(p.observe(ctx, map[string]any{"limit": 100, "query": "tick-"}).Events)
	if len(want) < 20 || len(wantTicks) != 6 {
		t.Fatalf("precondition: %d events, %d ticks", len(want), len(wantTicks))
	}
	d := stageObsDefaultBounds
	bounds := map[string]stageObsBounds{"default": d}
	for name, set := range map[string]func(b *stageObsBounds){
		"one event":  func(b *stageObsBounds) { b.events = 1 },
		"few events": func(b *stageObsBounds) { b.events = 4 },
		"one looked": func(b *stageObsBounds) { b.looked = 1 },
		"few looked": func(b *stageObsBounds) { b.looked = 3 },
		"no bytes":   func(b *stageObsBounds) { b.bytes = 0 },
		"few bytes":  func(b *stageObsBounds) { b.bytes = 200 },
		"no reply":   func(b *stageObsBounds) { b.reply = 0 },
		"short page": func(b *stageObsBounds) { b.reply = 700 },
	} {
		b := d
		set(&b)
		bounds[name] = b
	}
	for name, b := range bounds {
		for _, limit := range []int{1, 2, 3, 7, 100} {
			if got := obsNames(p.observeAll(ctx, map[string]any{"limit": limit}, b)); !slices.Equal(got, want) {
				t.Errorf("%s, limit %d: %d events, want %d in order", name, limit, len(got), len(want))
			}
			if got := obsNames(p.observeAll(ctx, map[string]any{"limit": limit, "query": "TICK-"}, b)); !slices.Equal(got, wantTicks) {
				t.Errorf("%s, limit %d: ticks %v\nwant %v", name, limit, got, wantTicks)
			}
		}
	}
	// New entries between the pages: each event there from the start still comes
	// once. The peer's clock runs ahead, so a new one may sort among them.
	isLate := func(e obsEvent) bool {
		msg, _ := e.Event["message"].(map[string]any)
		text, _ := msg["text"].(string)
		return strings.HasPrefix(text, "late-")
	}
	var got []obsEvent
	args := map[string]any{"limit": 3}
	landed := 0
	for {
		o := p.observe(ctx, args)
		got = append(slices.Clone(o.Events), got...)
		if o.Next == nil {
			break
		}
		args["before"] = *o.Next
		p.kernelLine(fmt.Sprintf("late-%d", landed))
		landed++
	}
	if got := obsNames(slices.DeleteFunc(got, isLate)); !slices.Equal(got, want) {
		t.Errorf("while entries land: %d events, want the %d there were, in order", len(got), len(want))
	}
	if o := p.observe(ctx, map[string]any{"query": "late-"}); landed < 5 || o.Total != landed {
		t.Errorf("a new search finds %d of the %d that landed", o.Total, landed)
	}
}

func TestStageObservatory_BadCursorsRefused(t *testing.T) {
	p := newEventsFixture(t)
	p.flip()
	good := *p.observe(seat("l"), map[string]any{"limit": 1}).Next
	mk := func(js string) string {
		return stageObsCursorPrefix + base64.RawURLEncoding.EncodeToString([]byte(js))
	}
	for name, c := range map[string]string{
		"room_events'": p.observeCursorOfRoomEvents(), "not base64": "o1.!!", "cut": good[:len(good)-3], "empty": "o1.", "other version": "o2." + good[3:],
		"no stream": mk(`{"t":"x"}`), "negative": mk(`{"s":"x","q":-1}`), "trailing": mk(`{"s":"x"} {}`), "unknown key": mk(`{"s":"x","z":1}`),
		"oversized": "o1." + strings.Repeat("A", stageObsCursorMax),
	} {
		if got := p.observeText(seat("l"), map[string]any{"before": c}, stageObsDefaultBounds); got != stageErr(stageObsCursorRefusal, false) {
			t.Errorf("%s: %s", name, got)
		}
	}
	// A withheld position that is in no room of the caller's: the call goes on
	// from the visible event, or from the newest one.
	for with, without := range map[string]string{`{"p":{"r":"zz","l":"x","q":1}}`: "", mk0(good): good} {
		if with[0] == '{' {
			with = mk(with)
		}
		if a, b := p.observeText(seat("l"), map[string]any{"before": with}, stageObsDefaultBounds), p.observeText(seat("l"), map[string]any{"before": without}, stageObsDefaultBounds); a != b {
			t.Errorf("a position nobody knows: %s\nwant %s", a, b)
		}
	}
	// One that names nothing, even in a hidden room, is only a position.
	if o := p.observe(seat("l"), map[string]any{"before": mk(`{"t":"0","s":"zz"}`)}); o.Total != 0 || o.Next != nil {
		t.Errorf("before everything = %+v", o)
	}
}

// mk0 is cursor c with a withheld position no room has.
func mk0(c string) string {
	k, _ := stageObsCursorOf(c)
	k.Past = &stageObsPos{Room: "zz", Log: "x", Seq: 1}
	return k.text()
}

func (p *eventsPeer) observeCursorOfRoomEvents() string {
	_, c := p.drain("", 200)
	return c
}

// obsHashed is a body value that counts how often its entry's id is computed.
type obsHashed struct{ n *int }

func (h obsHashed) MarshalJSON() ([]byte, error) { *h.n++; return []byte(`"v"`), nil }

// putEntries adds n entries to a room's log as they are, unsigned and not
// folded: signing many takes minutes here.
func (f *syncFixture) putEntries(kroom string, n int, set func(i int, e *room.Entry)) {
	f.t.Helper()
	all := f.rooms.entriesForTest(kroom)
	last := all[len(all)-1]
	for i := range n {
		e := *last
		e.Seq += uint64(i + 1)
		e.HLC = fmt.Sprintf("%s/%d", "2100-01-01T00:00:00.000Z", i)
		set(i, &e)
		all = append(all, &e)
	}
	f.rooms.mu.Lock()
	f.rooms.rooms[kroom].entries = all
	f.rooms.mu.Unlock()
}

// Withheld entries are bounded too: a call hashes none of an archived card's,
// looks at a bounded number of any others, and where it stops it says so,
// without their time or kind; from there the older events are still reached.
func TestStageObservatory_WithheldEntriesAreBounded(t *testing.T) {
	for _, archived := range []bool{true, false} {
		f := newSyncFixture(t)
		f.flip()
		_, it, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"section": "tasks", "text": "card"}, eventsAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if archived {
			if _, _, err := f.rooms.ApplyOp(f.kroom, "archive", it.ID, map[string]any{"closure": "done"}, eventsAdmin); err != nil {
				t.Fatal(err)
			}
		}
		want := obsNames(f.observe(seat("l"), map[string]any{"limit": 100}).Events)
		bounds := stageObsDefaultBounds
		bounds.looked = 500
		hashed := 0
		const n = 1800
		f.putEntries(f.kroom, n, func(i int, e *room.Entry) {
			e.Kind, e.Body = room.KindItemSet, map[string]any{"item": it.ID, "field": "text", "value": obsHashed{&hashed}}
		})
		var got []obsEvent
		args, calls, empty := map[string]any{"limit": 100}, 0, 0
		for {
			before := hashed
			o := f.observeIn(seat("l"), args, bounds)
			if calls++; calls > 20 {
				t.Fatal("paging did not end")
			}
			got = append(slices.Clone(o.Events), got...)
			if d := hashed - before; (archived && d != 0) || d > bounds.looked {
				t.Fatalf("archived %v: call %d hashed %d entries", archived, calls, d)
			}
			if o.Next == nil {
				break
			}
			if o.Returned == 0 {
				empty++
				if !o.Truncated || o.Total != 0 || o.Scanned != 0 {
					t.Errorf("archived %v: a page that stopped among withheld events = %+v", archived, o)
				}
				raw, _ := base64.RawURLEncoding.DecodeString((*o.Next)[len(stageObsCursorPrefix):])
				if s := string(raw); strings.Contains(s, "2100") || strings.Contains(s, "item") {
					t.Errorf("the cursor tells more than the position: %s", s)
				}
			}
			args["before"] = *o.Next
		}
		if !slices.Equal(obsNames(got), want) || calls != n/bounds.looked+1 || empty != calls-1 {
			t.Errorf("archived %v: %d calls (%d empty) returned %v\nwant %v", archived, calls, empty, obsNames(got), want)
		}
		// With the default bounds too, whatever is asked for.
		hashed = 0
		f.observe(seat("l"), map[string]any{"query": "no such text"})
		if archived && hashed != 0 {
			t.Errorf("a search hashed %d entries of an archived card", hashed)
		}
	}
}

// A card with a very long history costs a call no search of it per entry.
func TestStageObservatory_LongItemHistory(t *testing.T) {
	f := newSyncFixture(t)
	f.flip()
	_, it, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"section": "tasks", "text": "card"}, eventsAdmin)
	if err != nil {
		t.Fatal(err)
	}
	f.putEntries(f.kroom, 4000, func(i int, e *room.Entry) {
		e.Kind, e.Body = room.KindItemSet, map[string]any{"item": it.ID, "field": "text", "value": "v"}
	})
	board, _ := f.rooms.Board(f.kroom)
	folded := board.Items[it.ID]
	folded.History = append(folded.History, slices.Repeat([]string{strings.Repeat("x", 64)}, 2000000)...)
	start := time.Now()
	if o := f.observe(seat("l"), map[string]any{"query": "card"}); o.Total != 1 {
		t.Errorf("the card = %+v", o)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("one call took %s", d)
	}
}

// Where a call stops among withheld events does not depend on the time in the
// caller's cursor, so their times cannot be found by trying some.
func TestStageObservatory_StopsAreNoClock(t *testing.T) {
	f := newSyncFixture(t)
	f.flip()
	f.putEntries(f.kroom, 100, func(i int, e *room.Entry) { e.Kind = room.KindMark })
	bounds := stageObsDefaultBounds
	bounds.looked = 40
	stops := map[string]bool{}
	for i := 99; i > 0; i-- {
		c := stageObsCursor{stageObsKey: stageObsKey{Time: "2100-01-01T00:00:00.000Z", N: uint64(i), Stream: syncPyRoom}}
		o := f.observeIn(seat("l"), map[string]any{"before": c.text()}, bounds)
		if o.Next == nil {
			continue
		}
		k, _ := stageObsCursorOf(*o.Next)
		if k.Past == nil {
			t.Fatalf("a stop among withheld events holds no position: %+v", k)
		}
		stops[fmt.Sprint(k.Past.Seq)] = true
	}
	if len(stops) == 0 || len(stops) > 100/bounds.looked {
		t.Errorf("calls stop at %d places, want the %d fixed ones", len(stops), 100/bounds.looked)
	}
}

// What is in a room the caller cannot see moves no count and no stop.
func TestStageObservatory_HiddenRoomsMoveNoBound(t *testing.T) {
	v := newVisFixture(t)
	v.flip()
	ctx := seat("link-web")
	bounds := map[string]stageObsBounds{"default": stageObsDefaultBounds}
	for looked := range 4 {
		b := stageObsDefaultBounds
		b.looked = looked + 1
		bounds[fmt.Sprint(b.looked)] = b
	}
	pages := func() (out []string) {
		for name, b := range bounds {
			args := map[string]any{"limit": 1}
			for {
				s := v.observeText(ctx, args, b)
				out = append(out, name+s)
				o := v.observeIn(ctx, args, b)
				if o.Next == nil {
					break
				}
				args["before"] = *o.Next
			}
		}
		slices.Sort(out)
		return out
	}
	before := pages()
	for _, hidden := range []string{"bbbb02", "eeee05"} {
		v.putEntries(v.ids[hidden], 50, func(i int, e *room.Entry) {
			if i%2 == 0 {
				e.Kind = room.KindMark
			}
		})
	}
	if after := pages(); !slices.Equal(before, after) {
		t.Errorf("entries in hidden rooms changed the pages:\n%v\n%v", before, after)
	}
}

// putRuns adds n ended runs, each with its report file unless it is "".
func (f *workFixture) putRuns(n int, report string) *Run {
	f.t.Helper()
	base := f.ended("Count THE lines")
	for i := range n {
		r := *base
		r.ID = fmt.Sprintf("%s-%d", base.ID, i)
		if report != "" {
			path := runReportPath(f.root, r.ID)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				f.t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(report), 0o600); err != nil {
				f.t.Fatal(err)
			}
		}
		f.runs.mu.Lock()
		f.runs.runs[r.ID], f.runs.order = &r, append(f.runs.order, r.ID)
		f.runs.mu.Unlock()
	}
	return base
}

// Reading a report counts for the bound of a call, also when the event would
// match without it or no query is given; and none is read for the count alone.
func TestStageObservatory_ReportReadsAreBounded(t *testing.T) {
	f := newWorkFixture(t, nil)
	const n = 40
	base := f.putRuns(n, strings.Repeat("filler ", 1000)+"tail-word")
	size := len("filler ")*1000 + len("tail-word")
	d := stageObsDefaultBounds
	d.reply = 1 << 20
	few := d
	few.bytes = 5 * size
	for _, q := range []string{"", base.Title, "tail-word", "no such text"} {
		want := obsNames(f.observeAll(f.b, map[string]any{"query": q, "limit": 100}, d))
		if (q == "tail-word" || q == base.Title) && len(want) < n {
			t.Fatalf("precondition: query %q finds %d events", q, len(want))
		}
		args := map[string]any{"query": q, "limit": 100}
		var got []obsEvent
		for calls := 1; ; calls++ {
			if calls > 100 {
				t.Fatal("paging did not end")
			}
			o := f.observeIn(f.b, args, few)
			got = append(slices.Clone(o.Events), got...)
			reports := 0
			for _, e := range o.Events {
				if e.Event["kind"] == "run.end" {
					reports++
				}
			}
			if reports > 5 || o.Scanned > n+5 {
				t.Errorf("query %q: a call bounded to five reports returned %d of %d events", q, reports, o.Scanned)
			}
			if o.Next == nil {
				if calls < n/5 {
					t.Errorf("query %q: %d calls read %d reports", q, calls, n)
				}
				break
			}
			args["before"] = *o.Next
		}
		if !slices.Equal(obsNames(got), want) {
			t.Errorf("query %q: %d events in bounded calls, want %d", q, len(got), len(want))
		}
	}

	// A report that is gone is logged when it is read, which counts the reads.
	f = newWorkFixture(t, nil)
	f.putRuns(n, "")
	var log warnCounter
	prev := slog.Default()
	slog.SetDefault(slog.New(&log))
	defer slog.SetDefault(prev)
	for q, most := range map[string]int{"": 3, base.Title: 3, base.ID: 3} {
		log.n.Store(0)
		o := f.observe(f.b, map[string]any{"query": q, "limit": 3})
		if got := int(log.n.Load()); o.Returned != 3 || got > most {
			t.Errorf("query %q: %d reports read to show %d events", q, got, o.Returned)
		}
	}
}

// warnCounter is a log handler that counts the warnings about report files.
type warnCounter struct{ n atomic.Int64 }

func (c *warnCounter) Enabled(context.Context, slog.Level) bool { return true }
func (c *warnCounter) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c *warnCounter) WithGroup(string) slog.Handler            { return c }
func (c *warnCounter) Handle(_ context.Context, r slog.Record) error {
	if strings.Contains(r.Message, "report could not be read") {
		c.n.Add(1)
	}
	return nil
}

// An event too large for the bound keeps its name and loses its content; the
// reply stays within its bound, and every cut is at a character.
func TestStageObservatory_SizeBounds(t *testing.T) {
	f := newSyncFixture(t)
	f.flip()
	text := strings.Repeat("é漢🙂\"\x01", 2000)
	var lines []map[string]any
	for i := range 40 {
		lines = append(lines, map[string]any{"id": fmt.Sprintf("m-big-%d", i), "rev": 100 + i, "kind": "me", "by": "owner", "text": text})
	}
	f.appendLines(lines...)
	s := f.observeText(seat("l"), map[string]any{"limit": 100}, stageObsDefaultBounds)
	o := f.observe(seat("l"), map[string]any{"limit": 100})
	if len(s) > stageObsDefaultBounds.reply+2000 || o.Returned < 2 || o.Next == nil || !o.Truncated {
		t.Errorf("reply of %d characters with %d events", len(s), o.Returned)
	}
	for _, e := range o.Events {
		if msg := e.Event["message"].(map[string]any); !e.Truncated || msg["text"] != clipRunes(text, stageInboxTextCap) {
			t.Errorf("event = %v", e)
		}
	}
	b := stageObsDefaultBounds
	b.event = 1000
	o = f.observeIn(seat("l"), map[string]any{"limit": 1, "query": "漢"}, b)
	if e := o.Events[0]; !e.Truncated || e.Event["message"] != nil || e.Event["room_id"] != syncPyRoom || e.Event["seq"] == nil || e.Event["kind"] != "line" {
		t.Errorf("an event past the bound = %+v", e)
	}
	if o := f.observe(seat("l"), map[string]any{"query": strings.Repeat("é漢🙂\"\x01", 1990), "limit": 1}); o.Total != 40 || len([]rune(o.Events[0].Excerpt)) > stageInboxTextCap+2*stageObsExcerpt {
		t.Errorf("a long query's excerpt: %+v", o)
	}
}

// A record with tens of thousands of entries: one call looks at a bounded
// number of them, says so, and answers in seconds under the race detector.
func TestStageObservatory_LargeRecord(t *testing.T) {
	f := newSyncFixture(t)
	f.flip()
	f.putEntries(f.kroom, 45000, func(i int, e *room.Entry) {
		e.Body = map[string]any{"id": fmt.Sprintf("m-n-%d", i), "rev": 100 + i, "kind": "me", "by": "owner", "text": "filler"}
		if i == 0 {
			e.Body["text"] = "oldest-needle"
		}
	})
	start := time.Now()
	o := f.observe(seat("l"), map[string]any{"query": "oldest-needle"})
	if o.Total != 0 || o.Scanned != stageObsDefaultBounds.events || o.Next == nil || !o.Truncated {
		t.Fatalf("first call = %+v, want it to stop at the bound and say so", o)
	}
	calls := 1
	for ; o.Total == 0 && o.Next != nil; calls++ {
		o = f.observe(seat("l"), map[string]any{"query": "oldest-needle", "before": *o.Next})
	}
	if o.Total != 1 || calls != 3 {
		t.Errorf("call %d = %+v, want the match on the third", calls, o)
	}
	if o := f.observe(seat("l"), map[string]any{}); o.Returned != 10 || o.Scanned != stageObsDefaultBounds.events || o.Next == nil {
		t.Errorf("newest = %+v", o)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("four calls took %s", d)
	}
}

// After a restart on a file with a torn last line, everything before it is
// served; a log that lost an entry is served up to the loss, and said so.
func TestStageObservatory_TornAndDamaged(t *testing.T) {
	f := newCreateFixture(t)
	for i := range 4 {
		if _, err := f.rooms.AppendStageLine(f.entries["aaaa01"], map[string]any{"mid": fmt.Sprintf("m-%d", i), "by": "owner", "text": fmt.Sprintf("line-%d", i)}, f.clock(), eventsAdmin); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(f.root, ".cog", "ledger", RoomsLedgerBucket, "events.jsonl")
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"hashed_payload":{"type":"room.entry","data":{"text":"TORN`); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	f.restart()
	if o := f.observe(seat("l"), map[string]any{}); o.Total != 4 || o.Incomplete != nil {
		t.Errorf("behind a torn line: %+v, want the 4 lines", o)
	}
	if o := f.observe(seat("l"), map[string]any{"query": "torn"}); o.Total != 0 {
		t.Errorf("the torn line matched: %+v", o)
	}

	p := newEventsFixture(t)
	p.flip()
	peer, all := p.app.Log, p.rooms.entriesForTest(p.kroom)
	p.rooms.mu.Lock()
	p.rooms.rooms[p.kroom].entries = slices.DeleteFunc(slices.Clone(all), func(e *room.Entry) bool { return e.Log == peer && e.Seq == 3 })
	p.rooms.mu.Unlock()
	want := []string{}
	events, _ := p.drain("", 200)
	for _, e := range events {
		if !e.Withheld {
			want = append(want, fmt.Sprint(syncPyRoom, "/", e.Log, "/", e.Seq))
		}
	}
	o := p.observe(seat("l"), map[string]any{"limit": 100})
	got := obsNames(o.Events)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) || !slices.Equal(o.Incomplete, []string{syncPyRoom}) {
		t.Errorf("behind a loss: %v, incomplete %v\nwant %v", got, o.Incomplete, want)
	}
}

// It writes nothing: no binding is minted or slid, no entry or event appended.
func TestStageObservatory_WritesNothing(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	var rooms boardLedger
	rooms.wire(t, f.rooms)
	tbl := f.table()
	tblEvents := 0
	tbl.workspaceRoot = t.TempDir()
	tbl.appendEvent = func(string, string, *EventEnvelope) error { tblEvents++; return nil }
	before, rows, entries := asJSONValue(t, f.boundOf(seat("l"))), tbl.Len(), len(f.logIDs())
	f.observe(seat("l"), map[string]any{})
	f.observe(seat("l"), map[string]any{"query": "first", "session_id": syncPyRoom})
	if rooms.len() != 0 || tblEvents != 0 || tbl.Len() != rows || len(f.logIDs()) != entries || !reflect.DeepEqual(before, asJSONValue(t, f.boundOf(seat("l")))) {
		t.Errorf("observatory_read wrote: room events %d, table events %d, rows %d -> %d, entries %d -> %d", rooms.len(), tblEvents, rows, tbl.Len(), entries, len(f.logIDs()))
	}
}

// Reads while lines and cards land and are archived: every page is whole, and
// at the end the pages hold what room_events shows.
func TestStageObservatory_ConcurrentAppend(t *testing.T) {
	f := newWorkFixture(t, nil)
	kroom := f.entries["aaaa01"]
	var writers, readers sync.WaitGroup
	stop := make(chan struct{})
	for w := range 2 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := range 12 {
				if _, err := f.rooms.AppendStageLine(kroom, map[string]any{"mid": fmt.Sprintf("m-%d-%d", w, i), "by": "owner", "text": "landed"}, f.clock(), eventsAdmin); err != nil {
					t.Error(err)
					return
				}
				_, it, err := f.rooms.ApplyOp(kroom, "create", "", map[string]any{"section": "tasks", "text": "SHORT-lived"}, RoomCaller{Actor: "owner"})
				if err != nil {
					t.Error(err)
					return
				}
				if _, _, err := f.rooms.ApplyOp(kroom, "archive", it.ID, map[string]any{"closure": "done"}, RoomCaller{Actor: "owner"}); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for range 3 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, args := range []string{`{"limit":7}`, `{"query":"LANDED","limit":100}`} {
					in, _ := stageObservatoryArgs(json.RawMessage(args))
					var o obsOut
					if err := json.Unmarshal([]byte(f.m.stageObservatoryText(f.a, in, stageObsDefaultBounds)), &o); err != nil {
						t.Error(err)
					}
					names := obsNames(o.Events)
					slices.Sort(names)
					if len(slices.Compact(names)) != o.Returned || (o.Mode == "search" && len(o.Events) > 0 && o.Events[0].Event["kind"] != "line") {
						t.Errorf("%s = %+v", args, o)
					}
				}
			}
		}()
	}
	r := f.started("echo")
	writers.Wait()
	waitRunEnd(t, f.runs, r.ID)
	close(stop)
	readers.Wait()
	all := f.observeAll(f.a, map[string]any{"limit": 9, "session_id": "aaaa01"}, stageObsDefaultBounds)
	lines := 0
	for _, e := range all {
		if m, ok := e.Event["message"].(map[string]any); ok && m["text"] == "landed" {
			lines++
		}
	}
	if o := f.observe(f.a, map[string]any{"query": "short-lived"}); lines != 24 || o.Total != 0 {
		t.Errorf("%d lines, want 24; %d archived cards found", lines, o.Total)
	}
}
