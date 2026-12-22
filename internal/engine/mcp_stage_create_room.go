// mcp_stage_create_room.go — native create_room on the scoped "stage" tool
// set.
//
// The Python connector served create_room (mcp_connector.py:2025, gap list
// T1 #2); seats lost it at the cutover. Its FastMCP entry and result were not
// captured into testdata, so beyond the name and the created_by mark the
// contract here is the kernel's own, in the style of its twins.
//
// The room is made by StageRoomMap.CreateNative (stage_native_rooms.go): the
// same signed genesis and rooms ledger event as POST /v1/rooms, owned as an
// imported room is, plus an access record. That record is private with the
// caller's own creator mark, so stageRoomVisible admits exactly the callers
// it admits to a private room this caller opened on the Python Stage, and
// no one else. The room is not attached: attach_room takes the returned id.
//
// Refusals are post_message's, in its order: a guest, the write fence
// (group:stage-writes must be kernel), approval-shaped text, then the rate cap
// post_message draws on. A room made also takes a slot of the seat's hourly
// cap, given back when none was made; repeating a request that already made
// its room takes none.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// stageCreateRoomTitleMax and stageCreateRoomRequestMax are in characters.
	stageCreateRoomTitleMax   = 120
	stageCreateRoomRequestMax = 200
	// stageCreateRoomMax rooms per seat in any stageCreateRoomWindow.
	stageCreateRoomMax    = 10
	stageCreateRoomWindow = time.Hour
)

const stageCreateRoomDescription = "Create a stage room. It is private to this connector's client, as any private room this client created is;\n" +
	"    other clients do not see it. Nothing is attached: call attach_room(room=<room_id>) next, then post_message\n" +
	"    and write_board with the binding_id it returns. `title` is 1 to 120 characters, no control characters.\n" +
	"    `request_id` (optional, any string you choose, up to 200 characters) makes a retry safe: repeating it from\n" +
	"    this connector returns the room it already made, with created=false. Without it every call makes a room.\n" +
	"    Rate: a call counts as a post (20 per 60 s per client), and a connector may create 10 rooms an hour.\n" +
	"    Output JSON: {room_id, title, created}."

// StageRoomCreator is the optional half of a StageBindingResolver that makes
// rooms for create_room (stageMappedBindings).
type StageRoomCreator interface {
	CreateStageRoom(ctx context.Context, title, requestID string, admit func() bool) (ref StageRoomRef, created bool, err error)
}

var _ StageRoomCreator = (*stageMappedBindings)(nil)

// CreateStageRoom implements StageRoomCreator for the caller's seat. A caller
// with no seat or no creator mark could never see its room, so none is made.
func (r *stageMappedBindings) CreateStageRoom(ctx context.Context, title, requestID string, admit func() bool) (StageRoomRef, bool, error) {
	seat := stageSeatOf(ctx)
	a, ok := stageAttributionFromContext(ctx)
	if !ok || a.Guest != "" || seat == "" || a.stageCreatorMark() == "" {
		return StageRoomRef{}, false, errStageNativeRoomNoMap
	}
	request := ""
	if requestID != "" {
		request = sha256Hex(seat + "\x00" + requestID)
	}
	return r.roomMap.CreateNative(r.rooms, title, request, a.stageCreatorMark(), admit)
}

// registerStageCreateRoomTool adds create_room. Called from
// registerStageTools.
func (m *MCPServer) registerStageCreateRoomTool() {
	addScopedRawTool(m, &mcp.Tool{
		Name:        "create_room",
		Title:       "Create a stage room",
		Description: stageCreateRoomDescription,
		Annotations: &mcp.ToolAnnotations{Title: "Create a stage room", ReadOnlyHint: false, DestructiveHint: stageBool(false)},
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "create_roomArguments",
			Properties: map[string]*jsonschema.Schema{
				"title":      {Type: "string", Title: "Title"},
				"request_id": {Type: "string", Title: "Request Id", Default: json.RawMessage(`""`)},
			},
			Required: []string{"title"},
		},
		OutputSchema: stageTextOutputSchema("create_room"),
	}, stageRawText(stageCreateRoomArgs, m.stageCreateRoomText))
}

type stageCreateRoomIn struct {
	Title, RequestID string
}

// stageCreateRoomArgs is FastMCP's handling of create_room(title: str,
// request_id: str = "").
func stageCreateRoomArgs(raw json.RawMessage) (stageCreateRoomIn, error) {
	var in stageCreateRoomIn
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	if in.Title, err = stageStrArg(args, "title", nil); err != nil {
		return in, err
	}
	empty := ""
	in.RequestID, err = stageStrArg(args, "request_id", &empty)
	return in, err
}

// stageCreateRoomText is create_room's body.
func (m *MCPServer) stageCreateRoomText(ctx context.Context, in stageCreateRoomIn) string {
	w := m.stageReady()
	if w == nil {
		return stageErr(stageNotReady, true)
	}
	creator, ok := w.b.Bindings.(StageRoomCreator)
	if !ok {
		return stageErr(stageNotReady, true)
	}
	a, ok := w.b.Attribute(ctx)
	if !ok {
		return stageErr(stageNotReady, true)
	}
	if a.Guest != "" {
		return stageErr("create_room is not available on a guest connector", false)
	}
	title := strings.TrimFunc(in.Title, pyIsSpace)
	if title == "" {
		return stageErr("title required", false)
	}
	if len([]rune(title)) > stageCreateRoomTitleMax {
		return stageErr(fmt.Sprintf("title too long (max %d characters)", stageCreateRoomTitleMax), false)
	}
	if strings.ContainsFunc(title, unicode.IsControl) {
		return stageErr("title must not contain control characters", false)
	}
	requestID := strings.TrimFunc(in.RequestID, pyIsSpace)
	if len([]rune(requestID)) > stageCreateRoomRequestMax {
		return stageErr(fmt.Sprintf("request_id too long (max %d characters)", stageCreateRoomRequestMax), false)
	}
	// The write fence, as post_message: nothing below writes unless the
	// kernel owns stage writes.
	if !w.b.KernelMayWrite(StageWritesSubject) {
		return stageErr(stageImportInProcess, true)
	}
	if stageApprovalShaped(title) {
		return stageErr(stageApprovalTextRefusal, false)
	}
	if !w.posts.allow(a.stageRateKey(), a.stageRateCap()) {
		return stageErr(fmt.Sprintf("rate limit: at most %d posts per %ds from this client; try again shortly",
			a.stageRateCap(), int(stagePostRateWindow/time.Second)), true)
	}
	seat := stageSeatOf(ctx)
	var slot time.Time
	taken := false
	ref, created, err := creator.CreateStageRoom(ctx, title, requestID, func() bool {
		slot, taken = w.creates.take(seat, stageCreateRoomMax)
		return taken
	})
	if taken && !created {
		w.creates.refund(seat, slot)
	}
	switch {
	case errors.Is(err, errStageNativeRoomNoMap):
		return stageErr(stageNotReady, true)
	case errors.Is(err, errStageNativeRoomCap):
		return stageErr(fmt.Sprintf("rate limit: at most %d rooms an hour from this connector; nothing was created", stageCreateRoomMax), true)
	case err != nil:
		slog.Warn("stage: create_room could not make a room", "seat", seat, "err", err)
		return stageErr("create failed: the room could not be recorded; try again (with the same request_id, if you gave one)", true)
	}
	return pyJSON(pyObj{{"room_id", ref.PythonID}, {"title", stageRoomTitle(ref)}, {"created", created}})
}
