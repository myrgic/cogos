// mcp_stage_post_test.go — native post_message / await_run: the Python
// contract (stage-python mcp_connector.py at 611027f), the write fence, the
// rate cap, attribution, and the inert-by-default guarantee.
package engine

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// FastMCP's tools/list entries for the Python tools, captured from mcp 1.30.0
// (stage-python's venv) by registering the decorators and signatures of
// mcp_connector.py:1434-1435 and :1762-1763 on a bare FastMCP and dumping
// list_tools() with exclude_none.
const pythonPostMessageTool = `{"name": "post_message", "title": "Post a message to the room", "description": "Post a message into the bound room. turn=\"reply\" (default) gives Cog a turn, and its reply lands in the room\n    history (read it back on the next stage_sync, or block for it with await_run(run_id)). turn=\"none\" records the line\n    with the same attribution and never wakes Cog: no turn is queued and no run_id is returned (a note for Chaz, not a\n    request). The write is attributed to the registered client that attached this binding (claude-web for claude.ai;\n    owner-attributed with the client recorded as origin for any other registered client, e.g. ChatGPT/Cog Dot). relay=True\n    marks it as Chaz's own spoken words relayed (recorded with relay={person: chaz, via: <the attaching client>}); False\n    (default) is the connector's own suggestion, not Chaz's words. The mark is information, never authority.\n    Rate: each client may post 20 times per 60 s, either turn value; past that the call is refused with retryable=true.\n    Output JSON: {message_id, run_id, summary} (run_id is null for turn=\"none\").\n    run_id's completion is INFERRED (the front goes idle), not signalled \u2014 there is no turn-complete event in this\n    codebase today; see await_run's docstring.", "inputSchema": {"properties": {"binding_id": {"title": "Binding Id", "type": "string"}, "text": {"title": "Text", "type": "string"}, "relay": {"default": false, "title": "Relay", "type": "boolean"}, "turn": {"default": "reply", "title": "Turn", "type": "string"}}, "required": ["binding_id", "text"], "title": "post_messageArguments", "type": "object"}, "outputSchema": {"properties": {"result": {"title": "Result", "type": "string"}}, "required": ["result"], "title": "post_messageOutput", "type": "object"}, "annotations": {"title": "Post a message to the room", "readOnlyHint": false, "destructiveHint": false}}`

const pythonAwaitRunTool = `{"name": "await_run", "title": "Await a run (blocks up to a timeout)", "description": "Block until ` + "`run_id`" + ` (from post_message or delegate_task) finishes OR ` + "`timeout_s`" + ` elapses, whichever is\n    first \u2014 the thing to call right after post_message/delegate_task so a late reply wakes claude-web with no\n    busy loop and no push channel needed. Capped at 55s regardless of what's asked, to stay under\n    cloudflared's / claude.ai's proxy idle timeout; if ` + "`state`" + ` comes back \"running\" at the cap, call again with\n    the SAME run_id (it is still tracked) \u2014 this is resumable polling with a long step, not a single shot.\n    Output JSON: {run_id, state: running|done|failed, cursor}: ` + "`cursor`" + ` is room.rev right now, pass it to\n    stage_sync to read exactly what changed, nothing stale and nothing missed.\n    HONEST LIMIT (answering the open question directly): there is no turn-complete EVENT anywhere in this stage \u2014\n    frontloop.py's FrontLoopMixin sets a plain dict on turn start and clears it to None on end, no callback, no\n    asyncio.Event, nothing to await directly (confirmed by reading it, not inferred). The one real completion\n    signal that exists in this codebase (kernel_session's wait_run, work.py's _work_run) only covers work threads\n    running as kernel runs (STAGE_RUNS_KERNEL=1), which is OFF on this node right now \u2014 so even that path is not\n    live here today. This tool polls front_busy / the board card every ~1s inside its own budget; it is inference,\n    tightenable later if frontloop ever grows a real per-turn signal, not a limitation of this implementation.", "inputSchema": {"properties": {"binding_id": {"title": "Binding Id", "type": "string"}, "run_id": {"title": "Run Id", "type": "string"}, "timeout_s": {"default": 30, "title": "Timeout S", "type": "number"}}, "required": ["binding_id", "run_id"], "title": "await_runArguments", "type": "object"}, "outputSchema": {"properties": {"result": {"title": "Result", "type": "string"}}, "required": ["result"], "title": "await_runOutput", "type": "object"}, "annotations": {"title": "Await a run (blocks up to a timeout)", "readOnlyHint": true, "destructiveHint": false}}`

func TestStagePostToolsListMatchPython(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	got := map[string]*mcp.Tool{}
	for _, tl := range listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))) {
		got[tl.Name] = tl
	}
	for name, py := range map[string]string{"post_message": pythonPostMessageTool, "await_run": pythonAwaitRunTool} {
		tool := got[name]
		if tool == nil {
			t.Fatalf("%s not listed for the stage set", name)
		}
		var want map[string]any
		if err := json.Unmarshal([]byte(py), &want); err != nil {
			t.Fatal(err)
		}
		// One documented wire difference: go-sdk v1.5.0's ToolAnnotations has
		// `ReadOnlyHint bool` with omitempty, so readOnlyHint:false cannot be
		// sent. The MCP spec's default for the hint is false, so the meaning
		// is the same; the key is absent rather than false.
		if ann, _ := want["annotations"].(map[string]any); ann["readOnlyHint"] == false {
			delete(ann, "readOnlyHint")
		}
		// The descriptions are the kernel's own: Python's explained the retired
		// Stage's internals (TestStageRunDescriptionsAreTheKernels).
		want["description"] = map[string]string{"post_message": stagePostMessageDescription, "await_run": stageAwaitRunDescription}[name]
		// The kernel's one addition to Python's arguments: post_message takes
		// `to` (stage_relay_wake.go).
		if name == "post_message" {
			want["inputSchema"].(map[string]any)["properties"].(map[string]any)["to"] = map[string]any{
				"type": "array", "title": "To", "items": map[string]any{"type": "string"}, "default": []any{}}
		}
		wantJSON, _ := json.Marshal(want)
		if g := stageCanonJSON(t, asJSONValue(t, tool)); string(g) != string(wantJSON) {
			t.Errorf("%s tools/list entry differs from Python's\n got: %s\nwant: %s", name, g, wantJSON)
		}
	}
}

// No description a client reads explains the retired Python Stage.
func TestStageRunDescriptionsAreTheKernels(t *testing.T) {
	for name, d := range map[string]string{"post_message": stagePostMessageDescription, "await_run": stageAwaitRunDescription} {
		for _, old := range []string{"frontloop", "STAGE_RUNS_KERNEL", "asyncio", "docstring", "INFERRED"} {
			if strings.Contains(d, old) {
				t.Errorf("%s's description still says %q", name, old)
			}
		}
	}
}

// ─── fixture ─────────────────────────────────────────────────────────────

type fakeBindings map[string]StageBinding

func (f fakeBindings) ResolveStageBinding(_ context.Context, id string) (StageBinding, string) {
	b, ok := f[id]
	if !ok {
		return StageBinding{}, StageUnknownBinding(id)
	}
	return b, ""
}

type fakeTurner struct {
	mu    sync.Mutex
	items []StageTurnItem
	done  map[string]bool // message ids whose turn finish() ended
	busy  atomic.Bool
	err   error
}

func (f *fakeTurner) QueueFrontTurn(_ context.Context, it StageTurnItem) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.items = append(f.items, it)
	return nil
}
func (f *fakeTurner) FrontBusy(string) bool { return f.busy.Load() }
func (f *fakeTurner) FrontTurnPending(roomID, mid string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, it := range f.items {
		if it.RoomID == roomID && it.MessageID == mid {
			return !f.done[mid]
		}
	}
	return false
}
func (f *fakeTurner) finish(mid string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done == nil {
		f.done = map[string]bool{}
	}
	f.done[mid] = true
}
func (f *fakeTurner) queued() []StageTurnItem {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]StageTurnItem(nil), f.items...)
}

type stagePostFixture struct {
	m      *MCPServer
	url    string
	rooms  *RoomBoardStore
	roomID string
	turner *fakeTurner
	attr   atomic.Pointer[StageAttribution]
	owns   atomic.Bool
	clock  atomic.Int64 // unix nanos
}

func newStagePostFixture(t *testing.T, withTurner bool) *stagePostFixture {
	t.Helper()
	m, _ := newToolSetTestServer(t)
	f := &stagePostFixture{m: m}
	key := newRoomStoreFixture(t)
	f.rooms = NewRoomBoardStore("")
	if err := f.rooms.ConfigureNodeKey(key.certDir); err != nil {
		t.Fatal(err)
	}
	id, _, err := f.rooms.CreateRoom("a1b2c3", "Room", RoomCaller{Actor: "chaz"})
	if err != nil {
		t.Fatal(err)
	}
	f.roomID = id
	f.owns.Store(true)
	f.clock.Store(time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC).UnixNano())
	f.attr.Store(&StageAttribution{Legacy: true, Who: stageClaudeWeb, By: stageClaudeWeb, Source: stageClaudeWeb})
	b := &StageBackend{
		Rooms:          f.rooms,
		Bindings:       fakeBindings{"CW-0001": {RoomID: id, Session: "sess-1"}},
		Attribute:      func(context.Context) (StageAttribution, bool) { return *f.attr.Load(), true },
		KernelMayWrite: func(s string) bool { return s == StageWritesSubject && f.owns.Load() },
		Now:            func() time.Time { return time.Unix(0, f.clock.Load()) },
	}
	if withTurner {
		f.turner = &fakeTurner{}
		b.Turner = f.turner
	}
	m.SetStageBackend(b)
	f.url = serveWithToolSets(t, m).URL
	return f
}

func (f *stagePostFixture) call(t *testing.T, name string, args map[string]any) map[string]any {
	t.Helper()
	text := probeResultText(callStageTool(t, f.url, name, args))
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%s result is not JSON: %v\n%s", name, err, text)
	}
	return out
}

func (f *stagePostFixture) lines() []RoomLine { return f.rooms.LineBodies(f.roomID) }

// ─── tests ───────────────────────────────────────────────────────────────

// Unwired (as in production today): Python's "stage not ready" answer, and
// nothing reaches any store.
func TestStagePostUnwiredIsInert(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"post_message", map[string]any{"binding_id": "CW-0001", "text": "hi"}},
		{"await_run", map[string]any{"binding_id": "CW-0001", "run_id": "fr-00000000"}},
	} {
		got := probeResultText(callStageTool(t, srv.URL, c.tool, c.args))
		if want := `{"error": "stage not ready: room tools are not wired yet", "retryable": true}`; got != want {
			t.Errorf("%s unwired = %s, want %s", c.tool, got, want)
		}
	}
}

// Exactly one production file wires the backend, on purpose: the file with
// the exact repo-relative path internal/engine/stage_empty_backend.go
// (wireStageNativeBackend). Any other use of SetStageBackend (a call, a method
// value), in any non-test .go file in the repository, fails, and so does a
// second use in that file or none at all. And wireStageNativeBackend itself has
// exactly one use outside tests, and it is a call inside Server.startStageUI,
// under an if whose condition tests NativeDoors (the native-doors branch), in
// internal/engine/serve_stage_ui.go: a call from Serve(), an init path or a
// helper fails.
func TestStageBackendHasNoProductionCaller(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repo root %s has no go.mod: %v", root, err)
	}
	use := regexp.MustCompile(`\bSetStageBackend\b`)
	def := regexp.MustCompile(`^func \(m \*MCPServer\) SetStageBackend\(`)
	const wireFile = "internal/engine/stage_empty_backend.go"
	scanned, defs, wired := 0, 0, 0
	var wireUsers []string // files that mention wireStageNativeBackend
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n != "." && (strings.HasPrefix(n, ".") || n == "vendor" || n == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		scanned++
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if strings.Contains(string(src), "wireStageNativeBackend") {
			wireUsers = append(wireUsers, rel)
		}
		for i, line := range strings.Split(string(src), "\n") {
			code, _, _ := strings.Cut(line, "//")
			if !use.MatchString(code) {
				continue
			}
			if def.MatchString(line) {
				defs++
				continue
			}
			if rel == wireFile {
				wired++
				continue
			}
			t.Errorf("%s:%d uses SetStageBackend: wiring the native connector tools is its own reviewed change", path, i+1)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if wired != 1 {
		t.Fatalf("%s uses SetStageBackend %d times, want exactly 1", wireFile, wired)
	}
	if scanned < 100 || defs != 1 {
		t.Fatalf("scanned %d files and found %d definitions: the guard is not looking at the repository", scanned, defs)
	}
	assertWireCallSite(t, root, wireUsers)
}

// assertWireCallSite parses every non-test file that mentions
// wireStageNativeBackend and requires: its definition in stage_empty_backend.go,
// and exactly one other use anywhere, a call, in serve_stage_ui.go, inside the
// helper wireStageNativeDoors of *Server, with an enclosing if whose condition
// names NativeDoors; assertWireHelperCallers then pins that helper's callers
// to the named stage_ui start paths. It reads syntax, so a comment, a string
// or a rename of the local variable cannot satisfy or defeat it.
func assertWireCallSite(t *testing.T, root string, files []string) {
	t.Helper()
	const name = "wireStageNativeBackend"
	type site struct {
		file, fn string
		call     bool
		inNative bool
		line     int
	}
	var sites []site
	defs := 0
	for _, rel := range files {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(rel)), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		var stack []ast.Node
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			if fd, ok := n.(*ast.FuncDecl); ok && fd.Name.Name == name {
				defs++
				return true
			}
			var id *ast.Ident
			switch x := n.(type) {
			case *ast.SelectorExpr:
				if x.Sel.Name == name {
					id = x.Sel
				}
			case *ast.Ident:
				// A bare identifier (a method value written without a
				// receiver is not valid Go, but a package-level func would be);
				// the Sel of a selector and a declaration's name are not uses.
				if x.Name == name && len(stack) >= 2 {
					switch stack[len(stack)-2].(type) {
					case *ast.SelectorExpr, *ast.FuncDecl:
					default:
						id = x
					}
				}
			}
			if id == nil {
				return true
			}
			st := site{file: rel, line: fset.Position(id.Pos()).Line}
			if _, isSel := n.(*ast.SelectorExpr); isSel && len(stack) >= 2 {
				if c, ok := stack[len(stack)-2].(*ast.CallExpr); ok && c.Fun == n {
					st.call = true
				}
			}
			for _, a := range stack {
				switch x := a.(type) {
				case *ast.FuncDecl:
					st.fn = x.Name.Name
				case *ast.IfStmt:
					if strings.Contains(types.ExprString(x.Cond), "NativeDoors") {
						st.inNative = true
					}
				}
			}
			sites = append(sites, st)
			return true
		})
	}
	if defs != 1 {
		t.Fatalf("%s is defined %d times, want 1", name, defs)
	}
	if len(sites) != 1 {
		t.Fatalf("%s has %d non-test uses %+v, want exactly 1 (the call in %s)", name, len(sites), sites, stageNativeWireFunc)
	}
	got := sites[0]
	if got.file != "internal/engine/serve_stage_ui.go" || got.fn != stageNativeWireFunc || !got.call || !got.inNative {
		t.Fatalf("%s is used at %+v: want a call inside %s of serve_stage_ui.go, under an if that tests NativeDoors", name, got, stageNativeWireFunc)
	}
	assertWireHelperCallers(t, root)
}

// stageNativeWireFunc is the one helper that calls wireStageNativeBackend
// (#793 split startStageUI into a primary and per-listener start paths; both
// wire through this helper, so the call site stays single).
const stageNativeWireFunc = "wireStageNativeDoors"

// stageNativeWireCallers are the only functions allowed to call
// stageNativeWireFunc: the start path of the primary stage_ui listener and the
// start path of a stage_ui_listeners entry. The list is closed on purpose.
var stageNativeWireCallers = map[string]bool{"startStageUIPrimary": true, "startStageUIListener": true}

// assertWireHelperCallers requires that the wiring helper is called, in
// non-test code, only from the named start paths, and from each of them.
func assertWireHelperCallers(t *testing.T, root string) {
	t.Helper()
	seen := map[string]int{}
	for _, rel := range []string{"internal/engine/serve_stage_ui.go", "internal/engine/serve_stage_ui_listeners.go"} {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(rel)), nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == stageNativeWireFunc {
					if !stageNativeWireCallers[fd.Name.Name] {
						t.Errorf("%s:%d: %s called from %s; only %v may", rel, fset.Position(sel.Pos()).Line, stageNativeWireFunc, fd.Name.Name, stageNativeWireCallers)
					}
					seen[fd.Name.Name]++
				}
				return true
			})
		}
	}
	for fn := range stageNativeWireCallers {
		if seen[fn] != 1 {
			t.Errorf("%s calls %s %d times, want exactly 1", fn, stageNativeWireFunc, seen[fn])
		}
	}
	// No caller elsewhere in the repo (a grep, so a new file is caught too).
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if rel == "internal/engine/serve_stage_ui.go" || rel == "internal/engine/serve_stage_ui_listeners.go" {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(src), stageNativeWireFunc+"(") {
			t.Errorf("%s calls %s; only the stage_ui start paths may", rel, stageNativeWireFunc)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// The write fence: with group:stage-writes not kernel-owned, nothing is
// written and the rate cap is not spent.
func TestStagePostRefusedUnlessKernelOwnsStageWrites(t *testing.T) {
	f := newStagePostFixture(t, true)
	f.owns.Store(false)
	for i := 0; i < stagePostRateMax+5; i++ {
		out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "hi", "turn": "none"})
		if out["retryable"] != true || !strings.HasPrefix(out["error"].(string), "import in progress") {
			t.Fatalf("fenced post = %v", out)
		}
	}
	if n := len(f.lines()); n != 0 {
		t.Fatalf("fenced posts wrote %d lines", n)
	}
	if q := f.turner.queued(); len(q) != 0 {
		t.Fatalf("fenced posts queued %d turns", len(q))
	}
	f.owns.Store(true)
	if out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "hi", "turn": "none"}); out["message_id"] == nil {
		t.Fatalf("post after the flip = %v (fenced calls must not have spent the cap)", out)
	}
}

// The real ownership store, as a fresh node has it: python owns everything.
func TestStagePostFenceWithFreshOwnershipStore(t *testing.T) {
	st, err := OpenStageOwnershipStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if st.KernelMayWrite(StageWritesSubject) {
		t.Fatal("a fresh ownership record lets the kernel write stage state")
	}
}

func TestStagePostTurnNoneRecordsWithoutATurn(t *testing.T) {
	f := newStagePostFixture(t, true)
	text := probeResultText(callStageTool(t, f.url, "post_message",
		map[string]any{"binding_id": "CW-0001", "text": "  a note for Chaz \n", "turn": "none"}))
	re := regexp.MustCompile(`^\{"message_id": "(m-[0-9a-f]{8})", "run_id": null, "summary": "posted; recorded in the room without waking Cog \(turn=\\"none\\"\)\."\}$`)
	mm := re.FindStringSubmatch(text)
	if mm == nil {
		t.Fatalf("turn=none result = %s", text)
	}
	lines := f.lines()
	if len(lines) != 1 {
		t.Fatalf("lines = %d, want 1", len(lines))
	}
	b := lines[0].Body
	if b["mid"] != mm[1] || b["text"] != "a note for Chaz" || b["by"] != "claude-web" || b["source"] != "claude-web" ||
		b["session"] != "sess-1" || b["via"] != "typed" {
		t.Errorf("line body = %v", b)
	}
	if _, ok := b["relay"]; ok {
		t.Errorf("unrelayed line carries a relay mark: %v", b)
	}
	if q := f.turner.queued(); len(q) != 0 {
		t.Fatalf("turn=none queued %d turns", len(q))
	}
}

func TestStagePostReplyQueuesTurnAndAwaitFollowsIt(t *testing.T) {
	f := newStagePostFixture(t, true)
	out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "what's next?"})
	rid, _ := out["run_id"].(string)
	if !regexp.MustCompile(`^fr-[0-9a-f]{8}$`).MatchString(rid) ||
		out["summary"] != "posted; Cog has the turn. Read its reply via stage_sync, or await_run(run_id)." {
		t.Fatalf("turn=reply result = %v", out)
	}
	q := f.turner.queued()
	if len(q) != 1 || q[0].RoomID != f.roomID || q[0].MessageID != out["message_id"] || q[0].Text != "what's next?" ||
		q[0].Source != "claude-web" || q[0].Session != "sess-1" || q[0].Note != "" {
		t.Fatalf("queued turn = %+v", q)
	}
	if n := len(f.lines()); n != 1 {
		t.Fatalf("lines = %d, want 1", n)
	}

	await := func(rid any, timeout float64) map[string]any {
		return f.call(t, "await_run", map[string]any{"binding_id": "CW-0001", "run_id": rid, "timeout_s": timeout})
	}
	// Queued behind something else, whether the front reads idle or busy.
	for _, busy := range []bool{false, true, false} {
		f.turner.busy.Store(busy)
		if a := await(rid, 0.01); a["state"] != "running" || a["run_id"] != rid || a["cursor"] == nil {
			t.Fatalf("await while the turn is queued, busy=%v = %v", busy, a)
		}
	}
	// The turn ends while await_run is blocked: it returns done within a poll.
	mid := q[0].MessageID
	go func() { time.Sleep(200 * time.Millisecond); f.turner.finish(mid) }()
	start := time.Now()
	if a := await(rid, 10); a["state"] != "done" {
		t.Fatalf("await after the turn = %v", a)
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("await took %v after the turn ended", el)
	}
	// Its cursor is one stage_sync reads, and the reply is after it even though
	// the reply came before await_run answered.
	if _, err := f.rooms.AppendStageLine(f.roomID, map[string]any{"id": "m-reply", "kind": "cog", "text": "the answer"}, time.Now(), RoomCaller{Admin: true}); err != nil {
		t.Fatal(err)
	}
	cur, _ := await(rid, 0.01)["cursor"].(string)
	d := stageDigestHistory("chaz", stageRoomHistory(f.rooms, f.roomID), cur, 20, "")
	if len(d.inbox) != 1 || !strings.Contains(pyJSON(d.inbox[0]), `"id": "m-reply"`) || d.older {
		t.Fatalf("stage_sync from await_run's cursor %q = %v, want the reply alone", cur, d.inbox)
	}
	// Done stays done even if the front is busy again with something else.
	f.turner.busy.Store(true)
	if a := await(rid, 0.01); a["state"] != "done" {
		t.Fatalf("a done run reverted: %v", a)
	}
	// A turn already over by the first look, with the front never seen busy.
	f.turner.busy.Store(false)
	quick := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "quick one"})
	f.turner.finish(quick["message_id"].(string))
	if a := await(quick["run_id"], 0.01); a["state"] != "done" {
		t.Fatalf("await on a turn that ended before the first poll = %v", a)
	}
}

// turn="reply" with no turner refuses BEFORE writing: no unanswered line.
func TestStagePostReplyWithoutTurnerWritesNothing(t *testing.T) {
	f := newStagePostFixture(t, false)
	out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "hello?"})
	if out["retryable"] != false || !strings.Contains(out["error"].(string), "nothing was recorded") {
		t.Fatalf("reply without a turner = %v", out)
	}
	if n := len(f.lines()); n != 0 {
		t.Fatalf("refused reply wrote %d lines", n)
	}
	if out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "a note", "turn": "none"}); out["message_id"] == nil {
		t.Fatalf("turn=none without a turner = %v", out)
	}
}

// Refusals that write nothing spend nothing: retrying a refused
// turn="reply" (no turner) or an approval line never eats the client's cap.
func TestStagePostRefusalsDoNotSpendTheCap(t *testing.T) {
	f := newStagePostFixture(t, false)
	for i := 0; i < stagePostRateMax+5; i++ {
		f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "hello?"})
		f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "approve ap-0a1b2c", "turn": "none"})
	}
	if out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "a note", "turn": "none"}); out["message_id"] == nil {
		t.Fatalf("after refused calls, a real post = %v (the refusals spent the cap)", out)
	}
}

func TestStagePostRelayAttribution(t *testing.T) {
	f := newStagePostFixture(t, true)
	// claude-web: the relay mark and the turn note.
	if out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "his words", "relay": true}); strings.Contains(out["summary"].(string), "relay") {
		t.Errorf("an honoured relay is reported as dropped: %v", out)
	}
	// a registered non-legacy client: relay is dropped, origin recorded.
	origin := map[string]any{"kind": "oauth-client", "client_id": "https://duet.example/client", "label": "duet.example"}
	f.attr.Store(&StageAttribution{By: "connector", Source: "connector", Origin: origin, ClientID: "https://duet.example/client"})
	if out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "client words", "relay": true}); !strings.HasSuffix(out["summary"].(string), stageRelayDropped) {
		t.Errorf("a dropped relay is not reported: %v", out)
	}
	// a guest: relay dropped, recorded as the person.
	f.attr.Store(&StageAttribution{Guest: "rook", GuestRateMax: 6, Who: "rook", By: "rook", Source: "connector",
		Origin: map[string]any{"kind": "guest-connector", "label": "Rook", "actor": "rook"}})
	f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "guest words", "relay": true})

	lines := f.lines()
	if len(lines) != 3 {
		t.Fatalf("lines = %d, want 3", len(lines))
	}
	relay, _ := lines[0].Body["relay"].(map[string]any)
	if relay["person"] != "chaz" || relay["via"] != "claude-web" {
		t.Errorf("claude-web relay mark = %v", lines[0].Body)
	}
	for i, l := range lines[1:] {
		if _, ok := l.Body["relay"]; ok {
			t.Errorf("line %d carries a relay mark it has no authority for: %v", i+1, l.Body)
		}
		if l.Body["via"] != "connector" || l.Body["origin"] == nil {
			t.Errorf("line %d origin/via = %v", i+1, l.Body)
		}
	}
	if lines[1].Body["by"] != "connector" || lines[2].Body["by"] != "rook" {
		t.Errorf("by = %v / %v", lines[1].Body["by"], lines[2].Body["by"])
	}
	q := f.turner.queued()
	if len(q) != 3 || q[0].Note != stageRelayNote || q[1].Note != "" || q[2].Note != "" || q[2].Who != "rook" {
		t.Errorf("turn notes/who = %+v", q)
	}
}

func TestStagePostRateLimitSlidingPerClient(t *testing.T) {
	f := newStagePostFixture(t, true)
	post := func() map[string]any {
		return f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "x", "turn": "none"})
	}
	for i := 0; i < stagePostRateMax; i++ {
		if out := post(); out["message_id"] == nil {
			t.Fatalf("post %d refused: %v", i+1, out)
		}
		f.clock.Add(int64(time.Second))
	}
	out := post()
	if out["error"] != "rate limit: at most 20 posts per 60s from this client; try again shortly" || out["retryable"] != true {
		t.Fatalf("post 21 = %v", out)
	}
	if n := len(f.lines()); n != stagePostRateMax {
		t.Fatalf("lines = %d, want %d (the refused post must not write)", n, stagePostRateMax)
	}
	// Another client has its own bucket.
	claude := *f.attr.Load()
	f.attr.Store(&StageAttribution{By: "connector", Source: "connector", ClientID: "https://other.example/c",
		Origin: map[string]any{"kind": "oauth-client", "client_id": "https://other.example/c", "label": "other.example"}})
	if out := post(); out["message_id"] == nil {
		t.Fatalf("other client refused: %v", out)
	}
	// Sliding, not fixed: the first post (t0) leaves the window at t0+60s.
	f.attr.Store(&claude)
	f.clock.Add(int64(40 * time.Second)) // now t0+60s
	if out := post(); out["message_id"] == nil {
		t.Fatalf("post after the oldest left the window refused: %v", out)
	}
	if out := post(); out["error"] == nil {
		t.Fatalf("second post in the same second should be capped again: %v", out)
	}
	// A guest's own cap.
	f.attr.Store(&StageAttribution{Guest: "rook", GuestRateMax: 2, Who: "rook", By: "rook", Source: "connector"})
	post()
	post()
	if out := post(); out["error"] != "rate limit: at most 2 posts per 60s from this client; try again shortly" {
		t.Fatalf("guest third post = %v", out)
	}
}

func TestStagePostValidationOrderAndErrors(t *testing.T) {
	f := newStagePostFixture(t, true)
	cases := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"binding_id": "CW-dead", "text": "x"}, `{"error": "unknown binding 'CW-dead'; call attach_room first", "retryable": false}`},
		{map[string]any{"binding_id": "CW-0001", "text": "x", "turn": "later"}, `{"error": "turn must be \"reply\" or \"none\"", "retryable": false}`},
		{map[string]any{"binding_id": "CW-0001", "text": " \n\x1c"}, `{"error": "text required", "retryable": false}`},
		{map[string]any{"binding_id": "CW-0001", "text": "approve ap-0a1b2c"}, `{"error": "approval is a typed answer, not chat text: the owner answers this request on a paired device (the kernel approval page, /v1/approvals/<id>); nothing was recorded or approved", "retryable": false}`},
		{map[string]any{"binding_id": "CW-0001", "text": "DENY ap-0a1b2c"}, `{"error": "approval is a typed answer, not chat text: the owner answers this request on a paired device (the kernel approval page, /v1/approvals/<id>); nothing was recorded or approved", "retryable": false}`},
	}
	for _, c := range cases {
		if got := probeResultText(callStageTool(t, f.url, "post_message", c.args)); got != c.want {
			t.Errorf("post_message(%v) = %s, want %s", c.args, got, c.want)
		}
	}
	f.attr.Store(&StageAttribution{Guest: "rook", GuestRateMax: 6, Who: "rook", By: "rook", Source: "connector"})
	for args, want := range map[string]string{
		"/model opus":             "a line starting with / or ! is a command; commands are not available on a guest connector",
		strings.Repeat("é", 4001): "text too long for a guest connector (max 4000 characters)",
	} {
		out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": args})
		if out["error"] != want {
			t.Errorf("guest %q... = %v", args[:4], out)
		}
	}
	if n := len(f.lines()); n != 0 {
		t.Fatalf("refused posts wrote %d lines", n)
	}
	// For a guest, `approve ap-x` is just text.
	if out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "approve ap-0a1b2c", "turn": "none"}); out["message_id"] == nil {
		t.Fatalf("guest approve-shaped text = %v", out)
	}
}

// FastMCP/pydantic lax coercion, measured against stage-python's venv
// (pydantic 2.14, mcp 1.30.0).
func TestStagePostLaxArguments(t *testing.T) {
	for _, c := range []struct {
		raw  string
		want bool
	}{
		{`true`, true}, {`false`, false}, {`1`, true}, {`0`, false}, {`1.0`, true}, {`-0.0`, false},
		{`"yes"`, true}, {`"TRUE"`, true}, {`"off"`, false}, {`"t"`, true}, {`"0"`, false},
	} {
		got, err := pyLaxBool(json.RawMessage(c.raw))
		if err != nil || got != c.want {
			t.Errorf("pyLaxBool(%s) = %v, %v; want %v", c.raw, got, err, c.want)
		}
	}
	for _, raw := range []string{`2`, `-1`, `1.5`, `2.0`, `null`, `"maybe"`, `" true "`, `"2"`, `""`, `"1.0"`, `[]`} {
		if _, err := pyLaxBool(json.RawMessage(raw)); err == nil {
			t.Errorf("pyLaxBool(%s) accepted", raw)
		}
	}
	for _, c := range []struct {
		raw  string
		want float64
	}{
		{`5`, 5}, {`"5"`, 5}, {`" 5 "`, 5}, {`"1_0"`, 10}, {`"1e3"`, 1000}, {`".5"`, .5}, {`"5."`, 5}, {`"+5"`, 5},
		{`"1_0.5"`, 10.5}, {`"\u00a05"`, 5}, {`true`, 1}, {`"inf"`, math.Inf(1)}, {`"-Infinity"`, math.Inf(-1)},
		{`"1e400"`, math.Inf(1)}, {`1e400`, math.Inf(1)}, {`-3`, -3},
	} {
		got, err := pyLaxFloat(json.RawMessage(c.raw))
		if err != nil || got != c.want {
			t.Errorf("pyLaxFloat(%s) = %v, %v; want %v", c.raw, got, err, c.want)
		}
	}
	if got, err := pyLaxFloat(json.RawMessage(`"nan"`)); err != nil || !math.IsNaN(got) {
		t.Errorf("pyLaxFloat(nan) = %v, %v", got, err)
	}
	for _, raw := range []string{`null`, `"abc"`, `"1__0"`, `"_1"`, `"0x10"`, `""`, `"1e"`, `"5 5"`, `"\u001c5"`, `[1]`, `{}`} {
		if _, err := pyLaxFloat(json.RawMessage(raw)); err == nil {
			t.Errorf("pyLaxFloat(%s) accepted", raw)
		}
	}
	// End to end: lenient values are a normal result, not a schema error.
	f := newStagePostFixture(t, true)
	if out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "x", "relay": "yes", "turn": "none"}); out["message_id"] == nil {
		t.Fatalf("relay=\"yes\" = %v", out)
	}
	res := callStageToolRaw(t, f.url, "post_message", `{"binding_id": "CW-0001", "text": "x", "relay": 2}`)
	if !res.IsError || !strings.Contains(probeResultText(res), "relay: Input should be a valid boolean") {
		t.Fatalf("relay=2 = %s", probeResultText(res))
	}
	res = callStageToolRaw(t, f.url, "post_message", `{"binding_id": 5, "text": "x"}`)
	if !res.IsError || !strings.Contains(probeResultText(res), "binding_id: Input should be a valid string") {
		t.Fatalf("binding_id=5 = %s", probeResultText(res))
	}
}

func TestStageAwaitRunErrorsAndBudget(t *testing.T) {
	f := newStagePostFixture(t, true)
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"binding_id": "CW-dead", "run_id": "fr-1"}, `{"error": "unknown binding 'CW-dead'; call attach_room first", "retryable": false}`},
		{map[string]any{"binding_id": "CW-0001", "run_id": " "}, `{"error": "run_id required", "retryable": false}`},
		{map[string]any{"binding_id": "CW-0001", "run_id": "fr-nope"}, `{"error": "unknown run 'fr-nope'", "retryable": false}`},
		{map[string]any{"binding_id": "CW-0001", "run_id": "b-1234ab"}, `{"error": "unknown run 'b-1234ab'", "retryable": false}`},
	} {
		if got := probeResultText(callStageTool(t, f.url, "await_run", c.args)); got != c.want {
			t.Errorf("await_run(%v) = %s, want %s", c.args, got, c.want)
		}
	}
	for in, want := range map[float64]time.Duration{
		0: 30 * time.Second, 5: 5 * time.Second, 500: 55 * time.Second, -1: 0, math.Inf(1): 55 * time.Second,
		math.Inf(-1): 0, math.NaN(): 0,
	} {
		if got := stageAwaitBudget(in); got != want {
			t.Errorf("stageAwaitBudget(%v) = %v, want %v", in, got, want)
		}
	}
	// A queued turn that never starts: await_run returns "running" at its budget.
	out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "x"})
	start := time.Now()
	a := f.call(t, "await_run", map[string]any{"binding_id": "CW-0001", "run_id": out["run_id"], "timeout_s": "1"})
	if a["state"] != "running" || time.Since(start) < 900*time.Millisecond {
		t.Fatalf("await with a 1s budget = %v after %v", a, time.Since(start))
	}
}

// A turner that refuses: the line is already recorded, and the answer says so.
func TestStagePostTurnerFailure(t *testing.T) {
	f := newStagePostFixture(t, true)
	f.turner.err = context.DeadlineExceeded
	out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "x"})
	if e, _ := out["error"].(string); !strings.Contains(e, "was recorded as m-") || !strings.Contains(e, "not queued") {
		t.Fatalf("turner failure = %v", out)
	}
	if n := len(f.lines()); n != 1 {
		t.Fatalf("lines = %d", n)
	}
}

func TestStageFrontRunsCapAndGC(t *testing.T) {
	over := func(string, string) bool { return false }
	now := time.Unix(1_000_000, 0)
	r := newStageFrontRuns(func() time.Time { return now })
	first := r.begin("room", "m-1")
	r.state("room", first, over) // ended
	for i := 0; i < stageFrontRunMax-1; i++ {
		now = now.Add(time.Second)
		r.begin("room", "m")
	}
	now = now.Add(time.Second)
	r.begin("room", "m-new")
	if _, ok := r.message("room", first); ok {
		t.Error("at the cap the oldest finished run should be dropped first")
	}
	if n := len(r.runs["room"]); n != stageFrontRunMax {
		t.Errorf("runs = %d, want %d", n, stageFrontRunMax)
	}
	old := r.begin("other", "m")
	r.state("other", old, over)
	running := r.begin("other", "m")
	now = now.Add(2 * time.Hour)
	r.gc("other")
	_, hasOld := r.message("other", old)
	_, hasRunning := r.message("other", running)
	if hasOld || !hasRunning {
		t.Error("gc drops finished runs past the TTL and keeps running ones")
	}
}

// pyRepr matches Python's repr() (values printed by python3.12).
func TestPyReprMatchesPython(t *testing.T) {
	for in, want := range map[string]string{
		"CW-dead":          `'CW-dead'`,
		"a'b":              `"a'b"`,
		`a"b`:              `'a"b'`,
		`a'"b`:             `'a\'"b'`,
		"é\x00\u2028😀\n\\": `'é\x00\u2028😀\n\\'`,
	} {
		if got := pyRepr(in); got != want {
			t.Errorf("pyRepr(%q) = %s, want %s", in, got, want)
		}
	}
}

// AppendLine: a line lands through admission, signed by the node, and a line
// with no text, or with a `to` that is not a list of names, is refused
// without writing.
func TestRoomBoardAppendLine(t *testing.T) {
	f := newStagePostFixture(t, false)
	if _, err := f.rooms.AppendLine(f.roomID, map[string]any{"text": "hi", "by": "claude-web"}, RoomCaller{Admin: true}); err != nil {
		t.Fatal(err)
	}
	for _, body := range []map[string]any{{"by": "x"}, {"text": 5}, {"text": "x", "to": "cog"},
		{"text": "x", "to": nil}, {"text": "x", "to": []any{}}, {"text": "x", "to": []any{"cog", 5}}, {"text": "x", "to": []any{""}}} {
		if _, err := f.rooms.AppendLine(f.roomID, body, RoomCaller{Admin: true}); err == nil {
			t.Errorf("AppendLine(%v) accepted", body)
		}
	}
	if _, err := f.rooms.AppendLine(f.roomID, map[string]any{"text": "x"}, RoomCaller{Actor: "stranger"}); err == nil {
		t.Error("a non-member wrote a line")
	}
	if _, err := f.rooms.AppendLine("nope", map[string]any{"text": "x"}, RoomCaller{Admin: true}); err == nil {
		t.Error("a line landed in a room that does not exist")
	}
	lines := f.lines()
	if len(lines) != 1 || lines[0].Actor != "person:chaz" || lines[0].Body["text"] != "hi" {
		t.Fatalf("lines = %+v", lines)
	}
	// A second line chains on the first (seq/prev advance).
	if _, err := f.rooms.AppendLine(f.roomID, map[string]any{"text": "again"}, RoomCaller{Admin: true}); err != nil {
		t.Fatal(err)
	}
	if n := len(f.lines()); n != 2 {
		t.Fatalf("lines = %d", n)
	}
}
