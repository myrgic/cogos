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
// It is a read, as read_board: it does not slide the binding, and writes no
// line, item or ledger event.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stageMessageIDEchoMax is how much of an unknown message_id its refusal
// echoes, in characters.
const stageMessageIDEchoMax = 128

const stageFetchMessageDescription = "Read one message of the bound room in full, by its `id` from stage_sync's inbox (or post_message's\n" +
	"    message_id). Use it when stage_sync marks a message truncated:true: `text` here is never cut. An edited\n" +
	"    message is returned at its latest rev. Read-only: it changes nothing (it does not even refresh the\n" +
	"    binding).\n" +
	"    Output JSON: {id, rev, from, by, text, ts, thread, origin?, files?, room_id}. `by` is the full author\n" +
	"    record: {role, session} when the message was posted with a session. `files` is the attachments' metadata\n" +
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
			},
			Required: []string{"binding_id", "message_id"},
		},
		OutputSchema: stageTextOutputSchema("fetch_message"),
	}, stageRawText(stageFetchMessageArgs, m.stageFetchMessageText))
}

type stageFetchMessageIn struct {
	BindingID, MessageID string
}

// stageFetchMessageArgs is FastMCP's handling of fetch_message(binding_id:
// str, message_id: str).
func stageFetchMessageArgs(raw json.RawMessage) (stageFetchMessageIn, error) {
	var in stageFetchMessageIn
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	if in.BindingID, err = stageStrArg(args, "binding_id", nil); err != nil {
		return in, err
	}
	in.MessageID, err = stageStrArg(args, "message_id", nil)
	return in, err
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
	out := pyObj{{"id", h.id()}, {"rev", pyValue(h.get("rev"))}, {"from", stageSender(owner, h)}, {"by", stageMessageBy(h)},
		{"text", stagePyStr(h.get("text"))}, {"ts", pyValue(h.get("ts"))}, {"thread", pyValue(h.get("thread"))}}
	if origin := stageOriginMeta(h); origin != nil {
		out = append(out, pyKV{"origin", origin})
	}
	if files := stageAttachmentMeta(h); len(files) > 0 {
		out = append(out, pyKV{"files", files})
	}
	return pyJSON(append(out, pyKV{"room_id", binding.PythonRoom}))
}
