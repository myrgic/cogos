// mcp_stage_files.go — native list_files on the scoped "stage" tool set.
//
// The Python Stage kept each room's uploads (room.files) and artifacts
// (artifacts/<room>/<id>/) on disk. The importer copied those folders into
// the blob store and recorded, per room, which blobs belong to it: the room
// metadata store's files index (room_meta.go, RoomFile). list_files reads
// that index for the bound room. No FastMCP tools/list entry or result was
// captured for a files tool, so the arguments and result are the kernel's
// own, in the style of read_board: a str result (stageTextResult) holding
// Python json.dumps text (pyJSON), FastMCP-lax arguments.
//
// Visibility is stage_sync's and read_board's, exactly: the binding must
// resolve for the caller (ResolveStageBinding: not a guest, not archived, not
// a private room this seat was not handed, the mapped kernel room exists),
// with the same refusal texts byte for byte.
//
// list_files is a read. It does not slide the binding, records no board
// digest, and writes no line, item, metadata change or ledger event. It
// returns no file contents.
//
// Blobs. GET /v1/blobs/{digest} is gated by the blocks:read grant scope
// (isBlockStoreReadRequest), not by room: any holder of that scope reads any
// blob by digest. So list_files gives each file's content digest only, never
// a blob path or URL. fetch_attachment (mcp_stage_file_transfer.go) reads a
// blob by digest for a stage seat, and only one this list shows it.
//
// Private files. The index has no privacy field, and the kernel has no owner
// rule for a file. A file is hidden, from every caller, when its record's
// group (an upload with its renditions, an artifact with its files) carries
// a Python record (RoomFile.Meta) that marks it private or gone: private,
// hidden, secret, deleted, removed or tombstone truthy, or a visibility or
// access value other than public or room, each key matched case-insensitively;
// a record whose meta is not a JSON object (null included) is hidden too
// (fail closed); so is a file whose name has a path segment named private.
// Hidden files are not counted in total.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stageListFilesMax is list_files' cap on limit, and its default.
const stageListFilesMax = stageListRoomsMax

const stageListFilesDescription = "List the bound room's files: uploads, their renditions and artifacts, as the kernel's files index\n" +
	"    records them. Read-only: it changes nothing (it does not even refresh the binding) and returns no file\n" +
	"    contents. Pages in the order the files were recorded: `limit` (default 50) is capped at 50, `offset`\n" +
	"    (default 0) skips. Each file: {id, name, kind, mime, size, digest, ts?, author?, origin?}; `digest` is the\n" +
	"    sha256 of its contents, which fetch_attachment reads. upload_file adds a file.\n" +
	"    Output JSON: {total, count, offset, more, files: [...]}."

// registerStageFilesTools adds list_files. Called from registerStageTools.
func (m *MCPServer) registerStageFilesTools() {
	addScopedRawTool(m, &mcp.Tool{
		Name:        "list_files",
		Title:       "List room files",
		Description: stageListFilesDescription,
		Annotations: &mcp.ToolAnnotations{Title: "List room files", ReadOnlyHint: true, DestructiveHint: stageBool(false)},
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "list_filesArguments",
			Properties: map[string]*jsonschema.Schema{
				"binding_id": {Type: "string", Title: "Binding Id"},
				"limit":      {Type: "integer", Title: "Limit", Default: json.RawMessage(fmt.Sprint(stageListFilesMax))},
				"offset":     {Type: "integer", Title: "Offset", Default: json.RawMessage("0")},
			},
			Required: []string{"binding_id"},
		},
		OutputSchema: stageTextOutputSchema("list_files"),
	}, stageRawText(stageListFilesArgs, m.stageListFilesText))
}

type stageListFilesIn struct {
	BindingID     string
	Limit, Offset int
}

// stageListFilesArgs is FastMCP's handling of list_files(binding_id: str,
// limit: int = 50, offset: int = 0), then limit clamped to 1..50 (0 is the
// default, as `limit or 50`) and offset to 0 or more, as read_board.
func stageListFilesArgs(raw json.RawMessage) (stageListFilesIn, error) {
	in := stageListFilesIn{Limit: stageListFilesMax}
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	if in.BindingID, err = stageStrArg(args, "binding_id", nil); err != nil {
		return in, err
	}
	if l, ok := args["limit"]; ok {
		n, err := pyLaxInt(l)
		if err != nil {
			return in, fmt.Errorf("limit: %v", err)
		}
		if !stagePyIntIsZero(l) {
			in.Limit = n
		}
	}
	in.Limit = max(1, min(in.Limit, stageListFilesMax))
	if o, ok := args["offset"]; ok {
		n, err := stageLaxOffset(o)
		if err != nil {
			return in, fmt.Errorf("offset: %v", err)
		}
		in.Offset = n
	}
	return in, nil
}

// stageLaxOffset reads an offset as pydantic reads an int (pyLaxInt decides
// what is accepted), but keeps its value: pyLaxInt clamps to 1..50, a limit's
// range, which an offset must not take. Negative is 0; the value is capped at
// maxRoomMetaFiles, past any room's last file and any map's last room
// (maxStageRoomMapRooms).
func stageLaxOffset(v json.RawMessage) (int, error) {
	n, err := stageLaxNat(v, maxRoomMetaFiles)
	return int(n), err
}

// stageLaxNat is stageLaxOffset with the cap given (at most 2^53, up to which
// a float64 holds every integer).
func stageLaxNat(v json.RawMessage, most int64) (int64, error) {
	if _, err := pyLaxInt(v); err != nil {
		return 0, err
	}
	s := strings.TrimSpace(string(v))
	switch s {
	case "true":
		return 1, nil
	case "false":
		return 0, nil
	}
	if strings.HasPrefix(s, "\"") {
		var str string
		if err := json.Unmarshal(v, &str); err != nil {
			return 0, err
		}
		s = strings.ReplaceAll(strings.TrimFunc(str, unicode.IsSpace), "_", "")
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) {
		return 0, fmt.Errorf("Input should be a valid integer")
	}
	return int64(max(0, min(f, float64(most)))), nil
}

// stageFilesUnavailable is the index of a server whose metadata log failed
// to replay: every read answers unavailable.
type stageFilesUnavailable struct{}

func (stageFilesUnavailable) Files(string) ([]RoomFile, error) { return nil, ErrRoomMetaUnavailable }

// stageFileGroup is the record a file belongs to: an upload "file:<id>" with
// its renditions "file:<id>/view", an artifact "artifact:<id>" with each of
// its files "artifact:<id>/<rel>". A file with no id is its own group.
func stageFileGroup(f RoomFile) string {
	for _, p := range []string{"file:", "artifact:"} {
		if rest, ok := strings.CutPrefix(f.ID, p); ok {
			id, _, _ := strings.Cut(rest, "/")
			return p + id
		}
	}
	if f.ID != "" {
		return f.ID
	}
	return "blob:" + f.BlobHash + "\x00" + f.Name
}

// stageFileMeta decodes a record's meta: nil when it has none, ok false when
// it is not a JSON object.
func stageFileMeta(raw []byte) (map[string]any, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, true
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil || dec.More() {
		return nil, false
	}
	return m, true
}

// stageFileMetaPrivate reports whether a Python record marks its file
// private (see the file header). Keys match case-insensitively, after
// trimming, and fail closed: when two keys fold to one name (private and
// Private), any of them marking the file hides it.
func stageFileMetaPrivate(m map[string]any) bool {
	for k, v := range m {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "private", "hidden", "secret", "deleted", "removed", "tombstone":
			if pyTruthy(v) {
				return true
			}
		case "visibility", "access":
			if v == nil {
				continue
			}
			s, isStr := v.(string)
			switch strings.ToLower(strings.TrimSpace(s)) {
			case "", "public", "room":
				if isStr {
					continue
				}
			}
			return true
		}
	}
	return false
}

// stageFileTS is a record's ts in the tool's numeric form (Unix seconds, an
// int when whole, as pyValue writes a number): a JSON number as it is, or an
// ISO 8601 / RFC 3339 string converted (a string without a zone is read as
// UTC). ok is false for anything else, a non-finite number included, and
// the file then carries no ts.
func stageFileTS(v any) (any, bool) {
	switch x := v.(type) {
	case json.Number:
		// A number past float64's range parses as ±Inf, which pyJSON would
		// write as Infinity (not JSON): such a ts is dropped, as a non-date.
		if f, _ := x.Float64(); math.IsInf(f, 0) || math.IsNaN(f) {
			return nil, false
		}
		return pyValue(x), true
	case string:
		s := strings.TrimSpace(x)
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00",
			"2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999"} {
			if t, err := time.Parse(layout, s); err == nil {
				return pyValue(float64(t.Unix()) + float64(t.Nanosecond())/1e9), true
			}
		}
	}
	return nil, false
}

// stageFileNamePrivate reports whether a file's name has a path segment
// named private (an artifact's file under a private/ folder).
func stageFileNamePrivate(name string) bool {
	for _, seg := range strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == '\\' }) {
		switch strings.ToLower(seg) {
		case "private", "_private", ".private":
			return true
		}
	}
	return false
}

// stageVisibleFiles is the room's files with every private one dropped, each
// with the Python record of its group (nil when it has none).
func stageVisibleFiles(files []RoomFile) ([]RoomFile, []map[string]any) {
	groupMeta := map[string]map[string]any{}
	hidden := map[string]bool{}
	for _, f := range files {
		g := stageFileGroup(f)
		m, ok := stageFileMeta(f.Meta)
		switch {
		case !ok:
			hidden[g] = true
		case m != nil:
			if stageFileMetaPrivate(m) {
				hidden[g] = true
			}
			if groupMeta[g] == nil {
				groupMeta[g] = m
			}
		}
	}
	var out []RoomFile
	var metas []map[string]any
	for _, f := range files {
		g := stageFileGroup(f)
		if hidden[g] || stageFileNamePrivate(f.Name) {
			continue
		}
		out = append(out, f)
		metas = append(metas, groupMeta[g])
	}
	return out, metas
}

// stageFileObj is one listed file. ts and author come from the group's
// record (Python's, or upload_file's), only when it carries them (the index
// records neither), and origin from upload_file's alone.
func stageFileObj(f RoomFile, meta map[string]any) pyObj {
	o := pyObj{}
	if f.ID != "" {
		o = append(o, pyKV{"id", f.ID})
	}
	o = append(o, pyKV{"name", f.Name}, pyKV{"kind", f.Kind}, pyKV{"mime", f.ContentType},
		pyKV{"size", f.Size}, pyKV{"digest", "sha256:" + f.BlobHash})
	if ts, ok := stageFileTS(meta["ts"]); ok {
		o = append(o, pyKV{"ts", ts})
	}
	for _, k := range []string{"by", "author"} {
		if s, ok := meta[k].(string); ok && s != "" {
			o = append(o, pyKV{"author", s})
			break
		}
	}
	if stageIsUploadRecord(f) {
		if origin := stageOriginMeta(stageHistLine{body: meta}); origin != nil {
			o = append(o, pyKV{"origin", origin})
		}
	}
	return o
}

// stageListFilesText is list_files' body.
func (m *MCPServer) stageListFilesText(ctx context.Context, in stageListFilesIn) string {
	w := m.stageReady()
	if w == nil {
		return stageErr(stageNotReady, true)
	}
	binding, errText := w.b.Bindings.ResolveStageBinding(ctx, in.BindingID)
	if errText != "" {
		return stageErr(errText, false)
	}
	// No touch: list_files is a read (see the file header).
	var files []RoomFile
	if w.b.Files != nil {
		var err error
		if files, err = w.b.Files.Files(binding.RoomID); err != nil {
			return stageErr(stageFilesUnreadable, true)
		}
	}
	shown, metas := stageVisibleFiles(files)
	total := len(shown)
	start := min(in.Offset, total)
	end := min(start+in.Limit, total)
	list := make([]pyObj, 0, end-start)
	for i := start; i < end; i++ {
		list = append(list, stageFileObj(shown[i], metas[i]))
	}
	return pyJSON(pyObj{{"total", total}, {"count", len(list)}, {"offset", start}, {"more", end < total}, {"files", list}})
}
