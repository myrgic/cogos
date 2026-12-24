// mcp_stage_message_test.go — native fetch_message: the whole text of a line
// stage_sync cuts, the full author record, the latest rev of an edited line,
// attachments, stage_sync's visibility, a read that writes nothing, and the
// tools/list entry.
package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (f *syncFixture) fetchMessage(ctx context.Context, binding, id string) string {
	f.t.Helper()
	raw, _ := json.Marshal(map[string]any{"binding_id": binding, "message_id": id})
	in, err := stageFetchMessageArgs(raw)
	if err != nil {
		f.t.Fatalf("fetch_message args %s: %v", raw, err)
	}
	return f.m.stageFetchMessageText(ctx, in)
}

func (f *syncFixture) appendLines(lines ...map[string]any) {
	f.t.Helper()
	if _, err := f.rooms.AppendLines(f.kroom, lines, RoomCaller{Admin: true}); err != nil {
		f.t.Fatal(err)
	}
}

// A line past stage_sync's cap comes back whole, multibyte text included,
// while stage_sync still cuts it; every key the two share has one value.
func TestStageFetchMessage_WholeTextStageSyncCuts(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	web := seat("l")
	long := strings.Repeat("é漢🙂x", 1000) + "\nthe end"
	f.appendLines(map[string]any{"id": "m-long", "rev": 12, "kind": "me", "by": "claude-web", "text": long, "ts": 1794180010, "thread": "t-1",
		"origin": map[string]any{"kind": "connector", "label": "Seat", "actor": "seat", "principal": "owner"},
		"files":  []any{map[string]any{"id": "f-1", "name": "a.png", "mime": "image/png", "size": 10, "w": 2, "h": 3, "path": "/private/a.png"}}})

	o := decodeSync(t, f.sync(web, map[string]any{"binding_id": syncBinding, "cursor": "r11"}))
	if len(o.Inbox) != 1 || o.Inbox[0]["truncated"] != true || o.Inbox[0]["text"] != clipRunes(long, stageInboxTextCap) {
		t.Fatalf("stage_sync no longer cuts the line: %v", o.Inbox)
	}
	got := f.fetchMessage(web, syncBinding, "m-long")
	msg := okObj(t, "fetch_message", got)
	if msg["text"] != long {
		t.Errorf("text is %d characters, want all %d", len([]rune(msg["text"].(string))), len([]rune(long)))
	}
	if _, ok := msg["truncated"]; ok || msg["room_id"] != syncPyRoom || msg["by"] != "claude-web" {
		t.Errorf("message = %s", got)
	}
	for k, v := range o.Inbox[0] {
		if k != "text" && k != "cut" && k != "truncated" && !stagePyEq(msg[k], v) {
			t.Errorf("%s = %v, stage_sync has %v", k, msg[k], v)
		}
	}
	if want := `"files": [{"id": "f-1", "name": "a.png", "mime": "image/png", "size": 10, "w": 2, "h": 3}], "room_id": "` + syncPyRoom + `"}`; !strings.HasSuffix(got, want) {
		t.Errorf("message = %s\nwant suffix %s", got, want)
	}
	// Optional keys are left out when the line has none.
	want := `{"id": "m-3", "rev": 7, "from": "claude-web", "by": "claude-web", "text": "third", "ts": 1794180002, "thread": null, "room_id": "` + syncPyRoom + `"}`
	if got := f.fetchMessage(web, syncBinding, " m-3 "); got != want {
		t.Errorf("plain message = %s\nwant %s", got, want)
	}
}

// by is the whole author record: a stored dict as it was stored, and for a
// post_message line the role with the attaching session.
func TestStageFetchMessage_FullBy(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "") // session sess-1
	f.flip()
	web := seat("l")
	by := map[string]any{"role": "claude-web", "session": strings.Repeat("s", 2000), "extra": map[string]any{"n": 1.0}}
	f.appendLines(map[string]any{"id": "m-by", "rev": 12, "kind": "me", "by": by, "text": "x"})
	if msg := okObj(t, "fetch_message", f.fetchMessage(web, syncBinding, "m-by")); !stagePyEq(msg["by"], by) {
		t.Errorf("stored by = %v, want %v", msg["by"], by)
	}

	post := okObj(t, "post_message", f.m.stagePostMessageText(web, stagePostIn{BindingID: syncBinding, Text: "posted", Turn: "none"}))
	msg := okObj(t, "fetch_message", f.fetchMessage(web, syncBinding, post["message_id"].(string)))
	if want := map[string]any{"role": "claude-web", "session": "sess-1"}; !stagePyEq(msg["by"], want) || msg["from"] != "claude-web" || msg["text"] != "posted" {
		t.Errorf("posted message = %v, want by %v", msg, want)
	}
}

// An edited line is read at its latest rev: the line an import carried with
// the edit in it, and a later line of the log under the same id, whichever
// order the two were stored in.
func TestStageFetchMessage_LatestRevision(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.appendLines(
		map[string]any{"id": "m-e", "rev": 12, "kind": "cog", "text": "draft"},
		map[string]any{"id": "m-e", "rev": 14, "kind": "cog", "text": "final"},
		map[string]any{"id": "m-e", "rev": 13, "kind": "cog", "text": "middle"},
	)
	for id, want := range map[string][2]any{"m-2": {"second (edited)", 11.0}, "m-e": {"final", 14.0}} {
		msg := okObj(t, "fetch_message", f.fetchMessage(seat("l"), syncBinding, id))
		if msg["text"] != want[0] || msg["rev"] != want[1] {
			t.Errorf("%s = %v at rev %v, want %v", id, msg["text"], msg["rev"], want)
		}
	}
}

// A message of another room, visible to the caller or not, reads exactly as
// an id no room has. A long id is not echoed whole.
func TestStageFetchMessage_UnknownAndOtherRoom(t *testing.T) {
	v := newVisFixture(t)
	web, open := seat("link-web"), visBinding("aaaa01")
	refusal := func(id string) string { return stageErr("no message with id '"+id+"' in this room", false) }
	for _, id := range []string{"m-nope", "m-cccc03", "m-bbbb02", "m-eeee05", ""} {
		if got := v.fetchMessage(web, open, id); got != refusal(id) {
			t.Errorf("fetch_message(%q) = %s, want %s", id, got, refusal(id))
		}
	}
	if msg := okObj(t, "fetch_message", v.fetchMessage(web, visBinding("cccc03"), "m-cccc03")); msg["room_id"] != "cccc03" {
		t.Errorf("the other room's own binding = %v", msg)
	}
	if got := v.fetchMessage(web, open, strings.Repeat("z", 5000)); got != refusal(strings.Repeat("z", stageMessageIDEchoMax)) {
		t.Errorf("long id = %s", got)
	}
}

// Every binding is answered as stage_sync answers it: the same refusal byte
// for byte, or served.
func TestStageFetchMessage_VisibilityMatchesStageSync(t *testing.T) {
	v := newVisFixture(t)
	callers := map[string]context.Context{
		"claude-web": seat("link-web"), "oauth client": dotSeat(), "claude.ai oauth": claudeOAuthSeat(),
		"guest":        withStageAttribution(context.Background(), StageAttribution{Guest: "guest", By: "guest"}),
		"unattributed": context.Background(),
	}
	ids := map[string]string{"CW-9999": "m-1", "KB-0000": "m-1"}
	for py := range visRooms {
		ids[visBinding(py)] = "m-" + py
	}
	served := 0
	for name, ctx := range callers {
		for binding, id := range ids {
			// Keep each seat under the refusal throttle's threshold.
			v.advance(stageBindingRefusalWindow)
			s := v.sync(ctx, map[string]any{"binding_id": binding})
			r := v.fetchMessage(ctx, binding, id)
			if _, refused := decodeObj(t, s)["error"]; refused {
				if r != s {
					t.Errorf("%s on %s: fetch_message %s, stage_sync %s", name, binding, r, s)
				}
				continue
			}
			served++
			if msg := okObj(t, "fetch_message", r); msg["id"] != id {
				t.Errorf("%s on %s: %s", name, binding, r)
			}
		}
	}
	if served != 6 {
		t.Errorf("%d bindings served, want 6", served)
	}
}

// fetch_message writes nothing: it slides no binding, records no digest and
// appends no entry or ledger event.
func TestStageFetchMessage_WritesNothing(t *testing.T) {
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
	entries := len(f.rooms.Entries(f.kroom))

	f.advance(time.Hour)
	okObj(t, "fetch_message", f.fetchMessage(seat("l"), syncBinding, "m-1"))
	f.fetchMessage(seat("l"), syncBinding, "m-nope")
	after, _ := tbl.Resolve(syncBinding, ConnectorBindingCaller{})
	if !after.LastUsedAt.Equal(before.LastUsedAt) || after.BoardHash != before.BoardHash {
		t.Errorf("fetch_message moved the binding: %+v -> %+v", before, after)
	}
	if rooms.len() != 0 || tblEvents != 0 || len(f.rooms.Entries(f.kroom)) != entries {
		t.Errorf("fetch_message wrote: room events %d, table events %d, entries %d -> %d", rooms.len(), tblEvents, entries, len(f.rooms.Entries(f.kroom)))
	}
	// The counters are wired: stage_sync, a reader that slides, moves them.
	f.sync(seat("l"), map[string]any{"binding_id": syncBinding})
	if tblEvents == 0 {
		t.Error("stage_sync recorded no table event; the check above proves nothing")
	}
}

// tools/list shows the tool on the stage set, read-only: the two ids required,
// the part arguments optional.
func TestStageFetchMessage_ToolsList(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	var tool *mcp.Tool
	for _, tl := range listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))) {
		if tl.Name == "fetch_message" {
			tool = tl
		}
	}
	if tool == nil {
		t.Fatal("fetch_message is not listed for the stage set")
	}
	if a := tool.Annotations; a == nil || !a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint {
		t.Errorf("annotations = %+v, want read-only", tool.Annotations)
	}
	b, _ := json.Marshal(asJSONValue(t, tool).(map[string]any)["inputSchema"])
	if want := `{"properties":{"binding_id":{"title":"Binding Id","type":"string"},"limit":{"default":0,"title":"Limit","type":"integer"},"message_id":{"title":"Message Id","type":"string"},"offset":{"default":0,"title":"Offset","type":"integer"}},"required":["binding_id","message_id"],"title":"fetch_messageArguments","type":"object"}`; string(b) != want {
		t.Errorf("inputSchema = %s\nwant %s", b, want)
	}
	for _, raw := range []string{`{}`, `{"binding_id":"x"}`, `{"binding_id":"x","message_id":1}`} {
		if _, err := stageFetchMessageArgs(json.RawMessage(raw)); err == nil {
			t.Errorf("args %s were accepted", raw)
		}
	}
}

// A cut line says so right after its text, and the offset it names reads on
// from exactly where the inbox stopped, multibyte text included. The shown text
// stays the start of the message word for word.
func TestStageFetchMessage_CutNoteReadsOn(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	web := seat("l")
	long := strings.Repeat("é漢🙂x", 1000) + "\nthe end" // 4008 characters
	exact := strings.Repeat("字", stageInboxTextCap)
	f.appendLines(
		map[string]any{"id": "m-long", "rev": 12, "kind": "me", "text": long},
		map[string]any{"id": "m-exact", "rev": 13, "kind": "me", "text": exact},
	)
	raw := f.sync(web, map[string]any{"binding_id": syncBinding, "cursor": "r11"})
	if want := `", "cut": "1500 of 4008 characters shown; read on with fetch_message(message_id, offset=1500)", "ts": `; strings.Count(raw, want) != 1 {
		t.Fatalf("no cut note right after the text: %s", raw[max(0, len(raw)-600):])
	}
	o := decodeSync(t, raw)
	if _, ok := o.Inbox[1]["cut"]; ok || o.Inbox[1]["text"] != exact {
		t.Errorf("a line of exactly the cap is marked cut")
	}
	text := o.Inbox[0]["text"].(string)
	for at := float64(stageInboxTextCap); ; {
		msg := okObj(t, "fetch_message", f.fetchPart(web, map[string]any{"message_id": "m-long", "offset": at, "limit": 1000}))
		if msg["offset"] != at || msg["total"] != 4008.0 {
			t.Fatalf("part at %v = offset %v, total %v", at, msg["offset"], msg["total"])
		}
		part := msg["text"].(string)
		text += part
		next, more := msg["next_offset"].(float64)
		if !more {
			if msg["next_offset"] != nil || at+float64(len([]rune(part))) != 4008 {
				t.Errorf("the last part ends at %v with next_offset %v", at+float64(len([]rune(part))), msg["next_offset"])
			}
			break
		}
		if next != at+1000 {
			t.Fatalf("next_offset = %v after %v", next, at)
		}
		at = next
	}
	if text != long {
		t.Errorf("inbox text and the parts after it are not the message")
	}
}

func (f *syncFixture) fetchPart(ctx context.Context, args map[string]any) string {
	f.t.Helper()
	args["binding_id"] = syncBinding
	raw, _ := json.Marshal(args)
	in, err := stageFetchMessageArgs(raw)
	if err != nil {
		f.t.Fatalf("fetch_message args %s: %v", raw, err)
	}
	return f.m.stageFetchMessageText(ctx, in)
}

// offset and limit read leniently, as the other tools' integers do, and never
// fail on a place past the end. Without either the answer has no part keys.
func TestStageFetchMessage_PartArguments(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	web := seat("l")
	f.appendLines(map[string]any{"id": "m-p", "rev": 12, "kind": "me", "text": "0123456789"})
	for _, c := range []struct {
		offset, limit any
		text, keys    string
	}{
		{0, 0, "0123456789", ""},
		{-3, -1, "0123456789", ""},
		{4, 0, "456789", `"offset": 4, "total": 10, "next_offset": null, `},
		{0, 3, "012", `"offset": 0, "total": 10, "next_offset": 3, `},
		{"7", "3", "789", `"offset": 7, "total": 10, "next_offset": null, `},
		{10, 5, "", `"offset": 10, "total": 10, "next_offset": null, `},
		{99, 5, "", `"offset": 10, "total": 10, "next_offset": null, `},
		{2, 1 << 40, "23456789", `"offset": 2, "total": 10, "next_offset": null, `},
	} {
		got := f.fetchPart(web, map[string]any{"message_id": "m-p", "offset": c.offset, "limit": c.limit})
		if want := `"text": "` + c.text + `", ` + c.keys + `"ts": `; !strings.Contains(got, want) {
			t.Errorf("offset %v limit %v = %s\nwant %s", c.offset, c.limit, got, want)
		}
	}
	for _, bad := range []string{`"x"`, `null`, `1.5`, `[]`} {
		for _, name := range []string{"offset", "limit"} {
			if _, err := stageFetchMessageArgs(json.RawMessage(`{"binding_id": "b", "message_id": "m", "` + name + `": ` + bad + `}`)); err == nil || !strings.HasPrefix(err.Error(), name+": ") {
				t.Errorf("%s = %s: err %v", name, bad, err)
			}
		}
	}
}
