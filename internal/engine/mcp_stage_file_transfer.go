// mcp_stage_file_transfer.go — native fetch_attachment and upload_file on the
// scoped "stage" tool set: the bytes of the files list_files lists
// (mcp_stage_files.go), out of and into the blob store.
//
// The Python connector had a fetch_attachment (it read the file from disk
// behind a private-file gate of its own) and no upload_file. Neither's
// tools/list entry was captured, so arguments and results are the kernel's
// own, in the style of list_files.
//
// fetch_attachment. A digest is served only if list_files would show it to
// this caller in the bound room now: the binding resolves the same way, and
// the digest is looked up in the same visible list (stageVisibleFiles). Any
// other well-formed digest (a hidden file's, another room's, one the store
// holds for something else, one that does not exist) gets one refusal, given
// before the blob store is asked, so it confirms nothing. Bytes come in
// pages read at an offset; the blob is never loaded whole and not re-hashed
// here: the caller hashes the pages it joined. It is a read, as list_files.
//
// upload_file is a write, behind post_message's gates in post_message's
// order: the binding (which it slides), the arguments, attribution, the
// guest rule (a guest cannot upload), the group:stage-writes fence, the
// approval-shaped refusal, then the rate cap, which it shares with
// post_message because it too puts a line in the room. It writes, in order:
//  1. the bytes, to the blob store under their digest;
//  2. a record in the room's files index, with the author fields a posted
//     line carries, so list_files shows it;
//  3. a line in the room's signed log, attributed as post_message attributes
//     one, with the file and its digest in `files` (the key stage_sync,
//     fetch_message and room_events already show), so a client that follows
//     the room can fetch it without asking list_files.
//
// The same content under the same name is one file: a repeat answers with the
// file as recorded and its line's message_id, and writes no second record or
// line. It does write a line that is missing, because a call can fail between
// 2 and 3 (it then answers a retryable error). A record hidden from
// list_files is not a file to repeat: the upload is then a new one, with an
// id of its own.
package engine

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// fetch_attachment's page size, in bytes of the file. A page is one tool
	// result, which the client's model may have to read, so the default is
	// small and the cap is for clients that join pages in code.
	stageFetchLimit    = 32 << 10
	stageFetchLimitMax = 256 << 10
	// The floor is one whole UTF-8 character, so a page that drops a cut
	// character still moves on.
	stageFetchLimitMin = utf8.UTFMax

	// stageUploadMax caps one upload's decoded bytes. The content is one JSON
	// string in one MCP call: held in memory several times over (body,
	// arguments, decoded bytes) and usually written out by a model. 1 MiB
	// covers documents, code and small images; base64 makes it 1.4 MB on the
	// wire.
	stageUploadMax     = 1 << 20
	stageUploadNameMax = 255 // bytes

	stageEncodingText   = "text"
	stageEncodingBase64 = "base64"

	stageFilesUnreadable = "the room's files cannot be read right now"
	stageFilesUnwritable = "files cannot be stored right now; nothing was recorded"
	// An upload whose record is in and whose room line is not.
	stageUploadLineUnwritten = "the file was stored, but the room line about it could not be written; send the same upload again to write it"
)

const stageFetchAttachmentDescription = "Read a file of the bound room by its `digest` from list_files (sha256:...), a page at a time. Serves only a\n" +
	"    file list_files shows you in this room now. Read-only: it changes nothing (it does not even refresh the\n" +
	"    binding).\n" +
	"    `offset` (default 0) and `limit` (default 32768, 4 to 262144) are in bytes of the file. To read it all, call\n" +
	"    again with offset=next_offset while `more` is true, and join the pages in order. Each page says its own\n" +
	"    `encoding`: \"text\" (content is the text itself) or \"base64\" (content is base64 of the bytes, used when the\n" +
	"    page is not UTF-8 text). A page may be a few bytes under limit, so as not to cut a character in two.\n" +
	"    To check the file arrived whole, compare the sha256 of the joined bytes with `digest`.\n" +
	"    Output JSON: {id, name, mime, digest, size, offset, bytes, next_offset, more, encoding, content}: `size` is\n" +
	"    the whole file, `bytes` this page."

const stageUploadFileDescription = "Put a file into the bound room. Its bytes are stored under their sha256 digest, list_files shows it, and the\n" +
	"    room gets one line from you saying so (\"uploaded <name>\", with the file attached). It never wakes Cog; use\n" +
	"    post_message to ask for something about it.\n" +
	"    `content` is the text itself (encoding=\"text\", the default) or standard base64 (encoding=\"base64\"). At most\n" +
	"    1048576 bytes once decoded, in one call: a larger file cannot be uploaded in parts here.\n" +
	"    `name` is a plain file name, not a path. `mime` is optional (guessed from the name). Pass the `digest` you\n" +
	"    expect (sha256:...) and a mismatch stores nothing.\n" +
	"    The same content under the same name again is harmless: you get the file already there.\n" +
	"    Each upload, a repeat too, counts toward post_message's rate limit. Not available on a guest connector.\n" +
	"    Output JSON: {id, name, size, digest, mime, message_id, summary}: `message_id` is the room line's, null when\n" +
	"    the file already there did not come from upload_file."

// registerStageFileTransferTools adds fetch_attachment and upload_file.
// Called from registerStageTools.
func (m *MCPServer) registerStageFileTransferTools() {
	addScopedRawTool(m, &mcp.Tool{
		Name:        "fetch_attachment",
		Title:       "Read a room file",
		Description: stageFetchAttachmentDescription,
		Annotations: &mcp.ToolAnnotations{Title: "Read a room file", ReadOnlyHint: true, DestructiveHint: stageBool(false)},
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "fetch_attachmentArguments",
			Properties: map[string]*jsonschema.Schema{
				"binding_id": {Type: "string", Title: "Binding Id"},
				"digest":     {Type: "string", Title: "Digest"},
				"offset":     {Type: "integer", Title: "Offset", Default: json.RawMessage("0")},
				"limit":      {Type: "integer", Title: "Limit", Default: json.RawMessage(fmt.Sprint(stageFetchLimit))},
			},
			Required: []string{"binding_id", "digest"},
		},
		OutputSchema: stageTextOutputSchema("fetch_attachment"),
	}, stageRawText(stageFetchAttachmentArgs, m.stageFetchAttachmentText))

	addScopedRawTool(m, &mcp.Tool{
		Name:        "upload_file",
		Title:       "Upload a file to the room",
		Description: stageUploadFileDescription,
		Annotations: &mcp.ToolAnnotations{Title: "Upload a file to the room", ReadOnlyHint: false, DestructiveHint: stageBool(false)},
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "upload_fileArguments",
			Properties: map[string]*jsonschema.Schema{
				"binding_id": {Type: "string", Title: "Binding Id"},
				"name":       {Type: "string", Title: "Name"},
				"content":    {Type: "string", Title: "Content"},
				"encoding":   {Type: "string", Title: "Encoding", Default: json.RawMessage(`"text"`)},
				"mime":       {Type: "string", Title: "Mime", Default: json.RawMessage(`""`)},
				"digest":     {Type: "string", Title: "Digest", Default: json.RawMessage(`""`)},
			},
			Required: []string{"binding_id", "name", "content"},
		},
		OutputSchema: stageTextOutputSchema("upload_file"),
	}, stageRawText(stageUploadFileArgs, m.stageUploadFileText))
}

// ─── fetch_attachment ────────────────────────────────────────────────────

type stageFetchAttachmentIn struct {
	BindingID, Digest string
	Offset            int64
	Limit             int
}

// stageFetchAttachmentArgs is FastMCP's handling of
// fetch_attachment(binding_id: str, digest: str, offset: int = 0,
// limit: int = 32768), then offset to 0 or more and limit clamped to
// 4..262144 (0 is the default, as list_files).
func stageFetchAttachmentArgs(raw json.RawMessage) (stageFetchAttachmentIn, error) {
	in := stageFetchAttachmentIn{Limit: stageFetchLimit}
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	if in.BindingID, err = stageStrArg(args, "binding_id", nil); err != nil {
		return in, err
	}
	if in.Digest, err = stageStrArg(args, "digest", nil); err != nil {
		return in, err
	}
	if o, ok := args["offset"]; ok {
		if in.Offset, err = stageLaxNat(o, maxRoomFileSize); err != nil {
			return in, fmt.Errorf("offset: %v", err)
		}
	}
	if l, ok := args["limit"]; ok {
		n, err := stageLaxNat(l, stageFetchLimitMax)
		if err != nil {
			return in, fmt.Errorf("limit: %v", err)
		}
		if !stagePyIntIsZero(l) {
			in.Limit = max(stageFetchLimitMin, int(n))
		}
	}
	return in, nil
}

// stageFetchAttachmentText is fetch_attachment's body.
func (m *MCPServer) stageFetchAttachmentText(ctx context.Context, in stageFetchAttachmentIn) string {
	w := m.stageReady()
	if w == nil {
		return stageErr(stageNotReady, true)
	}
	binding, errText := w.b.Bindings.ResolveStageBinding(ctx, in.BindingID)
	if errText != "" {
		return stageErr(errText, false)
	}
	// No touch: fetch_attachment is a read, as list_files.
	hash, ok := parseSHA256Digest(strings.TrimFunc(in.Digest, pyIsSpace))
	if !ok {
		return stageErr("digest must be sha256:<64 hex characters>, as list_files gives it", false)
	}
	_, shown, err := w.roomFiles(binding.RoomID)
	if err != nil {
		return stageErr(stageFilesUnreadable, true)
	}
	i := slices.IndexFunc(shown, func(f RoomFile) bool { return f.BlobHash == hash })
	if i < 0 {
		return stageErr("no file with digest sha256:"+hash+" in this room; list_files shows the files there are", false)
	}
	f := shown[i]
	page, offset, size, err := stageReadPage(w.b.Blobs, hash, in.Offset, in.Limit)
	if err == nil && stageSizeWrong(shown, hash, size) {
		err = fmt.Errorf("the blob holds %d bytes, not the size on record", size)
	}
	if err != nil {
		slog.Warn("stage: fetch_attachment could not read a listed file's blob", "digest", hash[:12], "err", err)
		return stageErr("the file is listed, but its contents cannot be read right now", true)
	}
	next := offset + int64(len(page))
	encoding, content := stageEncodingText, string(page)
	if !utf8.Valid(page) || bytes.IndexByte(page, 0) >= 0 {
		encoding, content = stageEncodingBase64, base64.StdEncoding.EncodeToString(page)
	}
	o := pyObj{}
	if f.ID != "" {
		o = append(o, pyKV{"id", f.ID})
	}
	return pyJSON(append(o, pyKV{"name", f.Name}, pyKV{"mime", f.ContentType}, pyKV{"digest", "sha256:" + hash},
		pyKV{"size", size}, pyKV{"offset", offset}, pyKV{"bytes", len(page)}, pyKV{"next_offset", next},
		pyKV{"more", next < size}, pyKV{"encoding", encoding}, pyKV{"content", content}))
}

// roomFiles is the room's files, all of them and those list_files shows;
// none when the backend has no index.
func (w *stageWiring) roomFiles(roomID string) (all, shown []RoomFile, err error) {
	if w.b.Files == nil {
		return nil, nil, nil
	}
	if all, err = w.b.Files.Files(roomID); err != nil {
		return nil, nil, err
	}
	shown, _ = stageVisibleFiles(all)
	return all, shown, nil
}

// stageSizeWrong reports whether the files with this digest have sizes on
// record and none is size: the blob was cut short. A record with no size (an
// imported one may have none) says nothing.
func stageSizeWrong(files []RoomFile, hash string, size int64) bool {
	wrong := false
	for _, f := range files {
		if f.BlobHash == hash && f.Size > 0 {
			if f.Size == size {
				return false
			}
			wrong = true
		}
	}
	return wrong
}

// stageReadPage reads up to limit bytes of a blob at offset, and only those.
// at is the offset read from: offset, or the blob's size when offset is past
// it. A UTF-8 character cut by the page's end is left to the next page.
func stageReadPage(blobs *BlobStore, hash string, offset int64, limit int) (page []byte, at, size int64, err error) {
	if blobs == nil {
		return nil, 0, 0, errors.New("no blob store")
	}
	f, err := blobs.Open(hash)
	if err != nil {
		return nil, 0, 0, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, 0, 0, err
	}
	size = info.Size()
	at = min(offset, size)
	page = make([]byte, min(int64(limit), size-at))
	if _, err := io.ReadFull(io.NewSectionReader(f, at, int64(len(page))), page); err != nil {
		return nil, 0, 0, err
	}
	if at+int64(len(page)) < size {
		page = page[:len(page)-stageCutRune(page)]
	}
	return page, at, size, nil
}

// stageCutRune is how many bytes at the end of p are the start of a UTF-8
// character whose rest is missing: 0 to 3.
func stageCutRune(p []byte) int {
	for n := 1; n < utf8.UTFMax && n <= len(p); n++ {
		tail := p[len(p)-n:]
		if utf8.RuneStart(tail[0]) {
			if utf8.FullRune(tail) {
				return 0
			}
			return n
		}
	}
	return 0
}

// ─── upload_file ─────────────────────────────────────────────────────────

type stageUploadFileIn struct {
	BindingID, Name, Content, Encoding, Mime, Digest string
	// ContentBroken is set when Content is not what was sent: decoding the
	// JSON string put U+FFFD where it held no character (stageJSONStringBroken).
	ContentBroken bool
}

// stageUploadFileArgs is FastMCP's handling of upload_file(binding_id: str,
// name: str, content: str, encoding: str = "text", mime: str = "",
// digest: str = "").
func stageUploadFileArgs(raw json.RawMessage) (stageUploadFileIn, error) {
	var in stageUploadFileIn
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	text, empty := stageEncodingText, ""
	for _, a := range []struct {
		name string
		to   *string
		def  *string
	}{
		{"binding_id", &in.BindingID, nil}, {"name", &in.Name, nil}, {"content", &in.Content, nil},
		{"encoding", &in.Encoding, &text}, {"mime", &in.Mime, &empty}, {"digest", &in.Digest, &empty},
	} {
		if *a.to, err = stageStrArg(args, a.name, a.def); err != nil {
			return in, err
		}
	}
	in.ContentBroken = stageJSONStringBroken(args["content"])
	return in, nil
}

// stageJSONStringBroken reports whether raw, a valid JSON string, holds what
// encoding/json silently decodes to U+FFFD: a \u escape of half a UTF-16
// surrogate pair, or bytes that are not UTF-8. A U+FFFD that was sent as one,
// escaped or not, is not broken.
func stageJSONStringBroken(raw []byte) bool {
	unit := func(i int) uint64 { // the \uXXXX escape at i, 0 when there is none
		if i+6 > len(raw) || raw[i] != '\\' || raw[i+1] != 'u' {
			return 0
		}
		u, _ := strconv.ParseUint(string(raw[i+2:i+6]), 16, 16)
		return u
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '\\' {
			continue
		}
		switch u := unit(i); {
		case u >= 0xDC00 && u <= 0xDFFF:
			return true
		case u >= 0xD800 && u <= 0xDBFF:
			if low := unit(i + 6); low < 0xDC00 || low > 0xDFFF {
				return true
			}
			i += 11
		default:
			i++ // the escaped character, which may be a backslash
		}
	}
	return !utf8.Valid(raw)
}

// stageUploadNameErr is why name cannot be a file's name, "" when it can. A
// bad name is refused, not rewritten: the file would come back under a name
// the caller did not give.
func stageUploadNameErr(name string) string {
	switch {
	case name == "":
		return "name required"
	case len(name) > stageUploadNameMax:
		return fmt.Sprintf("name too long (max %d bytes)", stageUploadNameMax)
	case strings.ContainsAny(name, `/\`) || name == "." || name == "..":
		return "name must be a plain file name, not a path"
	case strings.ContainsFunc(name, func(r rune) bool {
		// Line breaks, and the marks that make a name display as another.
		return unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp, unicode.Bidi_Control)
	}):
		return "name must not hold control characters"
	case stageFileNamePrivate(name):
		return fmt.Sprintf("a file named %s is hidden from every caller, you included; choose another name", pyRepr(name))
	}
	return ""
}

// stageUploadMime is the mime an upload is recorded with: the caller's, or
// one guessed from the name (text/plain for text the name says nothing of).
func stageUploadMime(given, name, encoding string) (string, bool) {
	if given == "" {
		guess := ContentTypeFromExt(name)
		if guess == "application/octet-stream" && encoding == stageEncodingText {
			guess = "text/plain"
		}
		return guess, true
	}
	mt, _, err := mime.ParseMediaType(given)
	return given, err == nil && strings.Contains(mt, "/") && len(given) <= 255 &&
		!strings.ContainsFunc(given, func(r rune) bool { return r < ' ' || r > '~' })
}

// stageUploadIDPrefix starts the id of every file upload_file records.
const stageUploadIDPrefix = "file:u-"

// stageUploadID is an upload's id in the files index. It is fixed by the
// content and the name, so two calls with the same file, at once or years
// apart, are one record. n is 0, or how many records of the file are hidden.
func stageUploadID(hash, name string, n int) string {
	key := hash + "\x00" + name
	if n > 0 {
		key += "\x00" + strconv.Itoa(n)
	}
	return stageUploadIDPrefix + sha256Hex(key)[:32]
}

// stageIsUploadRecord reports whether upload_file recorded f. The importer's
// uploads are "file:" and the short id the Python Stage gave.
func stageIsUploadRecord(f RoomFile) bool {
	rest, ok := strings.CutPrefix(f.ID, stageUploadIDPrefix)
	return ok && len(rest) == 32 && !strings.Contains(rest, "/")
}

// stageUploadFileText is upload_file's body (see the file header for the
// order of its checks).
func (m *MCPServer) stageUploadFileText(ctx context.Context, in stageUploadFileIn) string {
	w := m.stageReady()
	if w == nil {
		return stageErr(stageNotReady, true)
	}
	b := w.b
	binding, errText := b.Bindings.ResolveStageBinding(ctx, in.BindingID)
	if errText != "" {
		return stageErr(errText, false)
	}
	w.touch(ctx, in.BindingID, binding) // as post_message: _room slides the binding first

	name := strings.TrimFunc(in.Name, pyIsSpace)
	if e := stageUploadNameErr(name); e != "" {
		return stageErr(e, false)
	}
	content := []byte(in.Content)
	switch in.Encoding {
	case stageEncodingText:
		if in.ContentBroken {
			return stageErr(`content holds half a surrogate pair or a byte that is not UTF-8, which text cannot carry unchanged; send the bytes with encoding="base64"; nothing was stored`, false)
		}
	case stageEncodingBase64:
		var err error
		if content, err = base64.StdEncoding.DecodeString(in.Content); err != nil {
			return stageErr("content is not standard base64 (padded, + and /); nothing was stored", false)
		}
	default:
		return stageErr(`encoding must be "text" or "base64"`, false)
	}
	if len(content) > stageUploadMax {
		return stageErr(fmt.Sprintf("file too large: %d bytes, at most %d in one call; nothing was stored", len(content), stageUploadMax), false)
	}
	mimeType, ok := stageUploadMime(strings.TrimFunc(in.Mime, pyIsSpace), name, in.Encoding)
	if !ok {
		return stageErr("mime must be a media type such as text/markdown", false)
	}
	hash := hashBytes(content)
	if want := strings.TrimFunc(in.Digest, pyIsSpace); want != "" {
		wantHash, ok := parseSHA256Digest(want)
		if !ok {
			return stageErr("digest must be sha256:<64 hex characters>", false)
		}
		if wantHash != hash {
			return stageErr(fmt.Sprintf("digest mismatch: the content received is sha256:%s (%d bytes); nothing was stored", hash, len(content)), false)
		}
	}

	a, ok := b.Attribute(ctx)
	if !ok {
		return stageErr(stageNotReady, true)
	}
	if a.Guest != "" {
		// A guest never resolves a binding today (ResolveStageBinding); this
		// holds if it ever does.
		return stageErr("upload_file is not available on a guest connector", false)
	}
	// The write fence, as post_message: nothing below writes unless the
	// kernel owns stage writes.
	if !b.KernelMayWrite(StageWritesSubject) {
		return stageErr(stageImportInProcess, true)
	}
	if stageApprovalShaped(name) {
		return stageErr(stageApprovalTextRefusal, false)
	}
	if b.Blobs == nil || b.FilesWriter == nil {
		return stageErr(stageFilesUnwritable, true)
	}
	files, shown, err := w.roomFiles(binding.RoomID)
	if err != nil {
		return stageErr(stageFilesUnreadable, true)
	}
	// A repeat counts too, as a repeated post does.
	if !w.posts.allow(a.stageRateKey(), a.stageRateCap()) {
		return stageErr(fmt.Sprintf("rate limit: at most %d posts and uploads per %ds from this client; try again shortly",
			a.stageRateCap(), int(stagePostRateWindow/time.Second)), true)
	}

	// The blob store's own content type is what GET /v1/blobs/{digest} serves
	// the bytes as, from the kernel's origin, so a seat does not choose it.
	// The type given here is the files index's alone. For a file already
	// listed this puts back a blob that was lost or cut short.
	if _, _, err := b.Blobs.StoreReaderVerified(bytes.NewReader(content), hash, "application/octet-stream"); err != nil {
		slog.Warn("stage: upload_file could not store a blob", "digest", hash[:12], "err", err)
		return stageErr(stageFilesUnwritable, true)
	}
	now, stamp := w.now(), a.stageStamp(binding.Session, b.callsigns())
	var rec RoomFile
	added := false
	if i := slices.IndexFunc(shown, func(f RoomFile) bool { return f.BlobHash == hash && f.Name == name }); i >= 0 {
		rec = shown[i]
	} else {
		// No listed record is this file, so one with its id is hidden. It is
		// not owned up to: the upload takes the next id, a new file like any.
		id := stageUploadID(hash, name, 0)
		for n := 1; slices.ContainsFunc(files, func(f RoomFile) bool { return f.ID == id }); n++ {
			id = stageUploadID(hash, name, n)
		}
		// The record the index keeps beside the file, with the keys list_files
		// reads (ts, by, origin) as the line has them.
		meta := map[string]any{"id": id, "name": name, "mime": mimeType, "size": len(content), "ts": now.Unix(),
			"by": a.By, "source": a.Source, "stamp": stamp}
		if a.Origin != nil {
			meta["origin"] = a.Origin
		}
		metaJSON, err := json.Marshal(meta)
		if err != nil {
			return stageErr(stageFilesUnwritable, true)
		}
		rec, added, err = b.FilesWriter.AddFileOnce(binding.RoomID, RoomFile{ID: id, BlobHash: hash, Name: name, Kind: "upload",
			ContentType: mimeType, Size: int64(len(content)), Meta: metaJSON}, a.By, "upload_file")
		if err != nil {
			slog.Warn("stage: upload_file could not record a file", "digest", hash[:12], "err", err)
			return stageErr(stageFilesUnwritable, !errors.Is(err, ErrRoomMetaInvalid))
		}
	}
	const already = "already in the room under this name; no new file was recorded"
	if !stageIsUploadRecord(rec) {
		return stageUploadResult(rec, len(content), "", already) // imported: no line of upload_file's is owed
	}

	// The record is in; its line may not be, on a repeat too: an earlier call
	// may have failed or stopped right here.
	line := a.stageLineBody("m-"+stageRandHex(4), "uploaded "+rec.Name, binding.Session, stamp)
	line["files"] = []any{map[string]any{"id": rec.ID, "name": rec.Name, "mime": rec.ContentType, "size": len(content), "digest": "sha256:" + hash}}
	mid, wrote, err := b.Rooms.AppendStageFileLine(binding.RoomID, rec.ID, line, now, RoomCaller{Admin: true})
	if err != nil {
		slog.Warn("stage: upload_file recorded a file but not its room line", "file", rec.ID, "err", err)
		return stageErr(stageUploadLineUnwritten, true)
	}
	switch {
	case added:
		return stageUploadResult(rec, len(content), mid, "uploaded; list_files shows it, and the room has a line about it")
	case wrote:
		return stageUploadResult(rec, len(content), mid, already+"; the room line it lacked was written")
	}
	return stageUploadResult(rec, len(content), mid, already)
}

// stageUploadResult is upload_file's answer about a recorded file. size is
// the content's: an imported record may have none.
func stageUploadResult(f RoomFile, size int, mid, summary string) string {
	var id, message any
	if f.ID != "" {
		id = f.ID
	}
	if mid != "" {
		message = mid
	}
	return pyJSON(pyObj{{"id", id}, {"name", f.Name}, {"size", size}, {"digest", "sha256:" + f.BlobHash},
		{"mime", f.ContentType}, {"message_id", message}, {"summary", summary}})
}
