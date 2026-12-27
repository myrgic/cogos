// mcp_stage_board.go — native read_board and write_board on the scoped
// "stage" tool set.
//
// The Python connector served both (mcp_connector.py:1630 read_board over
// room.board_op("list"); :2413 write_board, ops add|set|done|remove over the
// four sections, gap list T1 #20 and #21). Neither tool's FastMCP tools/list
// entry or result was captured into testdata, so the arguments and results
// here are the kernel's own, in the style of their twins: a str result
// (stageTextResult) holding Python json.dumps text (pyJSON), FastMCP-lax
// arguments. stage_sync's board names read_board(binding_id, item_id=...)
// and read_board(binding_id) as the way to read past its short items
// (stageBoardFullText); that is the addressing used.
//
// What the board is. A room's board is the live (not archived) items of its
// folded room board (RoomBoardStore, room_board.go), decoded the way the
// board.json route and stage_sync decode them (stageBoardItems): an item's id
// is its stage_id when it has one (the Stage's b-xxxxxx id, kept by the
// importer), else its kernel id. Both tools resolve an item_id alike
// (liveBoardItem): a live item's kernel id first, then a unique stage_id; a
// stage_id two live items carry is refused as ambiguous. item_id is capped at
// stageBoardItemIDMax characters. Its revision, board_rev, is the room's fold
// hash (room_board_rev.go): any accepted item entry moves it, a line does not.
//
// Visibility is stage_sync's, exactly: the binding must resolve for the
// caller (ResolveStageBinding: not a guest, not archived, not a private room
// this seat was not handed, the mapped kernel room exists), with stage_sync's
// refusal texts byte for byte.
//
// read_board is a read. It resolves the binding and folds nothing new: it
// does not slide the binding (stage_sync and post_message do, under the
// §5.1 rule b fence), records no board digest, and writes no line, item or
// ledger event.
//
// write_board writes one board entry per call through the kernel's own board
// write path, RoomBoardStore.ApplyBoardOp (the ApplyOp that POST
// /v1/rooms/{room}/ops and the importer use, with a revision check): signed
// on this node's log as the room owner (RoomCaller{Admin: true}, as
// post_message signs its lines), admitted by room.Evaluate and recorded
// write-ahead as a board.entry ledger event, the same append path
// post_message's lines take. Its refusals are post_message's: the binding
// resolve above (no binding, a guest, an archived or hidden room), then the
// write fence (group:stage-writes must be kernel, else the import-in-progress
// text), post_message's refusal of approval-shaped text (on add and set: an
// "approve ap-…" line is never board text either), then a dry run of the op on the board as it stands (a stale
// board_rev, an unknown item or an op the item refuses is answered here, so it
// spends nothing), then a rate cap of the same size, counted separately from
// posts. A slot is spent only by a write that lands: when the locked write
// refuses (a writer that lost the race on the same board_rev, or a board the
// dry run could not read), the slot is given back.
// The kernel has no read-only seat type; a seat that may not write is one of
// those refusals.
//
// Concurrency. The caller passes the board_rev it read (read_board, or the
// last write_board). A board at any other revision is refused with its
// current board_rev and nothing written; the check and the write are one
// hold of the store's lock, so of two writers holding the same board_rev at
// most one lands.
//
// What it may change. Only an item's section (on add), text and state. An
// add takes a section (tasks, questions, decisions or pinned; default
// tasks); set changes one item's text or its state, one field per call, so
// a call is one entry; done sets a task's state to done or a question's to
// answered; remove archives the item (closure killed, reason "removed from
// the board"). Work fields (brief, executor, owner, workflow, model,
// worktree) are never written here, so a task's state may be set while its
// work fields stay as they are. done on an item already done (a task done,
// a question answered: one state value, not in conflict) writes nothing,
// spends no rate slot and leaves board_rev where it is, answering that it
// was already done; on a conflicted state (concurrent sets, one of them
// done) it writes, resolving the conflict to the done state. The stage's own
// context item, b-ctx, is not changed, whether named by b-ctx or by its
// kernel id (checked on the item as resolved, under the lock and in the dry
// run). Text is capped at stageBoardTextMax characters. Who wrote it
// is recorded as information, never authority: an added item carries
// stage_author (the attribution's by) and by {role, session} (and origin for
// a registered client); a set or archive entry carries the same by in its
// body, which the ledger event keeps.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/room"
)

const (
	// stageReadBoardMax is read_board's cap on limit, and its default.
	stageReadBoardMax = stageListRoomsMax
	// stageBoardTextMax caps an item's text on write_board, in characters.
	stageBoardTextMax = 2000
	// stageBoardRemoveReason is the closure reason of a removed item.
	stageBoardRemoveReason = "removed from the board"
	// stageBoardItemIDMax caps item_id, in characters, before it is echoed
	// in a refusal.
	stageBoardItemIDMax = 128
	// stageBoardCtxRefusal is write_board's answer to the stage's context
	// item, named by b-ctx or by its kernel id.
	stageBoardCtxRefusal = "b-ctx is the stage's own context item; write_board does not change it"
)

// stageBoardSections are the board's sections, in board_text order.
var stageBoardSections = []string{"tasks", "questions", "decisions", "pinned"}

// stageBoardQuestionStates are the states a question item takes.
var stageBoardQuestionStates = []string{"open", "answered"}

// stageBoardDoneStates is the state done sets, by section: a task to done, a
// question to answered. A section not here has no done state.
var stageBoardDoneStates = map[string]string{"tasks": "done", "questions": "answered"}

const stageReadBoardDescription = "Read the bound room's board in full. Read-only: it changes nothing (it does not even refresh the\n" +
	"    binding). With `item_id`, returns that one item with every field (full text, brief, by/set_by, and `stamp`: how\n" +
	"    whoever added it signed in, and its callsign).\n" +
	"    Without it, pages the board's live items in board order: `section` (tasks|questions|decisions|pinned)\n" +
	"    filters, `limit` (default 50) is capped at 50, `offset` (default 0) skips. Item text is cut at 1500\n" +
	"    characters here (truncated:true); read the item by id for all of it.\n" +
	"    Output JSON: {board_rev, counts, total, count, offset, more, items: [{id, section, state, text, author?,\n" +
	"    truncated?}, ...]}, or {board_rev, item: {...}} for one item. `board_rev` is what write_board needs."

const stageWriteBoardDescription = "Change the bound room's board, one entry per call. `op`: \"add\" (a new item: `text`, `section`\n" +
	"    tasks|questions|decisions|pinned, default tasks, optional `state`), \"set\" (one item's `text` OR `state`,\n" +
	"    not both), \"done\" (a task to done, a question to answered) or \"remove\" (archive the item); set, done and\n" +
	"    remove take `item_id`. `board_rev` is REQUIRED: the board_rev from read_board or your last write_board. If\n" +
	"    the board changed since, nothing is written and the error carries the current board_rev: read again and\n" +
	"    retry. Task states: queued, running, done, blocked, reported, processed, waiting, stalled, killed;\n" +
	"    question states: open, answered; decisions and pinned items take none. Text is capped at 2000 characters.\n" +
	"    The write is attributed to the client that attached this binding (by={role, session}); the mark is\n" +
	"    information, never authority. Rate: 20 board writes per 60 s per client (separate from post_message).\n" +
	"    Output JSON: {item_id, board_rev, summary, written} (written false: nothing changed, as done on an item\n" +
	"    already done)."

// registerStageBoardTools adds read_board and write_board. Called from
// registerStageTools.
func (m *MCPServer) registerStageBoardTools() {
	str := func(title string) *jsonschema.Schema {
		return &jsonschema.Schema{Type: "string", Title: title, Default: json.RawMessage(`""`)}
	}
	addScopedRawTool(m, &mcp.Tool{
		Name:        "read_board",
		Title:       "Read the room board",
		Description: stageReadBoardDescription,
		Annotations: &mcp.ToolAnnotations{Title: "Read the room board", ReadOnlyHint: true, DestructiveHint: stageBool(false)},
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "read_boardArguments",
			Properties: map[string]*jsonschema.Schema{
				"binding_id": {Type: "string", Title: "Binding Id"},
				"item_id":    str("Item Id"),
				"section":    str("Section"),
				"limit":      {Type: "integer", Title: "Limit", Default: json.RawMessage(fmt.Sprint(stageReadBoardMax))},
				"offset":     {Type: "integer", Title: "Offset", Default: json.RawMessage("0")},
			},
			Required: []string{"binding_id"},
		},
		OutputSchema: stageTextOutputSchema("read_board"),
	}, stageRawText(stageReadBoardArgs, m.stageReadBoardText))

	addScopedRawTool(m, &mcp.Tool{
		Name:        "write_board",
		Title:       "Write the room board",
		Description: stageWriteBoardDescription,
		Annotations: &mcp.ToolAnnotations{Title: "Write the room board", ReadOnlyHint: false, DestructiveHint: stageBool(true)},
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "write_boardArguments",
			Properties: map[string]*jsonschema.Schema{
				"binding_id": {Type: "string", Title: "Binding Id"},
				"op":         {Type: "string", Title: "Op"},
				"board_rev":  {Type: "string", Title: "Board Rev"},
				"item_id":    str("Item Id"),
				"section":    str("Section"),
				"text":       str("Text"),
				"state":      str("State"),
			},
			Required: []string{"binding_id", "op", "board_rev"},
		},
		OutputSchema: stageTextOutputSchema("write_board"),
	}, stageRawText(stageWriteBoardArgs, m.stageWriteBoardText))
}

// ─── read_board ──────────────────────────────────────────────────────────

type stageReadBoardIn struct {
	BindingID, ItemID, Section string
	Limit, Offset              int
}

// stageReadBoardArgs is FastMCP's handling of read_board(binding_id: str,
// item_id: str = "", section: str = "", limit: int = 50, offset: int = 0),
// then limit clamped to 1..50 (0 is the default, as `limit or 50`) and
// offset to 0 or more.
func stageReadBoardArgs(raw json.RawMessage) (stageReadBoardIn, error) {
	in := stageReadBoardIn{Limit: stageReadBoardMax}
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	if in.BindingID, err = stageStrArg(args, "binding_id", nil); err != nil {
		return in, err
	}
	empty := ""
	if in.ItemID, err = stageStrArg(args, "item_id", &empty); err != nil {
		return in, err
	}
	if in.Section, err = stageStrArg(args, "section", &empty); err != nil {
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
	in.Limit = max(1, min(in.Limit, stageReadBoardMax))
	if o, ok := args["offset"]; ok {
		// stageLaxOffset, as list_files: pyLaxInt clamps to a limit's 1..50,
		// which would turn offset 0 into 1 and cap it at 50.
		n, err := stageLaxOffset(o)
		if err != nil {
			return in, fmt.Errorf("offset: %v", err)
		}
		in.Offset = n
	}
	return in, nil
}

// stageBoardSectionOf is an item's section, "tasks" when it names none.
func stageBoardSectionOf(it map[string]any) string {
	if s, _ := it["section"].(string); s != "" {
		return s
	}
	return "tasks"
}

func stageBoardKnownSection(s string) bool {
	for _, x := range stageBoardSections {
		if x == s {
			return true
		}
	}
	return false
}

func stageBoardSectionErr() string {
	return stageErr("section must be one of "+strings.Join(stageBoardSections, ", "), false)
}

// stageBoardCountsObj counts the tasks section's states as stage_sync does
// (a reported card the front has collected is not counted).
func stageBoardCountsObj(items []map[string]any) pyObj {
	var c stageBoardCounts
	for _, it := range items {
		if stageBoardSectionOf(it) != "tasks" {
			continue
		}
		state, _ := it["state"].(string)
		n := c.slot(state)
		if n == nil || (state == "reported" && stageTruthy(it["collected"])) {
			continue
		}
		*n++
	}
	return pyObj{{"queued", c.Queued}, {"running", c.Running}, {"done", c.Done},
		{"blocked", c.Blocked}, {"reported", c.Reported}, {"processed", c.Processed},
		{"waiting", c.Waiting}, {"stalled", c.Stalled}, {"killed", c.Killed}}
}

// stageBoardItemIDErr is the refusal of an item_id too long to echo, or "".
func stageBoardItemIDErr(id string) string {
	if len([]rune(id)) > stageBoardItemIDMax {
		return stageErr(fmt.Sprintf("item_id too long (max %d characters)", stageBoardItemIDMax), false)
	}
	return ""
}

// stageBoardIsCtx reports whether a folded item is the stage's context item:
// its shown id (stage_id, else kernel id) or its kernel id is b-ctx.
func stageBoardIsCtx(it *room.Item) bool {
	return it != nil && (it.ID == stageCtxItemID || stageBoardItemPublicID(it) == stageCtxItemID)
}

// stageReadBoardText is read_board's body.
func (m *MCPServer) stageReadBoardText(ctx context.Context, in stageReadBoardIn) string {
	w := m.stageReady()
	if w == nil {
		return stageErr(stageNotReady, true)
	}
	binding, errText := w.b.Bindings.ResolveStageBinding(ctx, in.BindingID)
	if errText != "" {
		return stageErr(errText, false)
	}
	// No touch: read_board is a read (see the file header).
	board, rev, ok := w.b.Rooms.BoardWithRev(binding.RoomID)
	if !ok {
		return stageErr("the room's board cannot be read right now", true)
	}
	items := stageBoardItems(board)
	if id := strings.TrimFunc(in.ItemID, pyIsSpace); id != "" {
		if e := stageBoardItemIDErr(id); e != "" {
			return e
		}
		// write_board's resolution (liveBoardItem): kernel id, then a unique
		// stage_id; a stage_id two items carry is refused, as write_board does.
		it, err := liveBoardItem(board, id)
		if err != nil {
			return stageBoardUnwritten(err, id, rev)
		}
		return pyJSON(pyObj{{"board_rev", rev}, {"item", pyValue(stageBoardItem(it))}})
	}
	section := strings.TrimFunc(in.Section, pyIsSpace)
	if section != "" && !stageBoardKnownSection(section) {
		return stageBoardSectionErr()
	}
	var shown []map[string]any
	for _, it := range items {
		if section == "" || stageBoardSectionOf(it) == section {
			shown = append(shown, it)
		}
	}
	total := len(shown)
	start := min(in.Offset, total)
	end := min(start+in.Limit, total)
	list := make([]pyObj, 0, end-start)
	for _, it := range shown[start:end] {
		text := stagePyStr(it["text"])
		o := pyObj{{"id", pyValue(it["id"])}, {"section", stageBoardSectionOf(it)}, {"state", pyValue(it["state"])},
			{"text", clipRunes(text, stageInboxTextCap)}}
		if pyTruthy(it["author"]) {
			o = append(o, pyKV{"author", pyValue(it["author"])})
		}
		if len([]rune(text)) > stageInboxTextCap {
			o = append(o, pyKV{"truncated", true})
		}
		list = append(list, o)
	}
	return pyJSON(pyObj{{"board_rev", rev}, {"counts", stageBoardCountsObj(items)}, {"total", total},
		{"count", len(list)}, {"offset", start}, {"more", end < total}, {"items", list}})
}

// ─── write_board ─────────────────────────────────────────────────────────

const (
	stageBoardOpAdd    = "add"
	stageBoardOpSet    = "set"
	stageBoardOpDone   = "done"
	stageBoardOpRemove = "remove"
)

type stageWriteBoardIn struct {
	BindingID, Op, BoardRev, ItemID, Section, Text, State string
}

// stageWriteBoardArgs is FastMCP's handling of write_board(binding_id: str,
// op: str, board_rev: str, item_id: str = "", section: str = "",
// text: str = "", state: str = "").
func stageWriteBoardArgs(raw json.RawMessage) (stageWriteBoardIn, error) {
	var in stageWriteBoardIn
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	for _, f := range []struct {
		name string
		dst  *string
	}{{"binding_id", &in.BindingID}, {"op", &in.Op}, {"board_rev", &in.BoardRev}} {
		if *f.dst, err = stageStrArg(args, f.name, nil); err != nil {
			return in, err
		}
	}
	empty := ""
	for _, f := range []struct {
		name string
		dst  *string
	}{{"item_id", &in.ItemID}, {"section", &in.Section}, {"text", &in.Text}, {"state", &in.State}} {
		if *f.dst, err = stageStrArg(args, f.name, &empty); err != nil {
			return in, err
		}
	}
	return in, nil
}

// stageBoardRefusal is a write_board refusal decided while building the op
// (under the store's lock): its text is the answer, not retryable.
type stageBoardRefusal string

func (r stageBoardRefusal) Error() string { return string(r) }

// stageBoardAlreadyDone is done's answer, decided while building the op, on
// an item already in its done state (a task done, a question answered):
// nothing is written and board_rev does not move.
type stageBoardAlreadyDone string

func (d stageBoardAlreadyDone) Error() string { return "already " + string(d) }

// stageBoardStateOK reports whether state may be set on an item of section.
func stageBoardStateOK(section, state string) bool {
	var allowed []string
	switch section {
	case "tasks":
		allowed = stageBoardTaskStates
	case "questions":
		allowed = stageBoardQuestionStates
	}
	for _, s := range allowed {
		if s == state {
			return true
		}
	}
	return false
}

func stageBoardStateRefusal(section, state string) stageBoardRefusal {
	switch section {
	case "tasks":
		return stageBoardRefusal(fmt.Sprintf("state %s is not a task state (%s)", pyRepr(state), strings.Join(stageBoardTaskStates, ", ")))
	case "questions":
		return stageBoardRefusal(fmt.Sprintf("state %s is not a question state (%s)", pyRepr(state), strings.Join(stageBoardQuestionStates, ", ")))
	}
	return stageBoardRefusal(fmt.Sprintf("a %s item takes no state", section))
}

// stageBoardJSONText is v as JSON text, the form board_sync.py stores a
// non-string field in (stageBoardJSONFields decodes it back).
func stageBoardJSONText(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSuffix(buf.String(), "\n")
}

// stageBoardItemSection is a folded item's section, "tasks" when none.
func stageBoardItemSection(it *room.Item) string {
	if f, ok := it.Fields["section"]; ok && len(f.Values) > 0 {
		if s, _ := f.Values[0].Value.(string); s != "" {
			return s
		}
	}
	return "tasks"
}

// stageBoardItemStateIs reports whether a folded item's state is state and
// nothing else: one value, not in conflict. A conflicted state (concurrent
// sets, a multi-value register) is never already any one state, so a write
// that sets it resolves the conflict.
func stageBoardItemStateIs(it *room.Item, state string) bool {
	if it == nil || room.ConflictedState(it) {
		return false
	}
	f, ok := it.Fields["state"]
	if !ok || len(f.Values) != 1 {
		return false
	}
	s, _ := f.Values[0].Value.(string)
	return s == state
}

// stageBoardItemPublicID is the id read_board shows for a folded item.
func stageBoardItemPublicID(it *room.Item) string {
	if f, ok := it.Fields[stageBoardStageIDField]; ok && len(f.Values) > 0 {
		if s, _ := f.Values[0].Value.(string); s != "" {
			return s
		}
	}
	return it.ID
}

// stageWriteBoardText is write_board's body, post_message's order of checks.
func (m *MCPServer) stageWriteBoardText(ctx context.Context, in stageWriteBoardIn) string {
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

	op := strings.TrimFunc(in.Op, pyIsSpace)
	switch op {
	case stageBoardOpAdd, stageBoardOpSet, stageBoardOpDone, stageBoardOpRemove:
	default:
		return stageErr(`op must be "add", "set", "done" or "remove"`, false)
	}
	rev := strings.TrimFunc(in.BoardRev, pyIsSpace)
	if rev == "" {
		return stageErr("board_rev required: pass the board_rev read_board (or your last write_board) returned", false)
	}
	itemID := strings.TrimFunc(in.ItemID, pyIsSpace)
	if e := stageBoardItemIDErr(itemID); e != "" {
		return e
	}
	section := strings.TrimFunc(in.Section, pyIsSpace)
	text := strings.TrimFunc(in.Text, pyIsSpace)
	state := strings.TrimFunc(in.State, pyIsSpace)
	if section != "" && !stageBoardKnownSection(section) {
		return stageBoardSectionErr()
	}
	if len([]rune(text)) > stageBoardTextMax {
		return stageErr(fmt.Sprintf("text too long for a board item (max %d characters); nothing was written", stageBoardTextMax), false)
	}
	switch op {
	case stageBoardOpAdd:
		if itemID != "" {
			return stageErr("add makes a new item; it takes no item_id", false)
		}
		if text == "" {
			return stageErr("text required", false)
		}
		if section == "" {
			section = "tasks"
		}
		if state != "" && !stageBoardStateOK(section, state) {
			return stageErr(string(stageBoardStateRefusal(section, state)), false)
		}
	default:
		if itemID == "" {
			return stageErr(fmt.Sprintf("item_id required for op %s", pyRepr(op)), false)
		}
		if itemID == stageCtxItemID {
			return stageErr(stageBoardCtxRefusal, false)
		}
	}
	if op == stageBoardOpSet && (text == "") == (state == "") {
		return stageErr("set changes one field per call: pass text or state, not both", false)
	}
	if (op == stageBoardOpDone || op == stageBoardOpRemove) && (text != "" || state != "") {
		return stageErr(fmt.Sprintf("%s takes only item_id", op), false)
	}
	a, ok := b.Attribute(ctx)
	if !ok {
		return stageErr(stageNotReady, true)
	}
	if a.Guest != "" {
		// A guest never resolves a binding today (ResolveStageBinding); this
		// holds if it ever does.
		return stageErr("write_board is not available on a guest connector", false)
	}
	// The write fence, as post_message: nothing below writes unless the
	// kernel owns stage writes.
	if !b.KernelMayWrite(StageWritesSubject) {
		return stageErr(stageImportInProcess, true)
	}
	// As post_message: an approval-shaped line is refused, before any write
	// (approval is a typed answer on a paired device, never board text).
	if stageApprovalShaped(text) {
		return stageErr(stageApprovalTextRefusal, false)
	}
	by := map[string]any{"role": a.By}
	if binding.Session != "" {
		by["session"] = binding.Session
	}
	byText, stampText := stageBoardJSONText(by), stageBoardJSONText(a.stageStamp(binding.Session, b.callsigns()))
	build := func(it *room.Item) (string, map[string]any, error) {
		if op == stageBoardOpAdd {
			fields := map[string]any{"section": section, "text": text, stageBoardAuthorField: a.By, "by": byText, "stamp": stampText}
			if state != "" {
				fields["state"] = state
			} else if section == "tasks" {
				fields["state"] = "queued"
			} else if section == "questions" {
				fields["state"] = "open"
			}
			if a.Origin != nil {
				fields["origin"] = stageBoardJSONText(a.Origin)
			}
			return "create", fields, nil
		}
		// The context item by any name (its kernel id included): the
		// literal b-ctx check above sees only the id as passed.
		if stageBoardIsCtx(it) {
			return "", nil, stageBoardRefusal(stageBoardCtxRefusal)
		}
		sec := stageBoardItemSection(it)
		if section != "" && section != sec {
			return "", nil, stageBoardRefusal(fmt.Sprintf("item %s is in %s, not %s; an item's section is not changed here", pyRepr(itemID), sec, section))
		}
		switch op {
		case stageBoardOpSet:
			if text != "" {
				return "set", map[string]any{"field": "text", "value": text, "by": byText, "stamp": stampText}, nil
			}
			if !stageBoardStateOK(sec, state) {
				return "", nil, stageBoardStateRefusal(sec, state)
			}
			return "set", map[string]any{"field": "state", "value": state, "by": byText, "stamp": stampText}, nil
		case stageBoardOpDone:
			doneState, ok := stageBoardDoneStates[sec]
			if !ok {
				return "", nil, stageBoardRefusal(fmt.Sprintf("a %s item has no done state; remove it instead", sec))
			}
			if stageBoardItemStateIs(it, doneState) {
				return "", nil, stageBoardAlreadyDone(doneState)
			}
			return "set", map[string]any{"field": "state", "value": doneState, "by": byText, "stamp": stampText}, nil
		}
		return "archive", map[string]any{"closure": "killed", "reason": stageBoardRemoveReason, "by": byText, "stamp": stampText}, nil
	}
	ref := ""
	if op != stageBoardOpAdd {
		ref = itemID
	}
	// A dry run on the board as it stands: a stale board_rev, an unknown item
	// or an op the item refuses is answered before the rate cap, so it spends
	// nothing. The checks that count are the ones under the store's lock.
	if board, cur, ok := b.Rooms.BoardWithRev(binding.RoomID); ok {
		var it *room.Item
		var err error
		switch {
		case cur != rev:
			err = ErrRoomBoardRevStale
		case ref != "":
			it, err = liveBoardItem(board, ref)
		}
		if err == nil {
			_, _, err = build(it)
		}
		if err != nil {
			return stageBoardUnwritten(err, itemID, cur)
		}
	}
	// Board writes have a limiter of their own (w.boards), keyed as posts
	// are: a key prefix would share post_message's namespace, where a client
	// id "board:x" would draw on client x's board bucket.
	rateKey := a.stageRateKey()
	slot, ok := w.boards.take(rateKey, a.stageRateCap())
	if !ok {
		return stageErr(fmt.Sprintf("rate limit: at most %d board writes per %ds from this client; try again shortly",
			a.stageRateCap(), int(stagePostRateWindow/time.Second)), true)
	}
	if w.beforeBoardApply != nil {
		w.beforeBoardApply() // tests only: lands a write between the dry run and the locked one
	}
	kernelID, newRev, cur, err := b.Rooms.ApplyBoardOp(binding.RoomID, rev, ref, build, RoomCaller{Admin: true})
	if err != nil {
		// Nothing was written (a writer that lost the race under the lock, or
		// a board the dry run could not read): the slot is given back.
		w.boards.refund(rateKey, slot)
		return stageBoardUnwritten(err, itemID, cur)
	}
	shownID := kernelID
	if board, _, ok := b.Rooms.BoardWithRev(binding.RoomID); ok && board != nil {
		if it := board.Items[kernelID]; it != nil {
			shownID = stageBoardItemPublicID(it)
		}
	}
	if op != stageBoardOpAdd {
		shownID = itemID
	}
	summary := map[string]string{
		stageBoardOpAdd:    "added to the board",
		stageBoardOpSet:    "updated on the board",
		stageBoardOpDone:   "marked done on the board",
		stageBoardOpRemove: "removed from the board",
	}[op]
	return pyJSON(pyObj{{"item_id", shownID}, {"board_rev", newRev}, {"summary", summary}, {"written", true}})
}

// stageBoardUnwritten is the answer to a board op that wrote nothing: a
// refusal, or done on an item already done, which is answered as a write
// would be (with the unmoved board_rev and written false) and is not an
// error.
func stageBoardUnwritten(err error, itemID, cur string) string {
	var refusal stageBoardRefusal
	var already stageBoardAlreadyDone
	switch {
	case errors.As(err, &already):
		return pyJSON(pyObj{{"item_id", itemID}, {"board_rev", cur}, {"summary", "already " + string(already) + " on the board; nothing was written"}, {"written", false}})
	case errors.Is(err, ErrRoomBoardRevStale):
		return stageBoardStale(cur)
	case errors.Is(err, ErrRoomItemNotFound):
		return stageErr(fmt.Sprintf("no board item with id %s", pyRepr(itemID)), false)
	case errors.Is(err, ErrRoomItemAmbiguous):
		return stageErr(fmt.Sprintf("board item id %s names more than one item", pyRepr(itemID)), false)
	case errors.As(err, &refusal):
		return stageErr(string(refusal), false)
	}
	return stageErr(fmt.Sprintf("write failed: %v", err), true)
}

// stageBoardStale is the answer to a board_rev that is not the board's.
func stageBoardStale(cur string) string {
	return pyJSON(pyObj{{"error", "the board changed since that board_rev; nothing was written. Read it again (read_board) and retry with board_rev below"},
		{"board_rev", cur}, {"retryable", true}})
}
