// mcp_stage_sync.go — native attach_room and stage_sync on the scoped "stage"
// tool set (amendment two-tracks §5.6 T-a/T-b, §6 "Cursors" and "New
// bindings").
//
// Twins of stage-python mcp_connector.py (frozen at 611027f): attach_room
// :1098, stage_sync :1205, and their helpers _live_binding/_room :633-675,
// _cursor_rev :675-684, _digest_history, _drop_noise, _board_short and
// _board_hash. Names, titles, annotations, argument names, defaults and
// result shapes are Python's; the result string is pyJSON (json.dumps form).
//
// The cursor is the caller's: "r<N>" means room revision N, and stage_sync
// returns exactly the lines with rev > N, oldest change first, no duplicate
// and no gap. Imported lines keep their Python rev (§5.6), and every line the
// kernel writes for a Stage room takes the room's next rev
// (RoomBoardStore.AppendStageLine), so the meaning carries across the
// cutover. A line with no rev (an imported legacy line, or one written by a
// path that is not a Stage writer) reads as rev 0, as `h.get("rev") or 0`
// does in Python.
//
// What differs from Python, on purpose or because the kernel has no source:
//   - work counts the room's running worker runs (delegate_task) as threads;
//     queued is always 0, a run starts at once or is refused.
//   - attach_room lists, and every binding resolves to, only the rooms
//     Python's _attachable admits for the caller: not archived, and not a
//     private room this connector was not handed (prefs created_by). The
//     record comes with the room map (StageRoomAccess, written by the
//     importer at publish time from the stopped STATE); a room without one is
//     hidden. A guest sees no room until the kernel carries the guest
//     allowlist (fail closed).
//   - attach_room mints a KB- binding, not a CW- one (§6), and only where
//     writes are admitted for the room (group:stage-writes kernel, or the
//     room's own subject: §5.1 rules a and b). Before the flip it answers
//     the import-in-progress text and writes nothing.
//   - A brief is posted through post_message's own path (fence, rate cap,
//     turner). Its failure is reported in the summary, as Python does.
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// StageRoomRef is one room attach_room may bind: the id the seat knows
// (Python's), the kernel room it is stored as, and its title.
type StageRoomRef struct {
	PythonID string
	KernelID string
	Title    string
}

// StageBindingTable is the optional half of a StageBindingResolver that owns
// a binding table (stageMappedBindings). Without it the tools resolve only:
// nothing slides, no digest is kept and attach_room cannot bind.
type StageBindingTable interface {
	// TouchStageBinding is Python's _touch_binding after a successful
	// resolve (a no-op while writes are not admitted, §5.1 rule b).
	TouchStageBinding(ctx context.Context, bindingID string, b StageBinding)
	// SetStageBindingBoardHash records the board digest sent to the binding,
	// under the same fence.
	SetStageBindingBoardHash(ctx context.Context, bindingID string, b StageBinding, hash string)
	// StageRooms lists the rooms attach_room may bind, in order.
	StageRooms(ctx context.Context) []StageRoomRef
	// MintStageBinding issues a KB- binding for the caller on pythonRoom.
	// errText is a refusal (no table, writes not admitted, no seat).
	MintStageBinding(ctx context.Context, pythonRoom, session string) (bindingID, errText string)
}

// StageFrontTurnAger is an optional StageFrontTurner extension: the running
// front turn's age (front_turn_age_s).
type StageFrontTurnAger interface {
	FrontTurnAge(roomID string) (age time.Duration, ok bool)
}

func (w *stageWiring) touch(ctx context.Context, id string, b StageBinding) {
	if t, ok := w.b.Bindings.(StageBindingTable); ok {
		t.TouchStageBinding(ctx, id, b)
	}
}

// Python's caps, by name.
const (
	stageInboxTextCap   = 1500 // INBOX_TEXT_CAP
	stageBoardTitleCap  = 120  // BOARD_TITLE_CAP
	stageBoardItemsCap  = 20   // BOARD_ITEMS_CAP
	stageCtxItemID      = "b-ctx"
	stageUnknownAuthor  = "unknown" // UNKNOWN_AUTHOR_SPEAKER
	stageSyncKindsAll   = "all"
	stageSyncKindsFinal = "final"
	stageBoardFullText  = "read_board(binding_id, item_id=\"<id>\") returns one item's full text and brief; " +
		"read_board(binding_id) pages the open items"
)

// stageSysKeep is _SYS_KEEP (re.I).
var stageSysKeep = regexp.MustCompile(`(?i)error:|\x{26a0}|refused this turn|returned no reply|couldn't rewind|killed by the server`)

// stageAttachRoomCallsignNote ends the description with what Python's connector
// did not have (stage_callsigns.go).
const stageAttachRoomCallsignNote = "\n\n    Callsigns: when this node's callsign list names your seat with this exact `session`, the output also has\n" +
	"    `callsign`, the name rooms show beside your seat on what this binding writes. It is a label, not a permission."

const stageAttachRoomDescription = "Bind this connector session (claude.ai, ChatGPT/Cog Dot, or any registered OAuth client) to a stage room; returns a short binding_id to carry on every\n" +
	"    later call. Pass `room` (an existing room id) OR `title` (a unique, case-insensitive match on the\n" +
	"    room's title) -- `session` is OPTIONAL and almost always safe to omit entirely; leave it blank unless the\n" +
	"    note below applies to you. Optional `brief` is submitted as a first Cog turn (tagged with the connector's\n" +
	"    attribution). `session`: an opaque, caller-chosen id (any short string is fine -- it does NOT need to look like\n" +
	"    a claude.ai session id). Only worth setting if YOUR runtime expects several of ITS OWN concurrent sessions to\n" +
	"    share this one connector and you need to tell them apart afterward (Chaz 2026-11-18: this was originally\n" +
	"    noticed for claude-web, which has exactly that problem and passes its own session_... id here). If you don't\n" +
	"    have that problem, omit `session` -- the binding and every write still work correctly with no session set.\n" +
	"    Recorded on the binding and carried on every post_message/write_board this binding makes afterward, as\n" +
	"    by={role: <this connector>, session}; stage_sync's `from` stays \"claude-web\" for claude.ai specifically (a\n" +
	"    string, unchanged, so nothing that reads it today breaks), but fetch_message/read_board return the FULL\n" +
	"    by/set_by dict when you ask for one item by id -- that's where the session actually shows up. Output JSON:\n" +
	"    {binding_id, room_id, room_title, summary}. On ambiguity/miss, returns {error, rooms[]} listing\n" +
	"    every open room as {id, title} so the caller can pick.\n" +
	"\n" +
	"    Being woken (MCP Events, events/subscribe): to be woken when Cog finishes a reply in the CogDot room (e354e6), call\n" +
	"    events/subscribe with {\"name\": \"room.cog_message\", \"arguments\": {}, \"delivery\": {\"mode\": \"webhook\", \"url\": <https\n" +
	"    callback>, \"secret\": \"whsec_...\"}} -- `room` defaults to e354e6. For Home pass \"arguments\": {\"room\": \"a1c4ef\"}. You\n" +
	"    can subscribe for any other room only if you opened it or hold a binding for it (attach_room it first). The wake goes\n" +
	"    to YOUR client only; the callback is verified with a signed challenge. events/list shows the exact schema." + stageAttachRoomCallsignNote

const stageSyncDescription = "The single per-turn catch-up call. Returns every message added OR edited since `cursor` (inbox; a reply\n" +
	"    written into a line you already saw comes back with the same id and a higher rev), the board ONLY when it\n" +
	"    changed since this binding last got it, and work-thread state. Pass the `cursor` from the previous\n" +
	"    stage_sync; omit it on the first call to get the newest `limit` messages. Output JSON:\n" +
	"    {cursor, summary, inbox[], board?, board_changed, work, front_busy, front_turn_age_s, more, older}.\n" +
	"    `kinds`: 'all' (default, today's contract -- every line) or 'final' (R4, claude-web eval, a HEURISTIC not a\n" +
	"    precise turn boundary: drops bare sys lines except failure/refusal notices, and all but the LAST of a run of\n" +
	"    consecutive same-thread cog lines -- on a busy room `limit` otherwise fills with noise and a caller can see\n" +
	"    zero real replies). A multi-message reply keeps only its last message; a line already returned can later be\n" +
	"    superseded as more of the turn streams in. The response always says which `kinds` ran, and under 'final' how\n" +
	"    many lines it hid (`filtered`) -- the cut is never silent.\n" +
	"    `front_busy` is true while Cog's own FRONT turn is mid-turn (independent of `work`, which covers dispatched work\n" +
	"    threads only); `front_turn_age_s` is its age in seconds, null when idle.\n" +
	"    `work` is {busy, queued, threads, title?, truncated?, task_hash?}: the running brief as a short title + a hash\n" +
	"    (same hash = same task still running); call read_work_brief for its full text. Board items here are SHORT:\n" +
	"    {id, section, state, title, author?} (title cut at 120 chars, truncated:true if cut); call read_board(binding_id, item_id=...) for one item's full text."

// registerStageSyncTools adds attach_room and stage_sync. Called from
// registerStageTools.
func (m *MCPServer) registerStageSyncTools() {
	str := func(title string) *jsonschema.Schema {
		return &jsonschema.Schema{Type: "string", Title: title, Default: json.RawMessage(`""`)}
	}
	addScopedRawTool(m, &mcp.Tool{
		Name:        "attach_room",
		Title:       "Attach to a stage room",
		Description: stageAttachRoomDescription,
		// Not read-only: `brief` posts a line and gives Cog a turn.
		Annotations: &mcp.ToolAnnotations{Title: "Attach to a stage room", ReadOnlyHint: false, DestructiveHint: stageBool(false)},
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "attach_roomArguments",
			Properties: map[string]*jsonschema.Schema{
				"room": str("Room"), "title": str("Title"), "brief": str("Brief"), "session": str("Session"),
			},
		},
		OutputSchema: stageTextOutputSchema("attach_room"),
	}, stageRawText(stageAttachArgs, m.stageAttachRoomText))

	addScopedRawTool(m, &mcp.Tool{
		Name:        "stage_sync",
		Title:       "Sync room (messages, board, work)",
		Description: stageSyncDescription,
		Annotations: &mcp.ToolAnnotations{Title: "Sync room (messages, board, work)", ReadOnlyHint: true, DestructiveHint: stageBool(false)},
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "stage_syncArguments",
			Properties: map[string]*jsonschema.Schema{
				"binding_id": {Type: "string", Title: "Binding Id"},
				"cursor":     str("Cursor"),
				"limit":      {Type: "integer", Title: "Limit", Default: json.RawMessage("20")},
				"kinds":      {Type: "string", Title: "Kinds", Default: json.RawMessage(`"all"`)},
			},
			Required: []string{"binding_id"},
		},
		OutputSchema: stageTextOutputSchema("stage_sync"),
	}, stageRawText(stageSyncArgs, m.stageSyncText))
}

// ─── attach_room ─────────────────────────────────────────────────────────

type stageAttachIn struct {
	Room, Title, Brief, Session string
}

func stageAttachArgs(raw json.RawMessage) (stageAttachIn, error) {
	var in stageAttachIn
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	empty := ""
	for _, f := range []struct {
		name string
		dst  *string
	}{{"room", &in.Room}, {"title", &in.Title}, {"brief", &in.Brief}, {"session", &in.Session}} {
		if *f.dst, err = stageStrArg(args, f.name, &empty); err != nil {
			return in, err
		}
	}
	return in, nil
}

func stageRoomTitle(r StageRoomRef) string {
	if r.Title == "" {
		return "untitled"
	}
	return r.Title
}

func stageRoomList(rooms []StageRoomRef) []pyObj {
	out := make([]pyObj, 0, len(rooms))
	for _, r := range rooms {
		out = append(out, pyObj{{"id", r.PythonID}, {"title", stageRoomTitle(r)}})
	}
	return out
}

// stageAttachRoomText is attach_room's body, Python's order of checks.
func (m *MCPServer) stageAttachRoomText(ctx context.Context, in stageAttachIn) string {
	w := m.stageReady()
	if w == nil {
		return stageErr(stageNotReady, true)
	}
	tbl, ok := w.b.Bindings.(StageBindingTable)
	if !ok {
		return stageErr(stageNotReady, true)
	}
	if stageKeyScopeFromContext(ctx) != nil && strings.TrimFunc(in.Brief, pyIsSpace) != "" {
		// The brief is posted with a reply turn (below), which a share-key
		// caller may not start; refused before any binding is minted.
		return stageErr(stageKeyBriefRefusal, false)
	}
	rooms := tbl.StageRooms(ctx)
	rid := strings.TrimFunc(in.Room, pyIsSpace)
	ttl := strings.TrimFunc(in.Title, pyIsSpace)
	var target *StageRoomRef
	if rid != "" {
		for i := range rooms {
			if rooms[i].PythonID == rid {
				target = &rooms[i]
				break
			}
		}
		if target == nil {
			return pyJSON(pyObj{{"error", fmt.Sprintf("no room with id %s", pyRepr(rid))}, {"rooms", stageRoomList(rooms)}, {"retryable", false}})
		}
	}
	if target == nil && ttl != "" {
		var hits []StageRoomRef
		for _, r := range rooms {
			if strings.EqualFold(strings.TrimFunc(r.Title, pyIsSpace), ttl) {
				hits = append(hits, r)
			}
		}
		switch {
		case len(hits) == 1:
			target = &hits[0]
		case len(hits) > 1:
			return pyJSON(pyObj{{"error", fmt.Sprintf("title %s matches %d rooms; pass room=<id>", pyRepr(ttl), len(hits))},
				{"rooms", stageRoomList(hits)}, {"retryable", false}})
		default:
			return pyJSON(pyObj{{"error", fmt.Sprintf("no room titled %s", pyRepr(ttl))}, {"rooms", stageRoomList(rooms)}, {"retryable", false}})
		}
	}
	if target == nil {
		if len(rooms) != 1 {
			return pyJSON(pyObj{{"error", "which room? pass room=<id> or title=<exact title>"},
				{"rooms", stageRoomList(rooms)}, {"retryable", false}})
		}
		target = &rooms[0]
	}

	bid, errText := tbl.MintStageBinding(ctx, target.PythonID, strings.TrimFunc(in.Session, pyIsSpace))
	if errText != "" {
		return stageErr(errText, errText == stageNotReady || errText == stageImportInProcess || errText == stageBindingSeatCapText)
	}
	rtitle := stageRoomTitle(*target)
	boundAs, callsign := "this connector", ""
	if a, ok := w.b.Attribute(ctx); ok {
		if a.Legacy {
			boundAs = stageClaudeWeb
		}
		// What the next line would carry; it is looked up again when written.
		callsign = w.b.callsigns().name(a.Seat, strings.TrimFunc(in.Session, pyIsSpace))
	}
	bound := func(summary string) string {
		out := pyObj{{"binding_id", bid}, {"room_id", target.PythonID}, {"room_title", rtitle}, {"summary", summary}}
		if callsign != "" {
			out = append(out, pyKV{"callsign", callsign})
		}
		return pyJSON(out)
	}
	if brief := strings.TrimFunc(in.Brief, pyIsSpace); brief != "" {
		res := m.stagePostMessageText(ctx, stagePostIn{BindingID: bid, Text: brief, Turn: "reply"})
		var got struct {
			Error *string `json:"error"`
		}
		if json.Unmarshal([]byte(res), &got) == nil && got.Error != nil {
			return bound(fmt.Sprintf("bound to %s, but the brief turn failed: %s", rtitle, *got.Error))
		}
	}
	return bound(fmt.Sprintf("bound to room %s (%s) as %s", rtitle, target.PythonID, boundAs))
}

// ─── stage_sync ──────────────────────────────────────────────────────────

type stageSyncIn struct {
	BindingID string
	Cursor    string
	Limit     int
	Kinds     string
}

// stageSyncArgs is FastMCP's handling of stage_sync(binding_id: str,
// cursor: str = "", limit: int = 20, kinds: str = "all"), then the tool's own
// `max(1, min(int(limit or 20), 50))`.
func stageSyncArgs(raw json.RawMessage) (stageSyncIn, error) {
	in := stageSyncIn{Limit: 20}
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	if in.BindingID, err = stageStrArg(args, "binding_id", nil); err != nil {
		return in, err
	}
	empty, all := "", stageSyncKindsAll
	if in.Cursor, err = stageStrArg(args, "cursor", &empty); err != nil {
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
	if in.Kinds, err = stageStrArg(args, "kinds", &all); err != nil {
		return in, err
	}
	return in, nil
}

// stagePyIntIsZero reports whether a value pyLaxInt accepted is zero (False,
// 0, "0", 0.0), which `limit or 20` replaces with the default.
func stagePyIntIsZero(v json.RawMessage) bool {
	s := strings.TrimSpace(string(v))
	if s == "false" {
		return true
	}
	if s != "" && s[0] == '"' {
		var str string
		if json.Unmarshal(v, &str) != nil {
			return false
		}
		mm := pyLaxIntString.FindStringSubmatch(strings.TrimFunc(str, unicode.IsSpace))
		return mm != nil && strings.Trim(strings.ReplaceAll(mm[2], "_", ""), "0") == ""
	}
	f, err := strconv.ParseFloat(s, 64)
	return err == nil && f == 0
}

// stageHistLine is one history line as _digest_history reads it.
type stageHistLine struct {
	body map[string]any
	rev  int64 // `h.get("rev") or 0`
}

func (h stageHistLine) get(k string) any { return h.body[k] }
func (h stageHistLine) str(k string) string {
	s, _ := h.body[k].(string)
	return s
}

// id is the line's Python id; a line post_message wrote carries "mid".
func (h stageHistLine) id() any {
	if v, ok := h.body["id"]; ok {
		return pyValue(v)
	}
	if v, ok := h.body["mid"]; ok {
		return pyValue(v)
	}
	return nil
}

// kind: a post_message line has none and is a person's (or connector's)
// words, "me" (stage_front_backend.go reads it the same way).
func (h stageHistLine) kind() string {
	if k, ok := h.body["kind"].(string); ok {
		return k
	}
	if _, ok := h.body["kind"]; !ok {
		return "me"
	}
	return ""
}

// stageHistLineOf is a stored line body as a history line.
func stageHistLineOf(body map[string]any) stageHistLine {
	h := stageHistLine{body: body}
	if r, ok := stageLineRev(body["rev"]); ok {
		h.rev = r
	}
	return h
}

// stageRoomHistory is room.history for a kernel room: its stored line
// bodies in log order.
func stageRoomHistory(rooms *RoomBoardStore, roomID string) []stageHistLine {
	lines := rooms.LineBodies(roomID)
	out := make([]stageHistLine, 0, len(lines))
	for _, l := range lines {
		out = append(out, stageHistLineOf(l.Body))
	}
	return out
}

// stageRoomHeadRev is room.rev: the highest rev any line carries (Room
// recomputes it the same way at load, rooms.py:228).
func stageRoomHeadRev(rooms *RoomBoardStore, roomID string) int64 {
	if rooms == nil {
		return 0
	}
	var head int64
	for _, h := range stageRoomHistory(rooms, roomID) {
		if h.rev > head {
			head = h.rev
		}
	}
	return head
}

// stageCursorRev is _cursor_rev: "r<N>" is revision N; a bare message id is
// that line's rev; anything else (or nothing) is a first sync (ok false).
func stageCursorRev(hist []stageHistLine, cursor string) (int64, bool) {
	c := strings.TrimFunc(cursor, pyIsSpace)
	if strings.HasPrefix(c, "r") && len(c) > 1 && strings.Trim(c[1:], "0123456789") == "" {
		if n, err := strconv.ParseInt(c[1:], 10, 64); err == nil {
			return n, true
		}
	}
	if c == "" {
		return 0, false
	}
	for _, h := range hist {
		if id, ok := h.id().(string); ok && id == c {
			return h.rev, true
		}
	}
	return 0, false
}

// stagePyEq is Python == on two JSON-shaped values (None == None).
func stagePyEq(a, b any) bool { return pyJSON(pyValue(a)) == pyJSON(pyValue(b)) }

// stageIsNoise is _is_noise_line.
func stageIsNoise(h stageHistLine, next *stageHistLine) bool {
	switch h.kind() {
	case "sys":
		return !pyTruthy(h.get("level")) && !stageSysKeep.MatchString(stagePyStr(h.get("text")))
	case "cog":
		if next == nil || next.kind() != "cog" || !stagePyEq(next.get("thread"), h.get("thread")) {
			return false
		}
		t, nt := h.get("turn"), next.get("turn")
		return t == nil || nt == nil || stagePyEq(t, nt)
	}
	return false
}

// stagePyStr is str(h.get("text") or "").
func stagePyStr(v any) string {
	if !pyTruthy(v) {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return pyJSON(pyValue(v))
}

// stageDropNoise is _drop_noise.
func stageDropNoise(hist []stageHistLine) []stageHistLine {
	out := make([]stageHistLine, 0, len(hist))
	for i, h := range hist {
		var next *stageHistLine
		if i+1 < len(hist) {
			next = &hist[i+1]
		}
		if stageIsNoise(h, next) {
			continue
		}
		out = append(out, h)
	}
	return out
}

// stageSender is _sender.
func stageSender(owner string, h stageHistLine) any {
	if owner == "" {
		owner = "chaz"
	}
	kind := h.kind()
	if kind == "me" {
		by := h.get("by")
		if !pyTruthy(by) {
			return stageUnknownAuthor
		}
		if !stagePyEq(by, owner) {
			return pyValue(by)
		}
	}
	switch kind {
	case "me":
		return "chaz"
	case "cog":
		return "cog"
	case "room":
		return "stage"
	}
	if _, ok := h.body["kind"]; !ok {
		return nil
	}
	return pyValue(h.get("kind"))
}

// stageAttachmentMeta is _attachment_meta.
func stageAttachmentMeta(h stageHistLine) []pyObj {
	files, _ := h.get("files").([]any)
	var out []pyObj
	for _, f := range files {
		d, ok := f.(map[string]any)
		if !ok || !pyTruthy(d["id"]) {
			continue
		}
		o := pyObj{{"id", pyValue(d["id"])}, {"name", pyValue(d["name"])}, {"mime", pyValue(d["mime"])}, {"size", pyValue(d["size"])}}
		if d["digest"] != nil { // upload_file's lines; Python's have none
			o = append(o, pyKV{"digest", pyValue(d["digest"])})
		}
		if d["w"] != nil {
			o = append(o, pyKV{"w", pyValue(d["w"])})
		}
		if d["h"] != nil {
			o = append(o, pyKV{"h", pyValue(d["h"])})
		}
		out = append(out, o)
	}
	return out
}

// stageOriginMeta is a line's origin as the tools show it, nil when it has
// none. A line a share key wrote also shows its link id (origin.link,
// stageKeyAttribution), so two links of the same actor are told apart, and one
// from a listed interface its callsign, from the line's stamp.
func stageOriginMeta(h stageHistLine) pyObj {
	o, ok := h.get("origin").(map[string]any)
	if !ok {
		return nil
	}
	origin := pyObj{{"kind", pyValue(o["kind"])}, {"label", pyValue(o["label"])}}
	if pyTruthy(o["actor"]) {
		origin = append(origin, pyKV{"actor", pyValue(o["actor"])}, pyKV{"principal", pyValue(o["principal"])})
	}
	if name := stageStampCallsign(h.get("stamp")); name != "" {
		origin = append(origin, pyKV{"callsign", name})
	}
	if link, ok := o["link"].(string); ok && link != "" && o["kind"] == stageKeyOriginKind {
		origin = append(origin, pyKV{"link", link})
	}
	return origin
}

// stageInboxItem is one line as stage_sync's inbox shows it.
func stageInboxItem(owner string, h stageHistLine) pyObj {
	full := stagePyStr(h.get("text"))
	var rev any
	if v, ok := h.body["rev"]; ok {
		rev = pyValue(v)
	}
	item := pyObj{{"id", h.id()}, {"rev", rev}, {"from", stageSender(owner, h)}, {"text", clipRunes(full, stageInboxTextCap)}}
	total := len([]rune(full))
	if total > stageInboxTextCap {
		// Right after the text, where a reader is when the text stops.
		item = append(item, pyKV{"cut", stageCutNote(stageInboxTextCap, total)})
	}
	item = append(item, pyKV{"ts", pyValue(h.get("ts"))}, pyKV{"thread", pyValue(h.get("thread"))})
	if origin := stageOriginMeta(h); origin != nil {
		item = append(item, pyKV{"origin", origin})
	}
	if total > stageInboxTextCap {
		item = append(item, pyKV{"truncated", true})
	}
	if files := stageAttachmentMeta(h); len(files) > 0 {
		item = append(item, pyKV{"files", files})
	}
	return item
}

type stageDigest struct {
	cursor   string
	inbox    []pyObj
	more     bool
	older    bool
	kinds    string
	filtered int
}

// stageDigestHistory is _digest_history.
func stageDigestHistory(owner string, raw []stageHistLine, cursor string, limit int, kinds string) stageDigest {
	c, hasCursor := stageCursorRev(raw, cursor)
	if kinds == "" {
		kinds = stageSyncKindsAll
	}
	hist := raw
	if kinds == stageSyncKindsFinal {
		hist = stageDropNoise(raw)
	}
	// head is room.rev: the whole history's, not the kept lines' (Python's
	// `getattr(room, "rev", 0) or ...`), so kinds=final ends at the same cursor.
	var head int64
	for _, h := range raw {
		if h.rev > head {
			head = h.rev
		}
	}
	d := stageDigest{kinds: kinds, filtered: len(raw) - len(hist)}
	var shown []stageHistLine
	var newCursor int64
	if !hasCursor {
		shown = hist
		if len(hist) > limit {
			shown = hist[len(hist)-limit:]
		}
		d.older = len(hist) > limit
		newCursor = head
	} else {
		var changed []stageHistLine
		for _, h := range hist {
			if h.rev > c {
				changed = append(changed, h)
			}
		}
		sort.SliceStable(changed, func(i, j int) bool { return changed[i].rev < changed[j].rev })
		d.more = len(changed) > limit
		shown = changed
		if d.more {
			shown = changed[:limit]
			newCursor = shown[len(shown)-1].rev
			if newCursor == 0 {
				newCursor = c
			}
		} else {
			newCursor = max(c, head)
		}
	}
	d.cursor = "r" + strconv.FormatInt(newCursor, 10)
	d.inbox = make([]pyObj, 0, len(shown))
	for _, h := range shown {
		d.inbox = append(d.inbox, stageInboxItem(owner, h))
	}
	return d
}

// stageBoardShort is _board_short.
func stageBoardShort(it map[string]any) pyObj {
	text := stagePyStr(it["text"])
	section := any("tasks")
	if v, ok := it["section"]; ok {
		section = pyValue(v)
	}
	out := pyObj{{"id", pyValue(it["id"])}, {"section", section}, {"state", pyValue(it["state"])},
		{"title", clipRunes(text, stageBoardTitleCap)}}
	if pyTruthy(it["author"]) {
		out = append(out, pyKV{"author", pyValue(it["author"])})
	}
	if len([]rune(text)) > stageBoardTitleCap {
		out = append(out, pyKV{"truncated", true})
	}
	return out
}

// stageBoardDigest builds stage_sync's board field, its hash (with the
// stage-authored b-ctx item left out, as _board_hash is called), and the
// b-ctx line. ok is false when the room has no board (Python's board = {}).
func stageBoardDigest(rooms *RoomBoardStore, roomID string) (board pyObj, hash string, ctxLine any, hasCtx bool) {
	b, ok := rooms.Board(roomID)
	if !ok {
		return pyObj{}, stageBoardHash(pyObj{}), nil, false
	}
	items := stageBoardItems(b)
	var counts stageBoardCounts
	seenCtx := false
	for _, it := range items {
		if pyStrEq(it["id"], stageCtxItemID) && !seenCtx {
			// next((it.get("text") ...), None), then `if ctx_line is not None`.
			seenCtx = true
			if it["text"] != nil {
				ctxLine, hasCtx = pyValue(it["text"]), true
			}
		}
		sec, _ := it["section"].(string)
		if sec == "" {
			sec = "tasks"
		}
		state, _ := it["state"].(string)
		if sec != "tasks" {
			continue
		}
		n := counts.slot(state)
		if n == nil || (state == "reported" && stageTruthy(it["collected"])) {
			continue
		}
		*n++
	}
	short := make([]pyObj, 0, min(len(items), stageBoardItemsCap))
	for i, it := range items {
		if i >= stageBoardItemsCap {
			break
		}
		short = append(short, stageBoardShort(it))
	}
	countsObj := pyObj{{"queued", counts.Queued}, {"running", counts.Running}, {"done", counts.Done},
		{"blocked", counts.Blocked}, {"reported", counts.Reported}, {"processed", counts.Processed},
		{"waiting", counts.Waiting}, {"stalled", counts.Stalled}, {"killed", counts.Killed}}
	board = pyObj{{"counts", countsObj}, {"items", short}, {"full_text", stageBoardFullText}}
	if len(items) > stageBoardItemsCap {
		board = append(board, pyKV{"board_truncated", true}, pyKV{"board_total", len(items)})
	}
	forHash := make(pyObj, 0, len(board))
	for _, kv := range board {
		if kv.K == "items" {
			kept := make([]pyObj, 0, len(short))
			for _, it := range short {
				if !pyStrEq(pyObjGet(it, "id"), stageCtxItemID) {
					kept = append(kept, it)
				}
			}
			kv = pyKV{"items", kept}
		}
		forHash = append(forHash, kv)
	}
	return board, stageBoardHash(forHash), ctxLine, hasCtx
}

// stageBoardHash is _board_hash: sha256 of json.dumps(board, sort_keys=True)
// cut to 16 hex digits.
func stageBoardHash(board pyObj) string {
	sum := sha256.Sum256([]byte(pyJSON(pySortKeys(board))))
	return hex.EncodeToString(sum[:])[:16]
}

// pySortKeys returns v with every object's keys sorted, as sort_keys=True
// writes them (Python sorts str by code point, which is UTF-8 byte order).
func pySortKeys(v any) any {
	switch x := v.(type) {
	case pyObj:
		out := make(pyObj, len(x))
		for i, kv := range x {
			out[i] = pyKV{kv.K, pySortKeys(kv.V)}
		}
		sort.SliceStable(out, func(i, j int) bool { return out[i].K < out[j].K })
		return out
	case []pyObj:
		out := make([]pyObj, len(x))
		for i, e := range x {
			out[i] = pySortKeys(e).(pyObj)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = pySortKeys(e)
		}
		return out
	}
	return v
}

func pyObjGet(o pyObj, k string) any {
	for _, kv := range o {
		if kv.K == k {
			return kv.V
		}
	}
	return nil
}

func pyStrEq(v any, s string) bool {
	x, ok := v.(string)
	return ok && x == s
}

// pyTruthy is Python's bool() on a JSON-shaped value.
func pyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case json.Number:
		f, err := x.Float64()
		return err != nil || f != 0
	case map[string]any:
		return len(x) > 0
	case []any:
		return len(x) > 0
	}
	return true
}

// pyValue converts a stored (JCS-decoded) JSON value to what pyJSON writes.
// An integral number is an int: the kernel's canonical form already wrote
// Python's 12.0 as 12, so the float/int distinction is not recoverable.
// Object keys come out sorted (the stored form kept no order).
func pyValue(v any) any {
	switch x := v.(type) {
	case nil, bool, string, int, int64:
		return x
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
			return int64(x)
		}
		return x
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		f, _ := x.Float64()
		return pyValue(f)
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(pyObj, 0, len(keys))
		for _, k := range keys {
			out = append(out, pyKV{k, pyValue(x[k])})
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = pyValue(e)
		}
		return out
	}
	return fmt.Sprint(v)
}

// stageSyncText is stage_sync's body.
func (m *MCPServer) stageSyncText(ctx context.Context, in stageSyncIn) string {
	w := m.stageReady()
	if w == nil {
		return stageErr(stageNotReady, true)
	}
	binding, errText := w.b.Bindings.ResolveStageBinding(ctx, in.BindingID)
	if errText != "" {
		return stageErr(errText, false)
	}
	w.touch(ctx, in.BindingID, binding)
	limit := max(1, min(in.Limit, 50))
	kinds := in.Kinds
	if kinds != stageSyncKindsAll && kinds != stageSyncKindsFinal {
		kinds = stageSyncKindsAll
	}
	owner := ""
	if spec, ok := w.b.Rooms.Spec(binding.RoomID); ok {
		owner = spec.Owner
	}
	dig := stageDigestHistory(owner, stageRoomHistory(w.b.Rooms, binding.RoomID), in.Cursor, limit, kinds)

	board, bh, ctxLine, hasCtx := stageBoardDigest(w.b.Rooms, binding.RoomID)
	boardChanged := in.Cursor == "" || binding.BoardHash != bh
	if boardChanged {
		if t, ok := w.b.Bindings.(StageBindingTable); ok {
			t.SetStageBindingBoardHash(ctx, in.BindingID, binding, bh)
		}
	}
	running := w.b.Work.running(binding.RoomID)
	work := pyObj{{"busy", running > 0}, {"queued", 0}, {"threads", running}}

	frontBusy, age := false, any(nil)
	var ageS float64
	if w.b.Turner != nil && w.b.Turner.FrontBusy(binding.RoomID) {
		frontBusy = true
		if a, ok := w.b.Turner.(StageFrontTurnAger); ok {
			if d, ok := a.FrontTurnAge(binding.RoomID); ok {
				ageS = math.Max(0, d.Seconds())
			}
		}
		ageS = math.Round(ageS*10) / 10
		age = ageS
	}
	n := len(dig.inbox)
	summary := "Nothing new."
	if n > 0 {
		s := "s"
		if n == 1 {
			s = ""
		}
		summary = fmt.Sprintf("%d new message%s since last sync.", n, s)
	}
	if frontBusy {
		summary += fmt.Sprintf(" Cog's front turn is running (%ds).", int(ageS))
	}
	out := pyObj{{"cursor", dig.cursor}, {"summary", summary}, {"inbox", dig.inbox}, {"board_changed", boardChanged},
		{"work", work}, {"front_busy", frontBusy}, {"front_turn_age_s", age}, {"more", dig.more}, {"older", dig.older},
		{"kinds", dig.kinds}}
	if dig.kinds == stageSyncKindsFinal {
		out = append(out, pyKV{"filtered", dig.filtered})
	}
	if hasCtx {
		out = append(out, pyKV{"context", ctxLine})
	}
	if boardChanged {
		out = append(out, pyKV{"board", board})
	}
	return pyJSON(out)
}
