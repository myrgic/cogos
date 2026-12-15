// mcp_stage_files_import_test.go — list_files end to end over the server's
// one room metadata store: a Server built by NewServer, the Stage import run
// in process on it through the production entry point
// (stageimport.NewProductionKernel), and list_files through the Stage
// backend the Server wired before the import, with no restart. An external
// test package, because stageimport imports engine.
package engine_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/engine"
	"github.com/myrgic/cogos/internal/engine/stageimport"
)

// A test-only HMAC key, not a secret.
const filesE2EHMACKey = "files-e2e-binding-hmac-key-0001"

func filesE2EWrite(t *testing.T, p string, v any) {
	t.Helper()
	var data []byte
	switch x := v.(type) {
	case string:
		data = []byte(x)
	default:
		var err error
		if data, err = json.Marshal(v); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func filesE2ESha(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }

func filesE2EHmac(id string) string {
	m := hmac.New(sha256.New, []byte(filesE2EHMACKey))
	m.Write([]byte(id))
	return hex.EncodeToString(m.Sum(nil))
}

// The production import writes through the Server's own store, and the
// backend the Server wired at boot reads that store: the imported room's
// upload, its rendition and its artifact are listed at once. This fails if
// NewServer drops the store (list_files then answers that the files cannot
// be read) and if the importer opens a store of its own (the backend's
// index then stays empty until a restart).
func TestStageListFiles_ProductionImportSeenWithoutRestart(t *testing.T) {
	srv := engine.NewServerForStageFilesTest(t, filesE2EHMACKey)
	// Wired before the import, as startStageUI wires it at boot.
	engine.WireStageNativeBackendForTest(srv)
	const binding = "CW-0A1B"
	if got := engine.StageListFilesForTest(t, srv, binding); !strings.Contains(got, "unknown binding") {
		t.Fatalf("before the import: list_files = %s, want the unknown-binding refusal", got)
	}

	base := t.TempDir()
	state := filepath.Join(base, "state")
	refs := filepath.Join(base, "references.jsonl")
	now := float64(time.Now().Unix())
	filesE2EWrite(t, filepath.Join(state, "rooms.json"), map[string]any{"rooms": []any{map[string]any{
		"id": "r1", "key": "VAULTREF[stage/room-key/r1]", "title": "Room one", "owner": "chaz", "members": []any{"chaz"},
		"member_keys": map[string]any{},
		"history":     []any{map[string]any{"id": "m-00000001", "kind": "me", "text": "hello", "ts": now - 120, "rev": 1}},
		"board":       []any{},
		"files": map[string]any{"f1": map[string]any{"id": "f1", "name": "pic.png", "mime": "image/png", "size": 5, "ts": 1794180000, "by": "claude-web",
			"path":      "/Users/someone/stage/uploads/r1/f1-pic.png",
			"view_path": "/Users/someone/stage/uploads/r1/f1-pic.png.view.jpg"}},
		"artifacts":   map[string]any{"a1": map[string]any{"id": "a1", "title": "demo", "size": 4, "source": "put"}},
		"archived":    false,
		"agents_dead": []any{},
		"yolo_until":  0.0,
	}}})
	filesE2EWrite(t, filepath.Join(state, "uploads/r1/f1-pic.png"), "PNG!!")
	filesE2EWrite(t, filepath.Join(state, "uploads/r1/f1-pic.png.view.jpg"), "JPEG")
	filesE2EWrite(t, filepath.Join(state, "artifacts/r1/a1/index.html"), "<p/>")
	filesE2EWrite(t, filepath.Join(state, "connector-bindings.json"), map[string]any{
		"VAULTREF[stage/cw-binding/r1/001]": map[string]any{"room_id": "r1", "ts": now - 60, "client": "https://claude.ai"},
	})
	// The rest of the closed list, empty (stageimport's own fixture shape).
	for _, s := range []string{"canvases", "decks", "layouts", "surface", "briefs", "job-results", "said", "shots", "oracles-versions"} {
		filesE2EWrite(t, filepath.Join(state, s, "x.txt"), s)
	}
	for name, v := range map[string]any{
		"guest-connectors.json": map[string]any{}, "people.json": map[string]any{"people": []any{}},
		"devices.json":          map[string]any{"trusted": map[string]any{}, "pending": map[string]any{}, "single_use": map[string]any{}},
		"connector-enroll.json": map[string]any{}, "approval_holds.json": map[string]any{"holds": map[string]any{}},
		"mcp_events.json": map[string]any{"subscriptions": map[string]any{}}, "secret-reveals.json": map[string]any{},
		"kernel-session-classes.json": map[string]any{}, "front-door-published.json": map[string]any{"origin": "https://example.invalid"},
		"oracles-pins.json": map[string]any{}, "approvals.jsonl": "", "front-door": "https://example.invalid/stage", "url": "https://example.invalid",
	} {
		filesE2EWrite(t, filepath.Join(state, name), v)
	}
	excluded := filepath.Join(base, "excluded.json")
	filesE2EWrite(t, excluded, []any{map[string]any{"bucket": "state", "path": "keys-sync.json"}})
	filesE2EWrite(t, refs, `{"name":"stage/room-key/r1","hash":"sha256:`+filesE2ESha("room-key-value-r1")+`"}`+"\n"+
		`{"name":"stage/cw-binding/r1/001","hash":"hmac-sha256:`+filesE2EHmac(binding)+`"}`+"\n")
	// The room key is mirrored into the share-link store, as in production.
	if _, err := srv.ShareLinks().Import(engine.ShareLinkImport{Kind: engine.ShareLinkKindShare, Surface: "stage/room/r1/owner",
		Actor: "chaz", Role: "owner", Room: "r1", Scope: []string{"stage:room:r1"}, IntegrityHash: filesE2ESha("room-key-value-r1"),
		Confessed: "pre-B0"}, ""); err != nil {
		t.Fatal(err)
	}

	src, err := stageimport.LoadSource(state, stageimport.LoadOptions{ExcludedPath: excluded, ReferencesPath: refs})
	if err != nil {
		t.Fatal(err)
	}
	k, err := stageimport.NewProductionKernel(srv, srv.ConnectorBindings())
	if err != nil {
		t.Fatal(err)
	}
	im, err := stageimport.NewImporter(k, src, filepath.Join(base, "journal.jsonl"), "", stageimport.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer im.J.Close()
	if rep, err := im.Run(); err != nil {
		t.Fatalf("import: %v (refused %v)", err, rep.Refused)
	}
	g, err := im.Verify()
	if err != nil || !g.OK() {
		t.Fatalf("G2: %v %+v", err, g)
	}
	if err := stageimport.PublishRoomMap(k, im, g); err != nil {
		t.Fatal(err)
	}

	got := engine.StageListFilesForTest(t, srv, binding)
	var out struct {
		Error string `json:"error"`
		Total int    `json:"total"`
		Files []struct {
			Name, Kind, Digest string
		} `json:"files"`
	}
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("list_files = %s: %v", got, err)
	}
	if out.Error != "" {
		t.Fatalf("after the import: list_files refused: %s", got)
	}
	digests := map[string]string{}
	for _, f := range out.Files {
		digests[f.Name] = f.Digest
	}
	if out.Total != len(out.Files) || digests["pic.png"] != "sha256:"+filesE2ESha("PNG!!") {
		t.Fatalf("after the import: list_files = %s, want the room's upload with its digest", got)
	}
	var art bool
	for name, d := range digests {
		if strings.HasSuffix(name, "index.html") && d == "sha256:"+filesE2ESha("<p/>") {
			art = true
		}
	}
	if !art {
		t.Errorf("after the import: list_files = %s, want the artifact's file", got)
	}
}
