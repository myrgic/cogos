// mcp_stage_board_test.go — native read_board and write_board: stage_sync's
// visibility, a read that writes nothing, the board's items and one item,
// write_board's ops through the kernel's ledger-backed board write, the
// board_rev check (a stale rev writes nothing; of two writers on one rev one
// lands), post_message's refusals, the caps, refusals at the door and the
// scope as for attach_room, and the tools/list entries.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/room"
)

func (f *syncFixture) readBoard(ctx context.Context, args map[string]any) string {
	f.t.Helper()
	raw, _ := json.Marshal(args)
	in, err := stageReadBoardArgs(raw)
	if err != nil {
		f.t.Fatalf("read_board args %s: %v", raw, err)
	}
	return f.m.stageReadBoardText(ctx, in)
}

func (f *syncFixture) writeBoard(ctx context.Context, args map[string]any) string {
	f.t.Helper()
	raw, _ := json.Marshal(args)
	in, err := stageWriteBoardArgs(raw)
	if err != nil {
		f.t.Fatalf("write_board args %s: %v", raw, err)
	}
	return f.m.stageWriteBoardText(ctx, in)
}

func decodeObj(t *testing.T, s string) map[string]any {
	t.Helper()
	var o map[string]any
	if err := json.Unmarshal([]byte(s), &o); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, s)
	}
	return o
}

// okObj decodes s and fails the test if it is a refusal.
func okObj(t *testing.T, what, s string) map[string]any {
	t.Helper()
	o := decodeObj(t, s)
	if _, isErr := o["error"]; isErr {
		t.Fatalf("%s refused: %s", what, s)
	}
	return o
}

func (f *syncFixture) boardRev(ctx context.Context, binding string) string {
	f.t.Helper()
	rev, _ := okObj(f.t, "read_board", f.readBoard(ctx, map[string]any{"binding_id": binding}))["board_rev"].(string)
	if rev == "" {
		f.t.Fatal("read_board gave no board_rev")
	}
	return rev
}

func (f *syncFixture) foldHash() string {
	f.t.Helper()
	h, err := f.rooms.FoldHash(f.kroom)
	if err != nil {
		f.t.Fatal(err)
	}
	return h
}

// boardLedger records every room-board ledger event the store appends.
type boardLedger struct {
	mu     sync.Mutex
	events []*EventEnvelope
}

func (l *boardLedger) wire(t *testing.T, st *RoomBoardStore) {
	st.mu.Lock()
	st.workspaceRoot = t.TempDir()
	st.appendEvent = func(_, _ string, env *EventEnvelope) error {
		l.mu.Lock()
		l.events = append(l.events, env)
		l.mu.Unlock()
		return nil
	}
	st.mu.Unlock()
}

func (l *boardLedger) len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.events)
}

func (l *boardLedger) last() *EventEnvelope {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.events[len(l.events)-1]
}

// read_board answers every binding exactly as stage_sync does: a hidden, an
// archived or an unmapped room, a guest, an unattributed caller and an unknown
// id get stage_sync's refusal byte for byte, before and after the flip; a
// room stage_sync serves, read_board serves.
func TestStageReadBoard_VisibilityMatchesStageSync(t *testing.T) {
	v := newVisFixture(t)
	guest := withStageAttribution(context.Background(), StageAttribution{Guest: "vroku", By: "vroku"})
	callers := map[string]context.Context{
		"claude-web": seat("link-web"), "Dot": dotSeat(), "claude.ai oauth": claudeOAuthSeat(),
		"guest": guest, "unattributed": context.Background(),
	}
	ids := []string{"CW-9999", "KB-0000", "CW-1A2B"}
	for py := range visRooms {
		ids = append(ids, visBinding(py))
	}
	check := func(when string) {
		served := 0
		for name, ctx := range callers {
			for _, id := range ids {
				// Keep each seat under the refusal throttle's threshold.
				v.advance(stageBindingRefusalWindow)
				s := v.sync(ctx, map[string]any{"binding_id": id})
				r := v.readBoard(ctx, map[string]any{"binding_id": id})
				if _, refused := decodeObj(t, s)["error"]; refused {
					if r != s {
						t.Errorf("%s: %s on %s: read_board %s, stage_sync %s", when, name, id, r, s)
					}
					continue
				}
				served++
				if o := okObj(t, "read_board", r); o["board_rev"] == "" || o["items"] == nil {
					t.Errorf("%s: %s on %s: %s", when, name, id, r)
				}
			}
		}
		// claude-web and claude.ai: aaaa01 and cccc03; Dot: aaaa01 and dddd04.
		if served != 6 {
			t.Errorf("%s: %d bindings served, want 6", when, served)
		}
	}
	check("pre-flip")
	v.flip()
	check("post-flip")
	if got := v.readBoard(seat("link-web"), map[string]any{"binding_id": visBinding("eeee05")}); !strings.Contains(got, "room eeee05 is archived") {
		t.Errorf("archived = %s", got)
	}
}

// read_board shows the live items in board order, each by its stage_id when
// it has one, cut at the inbox cap, filtered by section and paged; one item
// by id comes with every field; its board_rev is the room's fold hash.
func TestStageReadBoard_ItemsAndOneItem(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	long := strings.Repeat("x", stageInboxTextCap+10)
	chaz := RoomCaller{Actor: "chaz"}
	mk := func(fields map[string]any) string {
		t.Helper()
		_, it, err := f.rooms.ApplyOp(f.kroom, "create", "", fields, chaz)
		if err != nil {
			t.Fatal(err)
		}
		return it.ID
	}
	mk(map[string]any{"stage_id": "b-aaaaaa", "section": "tasks", "state": "queued", "text": "first task", "stage_author": "cog",
		"brief": "the whole brief", "by": `{"role":"cog"}`})
	q := mk(map[string]any{"section": "questions", "state": "open", "text": "a question?"})
	mk(map[string]any{"section": "tasks", "state": "running", "text": long})
	gone := mk(map[string]any{"section": "tasks", "state": "done", "text": "archived one"})
	if _, _, err := f.rooms.ApplyOp(f.kroom, "archive", gone, map[string]any{"closure": "done"}, chaz); err != nil {
		t.Fatal(err)
	}

	web := seat("l")
	got := f.readBoard(web, map[string]any{"binding_id": syncBinding})
	o := okObj(t, "read_board", got)
	if o["board_rev"] != f.foldHash() {
		t.Errorf("board_rev %v, want the fold hash %s", o["board_rev"], f.foldHash())
	}
	items, _ := o["items"].([]any)
	if len(items) != 3 || o["total"] != 3.0 || o["more"] != false || strings.Contains(got, "archived one") {
		t.Fatalf("items = %s", got)
	}
	first := items[0].(map[string]any)
	if first["id"] != "b-aaaaaa" || first["author"] != "cog" || first["text"] != "first task" || first["section"] != "tasks" {
		t.Errorf("first item = %v", first)
	}
	if _, hasBrief := first["brief"]; hasBrief {
		t.Errorf("a page carries the brief: %v", first)
	}
	if items[1].(map[string]any)["id"] != q {
		t.Errorf("second item = %v, want the question %s", items[1], q)
	}
	third := items[2].(map[string]any)
	if third["truncated"] != true || len([]rune(third["text"].(string))) != stageInboxTextCap {
		t.Errorf("long item not cut at %d: %v", stageInboxTextCap, third["truncated"])
	}
	if c := o["counts"].(map[string]any); c["queued"] != 1.0 || c["running"] != 1.0 || c["done"] != 0.0 {
		t.Errorf("counts = %v", c)
	}

	// Section filter and paging.
	if p := okObj(t, "read_board", f.readBoard(web, map[string]any{"binding_id": syncBinding, "section": "questions"})); p["total"] != 1.0 {
		t.Errorf("questions = %v", p)
	}
	p := okObj(t, "read_board", f.readBoard(web, map[string]any{"binding_id": syncBinding, "limit": 1, "offset": "1"}))
	if p["count"] != 1.0 || p["offset"] != 1.0 || p["more"] != true || p["items"].([]any)[0].(map[string]any)["id"] != q {
		t.Errorf("page 2 = %v", p)
	}
	if p := okObj(t, "read_board", f.readBoard(web, map[string]any{"binding_id": syncBinding, "offset": 99})); p["count"] != 0.0 || p["more"] != false {
		t.Errorf("past the end = %v", p)
	}
	if got := f.readBoard(web, map[string]any{"binding_id": syncBinding, "section": "nope"}); !strings.Contains(got, "section must be one of") {
		t.Errorf("unknown section = %s", got)
	}

	// One item: every field, by its stage_id or its kernel id.
	one := okObj(t, "read_board", f.readBoard(web, map[string]any{"binding_id": syncBinding, "item_id": "b-aaaaaa"}))
	it := one["item"].(map[string]any)
	if it["brief"] != "the whole brief" || it["by"].(map[string]any)["role"] != "cog" || one["board_rev"] != f.foldHash() {
		t.Errorf("item = %v", one)
	}
	full := okObj(t, "read_board", f.readBoard(web, map[string]any{"binding_id": syncBinding, "item_id": items[2].(map[string]any)["id"]}))
	if full["item"].(map[string]any)["text"] != long {
		t.Error("one item's text is cut")
	}
	for _, id := range []string{"b-nope00", gone} {
		if got := f.readBoard(web, map[string]any{"binding_id": syncBinding, "item_id": id}); !strings.Contains(got, "no board item with id") {
			t.Errorf("item %s = %s", id, got)
		}
	}
}

// read_board writes nothing: called part-way through a binding's TTL after
// the flip (when stage_sync would slide it and record its board digest), it
// slides nothing, records no digest, and appends no line, item or ledger
// event, to the room store or the binding table.
func TestStageReadBoard_WritesNothing(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	if _, _, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"text": "card"}, RoomCaller{Actor: "chaz"}); err != nil {
		t.Fatal(err)
	}
	f.flip()
	var rooms boardLedger
	rooms.wire(t, f.rooms)
	tbl := f.table()
	tblEvents := 0
	tbl.workspaceRoot = t.TempDir()
	tbl.appendEvent = func(string, string, *EventEnvelope) error { tblEvents++; return nil }
	before, _ := tbl.Resolve(syncBinding, ConnectorBindingCaller{})
	entries, hash := len(f.rooms.Entries(f.kroom)), f.foldHash()

	f.advance(time.Hour)
	for _, args := range []map[string]any{{}, {"item_id": "x"}, {"section": "tasks"}, {"limit": 1, "offset": 1}} {
		args["binding_id"] = syncBinding
		for _, ctx := range []context.Context{seat("l"), dotSeat()} {
			f.readBoard(ctx, args)
		}
	}
	after, _ := tbl.Resolve(syncBinding, ConnectorBindingCaller{})
	if !after.LastUsedAt.Equal(before.LastUsedAt) || after.BoardHash != before.BoardHash {
		t.Errorf("read_board moved the binding: last use %v -> %v, digest %q -> %q", before.LastUsedAt, after.LastUsedAt, before.BoardHash, after.BoardHash)
	}
	if rooms.len() != 0 || tblEvents != 0 || len(f.rooms.Entries(f.kroom)) != entries || f.foldHash() != hash {
		t.Fatalf("read_board wrote: room events %d, table events %d, entries %d -> %d", rooms.len(), tblEvents, entries, len(f.rooms.Entries(f.kroom)))
	}
	// The counters are wired: stage_sync, a reader that slides, moves them.
	f.sync(seat("l"), map[string]any{"binding_id": syncBinding})
	if tblEvents == 0 {
		t.Error("stage_sync appended no table event: the counting handle is not wired")
	}
}

// write_board's four ops land through the kernel's board write path: each is
// one board.entry ledger event (the event post_message's line gets), signed
// as the room owner, with the connector's attribution recorded as
// information; each answers the board's new board_rev.
func TestStageWriteBoard_OpsGoThroughTheLedger(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	var led boardLedger
	led.wire(t, f.rooms)
	web := seat("l")
	rev := f.boardRev(web, syncBinding)

	write := func(args map[string]any, kind string) map[string]any {
		t.Helper()
		args["binding_id"], args["board_rev"] = syncBinding, rev
		n := led.len()
		o := okObj(t, "write_board", f.writeBoard(web, args))
		if led.len() != n+1 {
			t.Fatalf("%v: %d ledger events, want 1", args, led.len()-n)
		}
		ev := led.last()
		if ev.HashedPayload.Type != RoomEntryEventType || ev.Metadata.Source != "room-board" || ev.HashedPayload.Data["kind"] != kind {
			t.Errorf("%v: ledger event %s %s %v, want %s board.entry from room-board", args, ev.HashedPayload.Type, ev.Metadata.Source, ev.HashedPayload.Data["kind"], kind)
		}
		body := ev.HashedPayload.Data["entry"].(map[string]any)["body"].(map[string]any)
		if by, _ := body["by"].(string); by != `{"role":"claude-web","session":"sess-1"}` {
			t.Errorf("%v: entry by = %q", args, body["by"])
		}
		if o["board_rev"] == rev || o["board_rev"] != f.foldHash() {
			t.Errorf("%v: board_rev %v (was %s), want the new fold hash %s", args, o["board_rev"], rev, f.foldHash())
		}
		rev = o["board_rev"].(string)
		return o
	}
	item := func(id string) map[string]any {
		t.Helper()
		return okObj(t, "read_board", f.readBoard(web, map[string]any{"binding_id": syncBinding, "item_id": id}))["item"].(map[string]any)
	}

	task := write(map[string]any{"op": "add", "text": "  ship it  "}, "item.create")["item_id"].(string)
	if it := item(task); it["text"] != "ship it" || it["state"] != "queued" || it["section"] != "tasks" || it["author"] != "claude-web" ||
		it["by"].(map[string]any)["session"] != "sess-1" {
		t.Errorf("added task = %v", it)
	}
	write(map[string]any{"op": "set", "item_id": task, "state": "running"}, "item.set")
	write(map[string]any{"op": "set", "item_id": task, "text": "ship it today"}, "item.set")
	if it := item(task); it["state"] != "running" || it["text"] != "ship it today" {
		t.Errorf("set task = %v", it)
	}
	write(map[string]any{"op": "done", "item_id": task}, "item.set")
	if item(task)["state"] != "done" {
		t.Error("done task is not done")
	}
	question := write(map[string]any{"op": "add", "section": "questions", "text": "which?"}, "item.create")["item_id"].(string)
	if item(question)["state"] != "open" {
		t.Error("a new question is not open")
	}
	write(map[string]any{"op": "done", "item_id": question}, "item.set")
	if item(question)["state"] != "answered" {
		t.Error("done question is not answered")
	}
	decision := write(map[string]any{"op": "add", "section": "decisions", "text": "we go"}, "item.create")["item_id"].(string)
	if _, has := item(decision)["state"]; has {
		t.Error("a decision got a state")
	}
	write(map[string]any{"op": "remove", "item_id": decision}, "item.archive")
	if got := f.readBoard(web, map[string]any{"binding_id": syncBinding, "item_id": decision}); !strings.Contains(got, "no board item") {
		t.Errorf("removed item still read: %s", got)
	}
	// An item imported with a stage_id is addressed by it.
	if _, _, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"stage_id": "b-bbbbbb", "text": "imported"}, RoomCaller{Actor: "chaz"}); err != nil {
		t.Fatal(err)
	}
	rev = f.boardRev(web, syncBinding)
	if o := write(map[string]any{"op": "set", "item_id": "b-bbbbbb", "state": "blocked"}, "item.set"); o["item_id"] != "b-bbbbbb" || item("b-bbbbbb")["state"] != "blocked" {
		t.Errorf("stage_id write = %v", o)
	}

	// A registered client's origin is recorded on what it adds.
	n := led.len()
	dot := kbIDRe.FindStringSubmatch(f.attach(dotSeat(), map[string]any{"room": syncPyRoom}))
	if dot == nil {
		t.Fatal("Dot could not attach")
	}
	o := okObj(t, "write_board", f.writeBoard(dotSeat(), map[string]any{"binding_id": dot[1], "op": "add", "text": "from Dot", "board_rev": f.foldHash()}))
	if it := item(o["item_id"].(string)); it["author"] != "connector" || it["origin"].(map[string]any)["client_id"] != "https://chatgpt.com/cog-dot" {
		t.Errorf("Dot's item = %v", it)
	}
	if led.len() != n+1 {
		t.Errorf("Dot's add appended %d room events", led.len()-n)
	}

	// post_message's line takes the same append path: one board.entry event.
	n = led.len()
	if got := f.m.stagePostMessageText(web, stagePostIn{BindingID: syncBinding, Text: "a note", Turn: "none"}); strings.Contains(got, "error") {
		t.Fatalf("post = %s", got)
	}
	if led.len() != n+1 || led.last().HashedPayload.Type != RoomEntryEventType || led.last().HashedPayload.Data["kind"] != "line" {
		t.Errorf("post_message's ledger event differs: %d events, last %v", led.len()-n, led.last().HashedPayload.Data["kind"])
	}
}

// A board_rev that is not the board's is refused with the current board_rev
// and nothing written, before and at the write. A line does not move the
// board_rev.
func TestStageWriteBoard_StaleRevRefusedNothingWritten(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	var led boardLedger
	led.wire(t, f.rooms)
	web := seat("l")
	rev0 := f.boardRev(web, syncBinding)
	add := func(rev, text string) map[string]any {
		return decodeObj(t, f.writeBoard(web, map[string]any{"binding_id": syncBinding, "op": "add", "text": text, "board_rev": rev}))
	}
	rev1, _ := add(rev0, "one")["board_rev"].(string)
	if rev1 == "" || rev1 == rev0 {
		t.Fatalf("first write: rev %q", rev1)
	}
	n, entries := led.len(), len(f.rooms.Entries(f.kroom))
	for _, stale := range []string{rev0, "deadbeef", rev1 + " x"} {
		o := add(stale, "two")
		if o["retryable"] != true || o["board_rev"] != rev1 || !strings.Contains(o["error"].(string), "nothing was written") {
			t.Errorf("stale %q = %v", stale, o)
		}
	}
	if led.len() != n || len(f.rooms.Entries(f.kroom)) != entries || f.foldHash() != rev1 {
		t.Fatalf("a stale write wrote: events %d, entries %d -> %d", led.len()-n, entries, len(f.rooms.Entries(f.kroom)))
	}
	// The check under the lock refuses too, with nothing written.
	_, _, cur, err := f.rooms.ApplyBoardOp(f.kroom, rev0, "", func(*room.Item) (string, map[string]any, error) {
		t.Error("build ran on a stale rev")
		return "create", map[string]any{"text": "x"}, nil
	}, RoomCaller{Admin: true})
	if err == nil || cur != rev1 {
		t.Errorf("ApplyBoardOp on a stale rev: %v, cur %q", err, cur)
	}
	// A line is not a board change.
	f.m.stagePostMessageText(web, stagePostIn{BindingID: syncBinding, Text: "chat", Turn: "none"})
	if f.foldHash() != rev1 {
		t.Error("a post moved the board_rev")
	}
}

// Of several writers holding one board_rev, exactly one lands: the check and
// the write are one hold of the store's lock.
func TestStageWriteBoard_ConcurrentWritersOneLands(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	web := seat("l")
	rev1 := f.boardRev(web, syncBinding)
	const writers = 8
	var wg sync.WaitGroup
	results := make([]map[string]any, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			raw, _ := json.Marshal(map[string]any{"binding_id": syncBinding, "op": "add", "text": fmt.Sprint("racer ", i), "board_rev": rev1})
			in, _ := stageWriteBoardArgs(raw)
			_ = json.Unmarshal([]byte(f.m.stageWriteBoardText(web, in)), &results[i])
		}(i)
	}
	wg.Wait()
	landed := 0
	for _, r := range results {
		if _, refused := r["error"]; !refused {
			landed++
		} else if r["board_rev"] == rev1 || r["retryable"] != true {
			t.Errorf("a losing writer = %v", r)
		}
	}
	racers := strings.Count(f.readBoard(web, map[string]any{"binding_id": syncBinding}), "racer ")
	if landed != 1 || racers != 1 {
		t.Errorf("%d writers landed, %d racer items on the board; want exactly one", landed, racers)
	}

	// The store's own check, with no tool pre-check in front of it: writers
	// released together on one revision.
	rev2 := f.foldHash()
	start := make(chan struct{})
	var mu sync.Mutex
	won := 0
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, _, _, err := f.rooms.ApplyBoardOp(f.kroom, rev2, "", func(*room.Item) (string, map[string]any, error) {
				return "create", map[string]any{"text": fmt.Sprint("store racer ", i)}, nil
			}, RoomCaller{Admin: true})
			if err == nil {
				mu.Lock()
				won++
				mu.Unlock()
			} else if !errors.Is(err, ErrRoomBoardRevStale) {
				t.Errorf("store racer %d: %v", i, err)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if won != 1 {
		t.Errorf("%d store writers landed on one revision, want 1", won)
	}
}

// write_board is refused exactly as post_message is: no binding, a hidden,
// archived or unmapped room, a guest, an unattributed caller; before the
// flip, the import-in-progress text. None of them writes.
func TestStageWriteBoard_RefusedLikePostMessage(t *testing.T) {
	v := newVisFixture(t)
	guest := withStageAttribution(context.Background(), StageAttribution{Guest: "vroku", By: "vroku"})
	entries := func() int {
		n := 0
		for _, k := range v.ids {
			n += len(v.rooms.Entries(k))
		}
		return n
	}
	start := entries()
	compare := func(when string, ctx context.Context, id string) {
		t.Helper()
		v.advance(stageBindingRefusalWindow)
		post := v.m.stagePostMessageText(ctx, stagePostIn{BindingID: id, Text: "x", Turn: "none"})
		v.advance(stageBindingRefusalWindow)
		wb := v.writeBoard(ctx, map[string]any{"binding_id": id, "op": "add", "text": "x", "board_rev": "any"})
		if wb != post {
			t.Errorf("%s %s: write_board %s, post_message %s", when, id, wb, post)
		}
	}
	web := seat("link-web")
	// Before the flip every visible room answers the fence.
	for _, py := range []string{"aaaa01", "cccc03"} {
		compare("pre-flip", web, visBinding(py))
		if got := v.writeBoard(web, map[string]any{"binding_id": visBinding(py), "op": "add", "text": "x", "board_rev": "any"}); got != stageErr(stageImportInProcess, true) {
			t.Errorf("pre-flip %s = %s", py, got)
		}
	}
	v.flip()
	for _, id := range []string{"CW-9999", "KB-0000", "", visBinding("bbbb02"), visBinding("dddd04"), visBinding("eeee05"), visBinding("ffff06")} {
		compare("claude-web", web, id)
	}
	compare("Dot", dotSeat(), visBinding("cccc03"))
	compare("guest", guest, visBinding("aaaa01"))
	compare("unattributed", context.Background(), visBinding("aaaa01"))
	if got := v.writeBoard(web, map[string]any{"binding_id": visBinding("eeee05"), "op": "add", "text": "x", "board_rev": "any"}); !strings.Contains(got, "is archived") {
		t.Errorf("archived = %s", got)
	}
	if got := entries(); got != start {
		t.Errorf("refused writes stored %d entries", got-start)
	}
}

// Arguments: one field per set, sections and states checked, b-ctx left
// alone, text capped at 2000 characters, and a rate cap of its own.
func TestStageWriteBoard_ArgumentsAndCaps(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	web := seat("l")
	chaz := RoomCaller{Actor: "chaz"}
	if _, _, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"stage_id": stageCtxItemID, "text": "context"}, chaz); err != nil {
		t.Fatal(err)
	}
	_, pin, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"section": "pinned", "text": "a link"}, chaz)
	if err != nil {
		t.Fatal(err)
	}
	_, task, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"section": "tasks", "text": "a task"}, chaz)
	if err != nil {
		t.Fatal(err)
	}
	call := func(args map[string]any) string {
		args["binding_id"] = syncBinding
		if _, ok := args["board_rev"]; !ok {
			args["board_rev"] = f.foldHash()
		}
		return f.writeBoard(web, args)
	}
	hash := f.foldHash()
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"op": "nope"}, `op must be \"add\", \"set\", \"done\" or \"remove\"`},
		{map[string]any{"op": "add", "text": "x", "board_rev": " "}, "board_rev required"},
		{map[string]any{"op": "add", "text": "  "}, "text required"},
		{map[string]any{"op": "add", "text": "x", "item_id": task.ID}, "takes no item_id"},
		{map[string]any{"op": "add", "text": "x", "section": "nope"}, "section must be one of"},
		{map[string]any{"op": "add", "text": "x", "state": "answered"}, "is not a task state"},
		{map[string]any{"op": "add", "text": "x", "section": "pinned", "state": "open"}, "a pinned item takes no state"},
		{map[string]any{"op": "add", "text": strings.Repeat("é", stageBoardTextMax+1)}, "text too long"},
		{map[string]any{"op": "set", "item_id": task.ID}, "pass text or state, not both"},
		{map[string]any{"op": "set", "item_id": task.ID, "text": "a", "state": "done"}, "pass text or state, not both"},
		{map[string]any{"op": "set", "item_id": task.ID, "state": "open"}, "is not a task state"},
		{map[string]any{"op": "set", "item_id": task.ID, "section": "questions", "text": "a"}, "an item's section is not changed here"},
		{map[string]any{"op": "set", "text": "a"}, "item_id required"},
		{map[string]any{"op": "set", "item_id": "b-nope00", "text": "a"}, "no board item with id 'b-nope00'"},
		{map[string]any{"op": "set", "item_id": stageCtxItemID, "text": "a"}, "b-ctx is the stage's own context item"},
		{map[string]any{"op": "done", "item_id": pin.ID}, "a pinned item has no done state"},
		{map[string]any{"op": "done", "item_id": task.ID, "state": "done"}, "done takes only item_id"},
		{map[string]any{"op": "remove", "item_id": stageCtxItemID}, "b-ctx is the stage's own context item"},
	} {
		if got := call(tc.args); !strings.Contains(got, tc.want) || !strings.Contains(got, `"error"`) {
			t.Errorf("%v = %s, want %q", tc.args, got, tc.want)
		}
	}
	if f.foldHash() != hash {
		t.Fatal("a refused write changed the board")
	}
	if _, err := stageWriteBoardArgs(json.RawMessage(`{"binding_id": "x", "op": "add"}`)); err == nil {
		t.Error("board_rev is not required")
	}
	if _, err := stageWriteBoardArgs(json.RawMessage(`{"binding_id": "x", "op": "add", "board_rev": 5}`)); err == nil {
		t.Error("a numeric board_rev accepted")
	}
	// Exactly the cap is accepted.
	okObj(t, "write_board", call(map[string]any{"op": "add", "text": strings.Repeat("é", stageBoardTextMax)}))

	// The rate cap: 20 board writes per client per minute (one is spent above),
	// counted apart from posts.
	for i := 1; i < stagePostRateMax; i++ {
		okObj(t, "write_board", call(map[string]any{"op": "set", "item_id": task.ID, "text": fmt.Sprint("v", i)}))
	}
	hash = f.foldHash()
	if got := call(map[string]any{"op": "set", "item_id": task.ID, "text": "over"}); !strings.Contains(got, "rate limit") || !strings.Contains(got, `"retryable": true`) {
		t.Errorf("past the cap = %s", got)
	}
	if f.foldHash() != hash {
		t.Error("a rate-limited write changed the board")
	}
	if got := f.m.stagePostMessageText(web, stagePostIn{BindingID: syncBinding, Text: "still posting", Turn: "none"}); strings.Contains(got, "rate limit") {
		t.Errorf("board writes spent post_message's budget: %s", got)
	}
	f.advance(stagePostRateWindow)
	okObj(t, "write_board", call(map[string]any{"op": "set", "item_id": task.ID, "text": "after the window"}))
}

// Outside the stage set both tools are refused exactly as attach_room is.
func TestStageBoardTools_WrongScopeRefusedLikeOtherTools(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	for _, set := range []string{"bogus", "operator"} {
		sess := connectAs(t, srv.URL, strp(set))
		_, errAttach := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "attach_room", Arguments: map[string]any{}})
		for _, tool := range []string{"read_board", "write_board"} {
			_, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: map[string]any{"binding_id": "x"}})
			if err == nil || errAttach == nil {
				t.Fatalf("set %q: %s err %v, attach_room err %v; want both refused", set, tool, err, errAttach)
			}
			if !strings.Contains(err.Error(), "unknown tool") ||
				strings.ReplaceAll(err.Error(), tool, "TOOL") != strings.ReplaceAll(errAttach.Error(), "attach_room", "TOOL") {
				t.Errorf("set %q: %s refused as %q, attach_room as %q", set, tool, err, errAttach)
			}
		}
	}
}

// On the OAuth door, no token, a dead token and a token without the
// mcp:connector scope are refused before either tool runs, byte for byte as
// attach_room; a good token reaches both.
func TestStageBoardTools_DoorRefusesLikeOtherTools(t *testing.T) {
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
		return `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"` + tool + `","arguments":{"binding_id":"KB-0000","op":"add","board_rev":"x","text":"t"}}}`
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
		ac, ab, ah := e.do("POST", "/mcp", hdr, call("attach_room"))
		for _, tool := range []string{"read_board", "write_board"} {
			c, b, h := e.do("POST", "/mcp", hdr, call(tool))
			if c != tc.code || c != ac || b != ab || h.Get("WWW-Authenticate") != ah.Get("WWW-Authenticate") {
				t.Errorf("%s: %s %d %q %q; attach_room %d %q %q; want both %d", tc.name, tool,
					c, b, h.Get("WWW-Authenticate"), ac, ab, ah.Get("WWW-Authenticate"), tc.code)
			}
		}
	}
	sess, tools := e.connect(good.AccessToken)
	for _, tool := range []string{"read_board", "write_board"} {
		if !hasTool(tools, tool) {
			t.Fatalf("%s is not on the OAuth door's catalog", tool)
		}
		res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: tool,
			Arguments: map[string]any{"binding_id": "KB-0000", "op": "add", "board_rev": "x", "text": "t"}})
		if err != nil || res.IsError || len(res.Content) != 1 {
			t.Fatalf("%s through the door: %v %+v", tool, err, res)
		}
		if txt := res.Content[0].(*mcp.TextContent).Text; txt != stageErr(StageUnknownBinding("KB-0000"), false) {
			t.Errorf("%s with no map = %s", tool, txt)
		}
	}
}

// tools/list shows both tools on the stage set with their schemas: read_board
// read-only, write_board not, with board_rev required.
func TestStageBoardTools_ToolsList(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	tools := map[string]*mcp.Tool{}
	for _, tl := range listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))) {
		tools[tl.Name] = tl
	}
	for _, tc := range []struct {
		name, title string
		readOnly    bool
		destructive bool
		input       string
	}{
		{"read_board", "Read the room board", true, false,
			`{"properties":{"binding_id":{"title":"Binding Id","type":"string"},"item_id":{"default":"","title":"Item Id","type":"string"},"limit":{"default":50,"title":"Limit","type":"integer"},"offset":{"default":0,"title":"Offset","type":"integer"},"section":{"default":"","title":"Section","type":"string"}},"required":["binding_id"],"title":"read_boardArguments","type":"object"}`},
		{"write_board", "Write the room board", false, true,
			`{"properties":{"binding_id":{"title":"Binding Id","type":"string"},"board_rev":{"title":"Board Rev","type":"string"},"item_id":{"default":"","title":"Item Id","type":"string"},"op":{"title":"Op","type":"string"},"section":{"default":"","title":"Section","type":"string"},"state":{"default":"","title":"State","type":"string"},"text":{"default":"","title":"Text","type":"string"}},"required":["binding_id","op","board_rev"],"title":"write_boardArguments","type":"object"}`},
	} {
		tool := tools[tc.name]
		if tool == nil {
			t.Fatalf("%s is not listed for the stage set", tc.name)
		}
		a := tool.Annotations
		if a == nil || a.ReadOnlyHint != tc.readOnly || a.DestructiveHint == nil || *a.DestructiveHint != tc.destructive || a.Title != tc.title || tool.Title != tc.title {
			t.Errorf("%s annotations = %+v", tc.name, a)
		}
		got := asJSONValue(t, tool).(map[string]any)
		b, _ := json.Marshal(got["inputSchema"])
		if string(b) != tc.input {
			t.Errorf("%s inputSchema = %s\nwant %s", tc.name, b, tc.input)
		}
		b, _ = json.Marshal(got["outputSchema"])
		if want := `{"properties":{"result":{"title":"Result","type":"string"}},"required":["result"],"title":"` + tc.name + `Output","type":"object"}`; string(b) != want {
			t.Errorf("%s outputSchema = %s", tc.name, b)
		}
		if !strings.Contains(tool.Description, "board_rev") {
			t.Errorf("%s description = %q", tc.name, tool.Description)
		}
	}
}

// boardSlots is how many board-write rate slots the fixture's board limiter
// holds.
func (f *syncFixture) boardSlots() int {
	f.t.Helper()
	l := f.m.stageWiring().Load().boards
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, ts := range l.ts {
		n += len(ts)
	}
	return n
}

// The stage's context item cannot be changed by its kernel id either: the
// refusal is on the item as resolved (in the dry run and under the lock), so
// it spends no rate slot and writes nothing.
func TestStageWriteBoard_CtxItemByKernelIDRefused(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	web := seat("l")
	_, ctxItem, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"stage_id": stageCtxItemID, "text": "context"}, RoomCaller{Actor: "chaz"})
	if err != nil {
		t.Fatal(err)
	}
	if ctxItem.ID == stageCtxItemID {
		t.Fatalf("kernel id %q is the literal b-ctx; the test needs a distinct one", ctxItem.ID)
	}
	hash, slots := f.foldHash(), f.boardSlots()
	for _, args := range []map[string]any{
		{"op": "set", "item_id": ctxItem.ID, "text": "rewritten"},
		{"op": "set", "item_id": ctxItem.ID, "state": "done"},
		{"op": "done", "item_id": ctxItem.ID},
		{"op": "remove", "item_id": ctxItem.ID},
	} {
		args["binding_id"] = syncBinding
		args["board_rev"] = hash
		if got := f.writeBoard(web, args); got != stageErr(stageBoardCtxRefusal, false) {
			t.Errorf("%v = %s, want the b-ctx refusal", args, got)
		}
	}
	if f.foldHash() != hash {
		t.Error("a write by the ctx item's kernel id changed the board")
	}
	if got := f.boardSlots(); got != slots {
		t.Errorf("refused ctx writes spent %d rate slots", got-slots)
	}
	if it := okObj(t, "read_board", f.readBoard(web, map[string]any{"binding_id": syncBinding, "item_id": ctxItem.ID}))["item"].(map[string]any); it["text"] != "context" {
		t.Errorf("ctx item = %v", it)
	}
}

// A writer that passes the dry run but loses the race under the lock is
// refused stale and its rate slot is given back; a write that lands keeps
// its slot.
func TestStageWriteBoard_LostRaceRefundsRateSlot(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	web := seat("l")
	rev := f.boardRev(web, syncBinding)
	w := f.m.stageWiring().Load()
	fired := 0
	w.beforeBoardApply = func() {
		fired++
		if _, _, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"text": "interloper"}, RoomCaller{Actor: "chaz"}); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { w.beforeBoardApply = nil })
	slots := f.boardSlots()
	o := decodeObj(t, f.writeBoard(web, map[string]any{"binding_id": syncBinding, "op": "add", "text": "loser", "board_rev": rev}))
	if fired != 1 {
		t.Fatalf("the race hook ran %d times; the dry run refused before the locked write: %v", fired, o)
	}
	if o["retryable"] != true || o["board_rev"] != f.foldHash() || o["board_rev"] == rev {
		t.Fatalf("lost race = %v, want stale with the current board_rev", o)
	}
	if got := f.boardSlots(); got != slots {
		t.Errorf("a write refused under the lock spent %d rate slots", got-slots)
	}
	w.beforeBoardApply = nil
	okObj(t, "write_board", f.writeBoard(web, map[string]any{"binding_id": syncBinding, "op": "add", "text": "winner", "board_rev": f.foldHash()}))
	if got := f.boardSlots(); got != slots+1 {
		t.Errorf("a landed write spent %d rate slots, want 1", got-slots)
	}
}

// Board text gets post_message's approval-text refusal, on add and set, before
// any write and any rate slot.
func TestStageWriteBoard_ApprovalShapedTextRefused(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	web := seat("l")
	_, task, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"section": "tasks", "text": "a task"}, RoomCaller{Actor: "chaz"})
	if err != nil {
		t.Fatal(err)
	}
	hash, slots := f.foldHash(), f.boardSlots()
	want := stageErr(stageApprovalTextRefusal, false)
	for _, args := range []map[string]any{
		{"op": "add", "text": "approve ap-1a2b3c"},
		{"op": "add", "text": "  DENY ap-abcdef  ", "section": "questions"},
		{"op": "set", "item_id": task.ID, "text": "Approve ap-000000"},
	} {
		args["binding_id"] = syncBinding
		args["board_rev"] = hash
		if got := f.writeBoard(web, args); got != want {
			t.Errorf("%v = %s, want the approval-text refusal", args, got)
		}
		if got := f.m.stagePostMessageText(web, stagePostIn{BindingID: syncBinding, Text: args["text"].(string), Turn: "none"}); got != want {
			t.Errorf("post_message %q = %s; the two refusals differ", args["text"], got)
		}
	}
	if f.foldHash() != hash || f.boardSlots() != slots {
		t.Error("an approval-shaped write changed the board or spent a slot")
	}
	// Not approval-shaped: more than one line, or more than the line.
	for _, text := range []string{"approve ap-1a2b3c\nand ship it", "please approve ap-1a2b3c"} {
		okObj(t, "write_board", f.writeBoard(web, map[string]any{"binding_id": syncBinding, "op": "add", "text": text, "board_rev": f.foldHash()}))
	}
}

// item_id is capped before it is echoed, on both tools.
func TestStageBoardTools_ItemIDCapped(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	web := seat("l")
	long := strings.Repeat("b", stageBoardItemIDMax+1)
	want := stageErr(fmt.Sprintf("item_id too long (max %d characters)", stageBoardItemIDMax), false)
	if got := f.readBoard(web, map[string]any{"binding_id": syncBinding, "item_id": long}); got != want {
		t.Errorf("read_board long id = %s", got)
	}
	if got := f.writeBoard(web, map[string]any{"binding_id": syncBinding, "op": "remove", "item_id": long, "board_rev": f.foldHash()}); got != want {
		t.Errorf("write_board long id = %s", got)
	}
	atCap := strings.Repeat("b", stageBoardItemIDMax)
	if got := f.readBoard(web, map[string]any{"binding_id": syncBinding, "item_id": atCap}); !strings.Contains(got, "no board item with id") {
		t.Errorf("read_board id at the cap = %s", got)
	}
}

// read_board and write_board resolve an item_id alike: a live item's kernel
// id before another item's stage_id, and a stage_id two items carry is
// refused by both.
func TestStageBoardTools_ItemLookupConsistent(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	web := seat("l")
	chaz := RoomCaller{Actor: "chaz"}
	mk := func(fields map[string]any) *room.Item {
		t.Helper()
		_, it, err := f.rooms.ApplyOp(f.kroom, "create", "", fields, chaz)
		if err != nil {
			t.Fatal(err)
		}
		return it
	}
	mk(map[string]any{"stage_id": "b-dup001", "text": "first"})
	mk(map[string]any{"stage_id": "b-dup001", "text": "second"})
	plain := mk(map[string]any{"text": "by kernel id"})
	mk(map[string]any{"stage_id": plain.ID, "text": "stage_id shadow"})

	wantAmb := stageErr("board item id 'b-dup001' names more than one item", false)
	if got := f.readBoard(web, map[string]any{"binding_id": syncBinding, "item_id": "b-dup001"}); got != wantAmb {
		t.Errorf("read_board duplicate stage_id = %s", got)
	}
	if got := f.writeBoard(web, map[string]any{"binding_id": syncBinding, "op": "set", "item_id": "b-dup001", "text": "x", "board_rev": f.foldHash()}); got != wantAmb {
		t.Errorf("write_board duplicate stage_id = %s", got)
	}
	it := okObj(t, "read_board", f.readBoard(web, map[string]any{"binding_id": syncBinding, "item_id": plain.ID}))["item"].(map[string]any)
	if it["text"] != "by kernel id" {
		t.Errorf("read_board %s = %v, want the item with that kernel id", plain.ID, it)
	}
	okObj(t, "write_board", f.writeBoard(web, map[string]any{"binding_id": syncBinding, "op": "set", "item_id": plain.ID, "text": "rewritten", "board_rev": f.foldHash()}))
	if got := f.rooms.boardItemText(t, f.kroom, plain.ID); got != "rewritten" {
		t.Errorf("write_board set the wrong item: %s text %q", plain.ID, got)
	}
}

// boardItemText is a folded item's text (test helper).
func (st *RoomBoardStore) boardItemText(t *testing.T, roomID, id string) string {
	t.Helper()
	b, _, ok := st.BoardWithRev(roomID)
	if !ok || b.Items[id] == nil {
		t.Fatalf("no item %s", id)
	}
	s, _ := b.Items[id].Fields["text"].Values[0].Value.(string)
	return s
}

// clientSeat is a registered (non-legacy, non-guest) client whose rate bucket
// is id.
func clientSeat(id string) context.Context {
	return withStageAttribution(context.Background(), StageAttribution{By: "connector", Source: "connector", ClientID: id})
}

// fillBoardCap spends every board-write slot ctx's client has this window.
func (f *syncFixture) fillBoardCap(ctx context.Context, itemID string) {
	f.t.Helper()
	for i := 0; i < stagePostRateMax; i++ {
		okObj(f.t, "write_board", f.writeBoard(ctx, map[string]any{"binding_id": syncBinding, "op": "set", "item_id": itemID,
			"text": fmt.Sprint("fill ", i), "board_rev": f.foldHash()}))
	}
	if got := f.writeBoard(ctx, map[string]any{"binding_id": syncBinding, "op": "set", "item_id": itemID, "text": "over", "board_rev": f.foldHash()}); !strings.Contains(got, "rate limit") {
		f.t.Fatalf("the board cap is not reached: %s", got)
	}
}

// The dry run answers before the rate cap: a client already at its board cap
// that sends a stale board_rev gets the stale refusal with the current
// board_rev, an unknown item_id or the ctx item (by its kernel id) gets its
// own refusal, and done on a task already done gets "already done", never
// the rate-limit text.
func TestStageWriteBoard_DryRunAnswersBeforeRateCap(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	web := seat("l")
	chaz := RoomCaller{Actor: "chaz"}
	_, ctxItem, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"stage_id": stageCtxItemID, "text": "context"}, chaz)
	if err != nil {
		t.Fatal(err)
	}
	_, task, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"section": "tasks", "text": "a task"}, chaz)
	if err != nil {
		t.Fatal(err)
	}
	_, doneTask, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"section": "tasks", "text": "a done task", "state": "done"}, chaz)
	if err != nil {
		t.Fatal(err)
	}
	stale := f.foldHash()
	f.fillBoardCap(web, task.ID)
	cur := f.foldHash()
	if cur == stale {
		t.Fatal("filling the cap did not move the board_rev")
	}

	o := decodeObj(t, f.writeBoard(web, map[string]any{"binding_id": syncBinding, "op": "add", "text": "late", "board_rev": stale}))
	if msg, _ := o["error"].(string); strings.Contains(msg, "rate limit") || !strings.Contains(msg, "nothing was written") || o["board_rev"] != cur || o["retryable"] != true {
		t.Errorf("stale board_rev at the cap = %v, want the stale refusal with board_rev %s", o, cur)
	}
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"op": "set", "item_id": "b-nope00", "text": "a"}, stageErr("no board item with id 'b-nope00'", false)},
		{map[string]any{"op": "done", "item_id": "b-nope00"}, stageErr("no board item with id 'b-nope00'", false)},
		{map[string]any{"op": "set", "item_id": ctxItem.ID, "text": "rewritten"}, stageErr(stageBoardCtxRefusal, false)},
		{map[string]any{"op": "remove", "item_id": ctxItem.ID}, stageErr(stageBoardCtxRefusal, false)},
		{map[string]any{"op": "done", "item_id": doneTask.ID},
			pyJSON(pyObj{{"item_id", doneTask.ID}, {"board_rev", cur}, {"summary", "already done on the board; nothing was written"}, {"written", false}})},
	} {
		tc.args["binding_id"] = syncBinding
		tc.args["board_rev"] = cur
		if got := f.writeBoard(web, tc.args); got != tc.want {
			t.Errorf("%v at the cap = %s, want %s", tc.args, got, tc.want)
		}
	}
	if f.foldHash() != cur {
		t.Error("a refused write at the cap changed the board")
	}
}

// Board writes and posts keep separate buckets with no shared key space: a
// client whose id is "board:x" neither draws on nor fills client x's board
// bucket (the old "board:"+key scheme put x's board writes and "board:x"'s
// posts in one bucket), and post_message is counted as before.
func TestStageWriteBoard_RateKeyNamespace(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	x, bx := clientSeat("x"), clientSeat("board:x")
	_, task, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"section": "tasks", "text": "a task"}, RoomCaller{Actor: "chaz"})
	if err != nil {
		t.Fatal(err)
	}
	post := func(ctx context.Context, text string) string {
		return f.m.stagePostMessageText(ctx, stagePostIn{BindingID: syncBinding, Text: text, Turn: "none"})
	}

	// x at its board cap: x still posts, and "board:x" still posts and still
	// writes the board.
	f.fillBoardCap(x, task.ID)
	if got := post(x, "x after its board writes"); strings.Contains(got, "rate limit") || strings.Contains(got, `"error"`) {
		t.Errorf("x's board writes spent x's own post budget: %s", got)
	}
	if got := post(bx, "after x's board writes"); strings.Contains(got, "rate limit") || strings.Contains(got, `"error"`) {
		t.Errorf("x's board writes spent \"board:x\"'s post budget: %s", got)
	}
	okObj(t, "write_board", f.writeBoard(bx, map[string]any{"binding_id": syncBinding, "op": "set", "item_id": task.ID, "text": "from board:x", "board_rev": f.foldHash()}))

	// A fresh window, "board:x" at its post cap: x still writes the board.
	f.advance(stagePostRateWindow)
	for i := 0; i < stagePostRateMax; i++ {
		if got := post(bx, fmt.Sprint("post ", i)); strings.Contains(got, `"error"`) {
			t.Fatalf("post %d refused: %s", i, got)
		}
	}
	if got := post(bx, "over"); !strings.Contains(got, "rate limit") {
		t.Fatalf("post_message's cap is not reached: %s", got)
	}
	okObj(t, "write_board", f.writeBoard(x, map[string]any{"binding_id": syncBinding, "op": "set", "item_id": task.ID, "text": "from x", "board_rev": f.foldHash()}))

	// post_message's own bucket is the bare key, as before.
	l := f.m.stageWiring().Load().posts
	l.mu.Lock()
	n := len(l.ts["board:x"])
	l.mu.Unlock()
	if n != stagePostRateMax {
		t.Errorf("post_message's bucket \"board:x\" holds %d slots, want %d", n, stagePostRateMax)
	}
}

// done on an item already done (a task done, a question answered) writes no
// entry, spends no rate slot and leaves board_rev where it is.
func TestStageWriteBoard_DoneOnDoneWritesNothing(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	var led boardLedger
	led.wire(t, f.rooms)
	web := seat("l")
	chaz := RoomCaller{Actor: "chaz"}
	_, task, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"section": "tasks", "text": "a task", "state": "queued"}, chaz)
	if err != nil {
		t.Fatal(err)
	}
	_, q, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"section": "questions", "text": "a question", "state": "open"}, chaz)
	if err != nil {
		t.Fatal(err)
	}
	done := func(id string) map[string]any {
		return decodeObj(t, f.writeBoard(web, map[string]any{"binding_id": syncBinding, "op": "done", "item_id": id, "board_rev": f.foldHash()}))
	}
	for _, tc := range []struct{ id, state string }{{task.ID, "done"}, {q.ID, "answered"}} {
		first := done(tc.id)
		if _, isErr := first["error"]; isErr || first["summary"] != "marked done on the board" || first["written"] != true {
			t.Fatalf("first done on %s = %v", tc.id, first)
		}
		rev, events, entries, slots := f.foldHash(), led.len(), len(f.rooms.Entries(f.kroom)), f.boardSlots()
		again := done(tc.id)
		if _, isErr := again["error"]; isErr || again["board_rev"] != rev || again["item_id"] != tc.id ||
			again["summary"] != "already "+tc.state+" on the board; nothing was written" || again["written"] != false {
			t.Errorf("done again on %s = %v", tc.id, again)
		}
		if f.foldHash() != rev || led.len() != events || len(f.rooms.Entries(f.kroom)) != entries {
			t.Errorf("done again on %s wrote: rev moved %v, events %d, entries %d", tc.id, f.foldHash() != rev, led.len()-events, len(f.rooms.Entries(f.kroom))-entries)
		}
		if got := f.boardSlots(); got != slots {
			t.Errorf("done again on %s spent %d rate slots", tc.id, got-slots)
		}
	}
	// A stale board_rev is still refused stale, not answered as already done.
	o := decodeObj(t, f.writeBoard(web, map[string]any{"binding_id": syncBinding, "op": "done", "item_id": task.ID, "board_rev": "deadbeef"}))
	if o["retryable"] != true || o["board_rev"] != f.foldHash() {
		t.Errorf("done on done with a stale rev = %v", o)
	}
}

// entriesForTest is a room's stored entries, in append order.
func (st *RoomBoardStore) entriesForTest(roomID string) []*room.Entry {
	st.mu.Lock()
	defer st.mu.Unlock()
	if rec := st.rooms[roomID]; rec != nil {
		return append([]*room.Entry(nil), rec.entries...)
	}
	return nil
}

// newPeerSyncFixture is the sync fixture on a two-node room: node-a is this
// node (the kernel's own log) and node-b a peer whose fixture key signs
// entries delivered with its certificate. It returns the fixture, the peer's
// key and an appender on the peer's log that has observed the room so far.
func newPeerSyncFixture(t *testing.T) (*syncFixture, *NodeDeviceKey, *room.Appender) {
	t.Helper()
	var peerDir string
	f := newSyncFixtureRoom(t, func(st *RoomBoardStore, rf *roomStoreFixture) string {
		peerDir = filepath.Join(filepath.Dir(rf.certDir), "node-b")
		kroom := rf.declare("CogDot")
		if _, err := st.Append(kroom, rf.genesisJSON(kroom), nil, RoomCaller{Actor: "chaz"}); err != nil {
			t.Fatal(err)
		}
		return kroom
	})
	peer, err := LoadNodeDeviceKey(peerDir)
	if err != nil {
		t.Fatalf("load node-b key: %v", err)
	}
	pa := room.NewAppender(f.kroom, peer.DeviceID(), peer.priv)
	for _, e := range f.rooms.entriesForTest(f.kroom) {
		_ = pa.Observe(e)
	}
	return f, peer, pa
}

// peerHLC stamps a node-b entry after every kernel entry so far.
func peerHLC(n int) string {
	return time.Now().UTC().Add(time.Second).Format("2006-01-02T15:04:05.000Z") + fmt.Sprintf("/%d", n)
}

// done on an item whose state is in conflict (concurrent sets on two logs,
// one of them done) is not "already done": it writes a set that has seen
// both values, the conflict resolves to done, and board_rev moves. The
// conflict is built so its first value is done, the value a check of
// Values[0] alone would take for the whole state.
func TestStageWriteBoard_DoneOnConflictedStateWrites(t *testing.T) {
	f, peer, pa := newPeerSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	web := seat("l")
	vroku := room.Actor{Person: "vroku"}

	// vroku (node-b) authors the task, so both vroku and the owner may set
	// its state.
	itemID, err := room.ItemID(peer.DeviceID(), pa.NextSeq())
	if err != nil {
		t.Fatal(err)
	}
	create, err := pa.Next(room.KindItemCreate, vroku, f.kroom,
		map[string]any{"id": itemID, "section": "tasks", "text": "a peer task", "state": "queued"}, peerHLC(0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.rooms.Append(f.kroom, roomJSON(t, create), peer.certDER, RoomCaller{Admin: true}); err != nil {
		t.Fatalf("append the peer's item.create: %v", err)
	}

	// node-a sets running; node-b, not having seen it, sets done. The
	// register orders its values by entry id, so of a few candidates on each
	// log (fresh appenders at the same point, told apart by their by text)
	// the lowest done and the highest running are kept: done sorts first.
	seen := f.rooms.entriesForTest(f.kroom)
	candidate := func(key *NodeDeviceKey, actor room.Actor, value string, i int) *room.Entry {
		app := room.NewAppender(f.kroom, key.DeviceID(), key.priv)
		for _, e := range seen {
			_ = app.Observe(e)
		}
		e, err := app.Next(room.KindItemSet, actor, f.kroom,
			map[string]any{"item": itemID, "field": "state", "value": value, "by": fmt.Sprintf(`{"role":"test","try":%d}`, i)}, peerHLC(i+1))
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	var running, doneSet *room.Entry
	var runningID, doneID string
	for i := 0; i < 16; i++ {
		r := candidate(f.rooms.key, room.Actor{Person: "chaz"}, "running", i)
		if id, _ := r.ID(); running == nil || id > runningID {
			running, runningID = r, id
		}
		d := candidate(peer, vroku, "done", i)
		if id, _ := d.ID(); doneSet == nil || id < doneID {
			doneSet, doneID = d, id
		}
	}
	if doneID >= runningID {
		t.Fatal("no done candidate sorts before a running one")
	}
	if _, err := f.rooms.Append(f.kroom, roomJSON(t, running), nil, RoomCaller{Admin: true}); err != nil {
		t.Fatalf("append node-a's item.set: %v", err)
	}
	if _, err := f.rooms.Append(f.kroom, roomJSON(t, doneSet), nil, RoomCaller{Admin: true}); err != nil {
		t.Fatalf("append the peer's concurrent item.set: %v", err)
	}
	board, rev, ok := f.rooms.BoardWithRev(f.kroom)
	if !ok {
		t.Fatal("no board")
	}
	it := board.Items[itemID]
	if !room.ConflictedState(it) {
		t.Fatalf("precondition: state is not in conflict: %+v", it.Fields["state"])
	}
	vals := it.Fields["state"].Values
	if len(vals) != 2 || vals[0].Value != "done" || vals[1].Value != "running" {
		t.Fatalf("precondition: state values = %+v, want [done running]", vals)
	}

	o := okObj(t, "write_board", f.writeBoard(web, map[string]any{"binding_id": syncBinding, "op": "done", "item_id": itemID, "board_rev": rev}))
	if o["summary"] != "marked done on the board" || o["board_rev"] == rev {
		t.Errorf("done on a conflicted state = %v, want a write that moves board_rev from %s", o, rev)
	}
	if o["board_rev"] != f.foldHash() {
		t.Errorf("answered board_rev %v is not the board's %s", o["board_rev"], f.foldHash())
	}
	board, _, _ = f.rooms.BoardWithRev(f.kroom)
	it = board.Items[itemID]
	if room.ConflictedState(it) || !stageBoardItemStateIs(it, "done") {
		t.Errorf("after done, state = %+v, want done alone", it.Fields["state"])
	}
	// Now done is done: a second done writes nothing.
	again := decodeObj(t, f.writeBoard(web, map[string]any{"binding_id": syncBinding, "op": "done", "item_id": itemID, "board_rev": f.foldHash()}))
	if again["summary"] != "already done on the board; nothing was written" {
		t.Errorf("done after the conflict resolved = %v", again)
	}
}

// The limiter keeps no key without live slots: a refund of a key's only
// slot, and a refusal at a cap of 0, leave no entry in the map.
func TestStagePostLimiter_DropsEmptyKeys(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	l := newStagePostLimiter(func() time.Time { return now })
	slot, ok := l.take("k", 2)
	if !ok {
		t.Fatal("take under the cap refused")
	}
	l.refund("k", slot)
	if _, kept := l.ts["k"]; kept {
		t.Errorf("a refund of the only slot kept key k: %v", l.ts["k"])
	}
	if _, ok := l.take("z", 0); ok {
		t.Fatal("take at a cap of 0 allowed")
	}
	if _, kept := l.ts["z"]; kept {
		t.Error("a refusal with no live slots kept key z")
	}
	// Slots that expire are dropped with the key on the next refusal.
	l.take("e", 1)
	now = now.Add(stagePostRateWindow)
	if _, ok := l.take("e", 0); ok {
		t.Fatal("take at a cap of 0 allowed")
	}
	if _, kept := l.ts["e"]; kept {
		t.Error("a key whose slots all expired was kept")
	}
	if len(l.ts) != 0 {
		t.Errorf("limiter holds %d keys, want 0", len(l.ts))
	}
}

// read_board's offset is an offset, not a limit: 0 is the first item, and an
// offset past 50 pages on (pyLaxInt's 1..50 clamp once turned 0 into 1 and
// capped every offset at 50).
func TestStageReadBoard_OffsetNotClamped(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	chaz := RoomCaller{Actor: "chaz"}
	const n = 60
	ids := make([]string, n)
	for i := range ids {
		_, it, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"section": "tasks", "state": "queued", "text": fmt.Sprintf("task %d", i)}, chaz)
		if err != nil {
			t.Fatal(err)
		}
		ids[i] = stageBoardItemPublicID(it)
	}
	web := seat("l")
	for _, tc := range []struct {
		offset any
		want   int
	}{{0, 0}, {"0", 0}, {1, 1}, {50, 50}, {55, 55}, {"57", 57}} {
		p := okObj(t, "read_board", f.readBoard(web, map[string]any{"binding_id": syncBinding, "limit": 1, "offset": tc.offset}))
		items, _ := p["items"].([]any)
		if p["total"] != float64(n) || p["offset"] != float64(tc.want) || len(items) != 1 || items[0].(map[string]any)["id"] != ids[tc.want] {
			t.Errorf("offset %v = %v, want item %d (%s)", tc.offset, p, tc.want, ids[tc.want])
		}
	}
	if p := okObj(t, "read_board", f.readBoard(web, map[string]any{"binding_id": syncBinding, "offset": -3, "limit": 1})); p["offset"] != 0.0 {
		t.Errorf("negative offset = %v, want 0", p["offset"])
	}
}

// Every write answers written true; done on an item already done answers
// written false (TestStageWriteBoard_DoneOnDoneWritesNothing).
func TestStageWriteBoard_WrittenTrueOnWrites(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	web := seat("l")
	add := okObj(t, "write_board", f.writeBoard(web, map[string]any{"binding_id": syncBinding, "op": "add", "text": "new", "board_rev": f.foldHash()}))
	id, _ := add["item_id"].(string)
	if add["written"] != true || id == "" {
		t.Fatalf("add = %v", add)
	}
	for _, args := range []map[string]any{{"op": "set", "item_id": id, "text": "renamed"}, {"op": "done", "item_id": id}, {"op": "remove", "item_id": id}} {
		args["binding_id"], args["board_rev"] = syncBinding, f.foldHash()
		if o := okObj(t, "write_board", f.writeBoard(web, args)); o["written"] != true {
			t.Errorf("%v = %v, want written true", args["op"], o)
		}
	}
}

// Keys whose slots have all expired are swept, every
// stagePostLimiterSweepEvery takes, though none of them is taken again; a key
// with a live slot is kept and still counts.
func TestStagePostLimiter_SweepsIdleKeys(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	l := newStagePostLimiter(func() time.Time { return now })
	const idle = 100
	for i := 0; i < idle; i++ {
		if !l.allow(fmt.Sprintf("idle-%d", i), 1) {
			t.Fatal("take under the cap refused")
		}
	}
	now = now.Add(stagePostRateWindow)
	if !l.allow("live", 2) {
		t.Fatal("take under the cap refused")
	}
	for i := 0; i < stagePostLimiterSweepEvery; i++ {
		l.allow("busy", 1<<30)
	}
	for k := range l.ts {
		if strings.HasPrefix(k, "idle-") {
			t.Fatalf("idle key %s kept after %d takes (%d keys held)", k, stagePostLimiterSweepEvery, len(l.ts))
		}
	}
	if len(l.ts["live"]) != 1 {
		t.Errorf("live key = %v, want its one slot", l.ts["live"])
	}
	if !l.allow("live", 2) || l.allow("live", 2) {
		t.Error("the live key's cap changed across the sweep")
	}
}
