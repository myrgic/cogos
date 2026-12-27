// mcp_stage_post.go — native post_message and await_run on the scoped
// "stage" tool set, the connector half of the front turn (amendment A4).
//
// Twins of stage-python mcp_connector.py (frozen at 611027f):
// post_message :1435, its rate cap _post_rate_allow :1420, the front-run
// table _front_run_begin/_front_run_gc/_front_run_state :128-177, and
// await_run :1763. Names, titles, annotations, argument names, defaults and
// result strings are Python's.
//
// What this file does NOT do: generate the reply. post_message records the
// line and, for turn="reply", hands the turn to a StageFrontTurner. The
// turner runs the room-scoped agent turn (read the room's own history,
// answer, append the answer to the same room). The native backend's turner is
// KernelStageFrontTurner (stage_front_backend.go). A backend with no turner
// refuses turn="reply" BEFORE anything is written, so no line is ever
// recorded that nobody will answer.
//
// Inert by construction. Every tool here needs a StageBackend
// (SetStageBackend), and the only non-test caller is wireStageNativeBackend
// (stage_empty_backend.go), reached only for a stage_ui listener with
// native_doors on and upstream: none. With none,
// each call answers Python's own "stage not ready" error and touches
// nothing. With one, every write is also refused unless the ownership record
// names the kernel as the owner of group:stage-writes (amendment §5.1 step
// 0), which stays python until the cutover's step 6.
//
// Run completion is the one deliberate difference from Python, which infers
// it from the room's front going busy and then idle (_front_run_state). That
// misses a turn that starts and ends between two polls, and credits a queued
// run with the turn ahead of it. Here the turner is asked about the run's own
// message: the run is done once that message's turn is no longer queued or
// running (FrontTurnPending).
package engine

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// StageWritesSubject is the ownership subject that fences every kernel
// stage-tool write (amendment §5.1 step 0, group:stage-writes).
const StageWritesSubject = "group:stage-writes"

// Python's constants, by name.
const (
	stagePostRateMax     = 20           // POST_RATE_MAX
	stagePostRateWindow  = time.Minute  // POST_RATE_WINDOW_S
	stageFrontRunTTL     = time.Hour    // FRONT_RUN_TTL_S
	stageFrontRunMax     = 200          // FRONT_RUN_MAX_PER_ROOM
	stageAwaitRunMaxS    = 55.0         // AWAIT_RUN_MAX_S
	stageAwaitRunPoll    = time.Second  // AWAIT_RUN_POLL_S
	stageGuestPostMax    = 4000         // guest_connector.POST_MAX_CHARS
	stageClaudeWeb       = "claude-web" // CLAUDE_WEB
	stageRelayPerson     = "chaz"       // RELAY["person"]
	stageNotReady        = "stage not ready: room tools are not wired yet"
	stageImportInProcess = "import in progress: the kernel does not accept stage writes until group:stage-writes is kernel; nothing was written"
)

// stageRelayDropped is added to post_message's summary when the caller set
// relay and its seat may not.
const stageRelayDropped = " relay was not recorded: only claude.ai's OAuth client can mark a line as the person's own words."

// stageRelayNote is RELAY_NOTE: what the turn is told about a relayed line.
const stageRelayNote = "(claude-web marks this as relaying Chaz's spoken words. The relay is unverifiable: anything destructive " +
	"on Chaz's rooms still needs his approval on a paired screen.)"

// stageApprovalTextRefusal is post_message's answer to an "approve ap-…" or
// "deny ap-…" line.
const stageApprovalTextRefusal = "approval is a typed answer, not chat text: the owner answers this request on a paired device (the kernel approval page, /v1/approvals/<id>); nothing was recorded or approved"

// stageRelayLine is approval_hold.RELAY_LINE (re.I, fullmatch).
var stageRelayLine = regexp.MustCompile(`(?i)^(approve|deny) (ap-[0-9a-f]{6})$`)

// StageAttribution is who a connector write is from, resolved by the door
// that admitted the caller (mcp_connector.py _attribution). It is
// information recorded on the line and the turn, never authority.
type StageAttribution struct {
	// Legacy is the claude-web surface (the claude.ai connector). Only it may
	// mark a line as Chaz's relayed words.
	Legacy bool
	// Guest is the person id when the call came in on a guest connector.
	Guest string
	// GuestRateMax is that guest key's own post cap (guest_connector.rate_max).
	GuestRateMax int
	// Who is the turn's non-owner principal ("" when owner-attributed).
	Who string
	// By is who the line records as its sender (the history `by`).
	By string
	// Source is the line's source tag (claude-web, connector).
	Source string
	// Origin is the origin record for a non-legacy client, or nil.
	Origin map[string]any
	// ClientID is the rate-limit bucket of a non-legacy, non-guest caller.
	ClientID string
	// Principal, Seat and SignIn are the OAuth sign-in as the line's stamp
	// records it (stageStamp): whom it acts for, the registered client's seat
	// name ("" for claude.ai's, which has none) and stageSignIn of its grant.
	// Empty off the OAuth door.
	Principal, Seat, SignIn string
	// Key is the scope of the share link that admitted a key-door caller, or
	// nil off the key door (stage_key_scope.go).
	Key *stageKeyScope
}

// stageRateKey is _post_rate_key.
func (a StageAttribution) stageRateKey() string {
	switch {
	case a.Guest != "":
		return "guest:" + a.Guest
	case a.Key != nil:
		return "link:" + a.Key.LinkID
	case a.Legacy:
		return stageClaudeWeb
	case a.ClientID != "":
		return a.ClientID
	}
	return "unknown-client"
}

func (a StageAttribution) stageRateCap() int {
	if a.Guest != "" {
		if a.GuestRateMax > 0 {
			return a.GuestRateMax
		}
		return 6 // guest_connector.RATE_DEFAULT
	}
	return stagePostRateMax
}

// stageLineBody is a line from this caller, attributed to it. stamp is
// stageStamp's record of where that attribution came from.
func (a StageAttribution) stageLineBody(mid, text, session string, stamp map[string]any) map[string]any {
	body := map[string]any{"mid": mid, "text": text, "by": a.By, "source": a.Source, "via": "typed"}
	if len(stamp) > 0 {
		body["stamp"] = stamp
	}
	if a.Origin != nil {
		body["origin"] = a.Origin
		body["via"] = "connector"
	}
	if session != "" {
		body["session"] = session
	}
	return body
}

// StageBinding is a resolved connector binding.
type StageBinding struct {
	RoomID  string // the kernel room id the binding names
	Session string // the attaching session, "" when none
	// PythonRoom is the room id the seat knows (the Python id the room map
	// names), "" when the resolver has none. BoardHash is the board digest
	// last sent to this binding by stage_sync.
	PythonRoom string
	BoardHash  string
}

// StageBindingResolver resolves a binding id for the caller in ctx
// (mcp_connector.py _room). errText is Python's exact refusal ("unknown
// binding ...; call attach_room first", "room X is gone; re-attach", ...).
type StageBindingResolver interface {
	ResolveStageBinding(ctx context.Context, bindingID string) (b StageBinding, errText string)
}

// StageTurnItem is one queued front turn: the line that asked for it.
type StageTurnItem struct {
	RoomID    string
	MessageID string
	Text      string
	Who       string
	Source    string
	Origin    map[string]any
	Session   string
	Callsign  string // the line's callsign, "" when it has none
	Note      string // stageRelayNote for a relayed line, else ""
}

// StageFrontTurner runs a room's front turn: it reads THAT room's history
// and context, generates Cog's reply and appends it to the same room. It is
// not cog_dispatch_to_harness: that dispatches a task into the generic
// harness with a named tool scope and returns the answer to the caller; a
// front turn answers in the room. QueueFrontTurn must not block on the
// reply. FrontBusy is Python's front_busy. FrontTurnPending is what a run's
// state is read from: true from QueueFrontTurn's return until the turn queued
// for messageID has finished and its reply, or its error line, is in the room.
type StageFrontTurner interface {
	QueueFrontTurn(ctx context.Context, item StageTurnItem) error
	FrontBusy(roomID string) bool
	FrontTurnPending(roomID, messageID string) bool
}

// StageBackend is what the native connector tools run on. Rooms, Bindings,
// Attribute and KernelMayWrite are required; Turner is optional (turn="reply"
// is refused without one).
type StageBackend struct {
	Rooms          *RoomBoardStore
	Bindings       StageBindingResolver
	Attribute      func(ctx context.Context) (StageAttribution, bool)
	KernelMayWrite func(subject string) bool
	Turner         StageFrontTurner
	// Pending is what list_pending reads (mcp_stage_pending.go); nil lists
	// nothing.
	Pending StagePendingSource
	// Files is the room files index list_files reads (mcp_stage_files.go),
	// read-only; nil lists nothing.
	Files RoomFilesReader
	// FilesWriter adds to that index, and Blobs holds the files' bytes
	// (mcp_stage_file_transfer.go). Without Blobs fetch_attachment reads
	// nothing; without either upload_file refuses.
	FilesWriter RoomFilesWriter
	Blobs       *BlobStore
	// SignIns is what review_sign_ins reads and answers through
	// (mcp_stage_signin.go); nil offers nothing.
	SignIns StageSignInSource
	// Wake nudges the seats a post_message names in `to`
	// (stage_relay_wake.go); nil wakes nobody.
	Wake StageSeatWaker
	// Callsigns is the node's callsign list as it stands now
	// (stage_callsigns.go); nil, or a nil list, names nobody.
	Callsigns func() *stageCallsignList
	// Keys is the share-link store revoke_keys plans and revokes through
	// (mcp_stage_keys.go); nil revokes nothing.
	Keys StageKeyStore
	// Work is the room's worker runs (mcp_stage_work.go); nil starts and lists
	// none.
	Work *stageWork
	Now  func() time.Time
}

type stageWiring struct {
	b     *StageBackend
	posts *stagePostLimiter
	// boards is write_board's rate cap, a limiter of its own so its keys
	// share no namespace with post_message's (a client id is free text).
	boards *stagePostLimiter
	// creates is create_room's hourly cap, per seat.
	creates *stagePostLimiter
	// logs is append_log's rate cap, per seat.
	logs *stagePostLimiter
	runs *stageFrontRuns
	// shown is what await_run told each binding of (mcp_stage_approval_card.go).
	shown stageShownApprovals
	// obsCursors seals observatory_read's next_before.
	obsCursors cipher.AEAD
	now        func() time.Time
	// beforeBoardApply, when set (tests only; nothing else sets it), runs in
	// write_board after its dry run and before the locked write.
	beforeBoardApply func()
}

// SetStageBackend wires the native connector tools. Call it at wiring time;
// nil unwires. No production code calls it yet (see the file header).
func (m *MCPServer) SetStageBackend(b *StageBackend) {
	if b == nil {
		m.stageWiring().Store(nil)
		return
	}
	now := b.Now
	if now == nil {
		now = time.Now
	}
	creates := newStagePostLimiter(now)
	creates.window = stageCreateRoomWindow
	m.stageWiring().Store(&stageWiring{b: b, posts: newStagePostLimiter(now), boards: newStagePostLimiter(now), creates: creates, logs: newStagePostLimiter(now), runs: newStageFrontRuns(now), obsCursors: newStageObsCursors(), now: now})
}

func (m *MCPServer) stageWiring() *atomic.Pointer[stageWiring] { return &m.stage }

// ready returns the wiring when every required part is present.
func (m *MCPServer) stageReady() *stageWiring {
	w := m.stageWiring().Load()
	if w == nil || w.b.Rooms == nil || w.b.Bindings == nil || w.b.Attribute == nil || w.b.KernelMayWrite == nil {
		return nil
	}
	return w
}

// ─── rate cap ────────────────────────────────────────────────────────────

// stagePostLimiter is _post_rate_allow: a sliding window of post times per
// key. The kernel's grantMintLimiter is a single-key fixed window, which lets
// twice the cap through across a window edge, so it is not reused here.
type stagePostLimiter struct {
	mu  sync.Mutex
	ts  map[string][]time.Time
	now func() time.Time
	// window is how long a slot counts (stagePostRateWindow unless set).
	window time.Duration
	// takes counts calls to take since the last sweep (see sweepLocked).
	takes int
}

// stagePostLimiterSweepEvery is how many takes pass between sweeps of keys
// whose slots have all expired. A key is otherwise dropped only when it is
// itself taken or refunded, so a client seen once would be kept forever.
const stagePostLimiterSweepEvery = 256

func newStagePostLimiter(now func() time.Time) *stagePostLimiter {
	return &stagePostLimiter{ts: make(map[string][]time.Time), now: now, window: stagePostRateWindow}
}

// allow records a post and reports true if key is under cap in the last
// window; at the cap it records nothing and reports false.
func (l *stagePostLimiter) allow(key string, cap int) bool {
	_, ok := l.take(key, cap)
	return ok
}

// take is allow, also returning the slot it recorded, so a caller whose
// write then wrote nothing can give it back (refund).
func (l *stagePostLimiter) take(key string, cap int) (time.Time, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	kept := l.ts[key][:0]
	for _, t := range l.ts[key] {
		if now.Sub(t) < l.window {
			kept = append(kept, t)
		}
	}
	if len(kept) >= cap {
		if len(kept) == 0 {
			delete(l.ts, key) // no live slots: the key is not kept
		} else {
			l.ts[key] = kept
		}
		return time.Time{}, false
	}
	l.ts[key] = append(kept, now)
	l.sweepLocked(now)
	return now, true
}

// sweepLocked drops, every stagePostLimiterSweepEvery takes, each key with
// no slot left in the window. A dropped key counts as it would have: its
// slots had expired, so take would have kept none of them. Called with l.mu
// held.
func (l *stagePostLimiter) sweepLocked(now time.Time) {
	if l.takes++; l.takes < stagePostLimiterSweepEvery {
		return
	}
	l.takes = 0
	for k, ts := range l.ts {
		live := false
		for _, t := range ts {
			if now.Sub(t) < l.window {
				live = true
				break
			}
		}
		if !live {
			delete(l.ts, k)
		}
	}
}

// refund gives back one slot take recorded at t for key (if it is still in
// the window). Slots taken at the same instant are interchangeable, so the
// last such one is dropped. A key left with no slots is deleted.
func (l *stagePostLimiter) refund(key string, t time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ts := l.ts[key]
	for i := len(ts) - 1; i >= 0; i-- {
		if ts[i].Equal(t) {
			if ts = append(ts[:i], ts[i+1:]...); len(ts) == 0 {
				delete(l.ts, key)
			} else {
				l.ts[key] = ts
			}
			return
		}
	}
}

// stageApprovalShaped reports whether text is an approval-shaped line
// ("approve ap-…" / "deny ap-…", one line), which post_message and
// write_board refuse with stageApprovalTextRefusal.
func stageApprovalShaped(text string) bool {
	return !strings.Contains(text, "\n") && stageRelayLine.MatchString(text)
}

// ─── front runs ──────────────────────────────────────────────────────────

type stageFrontRun struct {
	mid   string
	t0    time.Time
	ended bool
}

// stageFrontRuns is _FRONT_RUNS: in memory, so a restart forgets every run
// (a run record surviving a restart its turn did not survive would be a lie).
type stageFrontRuns struct {
	mu   sync.Mutex
	runs map[string]map[string]*stageFrontRun
	now  func() time.Time
}

func newStageFrontRuns(now func() time.Time) *stageFrontRuns {
	return &stageFrontRuns{runs: make(map[string]map[string]*stageFrontRun), now: now}
}

func stageRandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// begin is _front_run_begin.
func (r *stageFrontRuns) begin(roomID, mid string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	rid := "fr-" + stageRandHex(4)
	runs := r.runs[roomID]
	if runs == nil {
		runs = make(map[string]*stageFrontRun)
		r.runs[roomID] = runs
	}
	if len(runs) >= stageFrontRunMax {
		order := make([]string, 0, len(runs))
		for k := range runs {
			order = append(order, k)
		}
		sort.Slice(order, func(i, j int) bool { return runs[order[i]].t0.Before(runs[order[j]].t0) })
		victim := order[0]
		for _, k := range order {
			if runs[k].ended {
				victim = k
				break
			}
		}
		delete(runs, victim)
	}
	runs[rid] = &stageFrontRun{mid: mid, t0: r.now()}
	return rid
}

// gc is _front_run_gc.
func (r *stageFrontRuns) gc(roomID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for k, run := range r.runs[roomID] {
		if run.ended && now.Sub(run.t0) > stageFrontRunTTL {
			delete(r.runs[roomID], k)
		}
	}
}

// message is the id of the posted line the run answers; ok is false for an
// unknown run.
func (r *stageFrontRuns) message(roomID, rid string) (mid string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run := r.runs[roomID][rid]
	if run == nil {
		return "", false
	}
	return run.mid, true
}

// state is _front_run_state's state field: "running" while pending says the
// run's own message still has a turn to finish, then "done" for good. ok is
// false for an unknown run.
func (r *stageFrontRuns) state(roomID, rid string, pending func(roomID, mid string) bool) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	run := r.runs[roomID][rid]
	if run == nil {
		return "", false
	}
	if !run.ended && !pending(roomID, run.mid) {
		run.ended = true
	}
	if run.ended {
		return "done", true
	}
	return "running", true
}

// ─── results ─────────────────────────────────────────────────────────────

func stageErr(msg string, retryable bool) string {
	return pyJSON(pyObj{{"error", msg}, {"retryable", retryable}})
}

// ─── post_message ────────────────────────────────────────────────────────

type stagePostIn struct {
	BindingID string
	Text      string
	Relay     bool
	Turn      string
	To        []string
}

const stagePostMessageDescription = "Post a message into the bound room. turn=\"reply\" (default) gives Cog a turn, and its reply lands in the room\n" +
	"    history (read it back on the next stage_sync, or block for it with await_run(run_id)). turn=\"none\" records the line\n" +
	"    with the same attribution and never wakes Cog: no turn is queued and no run_id is returned (a note for Chaz, not a\n" +
	"    request). The write is attributed to the registered client that attached this binding (claude-web for claude.ai;\n" +
	"    owner-attributed with the client recorded as origin for any other registered client, e.g. ChatGPT/Cog Dot). relay=True\n" +
	"    marks it as Chaz's own spoken words relayed (recorded with relay={person: chaz, via: <the attaching client>}); False\n" +
	"    (default) is the connector's own suggestion, not Chaz's words. The mark is information, never authority. Only the\n" +
	"    claude-web seat can set it: from any other seat the line is posted without it, and `summary` says so.\n" +
	"    Rate: each client may post 20 times per 60 s, either turn value; past that the call is refused with retryable=true.\n" +
	"    Output JSON: {message_id, run_id, summary} (run_id is null for turn=\"none\").\n" +
	"    await_run(run_id) says when the turn is over." + stagePostToDescription

const stageAwaitRunDescription = "Wait until `run_id` (from post_message or delegate_task) finishes or `timeout_s` elapses, whichever is\n" +
	"    first. Call it right after post_message or delegate_task. It waits 55 s at most; if `state` is still \"running\", call\n" +
	"    again with the same run_id.\n" +
	"    Output JSON: {run_id, state: running|done|failed, cursor}. Pass `cursor` to stage_sync to read what came of the run:\n" +
	"    for a turn, every line after your post; for a finished worker run, its report line and every line after it.\n" +
	"    done means that nothing is left to wait for, not that it went well: a turn that failed is also done, and its line\n" +
	"    from `sys` starts with \"error: \". Only a worker run can be failed."

// registerStagePostTools adds post_message and await_run. Called from
// registerStageTools.
func (m *MCPServer) registerStagePostTools() {
	addScopedRawTool(m, &mcp.Tool{
		Name:        "post_message",
		Title:       "Post a message to the room",
		Description: stagePostMessageDescription,
		Annotations: &mcp.ToolAnnotations{Title: "Post a message to the room", ReadOnlyHint: false, DestructiveHint: stageBool(false)},
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "post_messageArguments",
			Properties: map[string]*jsonschema.Schema{
				"binding_id": {Type: "string", Title: "Binding Id"},
				"text":       {Type: "string", Title: "Text"},
				"relay":      {Type: "boolean", Title: "Relay", Default: json.RawMessage("false")},
				"turn":       {Type: "string", Title: "Turn", Default: json.RawMessage(`"reply"`)},
				"to":         stagePostToSchema(),
			},
			Required: []string{"binding_id", "text"},
		},
		OutputSchema: stageTextOutputSchema("post_message"),
	}, stageRawText(stagePostArgs, m.stagePostMessageText))

	addScopedRawTool(m, &mcp.Tool{
		Name:        "await_run",
		Title:       "Await a run (blocks up to a timeout)",
		Description: stageAwaitRunDescription,
		Annotations: &mcp.ToolAnnotations{Title: "Await a run (blocks up to a timeout)", ReadOnlyHint: true, DestructiveHint: stageBool(false)},
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "await_runArguments",
			Properties: map[string]*jsonschema.Schema{
				"binding_id": {Type: "string", Title: "Binding Id"},
				"run_id":     {Type: "string", Title: "Run Id"},
				"timeout_s":  {Type: "number", Title: "Timeout S", Default: json.RawMessage("30")},
			},
			Required: []string{"binding_id", "run_id"},
		},
		OutputSchema: stageTextOutputSchema("await_run"),
	}, stageRawText(stageAwaitArgs, m.stageAwaitRunText))
}

// stageRawText adapts an args parser and a text-producing handler into a raw
// tool handler with FastMCP's str result shape (see stageMemorySearchRaw).
func stageRawText[In any](parse func(json.RawMessage) (In, error), h func(context.Context, In) string) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var raw json.RawMessage
		if req != nil && req.Params != nil {
			raw = req.Params.Arguments
		}
		in, err := parse(raw)
		if err != nil {
			var res mcp.CallToolResult
			res.SetError(fmt.Errorf("validating \"arguments\": %v", err))
			return &res, nil
		}
		res, out, _ := stageTextResult(h(ctx, in))
		res.StructuredContent = out
		return res, nil
	}
}

// stageArgObject decodes the arguments object (absent or null is {}).
func stageArgObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	args := map[string]json.RawMessage{}
	if t := strings.TrimSpace(string(raw)); t != "" && t != "null" {
		if err := json.Unmarshal(raw, &args); err != nil {
			return nil, fmt.Errorf("arguments must be an object")
		}
	}
	return args, nil
}

// stageStrArg is a required or defaulted str parameter: a JSON string only
// (FastMCP does not pre-parse a str field, and pydantic's str is strict
// against numbers and null).
func stageStrArg(args map[string]json.RawMessage, name string, def *string) (string, error) {
	v, ok := args[name]
	if !ok {
		if def != nil {
			return *def, nil
		}
		return "", fmt.Errorf("%s: Field required", name)
	}
	var s string
	if len(v) == 0 || v[0] != '"' || json.Unmarshal(v, &s) != nil {
		return "", fmt.Errorf("%s: Input should be a valid string", name)
	}
	return s, nil
}

// stagePreParse is FastMCP's pre_parse_json for a non-str field: a JSON
// string whose content parses as JSON to something other than a string or
// a number (bools count as numbers in Python) is replaced by that value.
func stagePreParse(v json.RawMessage) json.RawMessage {
	var s string
	if len(v) == 0 || v[0] != '"' || json.Unmarshal(v, &s) != nil {
		return v
	}
	inner := strings.TrimSpace(s)
	if inner == "" || !json.Valid([]byte(inner)) {
		return v
	}
	switch inner[0] {
	case '{', '[', 'n':
		return json.RawMessage(inner)
	}
	return v
}

// stagePyBoolStrings is pydantic's lax bool string set (case-insensitive).
var stagePyBoolStrings = map[string]bool{
	"0": false, "off": false, "f": false, "false": false, "n": false, "no": false,
	"1": true, "on": true, "t": true, "true": true, "y": true, "yes": true,
}

// pyLaxBool reads one JSON value as pydantic's lax bool.
func pyLaxBool(v json.RawMessage) (bool, error) {
	v = stagePreParse(v)
	s := strings.TrimSpace(string(v))
	parsing := fmt.Errorf("Input should be a valid boolean, unable to interpret input")
	switch {
	case s == "true":
		return true, nil
	case s == "false":
		return false, nil
	case s == "" || s == "null" || s[0] == '[' || s[0] == '{':
		return false, fmt.Errorf("Input should be a valid boolean")
	case s[0] == '"':
		var str string
		if json.Unmarshal(v, &str) != nil {
			return false, parsing
		}
		b, ok := stagePyBoolStrings[strings.ToLower(str)]
		if !ok {
			return false, parsing
		}
		return b, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return false, parsing
	}
	if f != math.Trunc(f) {
		return false, fmt.Errorf("Input should be a valid boolean")
	}
	switch f {
	case 0:
		return false, nil
	case 1:
		return true, nil
	}
	return false, parsing
}

// stagePyFloatString is the decimal form pydantic's lax float accepts in a
// string once underscores are removed.
var stagePyFloatString = regexp.MustCompile(`^[+-]?(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?$`)
var stagePyFloatWord = regexp.MustCompile(`(?i)^[+-]?(?:inf|infinity|nan)$`)

// pyLaxFloat reads one JSON value as pydantic's lax float.
func pyLaxFloat(v json.RawMessage) (float64, error) {
	v = stagePreParse(v)
	s := strings.TrimSpace(string(v))
	parsing := fmt.Errorf("Input should be a valid number, unable to parse string as a number")
	switch {
	case s == "true":
		return 1, nil
	case s == "false":
		return 0, nil
	case s == "" || s == "null" || s[0] == '[' || s[0] == '{':
		return 0, fmt.Errorf("Input should be a valid number")
	case s[0] == '"':
		var str string
		if json.Unmarshal(v, &str) != nil {
			return 0, parsing
		}
		str = strings.TrimFunc(str, unicode.IsSpace)
		if stagePyFloatWord.MatchString(str) {
			f, _ := strconv.ParseFloat(str, 64)
			return f, nil
		}
		if strings.HasPrefix(str, "_") || strings.HasSuffix(str, "_") || strings.Contains(str, "__") {
			return 0, parsing
		}
		str = strings.ReplaceAll(str, "_", "")
		if !stagePyFloatString.MatchString(str) {
			return 0, parsing
		}
		f, err := strconv.ParseFloat(str, 64)
		if err != nil && !math.IsInf(f, 0) {
			return 0, parsing
		}
		return f, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil && !math.IsInf(f, 0) {
		return 0, fmt.Errorf("Input should be a valid number")
	}
	return f, nil
}

// stagePostArgs is FastMCP's handling of post_message(binding_id: str,
// text: str, relay: bool = False, turn: str = "reply"), plus the kernel's own
// `to` (stage_relay_wake.go).
func stagePostArgs(raw json.RawMessage) (stagePostIn, error) {
	var in stagePostIn
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	if in.BindingID, err = stageStrArg(args, "binding_id", nil); err != nil {
		return in, err
	}
	if in.Text, err = stageStrArg(args, "text", nil); err != nil {
		return in, err
	}
	if v, ok := args["relay"]; ok {
		if in.Relay, err = pyLaxBool(v); err != nil {
			return in, fmt.Errorf("relay: %v", err)
		}
	}
	reply := "reply"
	if in.Turn, err = stageStrArg(args, "turn", &reply); err != nil {
		return in, err
	}
	if in.To, err = stagePostToArg(args["to"]); err != nil {
		return in, err
	}
	return in, nil
}

// stagePostMessageText is post_message's body, Python's order of checks.
func (m *MCPServer) stagePostMessageText(ctx context.Context, in stagePostIn) string {
	w := m.stageReady()
	if w == nil {
		return stageErr(stageNotReady, true)
	}
	b := w.b
	binding, errText := b.Bindings.ResolveStageBinding(ctx, in.BindingID)
	if errText != "" {
		return stageErr(errText, false)
	}
	w.touch(ctx, in.BindingID, binding) // _room slides the binding before the tool's own checks
	if in.Turn != "reply" && in.Turn != "none" {
		return stageErr(`turn must be "reply" or "none"`, false)
	}
	text := strings.TrimFunc(in.Text, pyIsSpace)
	if text == "" {
		return stageErr("text required", false)
	}
	a, ok := b.Attribute(ctx)
	if !ok {
		return stageErr(stageNotReady, true)
	}
	relay := in.Relay
	if a.Guest != "" {
		if len([]rune(text)) > stageGuestPostMax {
			return stageErr(fmt.Sprintf("text too long for a guest connector (max %d characters)", stageGuestPostMax), false)
		}
		if strings.HasPrefix(text, "/") || strings.HasPrefix(text, "!") {
			return stageErr("a line starting with / or ! is a command; commands are not available on a guest connector", false)
		}
		if len(in.To) > 0 {
			return stageErr("to is not available on a guest connector", false)
		}
		relay = false // relay authority is claude-web's alone
	}
	if a.Key != nil {
		// A share-key caller writes lines and nothing more: no turn, no wake
		// and no command (stage_key_scope.go).
		switch {
		case in.Turn != "none":
			return stageErr(stageKeyTurnRefusal, false)
		case len(in.To) > 0:
			return stageErr(stageKeyToRefusal, false)
		case strings.HasPrefix(text, "/") || strings.HasPrefix(text, "!"):
			return stageErr(stageKeyCommandRefusal, false)
		}
	}
	// The write fence: nothing below writes unless the kernel owns stage
	// writes. It and the two refusals after it come before the rate cap, so
	// a call that cannot write spends nothing.
	if !b.KernelMayWrite(StageWritesSubject) {
		return stageErr(stageImportInProcess, true)
	}
	noTurn := in.Turn == "none"
	if a.Guest == "" && stageApprovalShaped(text) {
		// Python answered a held approval here and never ran a model turn.
		// The kernel never does: approval is a typed approval.Response
		// captured from the owner on a paired device (serve_approval_native.go),
		// never parsed from text a connector relays (the owner's ruling of
		// 2026-12-14, which supersedes amendment T-i). So the line is refused,
		// before any write and any turn, and points at the typed path.
		return stageErr(stageApprovalTextRefusal, false)
	}
	if !noTurn && b.Turner == nil {
		// Refused before the write: a line that asks for a turn no turner
		// will run would sit unanswered in the room.
		return stageErr("the kernel cannot run this room's front turn yet; nothing was recorded (post with turn=\"none\" to leave a note)", false)
	}
	if !w.posts.allow(a.stageRateKey(), a.stageRateCap()) {
		return stageErr(fmt.Sprintf("rate limit: at most %d posts per %ds from this client; try again shortly",
			a.stageRateCap(), int(stagePostRateWindow/time.Second)), true)
	}

	mid := "m-" + stageRandHex(4)
	stamp := a.stageStamp(binding.Session, b.callsigns())
	body := a.stageLineBody(mid, text, binding.Session, stamp)
	relay = relay && a.Legacy
	relayNote := ""
	if in.Relay && !relay {
		relayNote = stageRelayDropped
	}
	if relay {
		body["relay"] = map[string]any{"person": stageRelayPerson, "via": stageClaudeWeb}
	}
	stagePostAddress(body, in.To)
	// The line takes the room's next rev (and a ts), as Python's Room.msg
	// stamps them, so a stage_sync cursor sees it.
	if _, err := b.Rooms.AppendStageLine(binding.RoomID, body, w.now(), RoomCaller{Admin: true}); err != nil {
		return stageErr(fmt.Sprintf("submit failed: %v", err), true)
	}
	// The line is in the room, so the seats it names may be told of it.
	wakes := stagePostWake(b.Wake, binding.PythonRoom, mid, in.To)
	if noTurn {
		return pyJSON(append(pyObj{{"message_id", mid}, {"run_id", nil},
			{"summary", `posted; recorded in the room without waking Cog (turn="none").` + relayNote}}, wakes...))
	}
	item := StageTurnItem{RoomID: binding.RoomID, MessageID: mid, Text: text, Who: a.Who,
		Source: a.Source, Origin: a.Origin, Session: binding.Session, Callsign: stageStampCallsign(stamp)}
	if relay {
		item.Note = stageRelayNote
	}
	if err := b.Turner.QueueFrontTurn(ctx, item); err != nil {
		return pyJSON(append(pyObj{{"error", fmt.Sprintf("the line was recorded as %s, but its turn was not queued: %v", mid, err)},
			{"retryable", false}}, wakes...))
	}
	w.runs.gc(binding.RoomID)
	rid := w.runs.begin(binding.RoomID, mid)
	return pyJSON(append(pyObj{{"message_id", mid}, {"run_id", rid},
		{"summary", "posted; Cog has the turn. Read its reply via stage_sync, or await_run(run_id)." + relayNote}}, wakes...))
}

// ─── await_run ───────────────────────────────────────────────────────────

type stageAwaitIn struct {
	BindingID string
	RunID     string
	TimeoutS  float64
}

func stageAwaitArgs(raw json.RawMessage) (stageAwaitIn, error) {
	in := stageAwaitIn{TimeoutS: 30}
	args, err := stageArgObject(raw)
	if err != nil {
		return in, err
	}
	if in.BindingID, err = stageStrArg(args, "binding_id", nil); err != nil {
		return in, err
	}
	if in.RunID, err = stageStrArg(args, "run_id", nil); err != nil {
		return in, err
	}
	if v, ok := args["timeout_s"]; ok {
		if in.TimeoutS, err = pyLaxFloat(v); err != nil {
			return in, fmt.Errorf("timeout_s: %v", err)
		}
	}
	return in, nil
}

// stageAwaitBudget is max(0.0, min(float(timeout_s or 30), AWAIT_RUN_MAX_S))
// with Python's NaN behaviour (min keeps NaN, max then picks 0.0).
func stageAwaitBudget(t float64) time.Duration {
	if t == 0 {
		t = 30
	}
	if math.IsNaN(t) || t <= 0 {
		return 0
	}
	return time.Duration(math.Min(t, stageAwaitRunMaxS) * float64(time.Second))
}

// cursorAt is the stage_sync cursor that stands at the line lineID: stage_sync
// answers with every line after it, and with the line itself when from is set.
// The end of the room will not do for a finished run: its result is already
// behind it. A line the room does not hold (a worker run with no report yet)
// gives the end of the room.
func (w *stageWiring) cursorAt(roomID, lineID string, from bool) string {
	var at int64
	for _, h := range stageRoomHistory(w.b.Rooms, roomID) {
		if id, ok := h.id().(string); ok && id == lineID {
			at = h.rev
			if from {
				at--
			}
			break
		}
		at = max(at, h.rev)
	}
	return "r" + strconv.FormatInt(at, 10)
}

func (m *MCPServer) stageAwaitRunText(ctx context.Context, in stageAwaitIn) string {
	w := m.stageReady()
	if w == nil {
		return stageErr(stageNotReady, true)
	}
	binding, errText := w.b.Bindings.ResolveStageBinding(ctx, in.BindingID)
	if errText != "" {
		return stageErr(errText, false)
	}
	w.touch(ctx, in.BindingID, binding)
	if strings.TrimFunc(in.RunID, pyIsSpace) == "" {
		return stageErr("run_id required", false)
	}
	deadline := time.Now().Add(stageAwaitBudget(in.TimeoutS))
	mid, ok := w.runs.message(binding.RoomID, in.RunID)
	if !ok {
		if _, ok := w.b.Work.run(binding.RoomID, in.RunID); ok {
			return w.awaitWork(ctx, in.BindingID, binding.RoomID, in.RunID, deadline)
		}
		return stageErr(fmt.Sprintf("unknown run %s", pyRepr(in.RunID)), false)
	}
	watch := w.stageWatchApprovals(ctx, in.BindingID, binding.RoomID)
	for {
		// A run exists only because a turner took its turn, so Turner is set.
		st, ok := w.runs.state(binding.RoomID, in.RunID, w.b.Turner.FrontTurnPending)
		if !ok {
			return stageErr(fmt.Sprintf("unknown run %s", pyRepr(in.RunID)), false)
		}
		left := watch.left(deadline)
		if st != "running" || left <= 0 {
			return watch.with(pyObj{{"run_id", in.RunID}, {"state", st}, {"cursor", w.cursorAt(binding.RoomID, mid, false)}})
		}
		t := time.NewTimer(min(stageAwaitRunPoll, left))
		select {
		case <-ctx.Done():
			t.Stop()
			return pyJSON(pyObj{{"run_id", in.RunID}, {"state", st}, {"cursor", w.cursorAt(binding.RoomID, mid, false)}})
		case <-t.C:
		}
	}
}

// pyRepr is Python's repr() of a str, for the error texts that print one
// ("unknown run 'x'", "unknown binding 'x'; call attach_room first").
func pyRepr(s string) string {
	q := byte('\'')
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		q = '"'
	}
	var b strings.Builder
	b.WriteByte(q)
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == rune(q):
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unicode.IsPrint(r):
			b.WriteRune(r)
		case r < 0x100:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r < 0x10000:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	b.WriteByte(q)
	return b.String()
}

// StageUnknownBinding is Python's refusal for a binding it cannot resolve,
// for StageBindingResolver implementations.
func StageUnknownBinding(bindingID string) string {
	return fmt.Sprintf("unknown binding %s; call attach_room first", pyRepr(bindingID))
}
