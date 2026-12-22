// mcp_stage_file_transfer_test.go — native fetch_attachment and upload_file:
// pages that join back to the digest, one refusal for every digest
// list_files does not show, post_message's gates on the write, the room line
// and index record an upload leaves, repeats and races, hostile names, the
// server's wiring, and the tools/list entries.
package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (f *syncFixture) fetchAttachment(ctx context.Context, args map[string]any) string {
	f.t.Helper()
	raw, _ := json.Marshal(args)
	in, err := stageFetchAttachmentArgs(raw)
	if err != nil {
		f.t.Fatalf("fetch_attachment args %s: %v", raw, err)
	}
	return f.m.stageFetchAttachmentText(ctx, in)
}

func (f *syncFixture) uploadFile(ctx context.Context, args map[string]any) string {
	f.t.Helper()
	raw, _ := json.Marshal(args)
	in, err := stageUploadFileArgs(raw)
	if err != nil {
		f.t.Fatalf("upload_file args %.200s: %v", raw, err)
	}
	return f.m.stageUploadFileText(ctx, in)
}

// setTransfer rewires the fixture's backend with st and bs behind both tools.
func (f *syncFixture) setTransfer(st *RoomMetaStore, bs *BlobStore) {
	f.t.Helper()
	b := *f.m.stageWiring().Load().b
	b.Files, b.FilesWriter, b.Blobs = roomFilesView{st: st}, roomFilesWriterView{st: st}, bs
	f.m.SetStageBackend(&b)
}

// newTransferFixture is a flipped room with an empty files index and blob
// store, and one binding (syncBinding).
func newTransferFixture(t *testing.T) (*syncFixture, *RoomMetaStore, *BlobStore) {
	t.Helper()
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	st, bs := newRoomMetaStore(""), NewBlobStore(t.TempDir())
	f.setTransfer(st, bs)
	f.flip()
	return f, st, bs
}

// storedBlobs is every file under the blob store's root but its manifest.
func storedBlobs(t *testing.T, bs *BlobStore) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(bs.root, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() != "manifest.jsonl" {
			out = append(out, p)
		}
		return nil
	})
	return out
}

// fetchAll reads a file in pages of limit and joins them, checking that each
// page says where it is and that a text page never splits a character.
func (f *syncFixture) fetchAll(digest string, limit int) (data []byte, encodings map[string]int) {
	f.t.Helper()
	encodings = map[string]int{}
	for offset := 0.0; ; {
		o := okObj(f.t, "fetch_attachment", f.fetchAttachment(seat("l"), map[string]any{"binding_id": syncBinding, "digest": digest, "offset": offset, "limit": limit}))
		content := o["content"].(string)
		page := []byte(content)
		if o["encoding"] == "base64" {
			var err error
			if page, err = base64.StdEncoding.DecodeString(content); err != nil {
				f.t.Fatal(err)
			}
		} else if strings.ContainsRune(content, utf8.RuneError) {
			f.t.Fatalf("a text page at %v holds a broken character: %q", offset, content)
		}
		encodings[o["encoding"].(string)]++
		data = append(data, page...)
		if o["offset"] != offset || o["bytes"] != float64(len(page)) || len(page) > limit || o["next_offset"] != float64(len(data)) || o["digest"] != digest {
			f.t.Fatalf("page at %v: %d bytes, says offset %v bytes %v next %v digest %v", offset, len(page), o["offset"], o["bytes"], o["next_offset"], o["digest"])
		}
		if o["more"] != (float64(len(data)) < o["size"].(float64)) || (o["more"] == true && len(page) == 0) {
			f.t.Fatalf("page at %v: more %v after %d of %v", offset, o["more"], len(data), o["size"])
		}
		if o["more"] != true {
			return data, encodings
		}
		offset = o["next_offset"].(float64)
	}
}

// What goes in comes out: text (with 1 to 4 byte characters) and binary, at
// every small page size and at the default, join back to the digest the
// upload and list_files gave.
func TestStageFileTransfer_RoundTripByPages(t *testing.T) {
	f, _, _ := newTransferFixture(t)
	text := strings.Repeat("aé漢🙂\n", 12)
	binary := make([]byte, 0, 1024)
	for i := range 1024 {
		binary = append(binary, byte(i*7))
	}
	for _, tc := range []struct {
		name, content, encoding, mime string
		data                          []byte
		textual                       bool
	}{
		{"notes.md", text, "text", "text/markdown", []byte(text), true},
		{"sent-as-base64.txt", base64.StdEncoding.EncodeToString([]byte(text + "2")), "base64", "text/plain; charset=utf-8", []byte(text + "2"), true},
		{"blob.dat", base64.StdEncoding.EncodeToString(binary), "base64", "", binary, false},
		{"nul.txt", "a\x00b", "text", "", []byte("a\x00b"), false},
		{"empty.txt", "", "text", "", nil, true},
	} {
		digest := "sha256:" + hashBytes(tc.data)
		up := okObj(t, "upload_file", f.uploadFile(seat("l"), map[string]any{"binding_id": syncBinding, "name": tc.name,
			"content": tc.content, "encoding": tc.encoding, "mime": tc.mime, "digest": digest}))
		if up["digest"] != digest || up["size"] != float64(len(tc.data)) || up["name"] != tc.name || up["message_id"] == nil ||
			(tc.mime != "" && up["mime"] != tc.mime) || up["mime"] == "" {
			t.Fatalf("%s: upload = %v", tc.name, up)
		}
		for _, limit := range []int{4, 5, 6, 7, 11, 64, 0} {
			want := limit
			if limit == 0 {
				want = stageFetchLimit
			}
			got, enc := f.fetchAll(digest, want)
			if hashBytes(got) != hashBytes(tc.data) {
				t.Fatalf("%s by %d: %d bytes back, want %d, and the digests differ", tc.name, limit, len(got), len(tc.data))
			}
			if tc.textual && enc["base64"] > 0 {
				t.Errorf("%s by %d: %v, want text only", tc.name, limit, enc)
			}
		}
	}
	if _, enc := f.fetchAll("sha256:"+hashBytes(binary), 1024); enc["base64"] != 1 {
		t.Errorf("binary pages = %v, want base64", enc)
	}
}

// offset and limit are clamped, an offset inside a character is answered as
// bytes and past the end as an empty last page, and a page reads only itself.
func TestStageFetchAttachment_OffsetsAndLimits(t *testing.T) {
	f, st, bs := newTransferFixture(t)
	// Larger than any page; its record gives no size, as an imported one may.
	big := bytes.Repeat([]byte("0123456789abcdef"), 40<<10)
	hash, _, err := bs.StoreReader(bytes.NewReader(big), "")
	if err != nil {
		t.Fatal(err)
	}
	importFiles(t, st, f.kroom, RoomFile{ID: "file:big", BlobHash: hash, Name: "big.txt", Kind: "upload"})
	for _, tc := range []struct {
		args          map[string]any
		offset, bytes int
		more          bool
	}{
		{map[string]any{}, 0, 32768, true},
		{map[string]any{"limit": 0}, 0, 32768, true},
		{map[string]any{"limit": 1}, 0, 4, true},
		{map[string]any{"limit": -9}, 0, 4, true},
		{map[string]any{"limit": 1e9}, 0, 262144, true},
		{map[string]any{"offset": -5, "limit": 16}, 0, 16, true},
		{map[string]any{"offset": "300000", "limit": "100"}, 300000, 100, true},
		{map[string]any{"offset": len(big) - 10}, len(big) - 10, 10, false},
		{map[string]any{"offset": len(big)}, len(big), 0, false},
		{map[string]any{"offset": 1e15}, len(big), 0, false},
	} {
		tc.args["binding_id"], tc.args["digest"] = syncBinding, "sha256:"+strings.ToUpper(hash)
		o := okObj(t, "fetch_attachment", f.fetchAttachment(seat("l"), tc.args))
		if o["offset"] != float64(tc.offset) || o["bytes"] != float64(tc.bytes) || o["more"] != tc.more || o["size"] != float64(len(big)) ||
			o["next_offset"] != float64(tc.offset+tc.bytes) || o["content"] != string(big[tc.offset:tc.offset+tc.bytes]) {
			t.Errorf("%v: offset %v bytes %v more %v size %v next %v", tc.args, o["offset"], o["bytes"], o["more"], o["size"], o["next_offset"])
		}
	}
	up := okObj(t, "upload_file", f.uploadFile(seat("l"), map[string]any{"binding_id": syncBinding, "name": "k.txt", "content": "漢字"}))
	o := okObj(t, "fetch_attachment", f.fetchAttachment(seat("l"), map[string]any{"binding_id": syncBinding, "digest": up["digest"], "offset": 1}))
	if want := base64.StdEncoding.EncodeToString([]byte("漢字")[1:]); o["encoding"] != "base64" || o["content"] != want {
		t.Errorf("from inside a character = %v", o)
	}
	for _, bad := range []string{`{"binding_id":"x"}`, `{"binding_id":"x","digest":7}`, `{"binding_id":"x","digest":"d","offset":1.5}`, `{"binding_id":"x","digest":"d","limit":"lots"}`} {
		if _, err := stageFetchAttachmentArgs(json.RawMessage(bad)); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
	// A listed file whose blob is gone says so, without a path.
	if err := os.Remove(bs.blobPath(hash)); err != nil {
		t.Fatal(err)
	}
	got := f.fetchAttachment(seat("l"), map[string]any{"binding_id": syncBinding, "digest": "sha256:" + hash})
	if o := decodeObj(t, got); o["retryable"] != true || !strings.Contains(got, "cannot be read") || strings.Contains(got, bs.root) {
		t.Errorf("a lost blob = %s", got)
	}
}

// A private file, a deleted one, a rendition of a private one, a file of
// another room (one the caller may not see, and one it may), a blob no room
// has, and a digest of nothing all get the same refusal, though every one of
// the first five is in the blob store.
func TestStageFetchAttachment_OneRefusalForEveryUnlistedDigest(t *testing.T) {
	v := newVisFixture(t)
	st, bs := newRoomMetaStore(""), NewBlobStore(t.TempDir())
	v.setTransfer(st, bs)
	put := func(s string) string {
		h, _, err := bs.StoreReader(strings.NewReader(s), "")
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	unlisted := map[string]string{
		"private": put("p"), "rendition": put("pv"), "deleted": put("d"), "bad meta": put("b"), "folder": put("f"),
		"hidden room": put("h"), "other room": put("o"), "no room": put("n"), "nothing": sha256Hex("never stored"),
	}
	open := put("open")
	importFiles(t, st, v.ids["aaaa01"],
		RoomFile{ID: "file:ok", BlobHash: open, Name: "open.txt", Kind: "upload"},
		RoomFile{ID: "file:p", BlobHash: unlisted["private"], Name: "p.txt", Kind: "upload", Meta: []byte(`{"private":true}`)},
		RoomFile{ID: "file:p/view", BlobHash: unlisted["rendition"], Name: "p.view.jpg", Kind: "rendition"},
		RoomFile{ID: "file:d", BlobHash: unlisted["deleted"], Name: "d.txt", Kind: "upload", Meta: []byte(`{"deleted":1}`)},
		RoomFile{ID: "file:b", BlobHash: unlisted["bad meta"], Name: "b.txt", Kind: "upload", Meta: []byte(`null`)},
		RoomFile{ID: "artifact:a/private/f.md", BlobHash: unlisted["folder"], Name: "private/f.md", Kind: "artifact"})
	importFiles(t, st, v.ids["bbbb02"], RoomFile{ID: "file:h", BlobHash: unlisted["hidden room"], Name: "h.txt", Kind: "upload"})
	importFiles(t, st, v.ids["cccc03"], RoomFile{ID: "file:o", BlobHash: unlisted["other room"], Name: "o.txt", Kind: "upload"})

	fetch := func(py, hash string) string {
		return v.fetchAttachment(seat("link-web"), map[string]any{"binding_id": visBinding(py), "digest": "sha256:" + hash})
	}
	for why, hash := range unlisted {
		want := `{"error": "no file with digest sha256:` + hash + ` in this room; list_files shows the files there are", "retryable": false}`
		if got := fetch("aaaa01", hash); got != want {
			t.Errorf("%s: %s, want %s", why, got, want)
		}
	}
	// The control: what is listed is served, in its own room only.
	if o := okObj(t, "fetch_attachment", fetch("aaaa01", open)); o["content"] != "open" {
		t.Errorf("a listed file = %v", o)
	}
	if o := okObj(t, "fetch_attachment", fetch("cccc03", unlisted["other room"])); o["content"] != "o" {
		t.Errorf("the other room's own file = %v", o)
	}
	for _, bad := range []string{"", open, "sha256:xyz", "md5:" + open, "sha256:../../" + open} {
		if got := v.fetchAttachment(seat("link-web"), map[string]any{"binding_id": visBinding("aaaa01"), "digest": bad}); !strings.Contains(got, "digest must be sha256:") {
			t.Errorf("digest %q = %s", bad, got)
		}
	}
	// A mark that lands later hides the file from the next page on.
	importFiles(t, st, v.ids["aaaa01"], RoomFile{ID: "file:ok/view", BlobHash: open, Name: "v.txt", Kind: "rendition", Meta: []byte(`{"hidden":true}`)})
	if got := fetch("aaaa01", open); !strings.Contains(got, "no file with digest") {
		t.Errorf("a file hidden since = %s", got)
	}
}

// Both tools refuse a binding as list_files and post_message do, byte for
// byte, and a guest and an unattributed caller with it.
func TestStageFileTransfer_BindingsRefusedAlike(t *testing.T) {
	v := newVisFixture(t)
	st, bs := newRoomMetaStore(""), NewBlobStore(t.TempDir())
	v.setTransfer(st, bs)
	h, _, err := bs.StoreReader(strings.NewReader("x"), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range v.ids {
		importFiles(t, st, k, RoomFile{ID: "file:x", BlobHash: h, Name: "x.txt", Kind: "upload"})
	}
	guest := withStageAttribution(context.Background(), StageAttribution{Guest: "guest-1", By: "guest-1"})
	ids := []string{"CW-9999", "KB-0000", ""}
	for py := range visRooms {
		ids = append(ids, visBinding(py))
	}
	served := 0
	check := func() {
		for name, ctx := range map[string]context.Context{"claude-web": seat("link-web"), "client": dotSeat(), "guest": guest, "unattributed": context.Background()} {
			for _, id := range ids {
				v.advance(stageBindingRefusalWindow)
				list := v.listFiles(ctx, map[string]any{"binding_id": id})
				fetch := v.fetchAttachment(ctx, map[string]any{"binding_id": id, "digest": "sha256:" + h})
				post := v.m.stagePostMessageText(ctx, stagePostIn{BindingID: id, Text: "x", Turn: "none"})
				up := v.uploadFile(ctx, map[string]any{"binding_id": id, "name": "n.txt", "content": "n"})
				if _, refused := decodeObj(t, list)["error"]; refused {
					if fetch != list || up != post {
						t.Errorf("%s on %q: fetch_attachment %s, list_files %s; upload_file %s, post_message %s", name, id, fetch, list, up, post)
					}
					continue
				}
				served++
				if o := okObj(t, "fetch_attachment", fetch); o["content"] != "x" {
					t.Errorf("%s on %q: %s", name, id, fetch)
				}
				if _, refused := decodeObj(t, post)["error"]; refused && up != post {
					t.Errorf("%s on %q: upload_file %s, post_message %s", name, id, up, post)
				}
			}
		}
	}
	check() // before the flip, when post_message answers the fence
	if n := len(storedBlobs(t, bs)); n != 1 {
		t.Fatalf("before the flip %d blobs are stored, want the 1 put there", n)
	}
	v.flip()
	check()
	if served != 8 {
		t.Errorf("%d bindings served, want 8", served)
	}
}

// An upload is recorded: list_files shows it with its author, the room gets
// one line attributed as post_message attributes one, and stage_sync,
// fetch_message and room_events show that line with the file. No turn is
// queued.
func TestStageUploadFile_RecordAndRoomLine(t *testing.T) {
	f, _, _ := newTransferFixture(t)
	_, cursor := f.drain("", 200)
	client := withStageAttribution(context.Background(), StageAttribution{By: "connector", Source: "connector", ClientID: "https://client.example/app",
		Origin: map[string]any{"kind": "oauth-client", "client_id": "https://client.example/app", "label": "client.example"}})
	for _, tc := range []struct {
		ctx    context.Context
		author string
		origin bool
	}{{seat("l"), "claude-web", false}, {client, "connector", true}} {
		name := tc.author + " plan.md"
		up := okObj(t, "upload_file", f.uploadFile(tc.ctx, map[string]any{"binding_id": syncBinding, "name": " " + name + "\n", "content": "# plan " + tc.author, "mime": "text/markdown"}))
		if up["name"] != name || up["mime"] != "text/markdown" || !strings.HasPrefix(up["id"].(string), "file:u-") {
			t.Fatalf("upload = %v", up)
		}
		files := okObj(t, "list_files", f.listFiles(seat("l"), map[string]any{"binding_id": syncBinding}))["files"].([]any)
		row := files[len(files)-1].(map[string]any)
		for _, k := range []string{"id", "name", "size", "digest", "mime"} {
			if row[k] != up[k] {
				t.Errorf("list_files %s = %v, upload_file said %v", k, row[k], up[k])
			}
		}
		origin, _ := row["origin"].(map[string]any)
		if row["author"] != tc.author || row["ts"] != float64(f.clock().Unix()) || row["kind"] != "upload" || (origin != nil) != tc.origin ||
			(tc.origin && origin["label"] != "client.example") {
			t.Errorf("list_files row = %v", row)
		}

		posted := okObj(t, "post_message", f.m.stagePostMessageText(tc.ctx, stagePostIn{BindingID: syncBinding, Text: "x", Turn: "none"}))
		var line, post map[string]any
		for _, l := range f.rooms.LineBodies(f.kroom) {
			switch l.Body["mid"] {
			case up["message_id"]:
				line = l.Body
			case posted["message_id"]:
				post = l.Body
			}
		}
		if line == nil || line["text"] != "uploaded "+name {
			t.Fatalf("the upload's line = %v", line)
		}
		for _, k := range []string{"by", "source", "via", "origin", "session"} {
			if a, b := asJSONValue(t, line[k]), asJSONValue(t, post[k]); fmt.Sprint(a) != fmt.Sprint(b) {
				t.Errorf("line %s = %v, a post's is %v", k, a, b)
			}
		}
		events, next := f.drain(cursor, 200)
		cursor = next
		if len(events) != 2 {
			t.Fatalf("room_events after an upload and a post = %d events", len(events))
		}
		page := f.sync(tc.ctx, map[string]any{"binding_id": syncBinding})
		in, err := stageFetchMessageArgs(json.RawMessage(fmt.Sprintf(`{"binding_id":%q,"message_id":%q}`, syncBinding, up["message_id"])))
		if err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf(`"files": [{"id": %q, "name": %q, "mime": "text/markdown", "size": %v, "digest": %q}]`, up["id"], name, up["size"], up["digest"])
		for tool, got := range map[string]string{"stage_sync": page, "fetch_message": f.m.stageFetchMessageText(tc.ctx, in),
			"room_events": f.roomEvents(tc.ctx, map[string]any{"binding_id": syncBinding, "limit": 200})} {
			if !strings.Contains(got, want) {
				t.Errorf("%s does not show %s: %s", tool, want, got)
			}
		}
	}
}

// The write gates: nothing is stored, recorded or said, and no rate slot is
// spent, when group:stage-writes is not the kernel's, for a guest (even one
// whose binding resolves), for an unattributed caller, for an approval-shaped
// name, and with no store to write to.
func TestStageUploadFile_WriteGates(t *testing.T) {
	f := newStagePostFixture(t, true)
	st, bs := newRoomMetaStore(""), NewBlobStore(t.TempDir())
	wire := func(change func(b *StageBackend)) {
		b := *f.m.stageWiring().Load().b
		b.Files, b.FilesWriter, b.Blobs = roomFilesView{st: st}, roomFilesWriterView{st: st}, bs
		change(&b)
		f.m.SetStageBackend(&b)
	}
	wire(func(*StageBackend) {})
	up := func(name string) string {
		return probeResultText(callStageTool(t, f.url, "upload_file", map[string]any{"binding_id": "CW-0001", "name": name, "content": "secret"}))
	}
	refuse := func(why, name, want string) {
		t.Helper()
		for range stagePostRateMax + 2 { // more than the cap: a refusal spends nothing
			if got := up(name); got != want {
				t.Fatalf("%s: %s, want %s", why, got, want)
			}
		}
		files, _ := st.Files(f.roomID)
		if n := len(storedBlobs(t, bs)); n != 0 || len(files) != 0 || len(f.lines()) != 0 {
			t.Fatalf("%s: wrote %d blobs, %d records, %d lines", why, n, len(files), len(f.lines()))
		}
	}
	f.owns.Store(false)
	refuse("fenced", "a.txt", stageErr(stageImportInProcess, true))
	f.owns.Store(true)
	owner := f.attr.Load()
	f.attr.Store(&StageAttribution{Guest: "guest-1", By: "guest-1", GuestRateMax: 50})
	refuse("guest", "a.txt", stageErr("upload_file is not available on a guest connector", false))
	f.attr.Store(owner)
	refuse("approval name", "approve ap-0a1b2c", stageErr(stageApprovalTextRefusal, false))
	wire(func(b *StageBackend) {
		b.Attribute = func(context.Context) (StageAttribution, bool) { return StageAttribution{}, false }
	})
	refuse("unattributed", "a.txt", stageErr(stageNotReady, true))
	wire(func(b *StageBackend) {
		b.Attribute = func(context.Context) (StageAttribution, bool) { return *f.attr.Load(), true }
	})
	wire(func(b *StageBackend) { b.Blobs = nil })
	refuse("no blob store", "a.txt", stageErr(stageFilesUnwritable, true))
	wire(func(b *StageBackend) { b.FilesWriter = nil })
	refuse("no index writer", "a.txt", stageErr(stageFilesUnwritable, true))
	wire(func(b *StageBackend) { b.Files = stageFilesUnavailable{} })
	refuse("unreadable index", "a.txt", stageErr(stageFilesUnreadable, true))
	wire(func(*StageBackend) {})
	if got := up("a.txt"); !strings.Contains(got, `"message_id": "m-`) {
		t.Fatalf("after the gates opened: %s", got)
	}
	if q := f.turner.queued(); len(q) != 0 {
		t.Errorf("an upload queued %d turns", len(q))
	}
}

// Uploads and posts share one cap per client; another client has its own.
func TestStageUploadFile_RateLimitSharedWithPosts(t *testing.T) {
	f, _, bs := newTransferFixture(t)
	up := func(ctx context.Context, i int) string {
		return f.uploadFile(ctx, map[string]any{"binding_id": syncBinding, "name": fmt.Sprintf("f%d.txt", i), "content": fmt.Sprint(i)})
	}
	post := func(ctx context.Context) string {
		return f.m.stagePostMessageText(ctx, stagePostIn{BindingID: syncBinding, Text: "x", Turn: "none"})
	}
	for i := range stagePostRateMax / 2 {
		okObj(t, "upload_file", up(seat("l"), i))
		okObj(t, "post_message", post(seat("l")))
	}
	before := len(storedBlobs(t, bs))
	if got := decodeObj(t, up(seat("l"), 99)); got["retryable"] != true || !strings.Contains(got["error"].(string), "rate limit: at most 20") {
		t.Errorf("past the cap: %v", got)
	}
	if n := len(storedBlobs(t, bs)); n != before {
		t.Errorf("a rate-limited upload stored a blob")
	}
	if got := post(seat("l")); !strings.Contains(got, "rate limit") {
		t.Errorf("a post past the shared cap = %s", got)
	}
	// A repeat is no way round the cap, and spends a slot under it.
	if got := up(seat("l"), 0); !strings.Contains(got, "rate limit") {
		t.Errorf("a repeat past the cap = %s", got)
	}
	okObj(t, "upload_file", up(dotSeat(), 50))
	f.advance(stagePostRateWindow)
	for range stagePostRateMax {
		okObj(t, "upload_file", up(seat("l"), 0))
	}
	if got := post(seat("l")); !strings.Contains(got, "rate limit") {
		t.Errorf("a post after a cap of repeats = %s", got)
	}
}

// A digest that does not match, content that does not decode, and content
// over the cap store nothing; the mismatch says what did arrive.
func TestStageUploadFile_BadContentStoresNothing(t *testing.T) {
	f, st, bs := newTransferFixture(t)
	lines := len(f.rooms.LineBodies(f.kroom))
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"content": "cut sho", "digest": "sha256:" + sha256Hex("cut short")}, "digest mismatch: the content received is sha256:" + sha256Hex("cut sho") + " (7 bytes); nothing was stored"},
		{map[string]any{"content": "x", "digest": sha256Hex("x")}, "digest must be sha256:"},
		{map[string]any{"content": "not base64!", "encoding": "base64"}, "not standard base64"},
		{map[string]any{"content": "QUI", "encoding": "base64"}, "not standard base64"},
		{map[string]any{"content": "x", "encoding": "hex"}, `encoding must be`},
		{map[string]any{"content": strings.Repeat("x", stageUploadMax+1)}, "file too large: 1048577 bytes, at most 1048576"},
		{map[string]any{"content": "x", "mime": "text/html\r\nX-A: b"}, "mime must be"},
		{map[string]any{"content": "x", "mime": "html"}, "mime must be"},
		{map[string]any{"content": "x", "mime": "text/" + strings.Repeat("x", 300)}, "mime must be"},
	} {
		tc.args["binding_id"], tc.args["name"] = syncBinding, "a.txt"
		got := decodeObj(t, f.uploadFile(seat("l"), tc.args))
		if e, _ := got["error"].(string); !strings.Contains(e, tc.want) || got["retryable"] != false {
			t.Errorf("%.80v: %v, want %q", tc.args, got, tc.want)
		}
	}
	if files, _ := st.Files(f.kroom); len(storedBlobs(t, bs)) != 0 || len(files) != 0 || len(f.rooms.LineBodies(f.kroom)) != lines {
		t.Fatal("a refused upload stored something")
	}
	// The cap itself, as base64, goes in and comes back whole.
	full := bytes.Repeat([]byte{0xff, 0x00, 0x41, 0x80}, stageUploadMax/4)
	up := okObj(t, "upload_file", f.uploadFile(seat("l"), map[string]any{"binding_id": syncBinding, "name": "full.bin",
		"content": base64.StdEncoding.EncodeToString(full), "encoding": "base64"}))
	if got, _ := f.fetchAll(up["digest"].(string), stageFetchLimitMax); !bytes.Equal(got, full) {
		t.Error("the largest upload did not come back whole")
	}
	for _, bad := range []string{`{"binding_id":"x","name":"a"}`, `{"binding_id":"x","content":"a"}`, `{"binding_id":"x","name":"a","content":7}`, `{"binding_id":"x","name":"a","content":"a","mime":null}`} {
		if _, err := stageUploadFileArgs(json.RawMessage(bad)); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

// The same file twice is one record, one line and one blob, whoever repeats
// it; another name or other content is another file; a copy the importer
// recorded is found too; and a repeat puts back a blob that was lost.
func TestStageUploadFile_RepeatIsHarmless(t *testing.T) {
	f, st, bs := newTransferFixture(t)
	imported := RoomFile{ID: "file:old", BlobHash: sha256Hex("old"), Name: "old.txt", Kind: "upload"}
	hidden := RoomFile{ID: "file:hid", BlobHash: sha256Hex("hid"), Name: "hid.txt", Kind: "upload", Meta: []byte(`{"private":true}`)}
	for _, s := range []string{"old", "hid"} {
		if _, _, err := bs.StoreReader(strings.NewReader(s), ""); err != nil {
			t.Fatal(err)
		}
	}
	importFiles(t, st, f.kroom, imported, hidden)
	base := len(f.rooms.LineBodies(f.kroom))
	up := func(ctx context.Context, name, content, mime string) map[string]any {
		return okObj(t, "upload_file", f.uploadFile(ctx, map[string]any{"binding_id": syncBinding, "name": name, "content": content, "mime": mime}))
	}
	counts := func(what string, files, lines, blobs int) {
		t.Helper()
		got, _ := st.Files(f.kroom)
		if len(got) != files+2 || len(f.rooms.LineBodies(f.kroom))-base != lines || len(storedBlobs(t, bs)) != blobs+2 {
			t.Fatalf("%s: %d records, %d lines, %d blobs; want %d, %d, %d", what, len(got)-2, len(f.rooms.LineBodies(f.kroom))-base, len(storedBlobs(t, bs))-2, files, lines, blobs)
		}
	}
	first := up(seat("l"), "a.txt", "one", "text/plain")
	f.advance(time.Hour)
	for _, ctx := range []context.Context{seat("l"), dotSeat()} {
		again := up(ctx, "a.txt", "one", "text/x-other")
		if !strings.Contains(again["summary"].(string), "already in the room") {
			t.Errorf("a repeat = %v", again)
		}
		for _, k := range []string{"id", "name", "size", "digest", "mime", "message_id"} {
			if again[k] != first[k] {
				t.Errorf("a repeat's %s = %v, want the first's %v", k, again[k], first[k])
			}
		}
	}
	counts("repeat", 1, 1, 1)
	if o := up(seat("l"), "b.txt", "one", ""); o["id"] == first["id"] || o["digest"] != first["digest"] {
		t.Errorf("another name = %v", o)
	}
	counts("another name", 2, 2, 1)
	if o := up(seat("l"), "a.txt", "two", ""); o["id"] == first["id"] || o["digest"] == first["digest"] {
		t.Errorf("other content = %v", o)
	}
	counts("other content", 3, 3, 2)
	if o := up(seat("l"), "old.txt", "old", ""); o["id"] != "file:old" || o["size"] != 3.0 || o["message_id"] != nil {
		t.Errorf("an imported copy = %v", o)
	}
	counts("imported copy", 3, 3, 2)
	// A hidden copy is not owned up to: the upload is a new file like any other.
	if o := up(seat("l"), "hid.txt", "hid", ""); o["id"] == "file:hid" || o["message_id"] == nil {
		t.Errorf("a copy of a hidden file = %v", o)
	}
	counts("hidden copy", 4, 4, 2)
	if err := os.Remove(bs.blobPath(sha256Hex("one"))); err != nil {
		t.Fatal(err)
	}
	if o := up(seat("l"), "a.txt", "one", ""); o["id"] != first["id"] {
		t.Errorf("a repeat after the blob was lost = %v", o)
	}
	counts("lost blob", 4, 4, 2)
}

// Names that are paths, hold control characters or line breaks, display as
// another name, or would be hidden by list_files are refused with a reason;
// names that are only odd are kept as given. Nothing lands outside the blob
// store's own digest path.
func TestStageUploadFile_HostileNames(t *testing.T) {
	f, st, bs := newTransferFixture(t)
	for name, want := range map[string]string{
		"": "name required", " \n ": "name required", ".": "not a path", "..": "not a path", "../../etc/passwd": "not a path", "/abs.txt": "not a path",
		`..\up.txt`: "not a path", "a/b.txt": "not a path", "private/x.txt": "not a path",
		"a\x00.txt": "control", "a\nb.txt": "control", "a\x1b[31m.txt": "control", "a\u0085b": "control", "a\u2028b.txt": "control", "cod\u202egnp.exe": "control",
		"private": "hidden from every caller", "Private": "hidden from every caller", ".private": "hidden from every caller", "_PRIVATE": "hidden from every caller",
		strings.Repeat("é", 128): "too long",
	} {
		got := f.uploadFile(seat("l"), map[string]any{"binding_id": syncBinding, "name": name, "content": "x"})
		if o := decodeObj(t, got); o["retryable"] != false || !strings.Contains(fmt.Sprint(o["error"]), want) {
			t.Errorf("name %q: %s, want %q", name, got, want)
		}
	}
	if files, _ := st.Files(f.kroom); len(storedBlobs(t, bs)) != 0 || len(files) != 0 {
		t.Fatal("a refused name stored something")
	}
	kept := []string{"private notes.txt", "..hidden", "C:.txt", "family 👨‍👩‍👧.png", `quo"te'.txt`, "-rf", strings.Repeat("n", stageUploadNameMax)}
	for _, name := range kept {
		if o := okObj(t, "upload_file", f.uploadFile(seat("l"), map[string]any{"binding_id": syncBinding, "name": name, "content": "x"})); o["name"] != name {
			t.Errorf("name %q came back as %q", name, o["name"])
		}
	}
	o := okObj(t, "list_files", f.listFiles(seat("l"), map[string]any{"binding_id": syncBinding}))
	if got := fileNames(t, o); strings.Join(got, "\n") != strings.Join(kept, "\n") {
		t.Errorf("list_files names %q, want %q", got, kept)
	}
	if got := storedBlobs(t, bs); len(got) != 1 || got[0] != bs.blobPath(sha256Hex("x")) {
		t.Errorf("stored files = %v", got)
	}
}

// Uploads at once: one file sent many times is one record and one line, and
// different files all land.
func TestStageUploadFile_Concurrent(t *testing.T) {
	f, st, bs := newTransferFixture(t)
	base := len(f.rooms.LineBodies(f.kroom))
	const n = 24
	var wg sync.WaitGroup
	out := make([]string, 2*n)
	for i := range n {
		// A client each, so the rate cap is not what is tested.
		ctx := clientSeat(fmt.Sprintf("https://client.example/%d", i))
		for j, args := range []map[string]any{
			{"binding_id": syncBinding, "name": "same.txt", "content": "same"},
			{"binding_id": syncBinding, "name": fmt.Sprintf("own-%d.txt", i), "content": fmt.Sprint("own ", i)},
		} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				out[2*i+j] = f.uploadFile(ctx, args)
			}()
		}
	}
	wg.Wait()
	announced := map[any]bool{} // every call for the one file names its one line
	for i, got := range out {
		if o := okObj(t, "upload_file", got); i%2 == 0 {
			announced[o["message_id"]] = true
		}
	}
	files, _ := st.Files(f.kroom)
	if lines := len(f.rooms.LineBodies(f.kroom)) - base; len(announced) != 1 || announced[nil] || len(files) != n+1 || lines != n+1 || len(storedBlobs(t, bs)) != n+1 {
		t.Fatalf("same-file uploads named the lines %v (want 1), %d records, %d lines, %d blobs (want %d each)", announced, len(files), lines, len(storedBlobs(t, bs)), n+1)
	}
	for _, r := range files {
		if data, _ := f.fetchAll("sha256:"+r.BlobHash, 4096); hashBytes(data) != r.BlobHash {
			t.Errorf("%s did not come back whole", r.Name)
		}
	}
}

// A store that fails says so without a path: a blob store that cannot write,
// and an index that cannot, which leaves no line behind.
func TestStageUploadFile_StoreFailures(t *testing.T) {
	f, st, _ := newTransferFixture(t)
	base := len(f.rooms.LineBodies(f.kroom))
	notDir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"binding_id": syncBinding, "name": "a.txt", "content": "x"}
	f.setTransfer(st, NewBlobStore(notDir))
	if got := f.uploadFile(seat("l"), args); got != stageErr(stageFilesUnwritable, true) {
		t.Errorf("a blob store that cannot write = %s", got)
	}
	st.workspaceRoot = t.TempDir()
	st.appendEvent = func(string, string, *EventEnvelope) error { return errors.New("disk full at /somewhere") }
	f.setTransfer(st, NewBlobStore(t.TempDir()))
	if got := f.uploadFile(seat("l"), args); got != stageErr(stageFilesUnwritable, true) {
		t.Errorf("an index that cannot write = %s", got)
	}
	if n := len(f.rooms.LineBodies(f.kroom)); n != base {
		t.Errorf("a failed upload left %d room lines", n-base)
	}
}

// The record is in and its line is not: the call that failed says so as an
// error to retry, and the retry writes the line, once, also when many retries
// arrive at once and when the first call stopped without answering.
func TestStageUploadFile_MissingLineIsWrittenOnRepeat(t *testing.T) {
	f, st, _ := newTransferFixture(t)
	base := len(f.rooms.LineBodies(f.kroom))
	args := map[string]any{"binding_id": syncBinding, "name": "a.txt", "content": "x", "mime": "text/x-first"}
	works := f.rooms.appendEvent
	f.rooms.workspaceRoot = t.TempDir()
	f.rooms.appendEvent = func(string, string, *EventEnvelope) error { return errors.New("disk full at /somewhere") }
	for range 2 {
		if got := f.uploadFile(seat("l"), args); got != stageErr(stageUploadLineUnwritten, true) {
			t.Fatalf("an upload whose line cannot be written = %s", got)
		}
	}
	files, _ := st.Files(f.kroom)
	if n := len(f.rooms.LineBodies(f.kroom)) - base; n != 0 || len(files) != 1 {
		t.Fatalf("after the failure: %d lines, %d records; want 0 and 1", n, len(files))
	}
	f.rooms.workspaceRoot, f.rooms.appendEvent = "", works

	args["mime"] = "text/x-second"
	const n = 16
	var wg sync.WaitGroup
	out := make([]string, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = f.uploadFile(clientSeat(fmt.Sprintf("https://client.example/%d", i)), args)
		}()
	}
	wg.Wait()
	lines := f.rooms.LineBodies(f.kroom)[base:]
	if len(lines) != 1 {
		t.Fatalf("%d repeats at once wrote %d lines, want 1", n, len(lines))
	}
	// The line carries the file as recorded, not as the repeat described it.
	want := fmt.Sprintf(`[{"digest":"sha256:%s","id":%q,"mime":"text/x-first","name":"a.txt","size":1}]`, sha256Hex("x"), files[0].ID)
	if got, _ := json.Marshal(lines[0].Body["files"]); string(got) != want || lines[0].Body["text"] != "uploaded a.txt" {
		t.Errorf("the line = %v, want files %s", lines[0].Body, want)
	}
	for _, got := range out {
		if o := okObj(t, "upload_file", got); o["message_id"] != lines[0].Body["mid"] || o["id"] != files[0].ID {
			t.Errorf("a repeat = %v, want the line %v", o, lines[0].Body["mid"])
		}
	}
	if files, _ = st.Files(f.kroom); len(files) != 1 {
		t.Errorf("the repeats left %d records", len(files))
	}
}

// An upload hidden since is not confirmed to whoever sends it again: the
// answer is a new file's, under an id of its own, which then repeats as any.
func TestStageUploadFile_RepeatOfHiddenUpload(t *testing.T) {
	f, st, _ := newTransferFixture(t)
	args := map[string]any{"binding_id": syncBinding, "name": "a.txt", "content": "x"}
	seen := map[any]bool{}
	for range 3 {
		up := okObj(t, "upload_file", f.uploadFile(seat("l"), args))
		if seen[up["id"]] || seen[up["message_id"]] || !strings.HasPrefix(up["summary"].(string), "uploaded;") {
			t.Fatalf("a repeat of a hidden upload = %v, after %v", up, seen)
		}
		seen[up["id"]], seen[up["message_id"]] = true, true
		if again := okObj(t, "upload_file", f.uploadFile(dotSeat(), args)); again["id"] != up["id"] || again["message_id"] != up["message_id"] {
			t.Fatalf("a repeat = %v, want %v", again, up)
		}
		o := okObj(t, "list_files", f.listFiles(seat("l"), map[string]any{"binding_id": syncBinding}))
		if o["total"] != 1.0 || o["files"].([]any)[0].(map[string]any)["id"] != up["id"] {
			t.Fatalf("list_files = %v, want %v alone", o, up["id"])
		}
		importFiles(t, st, f.kroom, RoomFile{ID: up["id"].(string) + "/mark", BlobHash: sha256Hex("x"), Name: "m", Kind: "rendition", Meta: []byte(`{"deleted":true}`)})
	}
}

// upload_file slides the binding, as post_message does; fetch_attachment,
// as its description says, does not.
func TestStageFileTransfer_BindingRefresh(t *testing.T) {
	f, _, _ := newTransferFixture(t)
	lastUse := func() time.Time {
		b, _ := f.table().Resolve(syncBinding, ConnectorBindingCaller{})
		return b.LastUsedAt
	}
	before := lastUse()
	f.advance(10 * time.Minute)
	up := okObj(t, "upload_file", f.uploadFile(seat("l"), map[string]any{"binding_id": syncBinding, "name": "a.txt", "content": "x"}))
	slid := lastUse()
	if !slid.Equal(f.clock()) || slid.Equal(before) {
		t.Errorf("upload_file left the binding's last use at %v, want %v", slid, f.clock())
	}
	f.advance(10 * time.Minute)
	okObj(t, "fetch_attachment", f.fetchAttachment(seat("l"), map[string]any{"binding_id": syncBinding, "digest": up["digest"]}))
	if got := lastUse(); !got.Equal(slid) {
		t.Errorf("fetch_attachment moved the binding's last use from %v to %v", slid, got)
	}
}

// Text that JSON decoding would change (half a surrogate pair, bytes that are
// not UTF-8) is refused, over the wire too; whole pairs, a U+FFFD sent as one
// and an escaped backslash before a u are stored as sent.
func TestStageUploadFile_BrokenText(t *testing.T) {
	for raw, broken := range map[string]bool{
		`"\ud83d"`: true, `"\uDE42"`: true, `"a\ud83db"`: true, `"\ud83d\u0041"`: true, `"\ud83d\ud83d\ude42"`: true, `"\ude42\ud83d"`: true,
		`"\ud83d\\ude42"`: true, `"\\\ud83d"`: true, "\"\xff\"": true, "\"\xed\xa0\xbd\"": true,
		`"\ud83d\ude42"`: false, `"\uD83D\uDE42\ud83d\ude42"`: false, `"🙂"`: false, `"\ufffd"`: false, `"` + "\uFFFD" + `"`: false,
		`"\\ud83d"`: false, `"\u0000\n\"\\"`: false, `""`: false,
	} {
		if got := stageJSONStringBroken([]byte(raw)); got != broken {
			t.Errorf("%q broken = %v, want %v", raw, got, broken)
		}
	}
	f := newStagePostFixture(t, true)
	st, bs := newRoomMetaStore(""), NewBlobStore(t.TempDir())
	b := *f.m.stageWiring().Load().b
	b.Files, b.FilesWriter, b.Blobs = roomFilesView{st: st}, roomFilesWriterView{st: st}, bs
	f.m.SetStageBackend(&b)
	up := func(content, encoding string) string {
		return probeResultText(callStageToolRaw(t, f.url, "upload_file", `{"binding_id":"CW-0001","name":"a.txt","content":`+content+`,"encoding":"`+encoding+`"}`))
	}
	if got := decodeObj(t, up(`"a\ud83d"`, "text")); got["retryable"] != false || !strings.Contains(fmt.Sprint(got["error"]), `encoding="base64"`) {
		t.Errorf("half a pair = %v", got)
	}
	if n := len(storedBlobs(t, bs)); n != 0 || len(f.lines()) != 0 {
		t.Errorf("refused text left %d blobs, %d lines", n, len(f.lines()))
	}
	for content, want := range map[string]string{`"\ud83d\ude42"`: "🙂", `"\ufffd"`: "\uFFFD", `"` + "\uFFFD!" + `"`: "\uFFFD!"} {
		if o := okObj(t, "upload_file", up(content, "text")); o["digest"] != "sha256:"+sha256Hex(want) {
			t.Errorf("%s = %v, want the digest of %q", content, o, want)
		}
	}
}

// A blob cut short on disk is not served as the file, and sending the file
// again puts it back whole.
func TestStageFileTransfer_TruncatedBlob(t *testing.T) {
	f, st, bs := newTransferFixture(t)
	args := map[string]any{"binding_id": syncBinding, "name": "a.txt", "content": "whole file"}
	up := okObj(t, "upload_file", f.uploadFile(seat("l"), args))
	hash := sha256Hex("whole file")
	// Another record of the same content, with no size, does not excuse it.
	importFiles(t, st, f.kroom, RoomFile{ID: "file:v", BlobHash: hash, Name: "v.txt", Kind: "rendition"})
	fetch := func() string {
		return f.fetchAttachment(seat("l"), map[string]any{"binding_id": syncBinding, "digest": up["digest"]})
	}
	if err := os.Truncate(bs.blobPath(hash), 5); err != nil {
		t.Fatal(err)
	}
	if got := fetch(); got != stageErr("the file is listed, but its contents cannot be read right now", true) {
		t.Errorf("a truncated blob = %s", got)
	}
	if again := okObj(t, "upload_file", f.uploadFile(seat("l"), args)); again["id"] != up["id"] {
		t.Errorf("a repeat = %v", again)
	}
	if o := okObj(t, "fetch_attachment", fetch()); o["content"] != "whole file" || o["more"] != false {
		t.Errorf("after the repeat = %v", o)
	}
}

// What the server wires: the process's blob store, and a writer over the one
// metadata store list_files reads. The bytes are kept with a neutral content
// type, whatever mime the seat gave, and the record survives a replay.
func TestStageFileTransfer_ServerWiring(t *testing.T) {
	s := NewServerForStageFilesTest(t, "file-transfer-test-key")
	b := s.newStageEmptyBackend()
	if b.Blobs == nil || b.Blobs != s.BlobStore() || b.FilesWriter == nil {
		t.Fatalf("backend blobs %v, writer %v", b.Blobs, b.FilesWriter)
	}
	if b := (&Server{cfg: s.cfg}).newStageEmptyBackend(); b.Blobs != nil || b.FilesWriter != nil {
		t.Errorf("a server with no stores wires blobs %v, writer %v", b.Blobs, b.FilesWriter)
	}
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	f.flip()
	fb := *f.m.stageWiring().Load().b
	fb.Files, fb.FilesWriter, fb.Blobs = b.Files, b.FilesWriter, b.Blobs
	f.m.SetStageBackend(&fb)
	up := okObj(t, "upload_file", f.uploadFile(seat("l"), map[string]any{"binding_id": syncBinding, "name": "p.html", "content": "<p>", "mime": "text/html"}))
	entries, err := s.BlobStore().List()
	if err != nil || len(entries) != 1 || "sha256:"+entries[0].Hash != up["digest"] || entries[0].ContentType != "application/octet-stream" {
		t.Errorf("blob manifest = %+v, %v", entries, err)
	}
	replayed, err := openServerRoomMeta(s.cfg.WorkspaceRoot)
	if err != nil {
		t.Fatal(err)
	}
	if files, err := replayed.Files(f.kroom); err != nil || len(files) != 1 || files[0].ID != up["id"] || files[0].ContentType != "text/html" {
		t.Errorf("after a restart the index holds %+v, %v", files, err)
	}
}

// tools/list shows both on the stage set with their schemas: fetch_attachment
// read-only, upload_file not.
func TestStageFileTransfer_ToolsList(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	got := map[string]*mcp.Tool{}
	for _, tl := range listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))) {
		got[tl.Name] = tl
	}
	for name, want := range map[string]struct {
		readOnly bool
		input    string
	}{
		"fetch_attachment": {true, `{"properties":{"binding_id":{"title":"Binding Id","type":"string"},"digest":{"title":"Digest","type":"string"},"limit":{"default":32768,"title":"Limit","type":"integer"},"offset":{"default":0,"title":"Offset","type":"integer"}},"required":["binding_id","digest"],"title":"fetch_attachmentArguments","type":"object"}`},
		"upload_file":      {false, `{"properties":{"binding_id":{"title":"Binding Id","type":"string"},"content":{"title":"Content","type":"string"},"digest":{"default":"","title":"Digest","type":"string"},"encoding":{"default":"text","title":"Encoding","type":"string"},"mime":{"default":"","title":"Mime","type":"string"},"name":{"title":"Name","type":"string"}},"required":["binding_id","name","content"],"title":"upload_fileArguments","type":"object"}`},
	} {
		tool := got[name]
		if tool == nil {
			t.Fatalf("%s is not listed for the stage set", name)
		}
		if a := tool.Annotations; a == nil || a.ReadOnlyHint != want.readOnly || a.DestructiveHint == nil || *a.DestructiveHint {
			t.Errorf("%s annotations = %+v", name, a)
		}
		b, _ := json.Marshal(asJSONValue(t, tool).(map[string]any)["inputSchema"])
		if string(b) != want.input {
			t.Errorf("%s inputSchema = %s\nwant %s", name, b, want.input)
		}
	}
	// The numbers in the descriptions are the constants.
	if d := got["fetch_attachment"].Description; !strings.Contains(d, fmt.Sprintf("default %d, %d to %d", stageFetchLimit, stageFetchLimitMin, stageFetchLimitMax)) {
		t.Errorf("fetch_attachment description = %s", d)
	}
	if d := got["upload_file"].Description; !strings.Contains(d, fmt.Sprintf("%d bytes", stageUploadMax)) || !strings.Contains(d, "cannot be uploaded in parts") {
		t.Errorf("upload_file description = %s", d)
	}
}
