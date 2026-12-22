package stageimportop

import (
	"bufio"
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/engine"
	"github.com/myrgic/cogos/internal/engine/stageimport"
	"github.com/myrgic/cogos/pkg/substrate/bep"
)

// ─── a production-shaped Server and a VAULTREF-redacted STATE copy ──────

var testHMACKey = []byte("production-binding-hmac-key-0001")

func hmacHex(id string) string {
	m := hmac.New(sha256.New, testHMACKey)
	m.Write([]byte(id))
	return hex.EncodeToString(m.Sum(nil))
}

func shaHex(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func writeJSONFile(t *testing.T, p string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, p, string(b))
}

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

type env struct {
	root     string // the Server's workspace root
	srv      *engine.Server
	bindings *engine.ConnectorBindingStore
	svc      *Service
	handler  http.Handler // the Server's own: grant gate, CORS, mux
	admin    string       // an admin grant token
	other    string       // a live grant without ScopeAdmin
	src      string       // STATE copy
	refs     string
	base     string
}

func newEnv(t *testing.T) *env { return newEnvOpts(t, false, "") }

func newEnvGate(t *testing.T, gateDisabled bool) *env { return newEnvOpts(t, gateDisabled, "") }

// newEnvGate builds (not serves) a Server the way `cogos serve` does, on a
// test root, with the node device key the Server loads at construction
// already in place (the importer never mints one), the routes registered
// through engine.RegisterHTTPExtensions as cmd/cogos does, the grant gate
// on (unless gateDisabled) and an admin grant on the ledger. The mirrored
// keys of the fixture are in the Server's share-link store, as the mirror
// keeps them in production, except skipMirror.
func newEnvOpts(t *testing.T, gateDisabled bool, skipMirror string) *env {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	if err := os.MkdirAll(bep.CertDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bep.CertDir(), "bep-cert.pem")); os.IsNotExist(err) {
		if err := bep.GenerateBEPCert(bep.CertDir()); err != nil {
			t.Fatal(err)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{".cog/config", ".cog/mem/semantic", "projects/cog_lab_package/identities"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(root, ".cog/config/identity.yaml"),
		"default_identity: test\nidentity_directory: projects/cog_lab_package/identities\n")
	writeFile(t, filepath.Join(root, "projects/cog_lab_package/identities/identity_test.md"), "# Test\nRole: tester\n")
	reg := engine.NewIdentityGrantRegistryWithLedger(root)
	admin, err := reg.MintOrReuse("stage-import-operator", []string{engine.ScopeAdmin}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	other, err := reg.MintOrReuse("stage-studio", []string{engine.ScopeStageKeys}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &engine.Config{WorkspaceRoot: root, CogDir: filepath.Join(root, ".cog"), Port: 0,
		ConsolidationInterval: 99999, HeartbeatInterval: 99999, SalienceDaysWindow: 90,
		ToolCallValidationEnabled: true, WriteRouteGrantAuthDisabled: gateDisabled,
		AllowedHosts: []string{"example.com"}} // httptest.NewRequest's Host; the kernel's Host allowlist refuses unlisted names
	nuc := &engine.Nucleus{Name: "Test", Role: "tester", Card: "# Test\n", WorkspaceRoot: root, LoadedAt: time.Now()}
	srv, svc := newServer(t, cfg, nuc)
	bindings := srv.ConnectorBindings()
	mirror(t, srv.ShareLinks(), skipMirror)
	e := &env{root: root, srv: srv, bindings: bindings, svc: svc, handler: srv.Handler(), admin: admin.Token, other: other.Token}
	e.base = t.TempDir()
	e.src = filepath.Join(e.base, "state")
	e.refs = filepath.Join(e.base, "references.jsonl")
	writeState(t, e.base)
	return e
}

// newServer builds a Server as `cogos serve` does, with the routes registered
// through engine.RegisterHTTPExtensions and the binding-HMAC key in the
// environment, so the import runs on the Server's own binding table
// (Server.ConnectorBindings, read once per process and then unset, as at
// boot). The service keeps its default Bindings, the Server's accessor.
func newServer(t *testing.T, cfg *engine.Config, nuc *engine.Nucleus) (*engine.Server, *Service) {
	t.Helper()
	t.Setenv(engine.StageRefsHMACKeyEnv, string(testHMACKey))
	var svc *Service
	prev := engine.RegisterHTTPExtensions
	engine.RegisterHTTPExtensions = func(s *engine.Server, mux *http.ServeMux) {
		svc = New(s)
		svc.StageWritesKernel = func() bool { return false }
		svc.Routes(mux)
	}
	srv := engine.NewServer(cfg, nuc, engine.NewProcess(cfg, nuc))
	engine.RegisterHTTPExtensions = prev
	if svc == nil {
		t.Fatal("the extension hook did not run")
	}
	if srv.ConnectorBindings() == nil {
		t.Fatal("the Server built no connector binding table")
	}
	if svc.Bindings() != srv.ConnectorBindings() {
		t.Fatal("the import does not use the Server's own binding table")
	}
	return srv, svc
}

// writeState is the importer's own fixture shape (stageimport_test.go), with
// binding last-use times on the real clock: production judges expiry by it.
func writeState(t *testing.T, base string) {
	t.Helper()
	d := filepath.Join(base, "state")
	now := float64(time.Now().Unix())
	big := strings.Repeat("y", 90<<10)
	rooms := []map[string]any{
		{"id": "r1", "key": "VAULTREF[stage/room-key/r1]", "title": "Room one", "owner": "chaz", "members": []any{"chaz", "vroku"},
			"member_keys": map[string]any{"vroku": "VAULTREF[stage/member-key/r1/vroku]"},
			"history": []any{
				map[string]any{"id": "m-00000001", "kind": "me", "text": "hello", "ts": 1797000000, "rev": 1, "by": nil},
				map[string]any{"id": "m-00000002", "kind": "cog", "text": "world é", "ts": 1797000001.5, "rev": 3, "turn": 12.0},
				map[string]any{"id": "m-00000003", "kind": "cog", "text": "edited earlier", "ts": 1797000002, "rev": 2},
				map[string]any{"id": "m-00000004", "kind": "sys", "text": big, "ts": 1797000003, "rev": nil},
				map[string]any{"id": "m-00000005", "kind": "me", "text": "after", "ts": 1797000004, "rev": 5, "by": "claude-web"},
			},
			"board": []any{
				map[string]any{"id": "b-000001", "section": "tasks", "text": "do it", "author": "cog", "ts": 1797000000,
					"by": map[string]any{"role": "work", "session": nil}, "state": "open", "options": []any{"a", "b"}},
				map[string]any{"id": "b-000002", "section": "questions", "text": "q?", "author": "chaz", "ts": 1797000001.25, "pending": true},
			},
			"files": map[string]any{"f1": map[string]any{"id": "f1", "name": "pic.png", "mime": "image/png", "size": 5,
				"path":      "/Users/someone/stage/uploads/r1/f1-pic.png",
				"view_path": "/Users/someone/stage/uploads/r1/f1-pic.png.view.jpg"}},
			"artifacts":   map[string]any{"a1": map[string]any{"id": "a1", "title": "demo", "size": 4, "source": "put"}},
			"archived":    false,
			"agents_dead": []any{},
			"yolo_until":  0.0,
		},
		{"id": "r2", "key": "VAULTREF[stage/room-key/r2]", "title": "Old", "owner": "chaz", "members": []any{"chaz"},
			"member_keys": map[string]any{},
			"history":     []any{map[string]any{"id": "m-00000001", "kind": "me", "text": "same id, other room", "ts": 1796000000, "rev": 1}},
			"board":       []any{}, "files": map[string]any{}, "artifacts": map[string]any{}, "archived": true,
			"archive_tombstone": map[string]any{"at": 1796000100}},
	}
	writeJSONFile(t, filepath.Join(d, "rooms.json"), map[string]any{"rooms": rooms})
	writeFile(t, filepath.Join(d, "uploads/r1/f1-pic.png"), "PNG!!")
	writeFile(t, filepath.Join(d, "uploads/r1/f1-pic.png.view.jpg"), "JPEG")
	writeFile(t, filepath.Join(d, "artifacts/r1/a1/index.html"), "<p/>")
	for _, s := range []string{"canvases", "decks", "layouts", "surface", "briefs", "job-results", "said", "shots", "oracles-versions"} {
		writeFile(t, filepath.Join(d, s, "x.txt"), s)
	}
	writeJSONFile(t, filepath.Join(d, "connector-bindings.json"), map[string]any{
		"VAULTREF[stage/cw-binding/r1/001]": map[string]any{"room_id": "r1", "ts": now - 60, "client": "https://claude.ai", "board_hash": "abcd"},
		"VAULTREF[stage/cw-binding/r1/002]": map[string]any{"room_id": "r1", "ts": now - 400*24*3600, "session": nil},
	})
	writeJSONFile(t, filepath.Join(d, "guest-connectors.json"), map[string]any{"vroku": map[string]any{"key_hash": shaHex("gk_guest"),
		"rooms": []any{"r1"}, "rate_max": 6}})
	writeJSONFile(t, filepath.Join(d, "people.json"), map[string]any{"people": []any{
		map[string]any{"id": "vroku", "name": "Vroku", "role": "collaborator", "home_key": "VAULTREF[stage/home-key/vroku]"}}})
	writeJSONFile(t, filepath.Join(d, "devices.json"), map[string]any{"trusted": map[string]any{shaHex("device-cookie"): map[string]any{"id": "dev-000001"}},
		"pending": map[string]any{}, "single_use": map[string]any{}})
	writeJSONFile(t, filepath.Join(d, "connector-enroll.json"), map[string]any{shaHex("enroll-pending"): map[string]any{"state": "pending", "ts": 1794180895}})
	writeJSONFile(t, filepath.Join(d, "approval_holds.json"), map[string]any{"holds": map[string]any{
		"ap-000001": map[string]any{"id": "ap-000001", "state": "held"}}})
	writeFile(t, filepath.Join(d, "approvals.jsonl"), "{\"x\":1}\n")
	writeJSONFile(t, filepath.Join(d, "mcp_events.json"), map[string]any{"subscriptions": map[string]any{}})
	writeJSONFile(t, filepath.Join(d, "secret-reveals.json"), map[string]any{})
	writeJSONFile(t, filepath.Join(d, "kernel-session-classes.json"), map[string]any{})
	writeJSONFile(t, filepath.Join(d, "front-door-published.json"), map[string]any{"origin": "https://example.invalid"})
	writeJSONFile(t, filepath.Join(d, "oracles-pins.json"), map[string]any{})
	writeFile(t, filepath.Join(d, "front-door"), "https://example.invalid/stage")
	writeFile(t, filepath.Join(d, "url"), "https://example.invalid")
	writeFile(t, filepath.Join(d, "server.log"), "log")
	writeFile(t, filepath.Join(d, "key"), "VAULTREF[stage/key]")
	writeJSONFile(t, filepath.Join(base, "excluded.json"), []any{map[string]any{"bucket": "state", "path": "keys-sync.json"}})
	writeJSONFile(t, filepath.Join(base, "MANIFEST.json"), map[string]any{"rooms": map[string]any{"rooms": map[string]any{
		"r1": map[string]any{"history": 5, "board": 2, "files": 1, "artifacts": 1},
		"r2": map[string]any{"history": 1, "board": 0, "files": 0, "artifacts": 0}}}})
	var refs []string
	add := func(name, hash string) { refs = append(refs, `{"name":"`+name+`","hash":"`+hash+`"}`) }
	add("stage/room-key/r1", "sha256:"+shaHex("room-key-value-r1"))
	add("stage/room-key/r2", "sha256:"+shaHex("room-key-value-r2"))
	add("stage/member-key/r1/vroku", "sha256:"+shaHex("member-key-r1-vroku"))
	add("stage/home-key/chaz", "sha256:"+shaHex("home-chaz"))
	add("stage/home-key/vroku", "sha256:"+shaHex("home-vroku"))
	add("stage/cw-binding/r1/001", "hmac-sha256:"+hmacHex("CW-0A1B"))
	add("stage/cw-binding/r1/002", "hmac-sha256:"+hmacHex("CW-0A1C"))
	writeFile(t, filepath.Join(base, "references.jsonl"), strings.Join(refs, "\n")+"\n")
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
}

// mirroredLinks are the fixture's keys as the mirror holds them in the live
// share-link store (the import only verifies these).
func mirroredLinks() map[string]engine.ShareLinkImport {
	room := []string{"stage:room:r1"}
	return map[string]engine.ShareLinkImport{
		"stage/room/r1/owner": {Kind: engine.ShareLinkKindShare, Surface: "stage/room/r1/owner", Actor: "chaz", Role: "owner",
			Room: "r1", Scope: room, IntegrityHash: shaHex("room-key-value-r1"), Confessed: "pre-B0"},
		"stage/room/r1/member/vroku": {Kind: engine.ShareLinkKindShare, Surface: "stage/room/r1/member/vroku", Actor: "vroku",
			Role: "collaborator", Room: "r1", Scope: room, IntegrityHash: shaHex("member-key-r1-vroku")},
		"stage/home/chaz": {Kind: engine.ShareLinkKindShare, Surface: "stage/home/chaz", Actor: "chaz", Role: "owner",
			Scope: []string{"stage:home"}, IntegrityHash: shaHex("home-chaz"), Confessed: "pre-B0"},
		"stage/home/vroku": {Kind: engine.ShareLinkKindShare, Surface: "stage/home/vroku", Actor: "vroku", Role: "collaborator",
			Scope: []string{"stage:home"}, IntegrityHash: shaHex("home-vroku")},
		"stage/device/dev-000001": {Kind: engine.ShareLinkKindDevice, Surface: "stage/device/dev-000001", Actor: "chaz", Role: "owner",
			Scope: []string{"stage:device", "stage:packs", "stage:screens"}, IntegrityHash: shaHex("device-cookie"), Confessed: "pre-B0"},
	}
}

// mirror puts every mirrored key except skip into links.
func mirror(t *testing.T, links *engine.ShareLinkStore, skip string) {
	t.Helper()
	for s, in := range mirroredLinks() {
		if s == skip {
			continue
		}
		if _, err := links.Import(in, ""); err != nil {
			t.Fatalf("mirror %s: %v", s, err)
		}
	}
}

// setRooms rewrites rooms.json through fn.
func setRooms(t *testing.T, e *env, fn func(rooms []map[string]any)) {
	t.Helper()
	p := filepath.Join(e.src, "rooms.json")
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
	fn(doc.Rooms)
	writeJSONFile(t, p, doc)
}

// do sends one request from the loopback address.
func (e *env) do(t *testing.T, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	req.RemoteAddr = "127.0.0.1:50123"
	req.Header.Set(engine.GrantHeaderName, e.admin)
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (e *env) start(t *testing.T, extra map[string]any) (int, map[string]any) {
	t.Helper()
	body := map[string]any{"source_dir": e.src, "references_path": e.refs, "dry_run": false}
	for k, v := range extra {
		body[k] = v
	}
	return e.do(t, "POST", "/v1/stage/import", body)
}

// wait polls the status route until the run leaves "running".
func (e *env) wait(t *testing.T, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		code, st := e.do(t, "GET", "/v1/stage/import/"+id, nil)
		if code != http.StatusOK {
			t.Fatalf("status %s: %d %v", id, code, st)
		}
		if st["state"] != StateRunning {
			return st
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("run %s did not finish", id)
	return nil
}

func (e *env) importOK(t *testing.T, extra map[string]any) map[string]any {
	t.Helper()
	code, out := e.start(t, extra)
	if code != http.StatusAccepted {
		t.Fatalf("start: %d %v", code, out)
	}
	st := e.wait(t, out["id"].(string))
	if st["state"] != StateDone || st["g2_ok"] != true {
		b, _ := json.MarshalIndent(st, "", " ")
		t.Fatalf("import did not pass G2: %s", b)
	}
	return st
}

// ledgerLines counts every ledger line under the Server's root.
func (e *env) ledgerLines(t *testing.T) int {
	t.Helper()
	n := 0
	m, _ := filepath.Glob(filepath.Join(e.root, ".cog", "ledger", "*", "events.jsonl"))
	for _, p := range m {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		for sc.Scan() {
			if len(sc.Bytes()) > 0 {
				n++
			}
		}
		f.Close()
	}
	return n
}

// ─── tests ──────────────────────────────────────────────────────────────

// The production path end to end: the import writes the Server's own room
// board (under the node key the Server loaded), binding table and share-link
// store, passes G2, leaves the room map unwritten, and the separate publish
// call writes it through the Server's one StageRoomMap.
func TestProductionImportOnServerStores(t *testing.T) {
	e := newEnv(t)
	st := e.importOK(t, nil)
	attempt := st["attempt"].(string)
	if st["id"] != attempt {
		t.Fatalf("run id %v is not the attempt %s", st["id"], attempt)
	}
	if _, err := os.Stat(JournalPath(e.src)); err != nil {
		t.Fatalf("no journal beside the source: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.root, "node-key")); !os.IsNotExist(err) {
		t.Fatal("the production import minted a node key under the workspace root")
	}
	rep := st["report"].(map[string]any)
	roomMap := rep["room_map"].(map[string]any)
	kid, _ := roomMap["r1"].(string)
	if kid == "" {
		t.Fatalf("no kernel room for r1: %v", roomMap)
	}
	if got := len(e.srv.RoomBoard().LineBodies(kid)); got != 5 {
		t.Fatalf("the server's room board holds %d lines of r1, want 5", got)
	}
	if n := e.bindings.LiveByAttempt()[attempt]; n != 1 {
		t.Fatalf("binding table holds %d rows of the attempt, want 1 (the other expired by the real clock)", n)
	}
	if _, ok := e.srv.ShareLinks().ResolveHash(shaHex("gk_guest")); !ok {
		t.Fatal("the guest connector link is not in the server's share-link store")
	}
	if g2 := st["g2"].(map[string]any); g2["manifest_diffs"] != nil {
		t.Fatalf("manifest diffs: %v", g2["manifest_diffs"])
	}
	m := e.srv.StageRoomMap()
	if m.Written() {
		t.Fatal("the import wrote the room map; only the publish call may")
	}
	code, out := e.do(t, "POST", "/v1/stage/import/"+attempt+"/publish-room-map", nil)
	if code != http.StatusOK {
		t.Fatalf("publish: %d %v", code, out)
	}
	if m.CurrentAttempt() != attempt {
		t.Fatalf("current map attempt %q, want %s", m.CurrentAttempt(), attempt)
	}
	if got, ok := m.Lookup("r1"); !ok || got != kid {
		t.Fatalf("Stage lookup r1 = %q %v, want %s", got, ok, kid)
	}
	if code, out := e.do(t, "POST", "/v1/stage/import/"+attempt+"/publish-room-map", nil); code != http.StatusConflict || out["error"] != CodeAlreadyPublished {
		t.Fatalf("second publish: %d %v", code, out)
	}
	if code, out := e.do(t, "GET", "/v1/stage/import", nil); code != http.StatusOK || len(out["runs"].([]any)) != 1 {
		t.Fatalf("list: %d %v", code, out)
	}
}

// A second import of the same source resumes the same attempt from the
// journal and writes nothing to the ledger; a dry run writes nothing either.
func TestResumeAgainstSameManifest(t *testing.T) {
	e := newEnv(t)
	first := e.importOK(t, nil)
	before := e.ledgerLines(t)
	jBefore, _ := os.ReadFile(JournalPath(e.src))

	dry := e.importOK(t, map[string]any{"dry_run": true})
	if dry["attempt"] != first["attempt"] || !strings.HasPrefix(dry["id"].(string), "dry-") {
		t.Fatalf("dry run %v / attempt %v, want a dry- id on attempt %v", dry["id"], dry["attempt"], first["attempt"])
	}
	if after := e.ledgerLines(t); after != before {
		t.Fatalf("the dry run wrote %d ledger lines", after-before)
	}
	if jNow, _ := os.ReadFile(JournalPath(e.src)); !bytes.Equal(jNow, jBefore) {
		t.Fatal("the dry run wrote the journal")
	}
	if e.srv.StageRoomMap().Written() {
		t.Fatal("the dry run wrote the room map")
	}

	second := e.importOK(t, nil)
	if second["attempt"] != first["attempt"] {
		t.Fatalf("resume took attempt %v, want %v", second["attempt"], first["attempt"])
	}
	if after := e.ledgerLines(t); after != before {
		t.Fatalf("the resume wrote %d ledger lines", after-before)
	}
	// Naming another attempt against this journal is refused up front.
	if code, out := e.start(t, map[string]any{"attempt": "0123456789ab"}); code != http.StatusConflict || out["error"] != CodeAttemptMismatch {
		t.Fatalf("other attempt on the same journal: %d %v", code, out)
	}
}

// A resume against a STATE that changed since the journal was written is
// refused (journal_stale), by the import and by a dry run, before any write.
func TestJournalStaleRefused(t *testing.T) {
	e := newEnv(t)
	e.importOK(t, nil)
	writeFile(t, filepath.Join(e.src, "server.log"), "log, and Python ran since")
	before := e.ledgerLines(t)
	for _, dry := range []bool{false, true} {
		code, out := e.start(t, map[string]any{"dry_run": dry})
		if code != http.StatusAccepted {
			t.Fatalf("start (dry %v): %d %v", dry, code, out)
		}
		st := e.wait(t, out["id"].(string))
		if st["state"] != StateRefused || st["code"] != CodeJournalStale {
			t.Fatalf("dry %v: state %v code %v (%v), want refused journal_stale", dry, st["state"], st["code"], st["error"])
		}
	}
	if after := e.ledgerLines(t); after != before {
		t.Fatalf("a stale resume wrote %d ledger lines", after-before)
	}
}

// A key field that is not a VAULTREF refuses the import before anything is
// written, and the value never appears in the status.
func TestRawKeyRefused(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(t *testing.T, e *env)
	}{
		{"room key", func(t *testing.T, e *env) {
			setRooms(t, e, func(rs []map[string]any) { rs[0]["key"] = "raw-room-key-SECRET" })
		}},
		{"member key", func(t *testing.T, e *env) {
			setRooms(t, e, func(rs []map[string]any) { rs[0]["member_keys"] = map[string]any{"vroku": "raw-room-key-SECRET"} })
		}},
		{"binding id", func(t *testing.T, e *env) {
			writeJSONFile(t, filepath.Join(e.src, "connector-bindings.json"), map[string]any{
				"CW-raw-room-key-SECRET": map[string]any{"room_id": "r1", "ts": float64(time.Now().Unix())}})
		}},
		{"home key", func(t *testing.T, e *env) {
			writeJSONFile(t, filepath.Join(e.src, "people.json"), map[string]any{"people": []any{
				map[string]any{"id": "vroku", "role": "collaborator", "home_key": "raw-room-key-SECRET"}}})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			c.edit(t, e)
			before := e.ledgerLines(t)
			code, out := e.start(t, nil)
			if code != http.StatusAccepted {
				t.Fatalf("start: %d %v", code, out)
			}
			st := e.wait(t, out["id"].(string))
			if st["state"] != StateRefused || st["code"] != CodeRawKey {
				t.Fatalf("state %v code %v (%v), want refused raw_key", st["state"], st["code"], st["error"])
			}
			if b, _ := json.Marshal(st); bytes.Contains(b, []byte("SECRET")) {
				t.Fatal("the status carries the raw key value")
			}
			if _, err := os.Stat(JournalPath(e.src)); !os.IsNotExist(err) {
				t.Fatal("a refused import created its journal")
			}
			if after := e.ledgerLines(t); after != before {
				t.Fatalf("a refused import wrote %d ledger lines", after-before)
			}
		})
	}
}

// The room map is not written for an attempt whose G2 failed, one that never
// ran in this process, or a dry run.
func TestPublishRefusedBeforeG2(t *testing.T) {
	e := newEnv(t)
	if code, out := e.do(t, "POST", "/v1/stage/import/0123456789ab/publish-room-map", nil); code != http.StatusNotFound {
		t.Fatalf("publish of an attempt never run: %d %v", code, out)
	}
	// A line with no text: the room is refused, so G2 fails.
	setRooms(t, e, func(rs []map[string]any) {
		h := rs[0]["history"].([]any)
		rs[0]["history"] = append(h, map[string]any{"id": "m-00000006", "kind": "me", "ts": 1797000005, "rev": 6})
	})
	code, out := e.start(t, nil)
	if code != http.StatusAccepted {
		t.Fatalf("start: %d %v", code, out)
	}
	st := e.wait(t, out["id"].(string))
	if st["state"] != StateDone || st["g2_ok"] != false {
		t.Fatalf("state %v g2_ok %v, want done with G2 failing", st["state"], st["g2_ok"])
	}
	attempt := st["attempt"].(string)
	if code, out := e.do(t, "POST", "/v1/stage/import/"+attempt+"/publish-room-map", nil); code != http.StatusConflict || out["error"] != CodeG2NotPassed {
		t.Fatalf("publish after a failing G2: %d %v", code, out)
	}
	if e.srv.StageRoomMap().Written() {
		t.Fatal("a failing G2 wrote the room map")
	}
	dry := e.importOK2(t)
	if code, _ := e.do(t, "POST", "/v1/stage/import/"+dry+"/publish-room-map", nil); code != http.StatusNotFound {
		t.Fatalf("publish of a dry run: %d", code)
	}
}

// importOK2 runs a dry run and returns its id, whatever its G2.
func (e *env) importOK2(t *testing.T) string {
	t.Helper()
	code, out := e.start(t, map[string]any{"dry_run": true})
	if code != http.StatusAccepted {
		t.Fatalf("dry start: %d %v", code, out)
	}
	id := out["id"].(string)
	e.wait(t, id)
	return id
}

// One import at a time: while one runs, another start and a publish are
// refused.
func TestConcurrentImportRefused(t *testing.T) {
	e := newEnv(t)
	e.svc.run.Lock() // an import in flight
	code, out := e.start(t, nil)
	if code != http.StatusConflict || out["error"] != CodeImportInProgress {
		t.Fatalf("start while busy: %d %v", code, out)
	}
	if code, out := e.do(t, "POST", "/v1/stage/import/0123456789ab/publish-room-map", nil); code != http.StatusConflict || out["error"] != CodeImportInProgress {
		t.Fatalf("publish while busy: %d %v", code, out)
	}
	if _, out := e.do(t, "GET", "/v1/stage/import", nil); out["busy"] != true {
		t.Fatalf("list while busy: %v", out)
	}
	e.svc.run.Unlock()
	if _, err := os.Stat(JournalPath(e.src)); !os.IsNotExist(err) {
		t.Fatal("a refused start created the journal")
	}
	e.importOK(t, nil)
}

// Only a loopback caller, with no browser headers, reaches the handlers.
func TestNonLoopbackRefused(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct {
		method, path, remote, origin string
	}{
		{"POST", "/v1/stage/import", "10.1.2.3:4000", ""},
		{"GET", "/v1/stage/import", "192.168.1.9:4000", ""},
		{"GET", "/v1/stage/import/0123456789ab", "[2001:db8::1]:4000", ""},
		{"POST", "/v1/stage/import/0123456789ab/publish-room-map", "100.64.0.7:4000", ""},
		{"POST", "/v1/stage/import", "127.0.0.1:4000", "http://127.0.0.1:7860"},
	} {
		b, _ := json.Marshal(map[string]any{"source_dir": e.src, "references_path": e.refs})
		req := httptest.NewRequest(c.method, c.path, bytes.NewReader(b))
		req.RemoteAddr = c.remote
		req.Header.Set(engine.GrantHeaderName, e.admin)
		if c.origin != "" {
			req.Header.Set("Origin", c.origin)
		}
		rec := httptest.NewRecorder()
		e.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), CodeLoopbackOnly) {
			t.Errorf("%s %s from %s origin %q: %d %s", c.method, c.path, c.remote, c.origin, rec.Code, rec.Body.String())
		}
	}
	if _, err := os.Stat(JournalPath(e.src)); !os.IsNotExist(err) {
		t.Fatal("a refused caller started an import")
	}
}

// The source must be a 0700 directory of the kernel user; the import refuses
// after group:stage-writes is kernel, and without a binding table.
func TestPreflightRefusals(t *testing.T) {
	e := newEnv(t)
	if err := os.Chmod(e.src, 0o750); err != nil {
		t.Fatal(err)
	}
	if code, out := e.start(t, nil); code != http.StatusForbidden || out["error"] != CodeSourcePermissions {
		t.Fatalf("0750 source: %d %v", code, out)
	}
	if err := os.Chmod(e.src, 0o700); err != nil {
		t.Fatal(err)
	}
	e.svc.UID = os.Getuid() + 1
	if code, out := e.start(t, nil); code != http.StatusForbidden || out["error"] != CodeSourcePermissions {
		t.Fatalf("source of another user: %d %v", code, out)
	}
	e.svc.UID = os.Getuid()
	e.svc.StageWritesKernel = func() bool { return true }
	if code, out := e.start(t, nil); code != http.StatusConflict || out["error"] != CodeStageWritesKernel {
		t.Fatalf("stage-writes kernel: %d %v", code, out)
	}
	e.svc.StageWritesKernel = func() bool { return false }
	e.svc.Bindings = func() *engine.ConnectorBindingStore { return nil }
	if code, out := e.start(t, nil); code != http.StatusServiceUnavailable || out["error"] != CodeBindingStore {
		t.Fatalf("no binding table: %d %v", code, out)
	}
	e.svc.Bindings = func() *engine.ConnectorBindingStore { return e.bindings }
	if code, out := e.do(t, "POST", "/v1/stage/import", map[string]any{"source_dir": "state", "references_path": e.refs}); code != http.StatusBadRequest {
		t.Fatalf("relative source: %d %v", code, out)
	}
	if _, err := os.Stat(JournalPath(e.src)); !os.IsNotExist(err) {
		t.Fatal("a refused start created the journal")
	}
}

// Another attempt's live bindings refuse a new attempt on a fresh copy
// (stale_global_units must be 0).
func TestStaleGlobalUnitsRefused(t *testing.T) {
	e := newEnv(t)
	e.importOK(t, nil)
	// A fresh copy of STATE beside the first: a new attempt.
	writeState(t, filepath.Join(e.base, "copy2"))
	src2 := filepath.Join(e.base, "copy2", "state")
	code, out := e.do(t, "POST", "/v1/stage/import", map[string]any{"source_dir": src2, "references_path": e.refs})
	if code != http.StatusConflict || out["error"] != CodeStaleGlobalUnits {
		t.Fatalf("second attempt with the first's bindings live: %d %v", code, out)
	}
}

// ─── review round 1: links, write-free refusals, side stores, the gate ──

// startRefused starts an import and requires a refusal with code, no
// journal, no ledger line and no raw value in the status.
func (e *env) startRefused(t *testing.T, code string, extra map[string]any) map[string]any {
	t.Helper()
	before := e.ledgerLines(t)
	snap := e.tree(t)
	c, out := e.start(t, extra)
	if c != http.StatusAccepted {
		t.Fatalf("start: %d %v", c, out)
	}
	st := e.wait(t, out["id"].(string))
	if st["state"] != StateRefused || st["code"] != code {
		t.Fatalf("state %v code %v (%v), want refused %s", st["state"], st["code"], st["error"], code)
	}
	if b, _ := json.Marshal(st); bytes.Contains(b, []byte("SECRET")) {
		t.Fatal("the status carries a raw value")
	}
	if after := e.ledgerLines(t); after != before {
		t.Fatalf("a refused import wrote %d ledger lines", after-before)
	}
	if _, err := os.Stat(JournalPath(e.src)); extra["dry_run"] != true && !os.IsNotExist(err) {
		t.Fatal("a refused import created its journal")
	}
	if d := diffTree(snap, e.tree(t)); d != "" {
		t.Fatalf("a refused import changed the filesystem: %s", d)
	}
	return st
}

// tree is every file and directory under the Server root and the source's
// parent, by path, with mode and content hash. The Server's request tracing
// (.cog/.state/buses: every route's handler span, written for any request on
// any route) is left out: it is the Server's telemetry, not the import's.
func (e *env) tree(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	buses := filepath.Join(e.root, ".cog", ".state", "buses")
	for _, dir := range []string{e.root, e.base} {
		err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if p == buses {
				return filepath.SkipDir
			}
			fi, err := os.Lstat(p)
			if err != nil {
				return err
			}
			v := fi.Mode().String()
			if fi.Mode().IsRegular() {
				b, err := os.ReadFile(p)
				if err != nil {
					return err
				}
				v += " " + shaHex(string(b))
			}
			out[p] = v
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func diffTree(a, b map[string]string) string {
	for p, v := range a {
		if b[p] != v {
			return "changed or removed " + p
		}
	}
	for p := range b {
		if _, ok := a[p]; !ok {
			return "added " + p
		}
	}
	return ""
}

// B1: a mirrored surface live under a different (rotated) key refuses the
// import before any write; the live link is not superseded.
func TestRotatedKeyRefusedInPreflight(t *testing.T) {
	e := newEnv(t)
	in := mirroredLinks()["stage/room/r1/owner"]
	in.IntegrityHash = shaHex("room-key-r1-ROTATED")
	rotated, err := e.srv.ShareLinks().Import(in, "") // supersedes the mirrored one: a rotation
	if err != nil {
		t.Fatal(err)
	}
	e.startRefused(t, CodeLinkConflict, nil)
	if l, ok := e.srv.ShareLinks().LiveOnSurface("stage/room/r1/owner"); !ok || l.LinkID != rotated.LinkID {
		t.Fatal("the rotated key is no longer the live link on its surface")
	}
	e.startRefused(t, CodeLinkConflict, map[string]any{"dry_run": true})
}

// B1: a mirrored key that was revoked refuses the import (never revived),
// and a mirrored key the store does not hold refuses it too (VERIFY only).
func TestRevokedOrMissingMirroredKeyRefused(t *testing.T) {
	e := newEnv(t)
	l, ok := e.srv.ShareLinks().ResolveHash(shaHex("home-vroku"))
	if !ok {
		t.Fatal("fixture: home-vroku not mirrored")
	}
	if _, err := e.srv.ShareLinks().Revoke(l.LinkID); err != nil {
		t.Fatal(err)
	}
	e.startRefused(t, CodeLinkConflict, nil)
	if _, ok := e.srv.ShareLinks().ResolveHash(shaHex("home-vroku")); ok {
		t.Fatal("the refused import revived a revoked key")
	}

	e2 := newEnvOpts(t, false, "stage/device/dev-000001")
	e2.startRefused(t, CodeLinkConflict, nil)
	if _, ok := e2.srv.ShareLinks().ResolveHash(shaHex("device-cookie")); ok {
		t.Fatal("production imported a mirrored key it should only verify")
	}
}

// B1: the guest link is the one link the import writes, tagged with the
// attempt; Rollback retires it by attempt and leaves the mirrored keys. The
// import's G2 counts zero revokes and supersedes and issues on the guest
// surface only (T-g).
func TestGuestLinkTaggedAndRetiredByRollback(t *testing.T) {
	e := newEnv(t)
	st := e.importOK(t, nil)
	attempt := st["attempt"].(string)
	ev := st["g2"].(map[string]any)["link_events"].(map[string]any)
	if ev["revoked"] != 0.0 || ev["superseded"] != 0.0 || ev["issued_guest"] != 1.0 || ev["issued_non_guest"] != nil {
		t.Fatalf("link events %v, want 0 revoked, 0 superseded, 1 guest issue only", ev)
	}
	l, ok := e.srv.ShareLinks().LiveOnSurface("stage/guest/vroku")
	if !ok || l.Attempt != attempt {
		t.Fatalf("guest link %+v, want live and tagged %s", l, attempt)
	}
	_, nl, err := stageimport.Rollback(e.svc.kernel, JournalPath(e.src), attempt)
	if err != nil || nl != 1 {
		t.Fatalf("rollback: links %d err %v, want 1", nl, err)
	}
	if _, ok := e.srv.ShareLinks().LiveOnSurface("stage/guest/vroku"); ok {
		t.Fatal("the guest link survived the rollback")
	}
	for s := range mirroredLinks() {
		if !e.srv.ShareLinks().HasLiveSurface(s) {
			t.Errorf("rollback revoked the mirrored key on %s", s)
		}
	}
	// A rebuilt store keeps the tag and the revoke.
	re, err := engine.RebuildShareLinkStoreFromLedger(e.root)
	if err != nil {
		t.Fatal(err)
	}
	if re.HasLiveSurface("stage/guest/vroku") || !re.WasRevoked(shaHex("gk_guest")) {
		t.Fatal("the ledger does not replay the retire")
	}
}

// G2 fails when a link was revoked inside the attempt's window, and the room
// map is then not published.
func TestG2CountsLinkRevokesInTheWindow(t *testing.T) {
	e := newEnv(t)
	st := e.importOK(t, nil)
	attempt := st["attempt"].(string)
	x, err := e.srv.ShareLinks().Import(engine.ShareLinkImport{Kind: engine.ShareLinkKindShare, Surface: "stage/home/zed",
		Actor: "zed", Role: "guest", Scope: []string{"stage:home"}, IntegrityHash: shaHex("zed")}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.srv.ShareLinks().Revoke(x.LinkID); err != nil {
		t.Fatal(err)
	}
	if code, out := e.do(t, "POST", "/v1/stage/import/"+attempt+"/publish-room-map", nil); code != http.StatusConflict || out["error"] != CodeG2NotPassed {
		t.Fatalf("publish with a revoke in the window: %d %v", code, out)
	}
	if e.srv.StageRoomMap().Written() {
		t.Fatal("the map was written")
	}
}

// M1: a dry run leaves the filesystem byte-identical, before any import and
// after one.
func TestDryRunWritesNothing(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 2; i++ {
		snap := e.tree(t)
		code, out := e.start(t, map[string]any{"dry_run": true})
		if code != http.StatusAccepted {
			t.Fatalf("dry start: %d %v", code, out)
		}
		dry := e.wait(t, out["id"].(string))
		if dry["state"] != StateDone || (i == 1 && dry["g2_ok"] != true) {
			t.Fatalf("dry run %d: state %v g2_ok %v (%v)", i, dry["state"], dry["g2_ok"], dry["error"])
		}
		if d := diffTree(snap, e.tree(t)); d != "" {
			t.Fatalf("dry run %d (%v) changed the filesystem: %s", i, dry["note"], d)
		}
		if i == 0 {
			e.importOK(t, nil)
		}
	}
}

// M2: a raw secret in any side store refuses the import before any write;
// connector-enroll.json is imported as records only, never byte-exact.
func TestRawKeyInSideStoresRefused(t *testing.T) {
	for _, c := range []struct{ name, file, body string }{
		{"approval hold token", "approval_holds.json", `{"holds":{"ap-1":{"id":"ap-1","state":"held","token":"raw-SECRET"}}}`},
		{"approvals log secret", "approvals.jsonl", `{"x":1}` + "\n" + `{"secret":"raw-SECRET"}` + "\n"},
		{"secret reveal value", "secret-reveals.json", `{"r1":{"name":"stage/x","value":"raw-SECRET"}}`},
		{"webhook secret", "mcp_events.json", `{"subscriptions":{"s1":{"url":"https://example.invalid/hook","webhook_secret":"raw-SECRET"}}}`},
		{"webhook url key", "mcp_events.json", `{"subscriptions":{"s1":{"url":"https://example.invalid/hook?token=raw-SECRET"}}}`},
		{"enroll token field", "connector-enroll.json", `{"` + shaHex("e") + `":{"state":"consumed","ts":1,"token":"raw-SECRET"}}`},
		{"front door key path", "front-door", "https://example.invalid/k/raw-SECRET"},
		{"url key param", "url", "https://example.invalid/?key=raw-SECRET"},
		{"published front door", "front-door-published.json", `{"origin":"https://example.invalid/r/raw-SECRET"}`},
		{"raw CW id", "kernel-session-classes.json", `{"s1":"bound to CW-0A1B"}`},
		{"raw CW id in a hunk", "approval_holds.json", `{"holds":{"ap-1":{"id":"ap-1","hunk":"@@ -1 +1 @@\n+CW-9F3E"}}}`},
		{"device pending code", "devices.json", `{"trusted":{},"pending":{"p1":{"pair_token":"raw-SECRET"}},"single_use":{}}`},
		{"guest raw gk key", "guest-connectors.json", `{"vroku":{"key_hash":"` + shaHex("gk_guest") + `","note":"gk_SECRET` + strings.Repeat("x", 26) + `"}}`},
		{"raw gk key in a command", "approvals.jsonl", `{"command":"curl -H 'Authorization: Bearer gk_SECRET` + strings.Repeat("y", 26) + `'"}` + "\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			writeFile(t, filepath.Join(e.src, c.file), c.body)
			e.startRefused(t, CodeRawKey, nil)
		})
	}
	e := newEnv(t)
	raw, err := os.ReadFile(filepath.Join(e.src, "connector-enroll.json"))
	if err != nil {
		t.Fatal(err)
	}
	e.importOK(t, nil)
	if e.srv.BlobStore() != nil && e.srv.BlobStore().Exists(shaHex(string(raw))) {
		t.Fatal("connector-enroll.json was stored byte-exact")
	}
	if engine.NewBlobStore(e.root).Exists(shaHex(string(raw))) {
		t.Fatal("connector-enroll.json was stored byte-exact")
	}
}

// Low: a symlink inside the source refuses the import as it is read.
func TestSymlinkInSourceRefused(t *testing.T) {
	e := newEnv(t)
	target := filepath.Join(t.TempDir(), "elsewhere.txt")
	writeFile(t, target, "outside")
	if err := os.Remove(filepath.Join(e.src, "shots", "x.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(e.src, "shots", "x.txt")); err != nil {
		t.Fatal(err)
	}
	e.startRefused(t, CodeSourcePermissions, nil)
}

// M3: the admin grant is the authentication. With the gate disabled the
// routes refuse; without a grant, or with a grant lacking ScopeAdmin, too.
func TestAdminGrantRequired(t *testing.T) {
	e := newEnv(t)
	for _, c := range []struct {
		name, token string
		want        int
	}{{"no grant", "", http.StatusUnauthorized}, {"non-admin grant", e.other, http.StatusForbidden}} {
		for _, rt := range []struct{ method, path string }{
			{"POST", "/v1/stage/import"}, {"GET", "/v1/stage/import"}, {"GET", "/v1/stage/import/0123456789ab"},
			{"POST", "/v1/stage/import/0123456789ab/publish-room-map"},
		} {
			b, _ := json.Marshal(map[string]any{"source_dir": e.src, "references_path": e.refs})
			req := httptest.NewRequest(rt.method, rt.path, bytes.NewReader(b))
			req.RemoteAddr = "127.0.0.1:4000"
			if c.token != "" {
				req.Header.Set(engine.GrantHeaderName, c.token)
			}
			rec := httptest.NewRecorder()
			e.handler.ServeHTTP(rec, req)
			if rec.Code != c.want {
				t.Errorf("%s: %s %s = %d %s, want %d", c.name, rt.method, rt.path, rec.Code, rec.Body.String(), c.want)
			}
		}
	}
	off := newEnvGate(t, true)
	code, out := off.start(t, nil)
	if code != http.StatusForbidden || out["error"] != CodeGrantGateDisabled {
		t.Fatalf("gate disabled: %d %v", code, out)
	}
	if _, err := os.Stat(JournalPath(off.src)); !os.IsNotExist(err) {
		t.Fatal("an import ran with the gate disabled")
	}
}

// The real snapshot's look-alike mentions (CW- with 7 and with 4 uppercase
// letters that are not hex, in a hunk and in a command) do not refuse the
// import.
func TestLookAlikeMentionsImport(t *testing.T) {
	e := newEnv(t)
	writeFile(t, filepath.Join(e.src, "approval_holds.json"),
		`{"holds":{"ap-000001":{"id":"ap-000001","state":"consumed","hunk":"@@ -3 +3 @@\n-old CW-ABCDEFG\n+new"}}}`)
	writeFile(t, filepath.Join(e.src, "approvals.jsonl"), `{"command":"grep -E \"CW-WXYZ\" bindings.json"}`+"\n")
	e.importOK(t, nil)
}

// ─── rollback (RB-01) ───────────────────────────────────────────────────

// restart replaces the Server and the service with fresh ones on the same
// root, as a kernel restart does: every store is rebuilt from the ledger and
// the in-memory run records are gone.
func (e *env) restart(t *testing.T) {
	t.Helper()
	cfg := &engine.Config{WorkspaceRoot: e.root, CogDir: filepath.Join(e.root, ".cog"), Port: 0,
		ConsolidationInterval: 99999, HeartbeatInterval: 99999, SalienceDaysWindow: 90, ToolCallValidationEnabled: true,
		AllowedHosts: []string{"example.com"}}
	nuc := &engine.Nucleus{Name: "Test", Role: "tester", Card: "# Test\n", WorkspaceRoot: e.root, LoadedAt: time.Now()}
	srv, svc := newServer(t, cfg, nuc)
	e.srv, e.svc, e.bindings, e.handler = srv, svc, srv.ConnectorBindings(), srv.Handler()
}

func (e *env) rollback(t *testing.T, attempt, sourceDir string) (int, map[string]any) {
	t.Helper()
	return e.do(t, "POST", "/v1/stage/import/"+attempt+"/rollback", map[string]any{"source_dir": sourceDir})
}

// T-k shape: attempt A imports and publishes; the rollback retires its map,
// bindings, guest link and imported holds; a fresh attempt B on a new copy
// then starts with stale_global_units 0, passes G2 and publishes.
func TestRollbackThenFreshAttempt(t *testing.T) {
	e := newEnv(t)
	a := e.importOK(t, nil)["attempt"].(string)
	if code, out := e.do(t, "POST", "/v1/stage/import/"+a+"/publish-room-map", nil); code != http.StatusOK {
		t.Fatalf("publish A: %d %v", code, out)
	}
	holds := filepath.Join(e.root, ImportedHoldsFile)
	writeFile(t, holds, `{"holds":{}}`)
	code, out := e.rollback(t, a, e.src)
	if code != http.StatusOK {
		t.Fatalf("rollback A: %d %v", code, out)
	}
	if out["bindings_live"] != 0.0 || out["links_live"] != 0.0 || out["room_map_current"] != "" || out["holds_renamed"] != true {
		t.Fatalf("after rollback: %v", out)
	}
	if out["bindings_retired"] != 1.0 || out["links_retired"] != 1.0 {
		t.Fatalf("retired counts: %v", out)
	}
	if _, err := os.Stat(holds); !os.IsNotExist(err) {
		t.Fatal("the imported holds file is still in place")
	}
	if _, err := os.Stat(holds + ".retired-" + a); err != nil {
		t.Fatalf("no retired holds file: %v", err)
	}
	if e.srv.StageRoomMap().Written() {
		t.Fatal("the Stage still has a room map")
	}
	// A second rollback is a no-op, not an error.
	if code, out := e.rollback(t, a, e.src); code != http.StatusOK || out["holds_renamed"] != false {
		t.Fatalf("second rollback: %d %v", code, out)
	}
	// A fresh attempt B on a new copy.
	writeState(t, filepath.Join(e.base, "copy2"))
	src2 := filepath.Join(e.base, "copy2", "state")
	b := e.importOK(t, map[string]any{"source_dir": src2})
	if b["attempt"] == a {
		t.Fatal("attempt B reused A's id")
	}
	if g2 := b["g2"].(map[string]any); g2["bindings_stale_units"] != 0.0 {
		t.Fatalf("B stale units %v", g2["bindings_stale_units"])
	}
	if code, out := e.do(t, "POST", "/v1/stage/import/"+b["attempt"].(string)+"/publish-room-map", nil); code != http.StatusOK {
		t.Fatalf("publish B: %d %v", code, out)
	}
	if e.srv.StageRoomMap().CurrentAttempt() != b["attempt"] {
		t.Fatal("B's map is not current")
	}
}

// The rollback resolves the attempt from its journal on disk, so it works
// after a restart that dropped the run records.
func TestRollbackAfterRestart(t *testing.T) {
	e := newEnv(t)
	a := e.importOK(t, nil)["attempt"].(string)
	e.restart(t)
	if code, _ := e.do(t, "GET", "/v1/stage/import/"+a, nil); code != http.StatusNotFound {
		t.Fatalf("run record survived the restart: %d", code)
	}
	if n := e.bindings.LiveByAttempt()[a]; n != 1 {
		t.Fatalf("rebuilt binding table holds %d rows of A, want 1", n)
	}
	code, out := e.rollback(t, a, e.src)
	if code != http.StatusOK || out["bindings_live"] != 0.0 || out["links_live"] != 0.0 || out["room_map_current"] != "" {
		t.Fatalf("rollback after restart: %d %v", code, out)
	}
	if e.srv.ShareLinks().HasLiveSurface("stage/guest/vroku") {
		t.Fatal("the guest link survived the rollback")
	}
	for s := range mirroredLinks() {
		if !e.srv.ShareLinks().HasLiveSurface(s) {
			t.Errorf("the rollback revoked the mirrored key on %s", s)
		}
	}
}

// The rollback refuses once group:stage-writes is kernel, and for an attempt
// the journal beside the source does not name; nothing is retired.
func TestRollbackRefusals(t *testing.T) {
	e := newEnv(t)
	a := e.importOK(t, nil)["attempt"].(string)
	e.svc.StageWritesKernel = func() bool { return true }
	if code, out := e.rollback(t, a, e.src); code != http.StatusConflict || out["error"] != CodeStageWritesKernel {
		t.Fatalf("stage-writes kernel: %d %v", code, out)
	}
	e.svc.StageWritesKernel = func() bool { return false }
	if code, out := e.rollback(t, "0123456789ab", e.src); code != http.StatusConflict || out["error"] != CodeAttemptMismatch {
		t.Fatalf("other attempt: %d %v", code, out)
	}
	writeState(t, filepath.Join(e.base, "copy3"))
	if code, out := e.rollback(t, a, filepath.Join(e.base, "copy3", "state")); code != http.StatusNotFound {
		t.Fatalf("no journal: %d %v", code, out)
	}
	if code, _ := e.rollback(t, "NOT-HEX", e.src); code != http.StatusBadRequest {
		t.Fatalf("bad attempt id: %d", code)
	}
	if n := e.bindings.LiveByAttempt()[a]; n != 1 || !e.srv.ShareLinks().HasLiveSurface("stage/guest/vroku") {
		t.Fatal("a refused rollback retired something")
	}
}

// The rollback report lists a kernel line written after the import exactly
// once, before and after a restart, and nothing the source copy already
// shows.
func TestRollbackReportListsKernelLineOnce(t *testing.T) {
	e := newEnv(t)
	st := e.importOK(t, nil)
	a := st["attempt"].(string)
	kid := st["report"].(map[string]any)["room_map"].(map[string]any)["r1"].(string)
	if _, err := e.srv.RoomBoard().AppendLine(kid, map[string]any{"id": "k-tl-" + a, "text": "a kernel-only write"},
		engine.RoomCaller{Admin: true}); err != nil {
		t.Fatal(err)
	}
	report := func() map[string]any {
		code, out := e.do(t, "GET", "/v1/stage/import/"+a+"/rollback-report?source_dir="+url.QueryEscape(e.src), nil)
		if code != http.StatusOK {
			t.Fatalf("report: %d %v", code, out)
		}
		return out
	}
	for i := 0; i < 2; i++ {
		out := report()
		entries := out["entries"].([]any)
		if out["count"] != 1.0 || len(entries) != 1 || entries[0].(map[string]any)["line_id"] != "k-tl-"+a ||
			entries[0].(map[string]any)["kind"] != "python-cannot-show" {
			t.Fatalf("report %d: %v", i, out)
		}
		e.restart(t)
	}
}
