package stageimport

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/engine"
)

// inertSentinel marks every imported task. If any byte of a task is decoded
// and acted on, or copied anywhere, the sentinel shows up where it must not.
const inertSentinel = "IMPORTED-TASK-SENTINEL-4b1e09c2"

// TestImportedTasksAreNeverDecodedOrRun is the negative proof for Dot's
// safety property: a Stage room's work_queue, imported, is held as inert
// bytes and the kernel never decodes or runs it.
//
// Dynamic half: the fixture's open room carries three real-shaped tasks (one
// was_running, one with a model and runtime, one fresh with a parent: the
// fields a resume path would act on). The importer runs, then a full kernel
// Server is constructed over the SAME workspace root and actually served
// (Serve starts the run executor's boot sweep, the session reaper and the
// managed-session driver), left running, and shut down. Then:
//   - GET /v1/runs lists 0 runs and GET /v1/managed-sessions 0 sessions;
//   - the room board gains no entry beyond what the import itself wrote,
//     and no board entry carries the sentinel;
//   - booting, which replays the room-meta log into the Server's own store
//     (a replay that would cut only a torn final line, and this log has
//     none), left every byte of that log as the import wrote it, and no
//     file under the root other than that log holds the sentinel or the
//     task bytes' base64; in the log itself the sentinel never appears in
//     clear;
//   - the stored bytes still compare equal (LegacyEqual), so "inert" is not
//     "lost".
//
// Static half: no non-test kernel source outside room_meta.go and this
// package names "work_queue", LegacyEqual, StageImportMeta,
// OpenStageImportMeta or ServerStageImportMeta, so no kernel path can reach
// the bag through the importer's view either (production.go, in this
// package, is the one caller of ServerStageImportMeta).
func TestImportedTasksAreNeverDecodedOrRun(t *testing.T) {
	f := newFixture(t)
	setWorkQueue(t, f, "r1", []map[string]any{
		{"task": inertSentinel + " rebuild the importer and commit", "cid": "m-00000001", "was_running": true, "agent": "b-000001"},
		{"task": inertSentinel + " run go test ./... and push", "cid": "m-00000002", "model": "sonnet", "runtime": "hermes"},
		{"task": inertSentinel + " open a PR", "cid": "m-00000003", "fresh": true, "parent": "b-000001"},
	})
	src := f.load(t)
	var r1 *Room
	for _, r := range src.Rooms {
		if r.ID == "r1" {
			r1 = r
		}
	}
	wq := []byte(r1.Raw["work_queue"])
	if !bytes.Contains(wq, []byte(inertSentinel)) {
		t.Fatal("fixture work_queue lacks the sentinel")
	}

	// The kernel root must look like a workspace for NewServer.
	k := newKernel(t)
	for _, d := range []string{".cog/config", ".cog/mem/semantic", "projects/cog_lab_package/identities"} {
		if err := os.MkdirAll(filepath.Join(k.Root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(k.Root, ".cog/config/identity.yaml"),
		"default_identity: test\nidentity_directory: projects/cog_lab_package/identities\n")
	writeFile(t, filepath.Join(k.Root, "projects/cog_lab_package/identities/identity_test.md"), "# Test\nRole: tester\n")

	_, rep := runImport(t, k, src, filepath.Join(t.TempDir(), "journal.jsonl"), "", Options{TimeShift: time.Since(f.snap)})
	kid := rep.RoomMap["r1"]
	if eq, err := k.Meta.LegacyEqual(kid, "work_queue", wq); err != nil || !eq {
		t.Fatalf("work_queue not stored byte-exact: eq=%v err=%v", eq, err)
	}
	entriesBefore := len(k.Rooms.Entries(kid))
	for _, e := range k.Rooms.Entries(kid) {
		if b, _ := json.Marshal(e); bytes.Contains(b, []byte(inertSentinel)) {
			t.Fatalf("an imported task reached the room board: %s", b)
		}
	}

	metaLog := filepath.Join(k.Root, ".cog", "ledger", engine.RoomMetaLedgerBucket, "events.jsonl")
	logBefore, err := os.ReadFile(metaLog)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(logBefore, []byte(inertSentinel)) {
		t.Fatal("the task text is in clear in the room-meta ledger; it must be opaque bytes")
	}
	snapshot := func() map[string][]byte {
		out := map[string][]byte{}
		_ = filepath.Walk(k.Root, func(p string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() {
				out[p], _ = os.ReadFile(p)
			}
			return nil
		})
		return out
	}
	pre := snapshot()

	// Boot and serve a full kernel over the imported root. NewProcess mints
	// a node identity under $HOME/.cog (etc/, node/); point HOME at a fresh
	// temp dir so the test creates nothing outside its own temp roots, and
	// does not depend on any real home existing.
	t.Setenv("HOME", t.TempDir())
	cfg := &engine.Config{WorkspaceRoot: k.Root, CogDir: filepath.Join(k.Root, ".cog"), Port: 0,
		ConsolidationInterval: 99999, HeartbeatInterval: 99999, SalienceDaysWindow: 90,
		ToolCallValidationEnabled: true, WriteRouteGrantAuthDisabled: true,
		AllowedHosts: []string{"example.com"}} // httptest.NewRequest's Host; the kernel's Host allowlist refuses unlisted names
	nuc := &engine.Nucleus{Name: "Test", Role: "tester", Card: "# Test\n", WorkspaceRoot: k.Root, LoadedAt: time.Now()}
	srv := engine.NewServer(cfg, nuc, engine.NewProcess(cfg, nuc))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	// Give the boot sweep, reaper and any resume path time to act.
	time.Sleep(500 * time.Millisecond)

	get := func(path string) map[string]json.RawMessage {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, rec.Code, rec.Body.String())
		}
		if bytes.Contains(rec.Body.Bytes(), []byte(inertSentinel)) {
			t.Errorf("GET %s returned imported task text", path)
		}
		var out map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		return out
	}
	count := func(raw json.RawMessage) int {
		var xs []json.RawMessage
		_ = json.Unmarshal(raw, &xs)
		return len(xs)
	}
	if n := count(get("/v1/runs")["runs"]); n != 0 {
		t.Errorf("serving a kernel over an imported work_queue produced %d runs", n)
	}
	if n := count(get("/v1/managed-sessions")["sessions"]); n != 0 {
		t.Errorf("serving a kernel over an imported work_queue started %d managed sessions", n)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Errorf("shutdown: %v", err)
	}
	if err := <-served; err != nil && err != http.ErrServerClosed {
		t.Errorf("serve: %v", err)
	}

	// The board, rebuilt from the ledger after the boot, holds only what the
	// import wrote.
	k2, err := NewRehearsalKernel(k.Root, testHMACKey)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(k2.Rooms.Entries(kid)); n != entriesBefore {
		t.Errorf("room board entries %d after boot, %d before", n, entriesBefore)
	}
	for _, e := range k2.Rooms.Entries(kid) {
		if b, _ := json.Marshal(e); bytes.Contains(b, []byte(inertSentinel)) {
			t.Errorf("an imported task reached the room board after boot: %s", b)
		}
	}
	enc := []byte(base64.StdEncoding.EncodeToString(wq))
	for p, data := range snapshot() {
		if p == metaLog {
			if !bytes.Equal(data, logBefore) {
				t.Error("booting the kernel changed the room-meta log")
			}
			continue
		}
		// The rehearsal source copy and journal are outside k.Root; anything
		// under it other than the meta log is kernel-written.
		if bytes.Contains(data, []byte(inertSentinel)) {
			t.Errorf("imported task text reached %s", p)
		}
		if bytes.Contains(data, enc) && !bytes.Equal(data, pre[p]) {
			t.Errorf("the encoded work_queue was copied into %s", p)
		}
	}
	if eq, err := k2.Meta.LegacyEqual(kid, "work_queue", wq); err != nil || !eq {
		t.Errorf("work_queue no longer byte-exact after boot: eq=%v err=%v", eq, err)
	}

	// Static half.
	repo, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	// ServerStageImportMeta hands out the importer's view of the Server's own
	// store; only this package (production.go) may call it.
	names := map[string]bool{"LegacyEqual": true, "StageImportMeta": true, "OpenStageImportMeta": true, "ServerStageImportMeta": true}
	scanned := 0
	for _, dir := range []string{"internal", "pkg", "cmd"} {
		_ = filepath.Walk(filepath.Join(repo, dir), func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if info.IsDir() {
				if info.Name() == "testdata" || strings.HasPrefix(info.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(repo, p)
			if rel == filepath.Join("internal", "engine", "room_meta.go") ||
				filepath.Dir(rel) == filepath.Join("internal", "engine", "stageimport") {
				return nil
			}
			file, perr := parser.ParseFile(fset, p, nil, 0)
			if perr != nil {
				t.Errorf("parse %s: %v", p, perr)
				return nil
			}
			scanned++
			ast.Inspect(file, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.Ident:
					if names[x.Name] {
						t.Errorf("%s names %s: the importer's view of the bag is reachable from kernel code", fset.Position(x.Pos()), x.Name)
					}
				case *ast.BasicLit:
					if x.Kind == token.STRING {
						if s, err := strconv.Unquote(x.Value); err == nil && strings.Contains(s, "work_queue") {
							t.Errorf("%s names \"work_queue\": kernel code must not know the Stage task queue", fset.Position(x.Pos()))
						}
					}
				}
				return true
			})
			return nil
		})
	}
	if scanned < 100 {
		t.Fatalf("scanned %d kernel files; the walk is wrong", scanned)
	}
}

// setWorkQueue rewrites one fixture room's work_queue in rooms.json.
func setWorkQueue(t *testing.T, f *fixture, roomID string, tasks []map[string]any) {
	t.Helper()
	p := filepath.Join(f.dir, "rooms.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Rooms []map[string]any `json:"rooms"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range doc.Rooms {
		if r["id"] == roomID {
			r["work_queue"], found = tasks, true
		}
	}
	if !found {
		t.Fatalf("fixture has no room %s", roomID)
	}
	writeJSON(t, p, doc)
}
