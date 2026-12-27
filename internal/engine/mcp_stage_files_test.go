// mcp_stage_files_test.go — native list_files: stage_sync's visibility, the
// files index as listed (no contents, no blob path), private files hidden
// from every caller, the limit clamp and paging, a read that writes nothing,
// an empty and an unreadable index, the server's one store shared with the
// importer, refusals at the door and the scope as for attach_room, and the
// tools/list entry.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (f *syncFixture) listFiles(ctx context.Context, args map[string]any) string {
	f.t.Helper()
	raw, _ := json.Marshal(args)
	in, err := stageListFilesArgs(raw)
	if err != nil {
		f.t.Fatalf("list_files args %s: %v", raw, err)
	}
	return f.m.stageListFilesText(ctx, in)
}

// setFiles rewires the fixture's backend with r as its files index.
func (f *syncFixture) setFiles(r RoomFilesReader) {
	f.t.Helper()
	b := *f.m.stageWiring().Load().b
	b.Files = r
	f.m.SetStageBackend(&b)
}

// importFiles records files for room in st as the importer does.
func importFiles(t *testing.T, st *RoomMetaStore, room string, files ...RoomFile) {
	t.Helper()
	if _, err := st.Import(room, RoomMetaImport{Files: files}, "stage-importer", "test import"); err != nil {
		t.Fatal(err)
	}
}

func fileNames(t *testing.T, o map[string]any) []string {
	t.Helper()
	files, ok := o["files"].([]any)
	if !ok {
		t.Fatalf("no files list: %v", o)
	}
	var out []string
	for _, f := range files {
		out = append(out, f.(map[string]any)["name"].(string))
	}
	return out
}

// list_files answers every binding exactly as stage_sync does: a hidden, an
// archived or an unmapped room, a guest, an unattributed caller and an
// unknown id get stage_sync's refusal byte for byte, before and after the
// flip; a room stage_sync serves, list_files serves (its own files only).
func TestStageListFiles_VisibilityMatchesStageSync(t *testing.T) {
	v := newVisFixture(t)
	st := newRoomMetaStore("")
	for py, k := range v.ids {
		importFiles(t, st, k, RoomFile{ID: "file:f-" + py, BlobHash: sha256Hex(py), Name: py + ".png", Kind: "upload", Size: 1})
	}
	v.setFiles(st)
	guest := withStageAttribution(context.Background(), StageAttribution{Guest: "vroku", By: "vroku"})
	callers := map[string]context.Context{
		"claude-web": seat("link-web"), "Dot": dotSeat(), "claude.ai oauth": claudeOAuthSeat(),
		"guest": guest, "unattributed": context.Background(),
	}
	ids := []string{"CW-9999", "KB-0000", "CW-1A2B", ""}
	for py := range visRooms {
		ids = append(ids, visBinding(py))
	}
	check := func(when string) {
		served := 0
		for name, ctx := range callers {
			for _, id := range ids {
				v.advance(stageBindingRefusalWindow)
				s := v.sync(ctx, map[string]any{"binding_id": id})
				r := v.listFiles(ctx, map[string]any{"binding_id": id})
				if _, refused := decodeObj(t, s)["error"]; refused {
					if r != s {
						t.Errorf("%s: %s on %q: list_files %s, stage_sync %s", when, name, id, r, s)
					}
					continue
				}
				served++
				o := okObj(t, "list_files", r)
				names := fileNames(t, o)
				var py string
				for p := range visRooms {
					if visBinding(p) == id {
						py = p
					}
				}
				if len(names) != 1 || names[0] != py+".png" {
					t.Errorf("%s: %s on %s lists %v, want only %s.png", when, name, id, names, py)
				}
			}
		}
		if served != 6 {
			t.Errorf("%s: %d bindings served, want 6", when, served)
		}
	}
	check("pre-flip")
	v.flip()
	check("post-flip")
	if got := v.listFiles(seat("link-web"), map[string]any{"binding_id": visBinding("eeee05")}); !strings.Contains(got, "room eeee05 is archived") {
		t.Errorf("archived = %s", got)
	}
	// An expired binding: list_files refuses it as stage_sync does.
	v.advance(400 * 24 * time.Hour)
	for _, py := range []string{"aaaa01", "cccc03"} {
		id := visBinding(py)
		s, r := v.sync(seat("link-web"), map[string]any{"binding_id": id}), v.listFiles(seat("link-web"), map[string]any{"binding_id": id})
		if _, refused := decodeObj(t, s)["error"]; !refused || r != s {
			t.Errorf("expired %s: list_files %s, stage_sync %s", id, r, s)
		}
	}
}

// list_files lists the index in recorded order with each file's name, kind,
// mime, size and digest, and ts and author from its Python record when it
// has them; never contents, a blob path or the record's on-disk path.
func TestStageListFiles_ListsTheIndex(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	st := newRoomMetaStore("")
	up := sha256Hex("pic")
	meta := `{"id":"f1","name":"pic.png","mime":"image/png","size":5,"ts":1794180000,"by":"claude-web","path":"/Users/someone/stage/uploads/r1/f1-pic.png"}`
	importFiles(t, st, f.kroom,
		RoomFile{ID: "file:f1", BlobHash: up, Name: "pic.png", Kind: "upload", ContentType: "image/png", Size: 5, Meta: []byte(meta)},
		RoomFile{ID: "file:f1/view", BlobHash: sha256Hex("view"), Name: "f1-pic.png.view.jpg", Kind: "rendition"},
		RoomFile{ID: "artifact:a1/index.html", BlobHash: sha256Hex("art"), Name: "index.html", Kind: "artifact", ContentType: "text/html"},
	)
	f.setFiles(st)
	got := f.listFiles(seat("l"), map[string]any{"binding_id": syncBinding})
	want := `{"total": 3, "count": 3, "offset": 0, "more": false, "files": [` +
		`{"id": "file:f1", "name": "pic.png", "kind": "upload", "mime": "image/png", "size": 5, "digest": "sha256:` + up + `", "ts": 1794180000, "author": "claude-web"}, ` +
		`{"id": "file:f1/view", "name": "f1-pic.png.view.jpg", "kind": "rendition", "mime": "", "size": 0, "digest": "sha256:` + sha256Hex("view") + `", "ts": 1794180000, "author": "claude-web"}, ` +
		`{"id": "artifact:a1/index.html", "name": "index.html", "kind": "artifact", "mime": "text/html", "size": 0, "digest": "sha256:` + sha256Hex("art") + `"}]}`
	if got != want {
		t.Fatalf("list_files =\n%s\nwant\n%s", got, want)
	}
	for _, leak := range []string{"/Users/", "uploads/", "/v1/blobs"} {
		if strings.Contains(got, leak) {
			t.Errorf("list_files shows %q: %s", leak, got)
		}
	}
}

// A record's ts given as an ISO 8601 / RFC 3339 string is listed in the same
// numeric form as a numeric ts (Unix seconds, an int when whole); a string
// that is not a date, a number too large to be finite, or any other type,
// gives no ts.
func TestStageListFiles_StringTSConverted(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	st := newRoomMetaStore("")
	cases := []struct{ ts, want string }{
		{`1794180000`, `"ts": 1794180000`},
		{`1794180000.5`, `"ts": 1794180000.5`},
		{`"2026-11-08T23:20:00Z"`, `"ts": 1794180000`},
		{`"2026-11-08T23:20:00+00:00"`, `"ts": 1794180000`},
		{`"2026-11-08T18:20:00.5-05:00"`, `"ts": 1794180000.5`},
		{`"2026-11-08 23:20:00+00:00"`, `"ts": 1794180000`},
		{`"2026-11-08T23:20:00"`, `"ts": 1794180000`},
		{`"yesterday"`, ``},
		{`true`, ``},
		// Past float64's range: +Inf/-Inf would be written as Infinity, which
		// is not JSON, so the ts is dropped.
		{`1e400`, ``},
		{`-1e400`, ``},
	}
	var files []RoomFile
	for i, c := range cases {
		files = append(files, RoomFile{ID: fmt.Sprintf("file:t%d", i), BlobHash: sha256Hex(fmt.Sprint(i)), Name: fmt.Sprintf("t%d.png", i),
			Kind: "upload", Meta: []byte(`{"ts":` + c.ts + `}`)})
	}
	importFiles(t, st, f.kroom, files...)
	f.setFiles(st)
	got := f.listFiles(seat("l"), map[string]any{"binding_id": syncBinding})
	objs, ok := okObj(t, "list_files", got)["files"].([]any)
	if !ok || len(objs) != len(cases) {
		t.Fatalf("list_files = %s", got)
	}
	for i, c := range cases {
		_, has := objs[i].(map[string]any)["ts"]
		switch {
		case c.want == "" && has:
			t.Errorf("ts %s: listed a ts: %v", c.ts, objs[i])
		case c.want != "" && !strings.Contains(got, `"name": "`+fmt.Sprintf("t%d.png", i)+`", "kind": "upload", "mime": "", "size": 0, "digest": "sha256:`+sha256Hex(fmt.Sprint(i))+`", `+c.want+`}`):
			t.Errorf("ts %s: want %s in %s", c.ts, c.want, got)
		}
	}
}

// Private files are hidden from every caller: an upload the Python record
// marks private (with its renditions), an artifact whose record has a
// non-public visibility (all its files), a file under a private/ folder, a
// record whose meta is not an object (null included), a record whose keys
// mark it in another case, and a deleted, removed or tombstoned record.
// total does not count them.
func TestStageListFiles_PrivateFilesHidden(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	st := newRoomMetaStore("")
	h := func(s string) string { return sha256Hex(s) }
	importFiles(t, st, f.kroom,
		RoomFile{ID: "file:ok1", BlobHash: h("ok1"), Name: "open.png", Kind: "upload", Meta: []byte(`{"id":"ok1","private":false,"visibility":"public"}`)},
		RoomFile{ID: "file:p1", BlobHash: h("p1"), Name: "secret-plan.png", Kind: "upload", Meta: []byte(`{"id":"p1","private":true}`)},
		RoomFile{ID: "file:p1/view", BlobHash: h("p1v"), Name: "secret-plan.view.jpg", Kind: "rendition"},
		RoomFile{ID: "file:p2", BlobHash: h("p2"), Name: "hidden-one.txt", Kind: "upload", Meta: []byte(`{"hidden":1}`)},
		RoomFile{ID: "artifact:a2/index.html", BlobHash: h("a2"), Name: "index.html", Kind: "artifact", Meta: []byte(`{"visibility":"owner"}`)},
		RoomFile{ID: "artifact:a2/app.js", BlobHash: h("a2js"), Name: "app.js", Kind: "artifact"},
		RoomFile{ID: "artifact:a3/private/notes.md", BlobHash: h("a3"), Name: "private/notes.md", Kind: "artifact"},
		RoomFile{ID: "artifact:a3/readme.md", BlobHash: h("a3r"), Name: "readme.md", Kind: "artifact"},
		RoomFile{ID: "file:bad", BlobHash: h("bad"), Name: "weird-meta.bin", Kind: "upload", Meta: []byte(`["not","an","object"]`)},
		RoomFile{ID: "file:acc", BlobHash: h("acc"), Name: "access-five.bin", Kind: "upload", Meta: []byte(`{"access":5}`)},
		RoomFile{ID: "file:nul", BlobHash: h("nul"), Name: "null-meta.bin", Kind: "upload", Meta: []byte(`null`)},
		// Keys match case-insensitively, and a folded duplicate fails closed.
		RoomFile{ID: "file:cap", BlobHash: h("cap"), Name: "capital-private.png", Kind: "upload", Meta: []byte(`{"Private":true}`)},
		RoomFile{ID: "file:up", BlobHash: h("up"), Name: "upper-hidden.png", Kind: "upload", Meta: []byte(`{" HIDDEN ":"yes"}`)},
		RoomFile{ID: "file:dup", BlobHash: h("dup"), Name: "folded-dup.png", Kind: "upload", Meta: []byte(`{"private":false,"PRIVATE":1}`)},
		RoomFile{ID: "artifact:a4/index.html", BlobHash: h("a4"), Name: "vis-upper.html", Kind: "artifact", Meta: []byte(`{"Visibility":"OWNER"}`)},
		// Deleted, removed and tombstoned records are hidden too.
		RoomFile{ID: "file:del", BlobHash: h("del"), Name: "deleted-one.png", Kind: "upload", Meta: []byte(`{"deleted":true}`)},
		RoomFile{ID: "file:rem", BlobHash: h("rem"), Name: "removed-one.png", Kind: "upload", Meta: []byte(`{"Removed":1}`)},
		RoomFile{ID: "file:tomb", BlobHash: h("tomb"), Name: "tombstoned-one.png", Kind: "upload", Meta: []byte(`{"tombstone":{"at":1796000100}}`)},
		RoomFile{ID: "file:tomb/view", BlobHash: h("tombv"), Name: "tombstoned-one.view.jpg", Kind: "rendition"},
		// Falsy marks hide nothing.
		RoomFile{ID: "file:ok2", BlobHash: h("ok2"), Name: "kept.png", Kind: "upload", Meta: []byte(`{"Deleted":false,"removed":0,"tombstone":null,"Visibility":"Room"}`)},
	)
	f.setFiles(st)
	f.flip()
	for name, ctx := range map[string]context.Context{"claude-web": seat("l"), "Dot": dotSeat()} {
		got := f.listFiles(ctx, map[string]any{"binding_id": syncBinding})
		o := okObj(t, "list_files", got)
		names := fileNames(t, o)
		if strings.Join(names, ",") != "open.png,readme.md,kept.png" || o["total"] != 3.0 {
			t.Errorf("%s: list_files lists %v (total %v), want open.png, readme.md and kept.png", name, names, o["total"])
		}
		for _, hidden := range []string{"secret", "hidden-one", h("p1"), "app.js", "notes.md", "weird-meta", "access-five",
			"null-meta", "capital-private", "upper-hidden", "folded-dup", "vis-upper", "deleted-one", "removed-one", "tombstoned"} {
			if strings.Contains(got, hidden) {
				t.Errorf("%s: a private file shows (%s): %s", name, hidden, got)
			}
		}
	}
}

// limit defaults to 50 and is clamped to 1..50 (0 is the default, a string
// is read laxly); offset pages and is floored at 0.
func TestStageListFiles_LimitClampAndPaging(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	st := newRoomMetaStore("")
	var files []RoomFile
	for i := range 60 {
		files = append(files, RoomFile{ID: fmt.Sprintf("file:f%02d", i), BlobHash: sha256Hex(fmt.Sprint(i)), Name: fmt.Sprintf("f%02d.txt", i), Kind: "upload"})
	}
	importFiles(t, st, f.kroom, files...)
	f.setFiles(st)
	for _, tc := range []struct {
		args          map[string]any
		count, offset int
		first         string
		more          bool
	}{
		{map[string]any{}, 50, 0, "f00.txt", true},
		{map[string]any{"limit": 0}, 50, 0, "f00.txt", true},
		{map[string]any{"limit": 500}, 50, 0, "f00.txt", true},
		{map[string]any{"limit": -3}, 1, 0, "f00.txt", true},
		{map[string]any{"limit": "3"}, 3, 0, "f00.txt", true},
		{map[string]any{"limit": 3.0, "offset": 57}, 3, 57, "f57.txt", false},
		{map[string]any{"offset": 50}, 10, 50, "f50.txt", false},
		{map[string]any{"offset": 99}, 0, 60, "", false},
		{map[string]any{"offset": -5, "limit": 2}, 2, 0, "f00.txt", true},
		{map[string]any{"offset": 0, "limit": 1}, 1, 0, "f00.txt", true},
		{map[string]any{"offset": "5", "limit": 1}, 1, 5, "f05.txt", true},
		{map[string]any{"offset": 1e12}, 0, 60, "", false},
	} {
		tc.args["binding_id"] = syncBinding
		o := okObj(t, "list_files", f.listFiles(seat("l"), tc.args))
		names := fileNames(t, o)
		if len(names) != tc.count || o["count"] != float64(tc.count) || o["offset"] != float64(tc.offset) ||
			o["more"] != tc.more || o["total"] != 60.0 || (tc.count > 0 && names[0] != tc.first) {
			t.Errorf("%v: %d files from %v, count %v offset %v more %v total %v", tc.args, len(names), names, o["count"], o["offset"], o["more"], o["total"])
		}
	}
	for _, bad := range []string{`{"binding_id":"x","limit":"lots"}`, `{"binding_id":"x","offset":"lots"}`, `{"binding_id":"x","offset":1.5}`, `{"binding_id":"x","offset":null}`} {
		if _, err := stageListFilesArgs(json.RawMessage(bad)); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

// list_files is a read: it does not slide the binding or move its digest,
// and writes no room entry, no metadata change and no ledger event.
func TestStageListFiles_WritesNothing(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	st := newRoomMetaStore("")
	importFiles(t, st, f.kroom, RoomFile{ID: "file:f1", BlobHash: sha256Hex("x"), Name: "x.txt", Kind: "upload"})
	metaEvents := 0
	st.mu.Lock()
	st.workspaceRoot = t.TempDir()
	st.appendEvent = func(string, string, *EventEnvelope) error { metaEvents++; return nil }
	st.syncFile = func(string) error { return nil }
	st.mu.Unlock()
	f.setFiles(st)
	f.flip()
	var rooms boardLedger
	rooms.wire(t, f.rooms)
	tbl := f.table()
	tblEvents := 0
	tbl.workspaceRoot = t.TempDir()
	tbl.appendEvent = func(string, string, *EventEnvelope) error { tblEvents++; return nil }
	before, _ := tbl.Resolve(syncBinding, ConnectorBindingCaller{})
	entries, hash := len(f.rooms.Entries(f.kroom)), f.foldHash()
	metaBefore, _ := st.Get(f.kroom)

	f.advance(time.Hour)
	for _, args := range []map[string]any{{}, {"limit": 1, "offset": 1}, {"limit": 0}} {
		args["binding_id"] = syncBinding
		for _, ctx := range []context.Context{seat("l"), dotSeat()} {
			okObj(t, "list_files", f.listFiles(ctx, args))
		}
	}
	after, _ := tbl.Resolve(syncBinding, ConnectorBindingCaller{})
	if !after.LastUsedAt.Equal(before.LastUsedAt) || after.BoardHash != before.BoardHash {
		t.Errorf("list_files moved the binding: last use %v -> %v, digest %q -> %q", before.LastUsedAt, after.LastUsedAt, before.BoardHash, after.BoardHash)
	}
	metaAfter, _ := st.Get(f.kroom)
	if rooms.len() != 0 || tblEvents != 0 || metaEvents != 0 || len(f.rooms.Entries(f.kroom)) != entries || f.foldHash() != hash ||
		len(metaAfter.Files) != len(metaBefore.Files) {
		t.Fatalf("list_files wrote: room events %d, table events %d, meta events %d", rooms.len(), tblEvents, metaEvents)
	}
	// The counters are wired: stage_sync, a reader that slides, moves them.
	f.sync(seat("l"), map[string]any{"binding_id": syncBinding})
	if tblEvents == 0 {
		t.Error("stage_sync appended no table event: the counting handle is not wired")
	}
}

// origin is upload_file's alone: a Python record that holds one is listed as
// it was before upload_file existed.
func TestStageListFiles_OriginOfUploadsOnly(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	st := newRoomMetaStore("")
	meta := []byte(`{"by":"claude-web","ts":1,"origin":{"kind":"oauth-client","label":"client.example"}}`)
	importFiles(t, st, f.kroom,
		RoomFile{ID: "file:0a1b2c3d", BlobHash: sha256Hex("a"), Name: "a", Kind: "upload", Meta: meta},
		RoomFile{ID: "artifact:u-1/x", BlobHash: sha256Hex("b"), Name: "b", Kind: "artifact", Meta: meta},
		RoomFile{ID: stageUploadID(sha256Hex("c"), "c", 0), BlobHash: sha256Hex("c"), Name: "c", Kind: "upload", Meta: meta})
	f.setFiles(roomFilesView{st: st})
	files := okObj(t, "list_files", f.listFiles(seat("l"), map[string]any{"binding_id": syncBinding}))["files"].([]any)
	for i, want := range []bool{false, false, true} {
		row := files[i].(map[string]any)
		if _, got := row["origin"]; got != want || row["author"] != "claude-web" {
			t.Errorf("row %d = %v, want origin %v", i, row, want)
		}
	}
}

// A room with no recorded files, and a backend with no index, list nothing;
// an index that cannot be read is refused as retryable, never listed empty.
func TestStageListFiles_EmptyAndUnreadableIndex(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	empty := `{"total": 0, "count": 0, "offset": 0, "more": false, "files": []}`
	if got := f.listFiles(seat("l"), map[string]any{"binding_id": syncBinding}); got != empty {
		t.Errorf("no index = %s", got)
	}
	st := newRoomMetaStore("")
	importFiles(t, st, strings.Repeat("ab", 32), RoomFile{BlobHash: sha256Hex("other"), Name: "other-room.txt"})
	f.setFiles(st)
	if got := f.listFiles(seat("l"), map[string]any{"binding_id": syncBinding}); got != empty {
		t.Errorf("a room with no files = %s", got)
	}
	f.setFiles(stageFilesUnavailable{})
	got := f.listFiles(seat("l"), map[string]any{"binding_id": syncBinding})
	if o := decodeObj(t, got); o["error"] != "the room's files cannot be read right now" || o["retryable"] != true {
		t.Errorf("unreadable index = %s", got)
	}
	// A broken store answers the same.
	st.mu.Lock()
	st.broken = true
	st.mu.Unlock()
	f.setFiles(st)
	if got2 := f.listFiles(seat("l"), map[string]any{"binding_id": syncBinding}); got2 != got {
		t.Errorf("broken store = %s, want %s", got2, got)
	}
}

// The server opens one metadata store: the backend's files index and the
// importer's view are the same instance, so an import is listed at once;
// the importer's read-only view refuses to import; a log that fails to
// replay leaves the index unreadable, not empty.
func TestStageListFiles_ServerSharesOneStore(t *testing.T) {
	root := t.TempDir()
	files, err := openServerRoomMeta(root)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &Config{WorkspaceRoot: root}, roomFiles: files}
	if _, isView := s.newStageEmptyBackend().Files.(roomFilesView); !isView {
		t.Fatalf("backend files index = %T, want the server's view", s.newStageEmptyBackend().Files)
	}
	room := strings.Repeat("cd", 32)
	if err := ServerStageImportMeta(s, true).ImportStageRoom(room, false, nil, []RoomFile{{BlobHash: sha256Hex("a"), Name: "a"}}, "t", "t"); !errors.Is(err, ErrStageImportMetaReadOnly) {
		t.Errorf("read-only view imported: %v", err)
	}
	if err := ServerStageImportMeta(s, false).ImportStageRoom(room, false, nil, []RoomFile{{BlobHash: sha256Hex("a"), Name: "a.txt", Kind: "upload"}}, "t", "t"); err != nil {
		t.Fatal(err)
	}
	got, err := s.newStageEmptyBackend().Files.Files(room)
	if err != nil || len(got) != 1 || got[0].Name != "a.txt" {
		t.Errorf("index after import = %v, %v", got, err)
	}
	// A log that does not replay: no views, and the backend refuses to read.
	bad := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(roomMetaLogPath(bad)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(roomMetaLogPath(bad), []byte("not json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if f, err := openServerRoomMeta(bad); err == nil || f != nil {
		t.Fatalf("a corrupt log opened: %v", err)
	}
	s2 := &Server{cfg: &Config{WorkspaceRoot: bad}}
	if ServerStageImportMeta(s2, false) != nil {
		t.Error("a server with no store hands the importer a view")
	}
	if _, err := s2.newStageEmptyBackend().Files.Files(room); !errors.Is(err, ErrRoomMetaUnavailable) {
		t.Errorf("no store: files read = %v, want unavailable", err)
	}
}

// A wrong tool set refuses list_files as it refuses attach_room.
func TestStageListFiles_WrongScopeRefusedLikeOtherTools(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	for _, set := range []string{"bogus", "operator"} {
		sess := connectAs(t, srv.URL, strp(set))
		_, errAttach := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "attach_room", Arguments: map[string]any{}})
		_, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_files", Arguments: map[string]any{"binding_id": "x"}})
		if err == nil || errAttach == nil {
			t.Fatalf("set %q: list_files err %v, attach_room err %v; want both refused", set, err, errAttach)
		}
		if !strings.Contains(err.Error(), "unknown tool") ||
			strings.ReplaceAll(err.Error(), "list_files", "TOOL") != strings.ReplaceAll(errAttach.Error(), "attach_room", "TOOL") {
			t.Errorf("set %q: list_files refused as %q, attach_room as %q", set, err, errAttach)
		}
	}
}

// On the OAuth door, no token, a dead token and a token without the
// mcp:connector scope are refused before list_files runs, byte for byte as
// attach_room; a good token reaches it.
func TestStageListFiles_DoorRefusesLikeOtherTools(t *testing.T) {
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
		return `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"` + tool + `","arguments":{"binding_id":"KB-0000"}}}`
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
		c, b, h := e.do("POST", "/mcp", hdr, call("list_files"))
		if c != tc.code || c != ac || b != ab || h.Get("WWW-Authenticate") != ah.Get("WWW-Authenticate") {
			t.Errorf("%s: list_files %d %q %q; attach_room %d %q %q; want both %d", tc.name,
				c, b, h.Get("WWW-Authenticate"), ac, ab, ah.Get("WWW-Authenticate"), tc.code)
		}
	}
	sess, tools := e.connect(good.AccessToken)
	if !hasTool(tools, "list_files") {
		t.Fatal("list_files is not on the OAuth door's catalog")
	}
	res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "list_files", Arguments: map[string]any{"binding_id": "KB-0000"}})
	if err != nil || res.IsError || len(res.Content) != 1 {
		t.Fatalf("list_files through the door: %v %+v", err, res)
	}
	if txt := res.Content[0].(*mcp.TextContent).Text; txt != stageErr(StageUnknownBinding("KB-0000"), false) {
		t.Errorf("list_files with no map = %s", txt)
	}
}

// tools/list shows list_files on the stage set, read-only, with its schema.
func TestStageListFiles_ToolsList(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	var tool *mcp.Tool
	for _, tl := range listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))) {
		if tl.Name == "list_files" {
			tool = tl
		}
	}
	if tool == nil {
		t.Fatal("list_files is not listed for the stage set")
	}
	a := tool.Annotations
	if a == nil || !a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint || a.Title != "List room files" || tool.Title != "List room files" {
		t.Errorf("list_files annotations = %+v", a)
	}
	got := asJSONValue(t, tool).(map[string]any)
	b, _ := json.Marshal(got["inputSchema"])
	if want := `{"properties":{"binding_id":{"title":"Binding Id","type":"string"},"limit":{"default":50,"title":"Limit","type":"integer"},"offset":{"default":0,"title":"Offset","type":"integer"}},"required":["binding_id"],"title":"list_filesArguments","type":"object"}`; string(b) != want {
		t.Errorf("list_files inputSchema = %s\nwant %s", b, want)
	}
	b, _ = json.Marshal(got["outputSchema"])
	if want := `{"properties":{"result":{"title":"Result","type":"string"}},"required":["result"],"title":"list_filesOutput","type":"object"}`; string(b) != want {
		t.Errorf("list_files outputSchema = %s", b)
	}
	if !strings.Contains(tool.Description, "Read-only") || !strings.Contains(tool.Description, "fetch_attachment") {
		t.Errorf("list_files description = %q", tool.Description)
	}
}
