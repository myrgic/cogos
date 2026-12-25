// mcp_stage_sync_test.go — native attach_room / stage_sync, the server's
// connector binding table, and the acceptance tests T-a and T-b of the
// amendment (docs/rfc-drafts/stage-into-the-kernel-amendment-two-tracks.md
// §5.6), plus the §5.1 rule b fence on what a pre-flip read may change.
package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ─── fixture ─────────────────────────────────────────────────────────────

const (
	syncPyRoom  = "e354e6"
	syncBinding = "CW-1A2B"
	syncHMACKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

type syncFixture struct {
	t     *testing.T
	m     *MCPServer
	rooms *RoomBoardStore
	kroom string
	rm    *StageRoomMap
	own   *StageOwnershipStore
	mu    sync.Mutex
	tbl   *ConnectorBindingStore
	now   time.Time
}

func (f *syncFixture) clock() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *syncFixture) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func (f *syncFixture) table() *ConnectorBindingStore {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tbl
}

func (f *syncFixture) newTable() *ConnectorBindingStore {
	f.t.Helper()
	tbl, err := NewConnectorBindingStore("", []byte(syncHMACKey))
	if err != nil {
		f.t.Fatal(err)
	}
	tbl.now = f.clock
	f.mu.Lock()
	f.tbl = tbl
	f.mu.Unlock()
	return tbl
}

// syncImportedLines is a Python room's history as the importer writes it:
// each line keeps its id, rev, kind, by and ts. m-2 was edited after m-3..m-7
// were added (Python stamps the edit with a higher rev on the same id), and
// m-5 is a legacy line with no rev.
var syncImportedLines = []map[string]any{
	{"id": "m-1", "rev": 5, "kind": "me", "by": "chaz", "text": "first", "ts": 1794180000},
	{"id": "m-2", "rev": 11, "kind": "cog", "text": "second (edited)", "ts": 1794180001, "thread": "front"},
	{"id": "m-3", "rev": 7, "kind": "me", "by": "claude-web", "text": "third", "ts": 1794180002},
	{"id": "m-4", "rev": 8, "kind": "cog", "text": "fourth", "ts": 1794180003, "thread": "front"},
	{"id": "m-5", "kind": "sys", "text": "legacy line, no rev", "ts": 1794180004},
	{"id": "m-6", "rev": 9, "kind": "me", "by": "claude-web", "text": "sixth", "ts": 1794180005,
		"origin": map[string]any{"kind": "connector", "label": "Cog Dot", "actor": "cog-dot", "principal": "chaz"}},
	{"id": "m-7", "rev": 10, "kind": "sys", "text": "seventh", "ts": 1794180006, "level": "info"},
}

func newSyncFixture(t *testing.T) *syncFixture {
	t.Helper()
	return newSyncFixtureRoom(t, func(st *RoomBoardStore, _ *roomStoreFixture) string {
		kroom, _, err := st.CreateRoom(syncPyRoom, "CogDot", RoomCaller{Actor: "chaz"})
		if err != nil {
			t.Fatal(err)
		}
		return kroom
	})
}

// newSyncFixtureRoom is newSyncFixture with the kernel room made by declare,
// on a store whose node key is rf's node-a key.
func newSyncFixtureRoom(t *testing.T, declare func(st *RoomBoardStore, rf *roomStoreFixture) string) *syncFixture {
	t.Helper()
	m, _ := newToolSetTestServer(t)
	f := &syncFixture{t: t, m: m, now: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}
	f.rooms = NewRoomBoardStore("")
	rf := newRoomStoreFixture(t)
	if err := f.rooms.ConfigureNodeKey(rf.certDir); err != nil {
		t.Fatal(err)
	}
	kroom := declare(f.rooms, rf)
	var err error
	f.kroom = kroom
	if _, err := f.rooms.AppendLines(kroom, syncImportedLines, RoomCaller{Admin: true}); err != nil {
		t.Fatal(err)
	}
	f.rm = NewStageRoomMap(t.TempDir())
	if err := f.rm.WriteWithAccess(testAttemptA, map[string]string{syncPyRoom: kroom}, map[string]StageRoomAccess{syncPyRoom: {}}, "test"); err != nil {
		t.Fatal(err)
	}
	if f.own, err = OpenStageOwnershipStore(""); err != nil {
		t.Fatal(err)
	}
	f.newTable()
	m.SetStageBackend(&StageBackend{
		Rooms:          f.rooms,
		Bindings:       &stageMappedBindings{bindings: f.table, roomMap: f.rm, rooms: f.rooms, mayWrite: f.own.KernelMayWrite, now: f.clock},
		Attribute:      stageAttributionFromContext,
		KernelMayWrite: f.own.KernelMayWrite,
		Now:            f.clock,
	})
	return f
}

// importCW imports one CW- binding as the cutover does, idle for idle.
func (f *syncFixture) importCW(id string, idle time.Duration, boardHash string) {
	f.t.Helper()
	tbl := f.table()
	if _, err := tbl.Import(ConnectorBindingImport{IDHash: tbl.IDHash(id), Room: syncPyRoom, Client: "dsh",
		Session: "sess-1", BoardHash: boardHash, LastUsedAt: f.clock().Add(-idle)}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *syncFixture) flip() {
	f.t.Helper()
	if _, err := f.own.Set(StageWritesSubject, StageOwnerKernel, 0, "test", "flip"); err != nil {
		f.t.Fatal(err)
	}
}

// seat is the context a key door gives a claude-web seat on link.
func seat(link string) context.Context {
	ctx := withStageAttribution(context.Background(), StageAttribution{
		Legacy: true, Who: stageClaudeWeb, By: stageClaudeWeb, Source: stageClaudeWeb,
	})
	return withStageKeyLink(ctx, link)
}

func (f *syncFixture) sync(ctx context.Context, args map[string]any) string {
	f.t.Helper()
	raw, _ := json.Marshal(args)
	in, err := stageSyncArgs(raw)
	if err != nil {
		f.t.Fatalf("stage_sync args %s: %v", raw, err)
	}
	return f.m.stageSyncText(ctx, in)
}

func (f *syncFixture) attach(ctx context.Context, args map[string]any) string {
	f.t.Helper()
	raw, _ := json.Marshal(args)
	in, err := stageAttachArgs(raw)
	if err != nil {
		f.t.Fatalf("attach_room args %s: %v", raw, err)
	}
	return f.m.stageAttachRoomText(ctx, in)
}

type syncOut struct {
	Cursor       string           `json:"cursor"`
	Summary      string           `json:"summary"`
	Inbox        []map[string]any `json:"inbox"`
	BoardChanged bool             `json:"board_changed"`
	Board        map[string]any   `json:"board"`
	More         bool             `json:"more"`
	Older        bool             `json:"older"`
	Error        string           `json:"error"`
}

func decodeSync(t *testing.T, s string) syncOut {
	t.Helper()
	var o syncOut
	if err := json.Unmarshal([]byte(s), &o); err != nil {
		t.Fatalf("stage_sync output is not JSON: %v\n%s", err, s)
	}
	if o.Error != "" {
		t.Fatalf("stage_sync refused: %s", s)
	}
	return o
}

func inboxIDs(o syncOut) []string {
	var ids []string
	for _, it := range o.Inbox {
		id, _ := it["id"].(string)
		ids = append(ids, id)
	}
	return ids
}

// captureLog sends slog's default logger to a buffer for the test.
type bindingRefusalLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *bindingRefusalLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *bindingRefusalLog) lines(substr string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(l.b.Bytes()))
	for sc.Scan() {
		if strings.Contains(sc.Text(), substr) {
			out = append(out, sc.Text())
		}
	}
	return out
}

func captureLog(t *testing.T) *bindingRefusalLog {
	t.Helper()
	buf := &bindingRefusalLog{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

// ─── tools/list ──────────────────────────────────────────────────────────

// testdata/stage_python_attach_sync_tools.jsonl is FastMCP's (mcp 1.30.0,
// stage-python's venv) tools/list entries for attach_room and stage_sync,
// dumped with exclude_none from the decorators, signatures and docstrings of
// mcp_connector.py at 611027f.
func TestStageSyncToolsListMatchPython(t *testing.T) {
	raw, err := os.ReadFile("testdata/stage_python_attach_sync_tools.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	got := map[string]*mcp.Tool{}
	for _, tl := range listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))) {
		got[tl.Name] = tl
	}
	n := 0
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var want map[string]any
		if err := json.Unmarshal([]byte(line), &want); err != nil {
			t.Fatal(err)
		}
		name, _ := want["name"].(string)
		tool := got[name]
		if tool == nil {
			t.Fatalf("%s is not listed for the stage set", name)
		}
		n++
		// attach_room can post (`brief`), so it is
		// not read-only. go-sdk leaves a false hint out, and false is the default.
		if name == "attach_room" {
			delete(want["annotations"].(map[string]any), "readOnlyHint")
		}
		// And the kernel adds a note on callsigns, which Python did not have.
		if name == "attach_room" {
			want["description"] = want["description"].(string) + stageAttachRoomCallsignNote
		}
		wantJSON, _ := json.Marshal(want)
		if g := stageCanonJSON(t, asJSONValue(t, tool)); string(g) != string(wantJSON) {
			t.Errorf("%s tools/list entry differs from Python's\n got: %s\nwant: %s", name, g, wantJSON)
		}
	}
	if n != 2 {
		t.Fatalf("compared %d tools, want 2", n)
	}
}

// ─── T-a ─────────────────────────────────────────────────────────────────

// T-a: a seat that held a CW- binding and an r<N> cursor before the stop
// calls stage_sync with both, without attach_room, and gets exactly the lines
// after N: no error, no duplicates, no gap. Paging with a small limit walks
// the same lines in rev order, each once.
func TestStageSync_TA_ImportedBindingAndCursor(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, 2*time.Hour, "")
	ctx := seat("link-web")

	o := decodeSync(t, f.sync(ctx, map[string]any{"binding_id": syncBinding, "cursor": "r7"}))
	if got, want := strings.Join(inboxIDs(o), ","), "m-4,m-6,m-7,m-2"; got != want {
		t.Fatalf("lines after r7 = %s, want %s (rev order, each once)", got, want)
	}
	if o.Cursor != "r11" || o.More {
		t.Errorf("cursor %s more %v, want r11 false", o.Cursor, o.More)
	}
	if o.Summary != "4 new messages since last sync." {
		t.Errorf("summary = %q", o.Summary)
	}
	// The next call with the returned cursor: nothing new, nothing repeated.
	o2 := decodeSync(t, f.sync(ctx, map[string]any{"binding_id": syncBinding, "cursor": o.Cursor}))
	if len(o2.Inbox) != 0 || o2.Cursor != "r11" || o2.Summary != "Nothing new." {
		t.Errorf("second sync = %+v, want nothing new at r11", o2)
	}

	// Paging: limit 2 from r7 gives m-4, m-6 (more, cursor r9), then m-7, m-2.
	p1 := decodeSync(t, f.sync(ctx, map[string]any{"binding_id": syncBinding, "cursor": "r7", "limit": 2}))
	if strings.Join(inboxIDs(p1), ",") != "m-4,m-6" || !p1.More || p1.Cursor != "r9" {
		t.Fatalf("page 1 = %v more=%v cursor=%s", inboxIDs(p1), p1.More, p1.Cursor)
	}
	p2 := decodeSync(t, f.sync(ctx, map[string]any{"binding_id": syncBinding, "cursor": p1.Cursor, "limit": 2}))
	if strings.Join(inboxIDs(p2), ",") != "m-7,m-2" || p2.More || p2.Cursor != "r11" {
		t.Fatalf("page 2 = %v more=%v cursor=%s", inboxIDs(p2), p2.More, p2.Cursor)
	}

	// The inbox item is Python's shape, in Python's key order.
	full := f.sync(ctx, map[string]any{"binding_id": syncBinding, "cursor": "r8", "limit": 1})
	want := `"inbox": [{"id": "m-6", "rev": 9, "from": "claude-web", "text": "sixth", "ts": 1794180005, "thread": null, ` +
		`"origin": {"kind": "connector", "label": "Cog Dot", "actor": "cog-dot", "principal": "chaz"}}]`
	if !strings.Contains(full, want) {
		t.Errorf("inbox item shape:\n got: %s\nwant a part: %s", full, want)
	}
	if !strings.HasPrefix(full, `{"cursor": "r9", "summary": "1 new message since last sync.", "inbox": [`) ||
		!strings.Contains(full, `"work": {"busy": false, "queued": 0, "threads": 0}, "front_busy": false, "front_turn_age_s": null, "more": true, "older": false, "kinds": "all"`) {
		t.Errorf("output key order differs from Python's: %s", full)
	}

	// No cursor: a first sync, the newest `limit` lines, cursor at the head.
	first := decodeSync(t, f.sync(ctx, map[string]any{"binding_id": syncBinding, "limit": 3}))
	if strings.Join(inboxIDs(first), ",") != "m-5,m-6,m-7" || first.Cursor != "r11" || !first.Older || !first.BoardChanged {
		t.Errorf("first sync = %v cursor=%s older=%v board_changed=%v", inboxIDs(first), first.Cursor, first.Older, first.BoardChanged)
	}

	// kinds=final drops the bare sys line with no level (m-5) and says so.
	fin := f.sync(ctx, map[string]any{"binding_id": syncBinding, "kinds": "final"})
	if !strings.Contains(fin, `"kinds": "final", "filtered": 1`) || strings.Contains(fin, `"m-5"`) {
		t.Errorf("kinds=final: %s", fin)
	}

	// After the flip a kernel post takes the room's next rev, and the held
	// cursor sees exactly it.
	f.flip()
	post := f.m.stagePostMessageText(ctx, stagePostIn{BindingID: syncBinding, Text: "after the cutover", Turn: "none"})
	if !strings.Contains(post, `"message_id"`) {
		t.Fatalf("post: %s", post)
	}
	o3 := decodeSync(t, f.sync(ctx, map[string]any{"binding_id": syncBinding, "cursor": "r11"}))
	if len(o3.Inbox) != 1 || o3.Inbox[0]["text"] != "after the cutover" || o3.Inbox[0]["rev"] != float64(12) || o3.Cursor != "r12" {
		t.Errorf("after a kernel post: %+v", o3)
	}
}

// ─── T-b ─────────────────────────────────────────────────────────────────

// T-b: an expired binding is refused with exactly the frozen text an unknown
// one gets, byte for byte, on every tool, and each refusal is logged with the
// id's HMAC prefix (never the id), the reason and the room.
func TestStageSync_TB_ExpiredIsRefusedAsUnknownAndLogged(t *testing.T) {
	f := newSyncFixture(t)
	logs := captureLog(t)
	f.importCW(syncBinding, 23*time.Hour, "")
	ctx := seat("link-web")
	if o := decodeSync(t, f.sync(ctx, map[string]any{"binding_id": syncBinding, "cursor": "r10"})); len(o.Inbox) != 1 {
		t.Fatalf("live before expiry: %+v", o)
	}
	f.advance(90 * time.Minute) // idle 24.5 h: past the TTL

	call := func() []string {
		return []string{
			f.sync(ctx, map[string]any{"binding_id": syncBinding, "cursor": "r10"}),
			f.m.stagePostMessageText(ctx, stagePostIn{BindingID: syncBinding, Text: "x", Turn: "none"}),
			f.m.stageAwaitRunText(ctx, stageAwaitIn{BindingID: syncBinding, RunID: "fr-1", TimeoutS: 0.01}),
		}
	}
	expired := call()
	want := `{"error": "unknown binding 'CW-1A2B'; call attach_room first", "retryable": false}`
	for i, got := range expired {
		if got != want {
			t.Errorf("expired, tool %d = %s\nwant %s", i, got, want)
		}
	}
	expLines := logs.lines("stage: connector binding refused")
	if len(expLines) != 3 {
		t.Fatalf("logged %d refusals for 3 expired calls: %v", len(expLines), expLines)
	}
	hmacPrefix := f.table().IDHash(syncBinding)[:16]
	for _, l := range expLines {
		if !strings.Contains(l, "reason=expired") || !strings.Contains(l, "room="+syncPyRoom) || !strings.Contains(l, "binding_hmac="+hmacPrefix) {
			t.Errorf("refusal log line %q lacks reason, room or hmac", l)
		}
		if strings.Contains(l, syncBinding) {
			t.Errorf("refusal log line carries the raw id: %q", l)
		}
	}

	// The same id, never imported: the same bytes, logged as unknown.
	f.newTable()
	unknown := call()
	for i := range unknown {
		if unknown[i] != expired[i] {
			t.Errorf("tool %d: expired and unknown differ\nexpired: %s\nunknown: %s", i, expired[i], unknown[i])
		}
	}
	all := logs.lines("stage: connector binding refused")
	if len(all) != 6 {
		t.Fatalf("logged %d refusals, want 6", len(all))
	}
	for _, l := range all[3:] {
		if !strings.Contains(l, "reason=unknown") || strings.Contains(l, "room=") {
			t.Errorf("unknown refusal log line = %q", l)
		}
	}
}

// ─── the 24 h boundary at import ─────────────────────────────────────────

// A binding idle 23.5 h at import still resolves (and serves stage_sync
// without attach_room); one idle 24 h or more past does not, before or after
// import; and the 23.5 h one lapses once it crosses 24 h unused.
func TestConnectorBinding_ImportIdleBoundary(t *testing.T) {
	f := newSyncFixture(t)
	tbl := f.table()
	f.importCW("CW-0A0A", 23*time.Hour+30*time.Minute, "")
	if _, err := tbl.Resolve("CW-0A0A", ConnectorBindingCaller{}); err != nil {
		t.Fatalf("idle 23.5 h: %v, want live", err)
	}
	if o := decodeSync(t, f.sync(seat("l"), map[string]any{"binding_id": "CW-0A0A", "cursor": "r10"})); len(o.Inbox) != 1 {
		t.Fatalf("idle 23.5 h stage_sync: %+v", o)
	}
	for _, idle := range []time.Duration{24*time.Hour + time.Second, 25 * time.Hour} {
		_, err := tbl.Import(ConnectorBindingImport{IDHash: tbl.IDHash("CW-0B0B"), Room: syncPyRoom, LastUsedAt: f.clock().Add(-idle)})
		if !errors.Is(err, ErrConnectorBindingExpired) {
			t.Errorf("import idle %v: %v, want ErrConnectorBindingExpired", idle, err)
		}
		if _, err := tbl.Resolve("CW-0B0B", ConnectorBindingCaller{}); err != ErrConnectorBindingUnknown {
			t.Errorf("idle %v resolves: %v", idle, err)
		}
	}
	// Pre-flip reads do not slide it (§5.1 rule b), so 31 minutes later it
	// is 24 h 1 min idle and gone.
	f.advance(31 * time.Minute)
	if b, why := tbl.Explain("CW-0A0A", ConnectorBindingCaller{}); b != nil || why.Reason != ConnectorBindingRefusedExpired {
		t.Errorf("after 24 h 1 min idle: %v %+v, want expired", b, why)
	}
}

// ─── §5.1 rule b and the board digest ────────────────────────────────────

// While group:stage-writes is python a read never moves an imported
// binding's expiry or board digest; after the flip the same read slides the
// expiry and records the digest, and an unchanged board is not resent.
func TestStageSync_RuleB_PreFlipReadChangesNothing(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	tbl := f.table()
	before, _ := tbl.Resolve(syncBinding, ConnectorBindingCaller{})
	ctx := seat("link-web")
	f.advance(10 * time.Minute)

	o := decodeSync(t, f.sync(ctx, map[string]any{"binding_id": syncBinding, "cursor": "r11"}))
	if !o.BoardChanged || o.Board == nil {
		t.Fatalf("no digest held yet: the board must be sent: %+v", o)
	}
	after, _ := tbl.Resolve(syncBinding, ConnectorBindingCaller{})
	if !after.LastUsedAt.Equal(before.LastUsedAt) || after.BoardHash != "" {
		t.Fatalf("a pre-flip read moved the binding: last use %v -> %v, board_hash %q", before.LastUsedAt, after.LastUsedAt, after.BoardHash)
	}
	// Still python: the board is resent every time (the documented cost).
	if o := decodeSync(t, f.sync(ctx, map[string]any{"binding_id": syncBinding, "cursor": "r11"})); !o.BoardChanged {
		t.Error("pre-flip: the digest must not have been recorded")
	}

	f.flip()
	f.advance(time.Minute)
	if o := decodeSync(t, f.sync(ctx, map[string]any{"binding_id": syncBinding, "cursor": "r11"})); !o.BoardChanged {
		t.Error("first post-flip sync: the board is sent once")
	}
	slid, _ := tbl.Resolve(syncBinding, ConnectorBindingCaller{})
	if !slid.LastUsedAt.Equal(f.clock()) || slid.BoardHash == "" {
		t.Fatalf("post-flip read: last use %v (want %v), board_hash %q", slid.LastUsedAt, f.clock(), slid.BoardHash)
	}
	if o := decodeSync(t, f.sync(ctx, map[string]any{"binding_id": syncBinding, "cursor": "r11"})); o.BoardChanged || o.Board != nil {
		t.Errorf("unchanged board resent: %+v", o)
	}
	if _, _, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"text": "a new card"}, RoomCaller{Actor: "chaz"}); err != nil {
		t.Fatal(err)
	}
	if o := decodeSync(t, f.sync(ctx, map[string]any{"binding_id": syncBinding, "cursor": "r11"})); !o.BoardChanged || o.Board == nil {
		t.Errorf("changed board not sent: %+v", o)
	}
	// A first sync (no cursor) always gets the board.
	if o := decodeSync(t, f.sync(ctx, map[string]any{"binding_id": syncBinding})); !o.BoardChanged {
		t.Error("a sync with no cursor always gets the board")
	}
}

// The board_hash imported with a binding is honoured before the flip: the
// first sync after the cutover does not resend a board it already had (§6).
func TestStageSync_ImportedBoardHashNotResent(t *testing.T) {
	f := newSyncFixture(t)
	if _, _, err := f.rooms.ApplyOp(f.kroom, "create", "", map[string]any{"text": "card one"}, RoomCaller{Actor: "chaz"}); err != nil {
		t.Fatal(err)
	}
	_, bh, _, _ := stageBoardDigest(f.rooms, f.kroom)
	f.importCW(syncBinding, time.Hour, bh)
	o := decodeSync(t, f.sync(seat("l"), map[string]any{"binding_id": syncBinding, "cursor": "r11"}))
	if o.BoardChanged || o.Board != nil {
		t.Errorf("imported digest %s ignored: %+v", bh, o)
	}
}

// _board_hash is sha256(json.dumps(board, sort_keys=True))[:16]; this value
// was computed with CPython for the same dict.
func TestStageBoardHash_PythonVector(t *testing.T) {
	board := pyObj{{"counts", pyObj{{"queued", 1}, {"running", 0}}}, {"items", []pyObj{{{"id", "b-1"}, {"section", "tasks"}, {"state", "queued"}, {"title", "xé"}}}},
		{"full_text", stageBoardFullText}}
	got := pyJSON(pySortKeys(board))
	want := `{"counts": {"queued": 1, "running": 0}, "full_text": "read_board(binding_id, item_id=\"<id>\") returns one item's full text and brief; read_board(binding_id) pages the open items", "items": [{"id": "b-1", "section": "tasks", "state": "queued", "title": "x\u00e9"}]}`
	if got != want {
		t.Fatalf("sorted dump:\n got %s\nwant %s", got, want)
	}
	if h := stageBoardHash(board); h != "43f21c35111cf26f" {
		t.Errorf("board hash = %s, want CPython's 43f21c35111cf26f", h)
	}
}

// ─── attach_room and KB- bindings ────────────────────────────────────────

var kbIDRe = regexp.MustCompile(`"binding_id": "(KB-[0-9a-f]{32})"`)

func TestAttachRoom_MintsKBBindingOnlyWhereWritesAreAdmitted(t *testing.T) {
	f := newSyncFixture(t)
	ctx := seat("link-web")

	// Before the flip: nothing is minted, the binding table is unchanged.
	if got := f.attach(ctx, map[string]any{"room": syncPyRoom}); got != stageErr(stageImportInProcess, true) {
		t.Fatalf("pre-flip attach = %s", got)
	}
	if n := f.table().Len(); n != 0 {
		t.Fatalf("pre-flip attach wrote %d bindings", n)
	}
	// Misses answer Python's errors, with the room list.
	if got := f.attach(ctx, map[string]any{"room": "nope00"}); got != `{"error": "no room with id 'nope00'", "rooms": [{"id": "e354e6", "title": "CogDot"}], "retryable": false}` {
		t.Errorf("unknown room id = %s", got)
	}
	if got := f.attach(ctx, map[string]any{"title": "nobody"}); got != `{"error": "no room titled 'nobody'", "rooms": [{"id": "e354e6", "title": "CogDot"}], "retryable": false}` {
		t.Errorf("unknown title = %s", got)
	}

	f.flip()
	got := f.attach(ctx, map[string]any{"title": "cogdot", "session": " s-9 "})
	mm := kbIDRe.FindStringSubmatch(got)
	if mm == nil || !strings.HasSuffix(got, `"room_id": "e354e6", "room_title": "CogDot", "summary": "bound to room CogDot (e354e6) as claude-web"}`) {
		t.Fatalf("attach = %s", got)
	}
	kb := mm[1]
	b, err := f.table().Resolve(kb, ConnectorBindingCaller{Seat: "link:link-web"})
	if err != nil || !b.Minted || b.Session != "s-9" || b.Room != syncPyRoom {
		t.Fatalf("minted row = %+v, %v", b, err)
	}
	// The new binding syncs; another seat holding the same id does not.
	if o := decodeSync(t, f.sync(ctx, map[string]any{"binding_id": kb, "cursor": "r10"})); len(o.Inbox) != 1 {
		t.Errorf("sync on the KB- binding: %+v", o)
	}
	if got := f.sync(seat("link-other"), map[string]any{"binding_id": kb}); got != stageErr(StageUnknownBinding(kb), false) {
		t.Errorf("another seat with the KB- id = %s, want unknown", got)
	}
	// Exactly one room: attach with nothing named binds it.
	if got := f.attach(ctx, map[string]any{}); !kbIDRe.MatchString(got) {
		t.Errorf("attach with nothing named = %s", got)
	}
}

// §5.1 rule a: a room whose own subject is kernel admits attach (and slides)
// while the group is still python.
func TestAttachRoom_RoomSubjectAdmitsBeforeTheFlip(t *testing.T) {
	f := newSyncFixture(t)
	if _, err := f.own.Set("room:"+syncPyRoom, StageOwnerKernel, 0, "test", "canary"); err != nil {
		t.Fatal(err)
	}
	if got := f.attach(seat("link-web"), map[string]any{"room": syncPyRoom}); !kbIDRe.MatchString(got) {
		t.Fatalf("attach on a kernel-owned room = %s", got)
	}
}

func TestConnectorBindingStore_KBSeatAndAttempts(t *testing.T) {
	tbl, err := NewConnectorBindingStore("", []byte(syncHMACKey))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := tbl.Mint(syncPyRoom, "", ConnectorBindingCaller{}); err == nil {
		t.Fatal("a mint with no seat must be refused")
	}
	me := ConnectorBindingCaller{Seat: "client:dsh", ClientID: "dsh"}
	id, _, err := tbl.Mint(syncPyRoom, "", me)
	if err != nil || !connectorBindingKBRe.MatchString(id) {
		t.Fatalf("mint = %q %v", id, err)
	}
	for _, c := range []ConnectorBindingCaller{{}, {Seat: "client:dsh"}, {Seat: "client:other", ClientID: "dsh"}, {Seat: "client:dsh", ClientID: "dsh", GuestPID: "vroku"}} {
		if _, err := tbl.Resolve(id, c); err != ErrConnectorBindingUnknown {
			t.Errorf("caller %+v resolves another seat's KB- binding: %v", c, err)
		}
	}
	if _, err := tbl.Resolve(id, me); err != nil {
		t.Fatalf("own seat: %v", err)
	}
	// A KB- row is not an import unit.
	if n := tbl.StaleUnits("deadbeef"); n != 0 {
		t.Errorf("StaleUnits counts a minted row: %d", n)
	}
	if n, err := tbl.RetireUntagged(); n != 0 || err != nil {
		t.Errorf("RetireUntagged removed %d minted rows (%v)", n, err)
	}
	if _, err := tbl.Resolve(id, me); err != nil {
		t.Errorf("minted row gone after RetireUntagged: %v", err)
	}
}

// ─── the server's table ──────────────────────────────────────────────────

func TestServerConnectorBindings_BootFromKeyAndLedger(t *testing.T) {
	logs := captureLog(t)
	if st := openServerConnectorBindings(t.TempDir(), nil); st != nil {
		t.Fatal("no key must leave the table nil")
	}
	if l := logs.lines("connector binding table not loaded"); len(l) != 1 || !strings.Contains(l[0], StageRefsHMACKeyVaultItem) || !strings.Contains(l[0], "level=WARN") {
		t.Fatalf("missing-key warning = %v", l)
	}
	if st := openServerConnectorBindings(t.TempDir(), []byte("short")); st != nil {
		t.Fatal("an unusable key must leave the table nil")
	}

	root := t.TempDir()
	st := openServerConnectorBindings(root, []byte(syncHMACKey))
	if st == nil {
		t.Fatal("a key must build the table")
	}
	me := ConnectorBindingCaller{Seat: "link:l1"}
	id, _, err := st.Mint(syncPyRoom, "sess", me)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash(syncBinding), Room: syncPyRoom, LastUsedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetBoardHash(syncBinding, ConnectorBindingCaller{}, "00112233aabbccdd"); err != nil {
		t.Fatal(err)
	}
	// A restart replays the bucket: both rows, the minted one still bound to
	// its seat, the digest kept.
	again := openServerConnectorBindings(root, []byte(syncHMACKey))
	if b, err := again.Resolve(id, me); err != nil || b.Session != "sess" {
		t.Errorf("minted row after replay: %+v %v", b, err)
	}
	if _, err := again.Resolve(id, ConnectorBindingCaller{Seat: "link:l2"}); err == nil {
		t.Error("minted row resolves for another seat after replay")
	}
	if b, err := again.Resolve(syncBinding, ConnectorBindingCaller{}); err != nil || b.BoardHash != "00112233aabbccdd" {
		t.Errorf("imported row after replay: %+v %v", b, err)
	}
	// The ledger never holds a raw id.
	raw, err := os.ReadFile(root + "/.cog/ledger/connector-bindings/events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(id)) || bytes.Contains(raw, []byte(syncBinding)) {
		t.Error("the bindings ledger carries a raw binding id")
	}
}

func TestLoadStageRefsHMACKey_ReadsOnceTrimsAndUnsets(t *testing.T) {
	reset := func() {
		stageRefsHMACKey = struct {
			once sync.Once
			key  []byte
		}{}
	}
	reset()
	t.Cleanup(reset)
	t.Setenv(StageRefsHMACKeyEnv, "  "+syncHMACKey+"\n")
	if got := string(loadStageRefsHMACKey()); got != syncHMACKey {
		t.Fatalf("key = %q", got)
	}
	if _, ok := os.LookupEnv(StageRefsHMACKeyEnv); ok {
		t.Error("the key stays in the environment, where child processes inherit it")
	}
	if got := string(loadStageRefsHMACKey()); got != syncHMACKey {
		t.Errorf("second read = %q", got)
	}
}

// ─── revs on kernel-written lines ────────────────────────────────────────

// Concurrent kernel lines never share a rev, and continue the imported head.
func TestAppendStageLine_UniqueRevsUnderConcurrency(t *testing.T) {
	f := newSyncFixture(t)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := f.rooms.AppendStageLine(f.kroom, map[string]any{"text": "x", "kind": "cog"}, f.clock(), RoomCaller{Admin: true}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	seen := map[int64]bool{}
	for _, h := range stageRoomHistory(f.rooms, f.kroom) {
		if h.str("text") != "x" {
			continue
		}
		if seen[h.rev] || h.rev <= 11 || h.rev > 27 {
			t.Errorf("rev %d duplicated or out of range", h.rev)
		}
		seen[h.rev] = true
		if _, ok := h.body["ts"]; !ok {
			t.Error("a kernel line has no ts")
		}
	}
	if len(seen) != 16 {
		t.Errorf("%d distinct revs, want 16", len(seen))
	}
}

// ─── visibility: private, handed-over and archived rooms ─────────────────

// visFixture maps six Python rooms, each with the visibility record the
// importer reads from STATE (or none), and imports one CW- binding per room
// plus one for a room the map does not name.
type visFixture struct {
	*syncFixture
	ids map[string]string // python room -> kernel room
}

var visRooms = map[string]struct {
	title string
	acc   *StageRoomAccess
}{
	"aaaa01": {"Open room", &StageRoomAccess{}},
	"bbbb02": {"Chaz private", &StageRoomAccess{Private: true}},
	"cccc03": {"Made by claude-web", &StageRoomAccess{Private: true, CreatedBy: stageClaudeWeb}},
	"dddd04": {"Made by Dot", &StageRoomAccess{Private: true, CreatedBy: "https://chatgpt.com/cog-dot"}},
	"eeee05": {"Archived room", &StageRoomAccess{Archived: true}},
	"ffff06": {"No record", nil},
}

func newVisFixture(t *testing.T) *visFixture {
	t.Helper()
	f := newSyncFixture(t)
	v := &visFixture{syncFixture: f, ids: map[string]string{}}
	entries := map[string]string{}
	access := map[string]StageRoomAccess{}
	for py, r := range visRooms {
		k, _, err := f.rooms.CreateRoom("vis-"+py, r.title, RoomCaller{Actor: "chaz"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.rooms.AppendLines(k, []map[string]any{{"id": "m-" + py, "rev": 1, "kind": "me", "by": "chaz", "text": "hi " + py, "ts": 1}}, RoomCaller{Admin: true}); err != nil {
			t.Fatal(err)
		}
		v.ids[py], entries[py] = k, k
		if r.acc != nil {
			access[py] = *r.acc
		}
	}
	// A fresh map holding only these rooms (the base fixture's map is replaced).
	f.rm = NewStageRoomMap(t.TempDir())
	if err := f.rm.WriteWithAccess(testAttemptA, entries, access, "test"); err != nil {
		t.Fatal(err)
	}
	f.m.SetStageBackend(&StageBackend{
		Rooms:          f.rooms,
		Bindings:       &stageMappedBindings{bindings: f.table, roomMap: f.rm, rooms: f.rooms, mayWrite: f.own.KernelMayWrite, now: f.clock},
		Attribute:      stageAttributionFromContext,
		KernelMayWrite: f.own.KernelMayWrite,
		Now:            f.clock,
	})
	tbl := f.table()
	for py := range visRooms {
		if _, err := tbl.Import(ConnectorBindingImport{IDHash: tbl.IDHash(visBinding(py)), Room: py, LastUsedAt: f.clock()}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tbl.Import(ConnectorBindingImport{IDHash: tbl.IDHash("CW-9999"), Room: "nnnn07", LastUsedAt: f.clock()}); err != nil {
		t.Fatal(err)
	}
	return v
}

// visBinding is the CW- id imported for a room: CW-AA01 for aaaa01.
func visBinding(py string) string { return "CW-" + strings.ToUpper(py[:2]+py[4:]) }

// dotSeat is a non-claude.ai OAuth seat as the OAuth door (#800) attributes
// it: not legacy, the client recorded as ClientID.
func dotSeat() context.Context {
	return withStageAttribution(context.Background(), StageAttribution{By: "connector", Source: "connector",
		ClientID: "https://chatgpt.com/cog-dot", Origin: map[string]any{"client_id": "https://chatgpt.com/cog-dot"}})
}

// claudeOAuthSeat is the claude.ai client on the OAuth door: the legacy
// claude-web attribution with no ClientID and no key link.
func claudeOAuthSeat() context.Context {
	return withStageAttribution(context.Background(), StageAttribution{Legacy: true, Who: stageClaudeWeb, By: stageClaudeWeb, Source: stageClaudeWeb})
}

// attach_room lists exactly the rooms Python's _attachable admits for the
// caller, and answers a hidden room's id exactly as a nonexistent one.
func TestStageVisibility_AttachRoomListsOnlyWhatPythonWould(t *testing.T) {
	v := newVisFixture(t)
	web := seat("link-web")
	list := `"rooms": [{"id": "aaaa01", "title": "Open room"}, {"id": "cccc03", "title": "Made by claude-web"}]`
	if got := v.attach(web, map[string]any{}); !strings.Contains(got, list) || !strings.Contains(got, "which room?") {
		t.Fatalf("claude-web's room list: %s\nwant %s", got, list)
	}
	if got := v.attach(dotSeat(), map[string]any{}); !strings.Contains(got, `"rooms": [{"id": "aaaa01", "title": "Open room"}, {"id": "dddd04", "title": "Made by Dot"}]`) {
		t.Errorf("Dot's room list: %s", got)
	}
	nonexistent := v.attach(web, map[string]any{"room": "zzzz99"})
	for _, hidden := range []string{"bbbb02", "dddd04", "eeee05", "ffff06"} {
		got := v.attach(web, map[string]any{"room": hidden})
		if strings.ReplaceAll(got, hidden, "zzzz99") != nonexistent {
			t.Errorf("attach to hidden %s = %s\nwant the nonexistent-room answer %s", hidden, got, nonexistent)
		}
	}
	// A title names only a visible room.
	if got := v.attach(web, map[string]any{"title": "Chaz private"}); !strings.HasPrefix(got, `{"error": "no room titled 'Chaz private'"`) {
		t.Errorf("title of a hidden room: %s", got)
	}
	// Minting is refused for a hidden room even when called directly.
	v.flip()
	res := v.m.stageReady().b.Bindings.(StageBindingTable)
	if id, errText := res.MintStageBinding(web, "bbbb02", ""); id != "" || errText == "" {
		t.Errorf("mint on a hidden room = %q %q", id, errText)
	}
	if got := v.attach(web, map[string]any{"room": "cccc03"}); !kbIDRe.MatchString(got) {
		t.Errorf("attach to the handed-over private room = %s", got)
	}
}

// A binding on a private room this seat was not handed answers exactly as a
// binding on a room that does not exist; an archived room answers Python's
// archived text; a handed-over private room serves.
func TestStageVisibility_BindingsFollowTheSameRule(t *testing.T) {
	v := newVisFixture(t)
	v.flip()
	web := seat("link-web")
	gone := func(py, text string) string { return strings.ReplaceAll(text, "nnnn07", py) }
	nonexistentSync := v.sync(web, map[string]any{"binding_id": "CW-9999"})
	nonexistentPost := v.m.stagePostMessageText(web, stagePostIn{BindingID: "CW-9999", Text: "x", Turn: "none"})
	if nonexistentSync != stageErr("room nnnn07 is gone; re-attach", false) {
		t.Fatalf("unmapped room: %s", nonexistentSync)
	}
	for _, py := range []string{"bbbb02", "dddd04", "ffff06"} {
		id := visBinding(py)
		if got := v.sync(web, map[string]any{"binding_id": id}); got != gone(py, nonexistentSync) {
			t.Errorf("stage_sync on hidden %s = %s", py, got)
		}
		if got := v.m.stagePostMessageText(web, stagePostIn{BindingID: id, Text: "x", Turn: "none"}); got != gone(py, nonexistentPost) {
			t.Errorf("post_message on hidden %s = %s", py, got)
		}
	}
	archived := stageErr("room eeee05 is archived (closed, not deleted); it cannot be used until it is unarchived", false)
	if got := v.sync(web, map[string]any{"binding_id": visBinding("eeee05")}); got != archived {
		t.Errorf("stage_sync on an archived room = %s\nwant %s", got, archived)
	}
	if got := v.m.stagePostMessageText(web, stagePostIn{BindingID: visBinding("eeee05"), Text: "x", Turn: "none"}); got != archived {
		t.Errorf("post_message on an archived room = %s", got)
	}
	for _, py := range []string{"aaaa01", "cccc03"} {
		if o := decodeSync(t, v.sync(web, map[string]any{"binding_id": visBinding(py)})); len(o.Inbox) != 1 {
			t.Errorf("visible %s: %+v", py, o)
		}
	}
	// Dot was handed dddd04, not cccc03.
	if o := decodeSync(t, v.sync(dotSeat(), map[string]any{"binding_id": visBinding("dddd04")})); len(o.Inbox) != 1 {
		t.Errorf("Dot on its own private room: %+v", o)
	}
	if got := v.sync(dotSeat(), map[string]any{"binding_id": visBinding("cccc03")}); got != stageErr("room cccc03 is gone; re-attach", false) {
		t.Errorf("Dot on claude-web's private room = %s", got)
	}
	// A guest reaches nothing until the kernel carries the guest allowlist:
	// every binding is unknown to it.
	guest := withStageAttribution(context.Background(), StageAttribution{Guest: "vroku", By: "vroku"})
	if got := v.sync(guest, map[string]any{"binding_id": visBinding("aaaa01")}); got != stageErr(StageUnknownBinding(visBinding("aaaa01")), false) {
		t.Errorf("guest = %s", got)
	}
	if got := v.attach(guest, map[string]any{}); !strings.Contains(got, `"rooms": []`) {
		t.Errorf("guest room list = %s", got)
	}
}

// The OAuth door's seats (#800): a non-claude.ai client is seat
// client:<ClientID>, the claude.ai client the legacy oauth:claude-web seat.
// Each mints and uses its own KB- binding, and neither resolves the other's
// or a key-door seat's.
func TestStageVisibility_OAuthSeatsMintAndHoldTheirOwnBindings(t *testing.T) {
	v := newVisFixture(t)
	v.flip()
	if s := stageSeatOf(dotSeat()); s != "client:https://chatgpt.com/cog-dot" {
		t.Fatalf("Dot's seat = %q", s)
	}
	if s := stageSeatOf(claudeOAuthSeat()); s != "oauth:claude-web" {
		t.Fatalf("claude.ai OAuth seat = %q", s)
	}
	seats := map[string]context.Context{"dot": dotSeat(), "claude": claudeOAuthSeat(), "key": seat("link-web")}
	ids := map[string]string{}
	for name, ctx := range seats {
		got := v.attach(ctx, map[string]any{"room": "aaaa01"})
		mm := kbIDRe.FindStringSubmatch(got)
		if mm == nil {
			t.Fatalf("%s attach = %s", name, got)
		}
		ids[name] = mm[1]
	}
	for holder, id := range ids {
		for name, ctx := range seats {
			got := v.sync(ctx, map[string]any{"binding_id": id})
			if ok := !strings.Contains(got, `"error"`); ok != (holder == name) {
				t.Errorf("%s's KB- binding presented by %s: %s", holder, name, got)
			}
		}
	}
}

func TestStageRoomMap_AccessReplaysAndFailsClosed(t *testing.T) {
	root := t.TempDir()
	m := NewStageRoomMap(root)
	acc := map[string]StageRoomAccess{"r-one": {Private: true, CreatedBy: "claude-web"}, "r-two": {Archived: true}}
	if err := m.WriteWithAccess(testAttemptA, map[string]string{"r-one": "k1", "r-two": "k2", "r-three": "k3"}, acc, "t"); err != nil {
		t.Fatal(err)
	}
	again, err := OpenStageRoomMap(root)
	if err != nil {
		t.Fatal(err)
	}
	for py, want := range acc {
		if got, ok := again.Access(py); !ok || got != want {
			t.Errorf("replayed access %s = %+v %v, want %+v", py, got, ok, want)
		}
	}
	if _, ok := again.Access("r-three"); ok {
		t.Error("a room written without a record must have none (hidden)")
	}
	if err := NewStageRoomMap("").WriteWithAccess(testAttemptA, map[string]string{"a": "b"}, map[string]StageRoomAccess{"zz": {}}, "t"); err == nil {
		t.Error("a record for a room the map does not name must be refused")
	}
}

// ─── review follow-ups ───────────────────────────────────────────────────

// A CW- row recorded for a guest resolves only for that guest (§6): not for
// another guest, not for a non-guest seat, and the refusal is the frozen text.
func TestConnectorBindingStore_GuestBindingOnlyForThatGuest(t *testing.T) {
	f := newSyncFixture(t)
	tbl := f.table()
	if _, err := tbl.Import(ConnectorBindingImport{IDHash: tbl.IDHash("CW-0C0C"), Room: syncPyRoom, Guest: "vroku", LastUsedAt: f.clock()}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []ConnectorBindingCaller{{}, {Seat: "link:l"}, {GuestPID: "other"}} {
		if _, err := tbl.Resolve("CW-0C0C", c); err != ErrConnectorBindingUnknown {
			t.Errorf("caller %+v resolves vroku's binding: %v", c, err)
		}
	}
	if _, err := tbl.Resolve("CW-0C0C", ConnectorBindingCaller{GuestPID: "vroku"}); err != nil {
		t.Errorf("vroku's own binding: %v", err)
	}
	if got := f.sync(seat("link-web"), map[string]any{"binding_id": "CW-0C0C"}); got != stageErr(StageUnknownBinding("CW-0C0C"), false) {
		t.Errorf("a key-door seat presenting a guest's binding = %s", got)
	}
}

// Past stageBindingRefusalMax refusals in a window, each further refusal
// for that seat is held stageBindingRefusalDelay (a cancelled request returns
// at once) and still answers the frozen text; a valid binding from the same
// seat resolves at once throughout; held refusals per seat are capped; one
// log line per window; other seats are unaffected; the hold ends as the
// refusals age out.
func TestStageBinding_RefusalThrottle(t *testing.T) {
	const delay = 300 * time.Millisecond
	prev := stageBindingRefusalDelay
	stageBindingRefusalDelay = delay
	t.Cleanup(func() { stageBindingRefusalDelay = prev })

	f := newSyncFixture(t)
	logs := captureLog(t)
	f.importCW(syncBinding, time.Hour, "")
	attacker := seat("link-attacker")
	guess := 0
	refuse := func(ctx context.Context) (string, time.Duration) {
		id := fmt.Sprintf("CW-%04X", 0xA000+guess)
		guess++
		start := time.Now()
		got := f.sync(ctx, map[string]any{"binding_id": id})
		if got != stageErr(StageUnknownBinding(id), false) {
			t.Fatalf("guess %s = %s, want the frozen text", id, got)
		}
		return got, time.Since(start)
	}
	valid := func(ctx context.Context) time.Duration {
		start := time.Now()
		if o := decodeSync(t, f.sync(ctx, map[string]any{"binding_id": syncBinding, "cursor": "r10"})); len(o.Inbox) != 1 {
			t.Fatalf("valid binding: %+v", o)
		}
		return time.Since(start)
	}

	for i := 0; i < stageBindingRefusalMax; i++ {
		if _, d := refuse(attacker); d >= delay {
			t.Fatalf("refusal %d below the threshold took %v", i, d)
		}
	}
	// Past the threshold: held, same text.
	for i := 0; i < 2; i++ {
		if _, d := refuse(attacker); d < delay {
			t.Errorf("refusal past the threshold took %v, want >= %v", d, delay)
		}
	}
	// A valid binding from the throttled seat is never held.
	if d := valid(attacker); d >= delay {
		t.Errorf("valid binding on a throttled seat took %v", d)
	}
	// A cancelled request returns at once, with the same text.
	ctx, cancel := context.WithCancel(attacker)
	cancel()
	if _, d := refuse(ctx); d >= delay/2 {
		t.Errorf("cancelled refusal took %v", d)
	}
	// Held refusals are capped per seat: of cap+3 concurrent refusals, at
	// least 3 return at once.
	n := stageBindingRefusalHeldMax + 3
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("CW-%04X", 0xB000+i)
	}
	durs := make([]time.Duration, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			start := time.Now()
			_ = f.sync(attacker, map[string]any{"binding_id": ids[i]})
			durs[i] = time.Since(start)
		}(i)
	}
	wg.Wait()
	fast := 0
	for _, d := range durs {
		if d < delay/2 {
			fast++
		}
	}
	if fast < 3 {
		t.Errorf("%d of %d concurrent refusals returned at once (%v), want >= 3: held refusals must be capped", fast, n, durs)
	}
	if l := logs.lines("past the threshold"); len(l) != 1 {
		t.Errorf("%d throttle log lines in one window, want 1", len(l))
	}
	// Another seat is not slowed.
	if _, d := refuse(seat("link-web")); d >= delay {
		t.Errorf("another seat's refusal took %v", d)
	}
	// The window passes: refusals are prompt again.
	f.advance(stageBindingRefusalWindow + time.Second)
	if _, d := refuse(attacker); d >= delay {
		t.Errorf("after the window a refusal took %v", d)
	}
}

// One seat holds at most maxConnectorBindingsPerSeat live KB- bindings, so it
// cannot fill the table; attach_room past the cap answers a retryable error
// and attaches nothing; other seats are unaffected; a lapsed binding frees a
// place.
func TestConnectorBindingStore_SeatCapOnMints(t *testing.T) {
	// CN-C9: the cap must sit well above one client's real daily use (62
	// bindings in 24 h for cog-duet, 41 live for ChatGPT), and several seats
	// at the cap must still fit in the table.
	if maxConnectorBindingsPerSeat < 8*62 {
		t.Fatalf("per-seat cap %d is too close to cog-duet's 62 bindings a day", maxConnectorBindingsPerSeat)
	}
	if maxConnectorBindings/maxConnectorBindingsPerSeat < 10 {
		t.Fatalf("only %d seats at the cap fit in the table", maxConnectorBindings/maxConnectorBindingsPerSeat)
	}
	f := newSyncFixture(t)
	f.flip()
	logs := captureLog(t)
	web := seat("link-web")
	for i := 0; i < maxConnectorBindingsPerSeat; i++ {
		if got := f.attach(web, map[string]any{"room": syncPyRoom}); !kbIDRe.MatchString(got) {
			t.Fatalf("attach %d = %s", i, got)
		}
	}
	for i := 0; i < 10; i++ {
		if got := f.attach(web, map[string]any{"room": syncPyRoom}); got != stageErr(stageBindingSeatCapText, true) {
			t.Fatalf("attach past the cap = %s", got)
		}
	}
	if n := f.table().Len(); n != maxConnectorBindingsPerSeat {
		t.Errorf("table holds %d rows after %d attaches, want %d", n, maxConnectorBindingsPerSeat+10, maxConnectorBindingsPerSeat)
	}
	if n := len(logs.lines("holds the most live bindings")); n != 10 {
		t.Errorf("%d cap log lines, want 10", n)
	}
	if got := f.attach(seat("link-other"), map[string]any{"room": syncPyRoom}); !kbIDRe.MatchString(got) {
		t.Errorf("another seat = %s", got)
	}
	f.advance(ConnectorBindingTTL + time.Minute)
	if got := f.attach(web, map[string]any{"room": syncPyRoom}); !kbIDRe.MatchString(got) {
		t.Errorf("after the seat's bindings lapsed = %s", got)
	}
}

// The server's table fails closed: a bucket with a line that does not parse,
// an event of an unknown type or an event missing what its type needs leaves
// no table (every binding unknown), with one error naming the cause. The
// lenient replay the importer uses still skips such lines.
func TestServerConnectorBindings_FailClosedOnBadLedger(t *testing.T) {
	for name, line := range map[string]string{
		"unparsable":   `{"hashed_payload": {"type": "connector.binding.imp`,
		"unknown type": `{"hashed_payload": {"type": "connector.binding.bogus", "data": {}}}`,
		"no room":      `{"hashed_payload": {"type": "connector.binding.imported", "data": {"id_hmac": "` + strings.Repeat("a", 64) + `", "last_used_at": "2026-12-14T00:00:00Z"}}}`,
		"bad hmac":     `{"hashed_payload": {"type": "connector.binding.touched", "data": {"id_hmac": "CW-1A2B", "last_used_at": "2026-12-14T00:00:00Z"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLog(t)
			root := t.TempDir()
			st := openServerConnectorBindings(root, []byte(syncHMACKey))
			if _, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash(syncBinding), Room: syncPyRoom, LastUsedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			path := root + "/.cog/ledger/connector-bindings/events.jsonl"
			fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = fh.WriteString(line + "\n")
			fh.Close()
			if again := openServerConnectorBindings(root, []byte(syncHMACKey)); again != nil {
				t.Fatal("a bucket that cannot be replayed whole must leave no table")
			}
			l := logs.lines("cannot be replayed whole")
			if len(l) != 1 || !strings.Contains(l[0], "level=ERROR") || !strings.Contains(l[0], "line 2") {
				t.Errorf("error log = %v", l)
			}
			if lenient, err := RebuildConnectorBindingStoreFromLedger(root, []byte(syncHMACKey)); err != nil || lenient.Len() != 1 {
				t.Errorf("lenient replay: %v rows, %v", lenient.Len(), err)
			}
		})
	}
}

// kinds=final ends at room.rev even when the newest line is hidden as noise
// (Python's head is the room's rev, not the kept lines').
func TestStageSync_FinalCursorIsRoomRev(t *testing.T) {
	f := newSyncFixture(t)
	f.importCW(syncBinding, time.Hour, "")
	if _, err := f.rooms.AppendStageLine(f.kroom, map[string]any{"kind": "sys", "text": "bare status"}, f.clock(), RoomCaller{Admin: true}); err != nil {
		t.Fatal(err)
	}
	ctx := seat("link-web")
	for _, args := range []map[string]any{
		{"binding_id": syncBinding, "kinds": "final"},
		{"binding_id": syncBinding, "kinds": "final", "cursor": "r11"},
	} {
		o := decodeSync(t, f.sync(ctx, args))
		if o.Cursor != "r12" {
			t.Errorf("%v: cursor %s, want r12 (room.rev)", args, o.Cursor)
		}
		for _, it := range o.Inbox {
			if it["text"] == "bare status" {
				t.Errorf("%v: the noise line was shown", args)
			}
		}
	}
}

// A torn final fragment (an append cut short: no trailing newline, not
// JSON) is skipped with one warning, the table loads with every prior row,
// and the next append cuts the fragment off so the bucket stays whole. A bad
// line anywhere else still leaves no table (the room map's rule, #797).
func TestServerConnectorBindings_TornFinalLine(t *testing.T) {
	logs := captureLog(t)
	root := t.TempDir()
	st := openServerConnectorBindings(root, []byte(syncHMACKey))
	for _, id := range []string{"CW-0D01", "CW-0D02", "CW-0D03"} {
		if _, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash(id), Room: syncPyRoom, LastUsedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	path := connectorBindingsLedgerPath(root)
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	torn := `{"hashed_payload": {"type": "connector.binding.impor`
	if err := os.WriteFile(path, append(append([]byte(nil), whole...), torn...), 0o644); err != nil {
		t.Fatal(err)
	}

	again := openServerConnectorBindings(root, []byte(syncHMACKey))
	if again == nil {
		t.Fatal("a torn final fragment must not drop the table")
	}
	for _, id := range []string{"CW-0D01", "CW-0D02", "CW-0D03"} {
		if _, err := again.Resolve(id, ConnectorBindingCaller{}); err != nil {
			t.Errorf("%s after a torn tail: %v", id, err)
		}
	}
	if l := logs.lines("torn final fragment (no trailing newline"); len(l) != 1 || !strings.Contains(l[0], "level=WARN") || !strings.Contains(l[0], "line=4") {
		t.Errorf("torn-tail warning = %v", l)
	}
	// The next append cuts the fragment, so the bucket replays whole again.
	if _, err := again.Import(ConnectorBindingImport{IDHash: again.IDHash("CW-0D04"), Room: syncPyRoom, LastUsedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if bytes.Contains(raw, []byte("connector.binding.impor\"")) || bytes.Contains(raw, []byte(torn)) {
		t.Error("the torn fragment is still in the bucket after the next append")
	}
	third := openServerConnectorBindings(root, []byte(syncHMACKey))
	if third == nil || third.Len() != 4 {
		t.Fatalf("after the cut and an append: table %v", third)
	}

	// The same fragment in the middle (newline-terminated, a whole line after
	// it): fail closed.
	mid := append(append(append([]byte(nil), whole...), torn+"\n"...), whole[bytes.IndexByte(whole, '\n')+1:]...)
	if err := os.WriteFile(path, mid, 0o644); err != nil {
		t.Fatal(err)
	}
	if bad := openServerConnectorBindings(root, []byte(syncHMACKey)); bad != nil {
		t.Error("a bad line before the end must leave no table")
	}
	if l := logs.lines("cannot be replayed whole"); len(l) != 1 || !strings.Contains(l[0], "line 4 does not parse") {
		t.Errorf("fail-closed error = %v", l)
	}
}

// The per-seat refusal record holds at most stageBindingRefusalMax times,
// however many refusals arrive in one window, and the threshold behaves the
// same as with every time kept.
func TestStageBinding_RefusalRecordIsBounded(t *testing.T) {
	var th stageRefusalThrottle
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	held := 0
	for i := 0; i < 1000; i++ {
		hold, _, release := th.refuse("s", now.Add(time.Duration(i)*time.Millisecond))
		if hold {
			held++
			release()
		}
	}
	if n := len(th.seats["s"].times); n != stageBindingRefusalMax {
		t.Fatalf("record holds %d times, want %d", n, stageBindingRefusalMax)
	}
	if held != 1000-stageBindingRefusalMax {
		t.Errorf("%d refusals held, want %d", held, 1000-stageBindingRefusalMax)
	}
	// 59 s after the last refusal the seat is still past the threshold; a
	// window after it, it is not.
	if hold, _, release := th.refuse("s", now.Add(time.Second+59*time.Second)); !hold {
		t.Error("still inside the window of the newest refusals: want held")
	} else {
		release()
	}
	if hold, _, _ := th.refuse("s", now.Add(3*stageBindingRefusalWindow)); hold {
		t.Error("a window after the last refusal: want not held")
	}
}
