// mcp_stage_message.go — native fetch_message on the scoped "stage" tool set.
//
// stage_sync cuts every inbox line at stageInboxTextCap characters and marks
// it truncated; fetch_message returns that one line whole. The Python
// connector served a tool of this name (mcp_connector.py:1282), but its
// tools/list entry and result were not captured, so the result here is the
// kernel's own, in the style of read_board: a str result (stageTextResult)
// holding Python json.dumps text (pyJSON), with stage_sync's inbox key names.
//
// `by` is the author record in full, as attach_room's description promises.
// An imported line's by is returned as it was stored. A line post_message
// wrote keeps the role in by and the attaching session beside it, so with a
// session the two are returned as {role, session}, the form write_board
// records.
//
// Visibility is stage_sync's, exactly: the binding must resolve for the
// caller, with the same refusal texts byte for byte. Only the bound room's
// lines are searched, so a message of another room reads as an unknown id.
//
// A long text can be read in parts with offset and limit, in characters, from
// where stage_sync's `cut` note says the shown part ends. The caller keeps its
// own place: nothing here records who has read what.
//
// It is a read, as read_board: it does not slide the binding, and writes no
// line, item or ledger event.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stageMessageIDEchoMax is how much of an unknown message_id its refusal
// echoes, in characters.
const stageMessageIDEchoMax = 128

const stageFetchMessageDescription = "Read one message of the bound room in full, by its `id` from stage_sync's inbox (or post_message's\n" +
	"    message_id). Use it when stage_sync cuts a message (`cut`, truncated:true): `text` here is never cut unless you\n" +
	"    ask for a part. `offset` skips that many characters, so the offset in `cut` reads on from where the inbox\n" +
	"    stopped; `limit` returns at most that many (default 0: all the rest). When either is above 0 the output also\n" +
	"    has offset, total (the whole text's characters) and next_offset, which is null at the end. A message is always\n" +
	"    returned at its latest rev, so when `rev` is not that of the line or part you are reading on from, the message\n" +
	"    was edited: start again from 0.\n" +
	"    Read-only: it changes nothing (it does not even refresh the binding).\n" +
	"    Output JSON: {id, rev, from, by, text, offset?, total?, next_offset?, ts, thread, origin?, stamp?, files?, room_id}.\n" +
	"    `by` is the full author record: {role, session} when the message was posted with a session.\n" +
	"    `stamp` is where the sender's name came from, as recorded when the message was written: how it got in (door),\n" +
	"    its seat, the session it gave, and its callsign with the list that callsign is from. It does not prove who\n" +
	"    typed. `files` is the attachments' metadata\n" +
	"    ({id, name, mime, size, w?, h?}), not their contents."

// registerStageMessageTools adds fetch_message. Called from
// registerStageTools.
func (m *MCPServer) registerStageMessageTools() {
	addScopedRawTool(m, &mcp.Tool{
		Name:        "fetch_message",
		Title:       "Read one message in full",
		Description: stageFetchMessageDescription,
		Annotations: &mcp.ToolAnnotations{Title: "Read one message in full", ReadOnlyHint: true, DestructiveHint: stageBool(false)},
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "fetch_messageArguments",
			Properties: map[string]*jsonschema.Schema{
				"binding_id": {Type: "string", Title: "Binding Id"},
				"message_id": {Type: "string", Title: "Message Id"},
				"offset":     {Type: "integer", Title: "Offset", Default: json.RawMessage("0")},
				"limit":      {Type: "integer", Title: "Limit", Default: json.RawMessage("0")},
			},
			Required: []string{"binding_id", "message_id"},
		},
		OutputSchema: stageTextOutputSchema("fetch_message"),
	}, stageRawText(stageFetchMessageArgs, m.stageFetchMessageText))
}

type stageFetchMessageIn struct {
	BindingID, MessageID string
	Offset, Limit        int // in characters; Limit 0 is no limit
}

// stageFetchMessageArgs is FastMCP's handling of fetch_message(binding_id:
// str, message_id: str), plus the kernel's own offset and limit.
func stageFetchMessageArgs(raw json.RawMessage) (stageFetchMessageIn, error) {
	var in stageFetchMessageIn
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	if in.BindingID, err = stageStrArg(args, "binding_id", nil); err != nil {
		return in, err
	}
	if in.MessageID, err = stageStrArg(args, "message_id", nil); err != nil {
		return in, err
	}
	for _, a := range []struct {
		name string
		dst  *int
	}{{"offset", &in.Offset}, {"limit", &in.Limit}} {
		if v, ok := args[a.name]; ok {
			n, err := stageLaxNat(v, math.MaxInt32)
			if err != nil {
				return in, fmt.Errorf("%s: %v", a.name, err)
			}
			*a.dst = int(n)
		}
	}
	return in, nil
}

// stageCutNote is what an inbox line cut at shown of total characters says
// beside its text. It stays out of the text itself, so that the text is still
// the start of the message, word for word.
func stageCutNote(shown, total int) string {
	return fmt.Sprintf("%d of %d characters shown; read on with fetch_message(message_id, offset=%d)", shown, total, shown)
}

// stageTextPart is the part of text from offset, at most limit characters of
// it (0: all the rest), and the keys that say where it stands. A call that
// asks for no part gets the whole text and no such keys.
func stageTextPart(text string, offset, limit int) (string, pyObj) {
	if offset == 0 && limit == 0 {
		return text, nil
	}
	r := []rune(text)
	from, to := min(offset, len(r)), len(r)
	if limit > 0 && limit < to-from {
		to = from + limit
	}
	var next any
	if to < len(r) {
		next = to
	}
	return string(r[from:to]), pyObj{{"offset", from}, {"total", len(r)}, {"next_offset", next}}
}

// stageFindMessage is the line with that id at its highest rev (the later
// one in the log on a tie).
func stageFindMessage(hist []stageHistLine, id string) (found stageHistLine, ok bool) {
	for _, h := range hist {
		if pyStrEq(h.id(), id) && (!ok || h.rev >= found.rev) {
			found, ok = h, true
		}
	}
	return found, ok
}

// stageMessageBy is the line's full author record (see the file header).
func stageMessageBy(h stageHistLine) any {
	by := h.get("by")
	if role, ok := by.(string); ok && h.str("session") != "" {
		return pyObj{{"role", role}, {"session", h.str("session")}}
	}
	return pyValue(by)
}

// stageFetchMessageText is fetch_message's body.
func (m *MCPServer) stageFetchMessageText(ctx context.Context, in stageFetchMessageIn) string {
	w := m.stageReady()
	if w == nil {
		return stageErr(stageNotReady, true)
	}
	binding, errText := w.b.Bindings.ResolveStageBinding(ctx, in.BindingID)
	if errText != "" {
		return stageErr(errText, false)
	}
	// No touch: fetch_message is a read (see the file header).
	id := strings.TrimFunc(in.MessageID, pyIsSpace)
	h, ok := stageFindMessage(stageRoomHistory(w.b.Rooms, binding.RoomID), id)
	if !ok {
		return stageErr(fmt.Sprintf("no message with id %s in this room", pyRepr(clipRunes(id, stageMessageIDEchoMax))), false)
	}
	owner := ""
	if spec, ok := w.b.Rooms.Spec(binding.RoomID); ok {
		owner = spec.Owner
	}
	text, part := stageTextPart(stagePyStr(h.get("text")), in.Offset, in.Limit)
	out := pyObj{{"id", h.id()}, {"rev", pyValue(h.get("rev"))}, {"from", stageSender(owner, h)}, {"by", stageMessageBy(h)},
		{"text", text}}
	out = append(append(out, part...), pyKV{"ts", pyValue(h.get("ts"))}, pyKV{"thread", pyValue(h.get("thread"))})
	if origin := stageOriginMeta(h); origin != nil {
		out = append(out, pyKV{"origin", origin})
	}
	if stamp, _ := h.get("stamp").(map[string]any); len(stamp) > 0 {
		out = append(out, pyKV{"stamp", pyValue(stamp)})
	}
	if files := stageAttachmentMeta(h); len(files) > 0 {
		out = append(out, pyKV{"files", files})
	}
	return pyJSON(append(out, pyKV{"room_id", binding.PythonRoom}))
}
