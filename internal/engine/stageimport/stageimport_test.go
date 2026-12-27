package stageimport

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/approval"
	"github.com/myrgic/cogos/internal/engine"
)

// ─── fixture: a small STATE that exercises every phase ──────────────────

var testHMACKey = []byte("rehearsal-binding-hmac-key-0001")

func hmacHex(id string) string {
	m := hmac.New(sha256.New, testHMACKey)
	m.Write([]byte(id))
	return hex.EncodeToString(m.Sum(nil))
}

func shaHex(s string) string { s2 := sha256.Sum256([]byte(s)); return hex.EncodeToString(s2[:]) }

type fixture struct {
	dir, refs, excluded string
	snap                time.Time
	guestKey            string
	roomKey             string
}

func writeJSON(t *testing.T, p string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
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

// newFixture builds STATE with two rooms (r1 open, r2 archived), a line over
// the 64 KiB default quota, a non-increasing rev, a Mac upload path, an
// artifact, a queued task, two bindings (one valid, one expired at the
// snapshot), a guest key, an enroll token, a held hold, and every other
// closed-list IMPORT entry.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	base := t.TempDir()
	f := &fixture{dir: filepath.Join(base, "state"), refs: filepath.Join(base, "references.jsonl"),
		excluded: filepath.Join(base, "excluded.json"), snap: time.Date(2026, 12, 13, 1, 25, 52, 0, time.UTC),
		guestKey: "gk_guest-key-value-for-tests", roomKey: "room-key-value-r1"}
	d := f.dir
	snap := float64(f.snap.Unix())
	big := strings.Repeat("y", 90<<10)
	rooms := []map[string]any{
		{"id": "r1", "key": "VAULTREF[stage/room-key/r1]", "title": "Room one", "owner": "chaz", "members": []any{"chaz", "vroku"},
			"member_keys": map[string]any{"vroku": "VAULTREF[stage/member-key/r1/vroku]"},
			"history": []any{
				map[string]any{"id": "m-00000001", "kind": "me", "text": "hello", "ts": 1797000000, "rev": 1, "by": nil},
				map[string]any{"id": "m-00000002", "kind": "cog", "text": "world \u00e9 \U0001F600", "ts": 1797000001.5, "rev": 3, "turn": 12.0},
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
				"path":      "/Users/someone/.hermes/profiles/cog/lanes/runs/stage/uploads/r1/f1-pic.png",
				"view_path": "/Users/someone/.hermes/profiles/cog/lanes/runs/stage/uploads/r1/f1-pic.png.view.jpg"}},
			"artifacts":   map[string]any{"a1": map[string]any{"id": "a1", "title": "demo", "size": 4, "source": "put"}},
			"archived":    false,
			"work_queue":  []any{map[string]any{"id": "b-queued1", "text": "queued task", "state": "queued"}},
			"agents_dead": []any{},
			"yolo_until":  0.0,
		},
		{"id": "r2", "key": "VAULTREF[stage/room-key/r2]", "title": "Old", "owner": "chaz", "members": []any{"chaz"},
			"member_keys": map[string]any{},
			"history":     []any{map[string]any{"id": "m-00000001", "kind": "me", "text": "same id, other room", "ts": 1796000000, "rev": 1}},
			"board":       []any{}, "files": map[string]any{}, "artifacts": map[string]any{}, "archived": true,
			"work_queue": []any{}, "archive_tombstone": map[string]any{"at": 1796000100}},
	}
	writeJSON(t, filepath.Join(d, "rooms.json"), map[string]any{"rooms": rooms})
	writeFile(t, filepath.Join(d, "uploads/r1/f1-pic.png"), "PNG!!")
	writeFile(t, filepath.Join(d, "uploads/r1/f1-pic.png.view.jpg"), "JPEG")
	writeFile(t, filepath.Join(d, "artifacts/r1/a1/index.html"), "<p/>")
	for _, s := range []string{"canvases", "decks", "layouts", "surface", "briefs", "job-results", "said", "shots", "oracles-versions"} {
		writeFile(t, filepath.Join(d, s, "x.txt"), s)
	}
	writeJSON(t, filepath.Join(d, "connector-bindings.json"), map[string]any{
		"VAULTREF[stage/cw-binding/r1/001]": map[string]any{"room_id": "r1", "ts": snap - 3600, "client": "https://claude.ai", "board_hash": "abcd"},
		"VAULTREF[stage/cw-binding/r1/002]": map[string]any{"room_id": "r1", "ts": snap - 25*3600, "session": nil},
	})
	writeJSON(t, filepath.Join(d, "guest-connectors.json"), map[string]any{"vroku": map[string]any{"key_hash": shaHex(f.guestKey),
		"rooms": []any{"r1"}, "rate_max": 6, "agent": map[string]any{"id": "rook", "name": "Rook"}}})
	writeJSON(t, filepath.Join(d, "people.json"), map[string]any{"people": []any{
		map[string]any{"id": "vroku", "name": "Vroku", "role": "collaborator", "home_key": "VAULTREF[stage/home-key/vroku]", "discord_id": "1"}}})
	writeJSON(t, filepath.Join(d, "devices.json"), map[string]any{"trusted": map[string]any{shaHex("device-cookie"): map[string]any{"id": "dev-000001"}},
		"pending": map[string]any{}, "single_use": map[string]any{}})
	writeJSON(t, filepath.Join(d, "connector-enroll.json"), map[string]any{shaHex("enroll-pending"): map[string]any{"state": "pending", "ts": 1794180895},
		shaHex("enroll-consumed"): map[string]any{"state": "consumed", "ts": 1794256207, "principal": "claude-web"}})
	writeJSON(t, filepath.Join(d, "approval_holds.json"), map[string]any{"holds": map[string]any{
		"ap-000001": map[string]any{"id": "ap-000001", "state": "held"}, "ap-000002": map[string]any{"id": "ap-000002", "state": "consumed"}}})
	writeFile(t, filepath.Join(d, "approvals.jsonl"), "{\"x\":1}\n")
	writeJSON(t, filepath.Join(d, "mcp_events.json"), map[string]any{"subscriptions": map[string]any{}})
	writeJSON(t, filepath.Join(d, "secret-reveals.json"), map[string]any{})
	writeJSON(t, filepath.Join(d, "kernel-session-classes.json"), map[string]any{})
	writeJSON(t, filepath.Join(d, "front-door-published.json"), map[string]any{"origin": "https://example.invalid"})
	writeJSON(t, filepath.Join(d, "oracles-pins.json"), map[string]any{})
	writeFile(t, filepath.Join(d, "front-door"), "https://example.invalid/stage")
	writeFile(t, filepath.Join(d, "url"), "https://example.invalid")
	writeFile(t, filepath.Join(d, "server.log"), "log")
	writeFile(t, filepath.Join(d, "key"), "VAULTREF[stage/key]")
	// keys-sync.json is excluded from the copy (D7).
	writeJSON(t, f.excluded, []any{map[string]any{"bucket": "state", "path": "keys-sync.json"}})
	var refs []string
	add := func(name, hash string) { refs = append(refs, `{"name":"`+name+`","hash":"`+hash+`"}`) }
	add("stage/room-key/r1", "sha256:"+shaHex(f.roomKey))
	add("stage/room-key/r2", "sha256:"+shaHex("room-key-value-r2"))
	add("stage/member-key/r1/vroku", "sha256:"+shaHex("member-key-r1-vroku"))
	add("stage/home-key/chaz", "sha256:"+shaHex("home-chaz"))
	add("stage/home-key/vroku", "sha256:"+shaHex("home-vroku"))
	add("stage/cw-binding/r1/001", "hmac-sha256:"+hmacHex("CW-0A1B"))
	add("stage/cw-binding/r1/002", "hmac-sha256:"+hmacHex("CW-0A1C"))
	writeFile(t, f.refs, strings.Join(refs, "\n")+"\n")
	return f
}

func (f *fixture) load(t *testing.T) *Source {
	t.Helper()
	src, err := LoadSource(f.dir, LoadOptions{ExcludedPath: f.excluded, ReferencesPath: f.refs, SnapshotAt: f.snap})
	if err != nil {
		t.Fatalf("LoadSource: %v", err)
	}
	return src
}

func newKernel(t *testing.T) *Kernel {
	t.Helper()
	k, err := NewRehearsalKernel(filepath.Join(t.TempDir(), "kernel"), testHMACKey)
	if err != nil {
		t.Fatalf("NewRehearsalKernel: %v", err)
	}
	return k
}

func runImport(t *testing.T, k *Kernel, src *Source, journal, attempt string, opt Options) (*Importer, *Report) {
	t.Helper()
	im, err := NewImporter(k, src, journal, attempt, opt)
	if err != nil {
		t.Fatalf("NewImporter: %v", err)
	}
	rep, err := im.Run()
	if err != nil {
		t.Fatalf("Run: %v (refused %v)", err, rep.Refused)
	}
	return im, rep
}

// ─── unit tests ─────────────────────────────────────────────────────────

func TestBoardEncodingMatchesBoardSyncPy(t *testing.T) {
	raw, err := os.ReadFile("testdata/board_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var gold []struct {
		Item json.RawMessage   `json:"item"`
		Enc  map[string]string `json:"enc"`
	}
	if err := json.Unmarshal(raw, &gold); err != nil {
		t.Fatal(err)
	}
	for i, g := range gold {
		var item map[string]any
		if err := decodeNumber(g.Item, &item); err != nil {
			t.Fatal(err)
		}
		got, err := EncodeBoardItem(item)
		if err != nil {
			t.Fatalf("item %d: %v", i, err)
		}
		if len(got) != len(g.Enc) {
			t.Errorf("item %d: %d fields, board_sync.py %d: %v vs %v", i, len(got), len(g.Enc), got, g.Enc)
		}
		for k, want := range g.Enc {
			if got[k] != want {
				t.Errorf("item %d field %s = %q, board_sync.py %q", i, k, got[k], want)
			}
		}
	}
}

func TestCheckSurrogates(t *testing.T) {
	for _, c := range []struct {
		in string
		ok bool
	}{
		{`{"t":"plain"}`, true},
		{`{"t":"\ud83d\ude00"}`, true},        // a valid pair
		{`{"t":"\\ud800"}`, true},             // an escaped backslash: text, as in the snapshot
		{`{"t":"a\\\\\ud800"}`, false},        // \\ then a real lone escape
		{`{"t":"\ud800"}`, false},             // lone high
		{`{"t":"\udc00"}`, false},             // lone low
		{`{"t":"\ud800\u0041"}`, false},       // high then not a low
		{`{"t":"\uD83D\uDE00 \u00e9"}`, true}, // uppercase hex pair
		{`{"t":"\ud83d"}` + "\n", false},      // at the very end
	} {
		err := CheckSurrogates([]byte(c.in))
		if (err == nil) != c.ok {
			t.Errorf("CheckSurrogates(%s) = %v, want ok=%v", c.in, err, c.ok)
		}
		if err != nil && !errors.Is(err, ErrSurrogate) {
			t.Errorf("error %v is not ErrSurrogate", err)
		}
	}
}

func TestClosedList(t *testing.T) {
	f := newFixture(t)
	src := f.load(t)
	cl := CheckClosedList(src.Entries, src.Excluded)
	if !cl.OK() {
		t.Fatalf("fixture misses: %+v", cl)
	}
	if len(cl.Excluded) != 1 || cl.Excluded[0] != "keys-sync.json" {
		t.Errorf("excluded = %v, want [keys-sync.json] (D7)", cl.Excluded)
	}
	// An entry nobody named refuses the import.
	writeFile(t, filepath.Join(f.dir, "new-store.json"), "{}")
	src = f.load(t)
	if _, err := NewImporter(newKernel(t), src, filepath.Join(t.TempDir(), "j"), "", Options{}); !errors.Is(err, ErrClosedList) {
		t.Fatalf("unnamed entry: err = %v, want ErrClosedList", err)
	}
	os.Remove(filepath.Join(f.dir, "new-store.json"))
	// An IMPORT entry that is absent (and not excluded) refuses it too.
	os.Remove(filepath.Join(f.dir, "mcp_events.json"))
	src = f.load(t)
	if cl := CheckClosedList(src.Entries, src.Excluded); cl.OK() || cl.AbsentNeeded[0] != "mcp_events.json" {
		t.Fatalf("absent IMPORT entry: %+v", cl)
	}
	// D7 narrowed (review finding): excluded.json cannot excuse an entry the
	// import reads. Naming mcp_events.json there still leaves it a miss.
	ex := map[string]bool{"mcp_events.json": true}
	for k := range src.Excluded {
		ex[k] = true
	}
	if cl := CheckClosedList(src.Entries, ex); cl.OK() || len(cl.AbsentNeeded) != 1 || cl.AbsentNeeded[0] != "mcp_events.json" {
		t.Fatalf("excluded IMPORT entry: %+v, want still absent-needed", cl)
	}
	// A room field off the 43-field table refuses the load.
	if err := CheckRoomFields("r1", []string{"id", "history", "brand_new"}); !errors.Is(err, ErrClosedList) {
		t.Errorf("unknown field: %v", err)
	}
	if n := len(RoomFields); n != 43 {
		t.Errorf("RoomFields has %d entries, the amendment lists 43", n)
	}
}

// The refusal must hold on any machine: it assumes no particular home
// directory exists, it judges absent and dangling targets without following
// them, and it never creates a directory outside its own temp root (the
// pre-fix code ran MkdirAll before resolving symlinks, so a link to an
// existing outside directory plus a missing child built that child outside
// the temp directory, and a dangling link failed with a mkdir error instead
// of ErrNotRehearsal).
func TestRehearsalRootRefusesOutsideTemp(t *testing.T) {
	nonce := fmt.Sprintf("stageimport-absent-%d-%d", os.Getpid(), time.Now().UnixNano())
	outside := filepath.Join(string(os.PathSeparator), nonce) // absent, outside the temp dir
	t.Cleanup(func() {
		if _, err := os.Lstat(outside); err == nil {
			t.Errorf("the test created %s outside the temp directory", outside)
		}
	})
	for _, p := range []string{"/home/cog/workspaces/cog", os.TempDir(), "/", outside, filepath.Join(outside, "kernel")} {
		if _, err := NewRehearsalKernel(p, testHMACKey); !errors.Is(err, ErrNotRehearsal) {
			t.Errorf("NewRehearsalKernel(%s) = %v, want ErrNotRehearsal", p, err)
		}
	}
	dir := t.TempDir()
	// A symlink inside the temp directory to a directory that exists outside
	// it (the filesystem root always does), used as the root itself and as
	// the parent of a root that does not exist yet.
	link := filepath.Join(dir, "escape")
	if err := os.Symlink(string(os.PathSeparator), link); err != nil {
		t.Fatal(err)
	}
	// A dangling symlink whose target is absent and outside the temp dir.
	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(outside, dangling); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{link, filepath.Join(link, nonce), filepath.Join(link, nonce, "kernel"), dangling, filepath.Join(dangling, "kernel")} {
		if _, err := NewRehearsalKernel(p, testHMACKey); !errors.Is(err, ErrNotRehearsal) {
			t.Errorf("symlink escape %s = %v, want ErrNotRehearsal", p, err)
		}
	}
	// And a root inside the temp dir whose parents do not exist yet is fine.
	if _, err := NewRehearsalKernel(filepath.Join(dir, "a", "b", "kernel"), testHMACKey); err != nil {
		t.Errorf("nested fresh root: %v", err)
	}
}

func TestJournalStaleAndResume(t *testing.T) {
	p := filepath.Join(t.TempDir(), "journal.jsonl")
	j, err := OpenJournal(p, "manifest-a", "")
	if err != nil {
		t.Fatal(err)
	}
	att := j.Header.Attempt
	if err := j.Record(JournalUnit{Phase: "rooms", Key: "r1", Hash: "h1", Outcome: "imported"}); err != nil {
		t.Fatal(err)
	}
	j.Close()
	j, err = OpenJournal(p, "manifest-a", att)
	if err != nil {
		t.Fatal(err)
	}
	if !j.Done("rooms", "r1", "h1") || j.Done("rooms", "r1", "h2") {
		t.Error("resume must skip a unit only when its content hash still matches")
	}
	j.Close()
	if _, err := OpenJournal(p, "manifest-b", att); !errors.Is(err, ErrJournalStale) {
		t.Errorf("another manifest = %v, want ErrJournalStale", err)
	}
}

// ─── the import, end to end, on the fixture ─────────────────────────────

func TestImportFixtureEndToEnd(t *testing.T) {
	f := newFixture(t)
	src := f.load(t)
	k := newKernel(t)
	shift := time.Since(f.snap) // D8: valid at the stop == valid now
	journal := filepath.Join(t.TempDir(), "import-journal.jsonl")
	im, rep := runImport(t, k, src, journal, "", Options{TimeShift: shift, BatchLines: 2})
	// The typed imported holds are left for the kernel's approval broker: the
	// fixture's held hold died at the cutover, the consumed one is kept.
	holds, err := approval.ReadImportedHolds(k.Root)
	if err != nil || len(holds) != 2 {
		t.Fatalf("imported holds = %+v, %v", holds, err)
	}
	if holds[0].ID != "ap-000001" || !holds[0].DiedAtCutover || holds[0].State != approval.StateExpired || holds[0].Line != approval.CutoverLine("ap-000001") ||
		holds[1].ID != "ap-000002" || holds[1].DiedAtCutover || holds[1].State != approval.StateConsumed {
		t.Fatalf("imported holds = %+v", holds)
	}
	g, err := im.Verify()
	if err != nil {
		t.Fatal(err)
	}
	if !g.OK() {
		b, _ := json.MarshalIndent(g, "", " ")
		t.Fatalf("G2 failed: %s\nrefused: %v", b, rep.Refused)
	}
	// D1: the 90 KiB line landed, in a room with a raised quota.
	spec, _ := k.Rooms.Spec(rep.RoomMap["r1"])
	if spec.Quota.EntryBodyBytes <= 64<<10 {
		t.Errorf("r1 quota = %d, want raised", spec.Quota.EntryBodyBytes)
	}
	// D2: max rev, not last rev.
	for _, c := range g.Rooms {
		if c.Room == "r1" && (c.MaxRev != 5 || c.KernelMaxRev != 5) {
			t.Errorf("r1 max rev = %d/%d, want 5", c.MaxRev, c.KernelMaxRev)
		}
	}
	// Archived stays archived; the open room is not archived.
	if a, _ := k.Meta.IsArchived(rep.RoomMap["r2"]); !a {
		t.Error("r2 imported un-archived")
	}
	if a, _ := k.Meta.IsArchived(rep.RoomMap["r1"]); a {
		t.Error("r1 imported archived")
	}
	// The queued task is inert bytes in the legacy bag, not a board item.
	var r1 *Room
	for i := range src.Rooms {
		if src.Rooms[i].ID == "r1" {
			r1 = src.Rooms[i]
		}
	}
	ok, _ := k.Meta.LegacyEqual(rep.RoomMap["r1"], "work_queue", r1.Raw["work_queue"])
	if !ok || !strings.Contains(string(r1.Raw["work_queue"]), "b-queued1") || g.WorkQueueOnBrd != 0 || g.WorkQueueItems != 1 {
		t.Errorf("work_queue: equal=%v on-board=%d items=%d", ok, g.WorkQueueOnBrd, g.WorkQueueItems)
	}
	if ok, _ := k.Meta.LegacyEqual(rep.RoomMap["r1"], "work_queue", append(append([]byte(nil), r1.Raw["work_queue"]...), ' ')); ok {
		t.Error("LegacyEqual matched bytes that differ by one trailing byte")
	}
	// Aliases are attempt-scoped.
	for _, s := range k.Rooms.List(k.Caller) {
		if !strings.HasPrefix(s.Alias, rep.Attempt+"/") {
			t.Errorf("room %s alias %q is not attempt-scoped", s.ID, s.Alias)
		}
	}

	// T-a (data half): the valid binding resolves on the kernel without
	// attach_room, and the lines after cursor r<N> are exactly Python's.
	if _, err := k.Bindings.Resolve("CW-0A1B", engine.ConnectorBindingCaller{}); err != nil {
		t.Errorf("T-a: valid binding: %v", err)
	}
	after := func(n int64, lines []map[string]any) []string {
		var out []string
		for _, h := range lines {
			if LineRev(h) > n {
				out = append(out, LineID(h))
			}
		}
		return out
	}
	var kl []map[string]any
	for _, l := range k.Rooms.LineBodies(rep.RoomMap["r1"]) {
		b, _ := json.Marshal(l.Body)
		var m map[string]any
		_ = decodeNumber(b, &m)
		kl = append(kl, m)
	}
	if got, want := after(2, kl), after(2, src.Rooms[0].History); strings.Join(got, ",") != strings.Join(want, ",") || len(want) != 2 {
		t.Errorf("T-a: lines after r2 = %v, Python %v", got, want)
	}
	// T-b: the binding expired at the stop is refused, and unknown on resolve.
	if rep.Counts["bindings"]["refused:expired"] != 1 || rep.Counts["bindings"]["imported"] != 1 {
		t.Errorf("T-b: binding counts %v", rep.Counts["bindings"])
	}
	if _, err := k.Bindings.Resolve("CW-0A1C", engine.ConnectorBindingCaller{}); !errors.Is(err, engine.ErrConnectorBindingUnknown) {
		t.Errorf("T-b: expired binding resolve = %v", err)
	}
	// T-d (data half): the guest key resolves as a connector link, same bearer.
	if l, ok := k.Links.ResolveConnector(f.guestKey); !ok || l.Surface != "stage/guest/vroku" {
		t.Errorf("T-d: guest key: %v %v", l, ok)
	}
	// T-e: a wrong guest key is refused; so is a key revoked in this kernel.
	if _, ok := k.Links.ResolveConnector("gk_wrong"); ok {
		t.Error("T-e: wrong guest key resolved")
	}
	// T-f: every expected link resolves (here: imported by hash into an empty
	// rehearsal store); the room key is not a connector key.
	if g.LinksResolved != g.LinksExpected || g.LinksExpected != 5 {
		t.Errorf("T-f: links %d/%d", g.LinksResolved, g.LinksExpected)
	}
	if _, ok := k.Links.ResolveConnector(f.roomKey); ok {
		t.Error("T-f: a room key opened the connector door")
	}
	// T-i (data half): the held hold is recorded as dead at the cutover.
	// T-j: neither enroll token resolves anywhere; the only connector link is the guest's.
	for _, tok := range []string{"enroll-pending", "enroll-consumed"} {
		if _, ok := k.Links.Resolve(tok); ok {
			t.Errorf("T-j: enroll token %s resolves", tok)
		}
	}
	nConn := 0
	for _, l := range k.Links.Snapshot() {
		if l.Kind == engine.ShareLinkKindConnector {
			nConn++
		}
	}
	if nConn != 1 {
		t.Errorf("T-j: %d connector links, want 1", nConn)
	}

	// Twice: the same manifest again (a resume of the same attempt, Python
	// still unreachable: this package dials nothing) writes zero ledger
	// events, and every room's max rev (the cursor) is unchanged.
	before, nBefore, _ := k.LedgerCounts()
	im2, rep2 := runImport(t, k, f.load(t), journal, rep.Attempt, Options{TimeShift: shift})
	after2, nAfter, _ := k.LedgerCounts()
	if nAfter != nBefore {
		t.Errorf("second pass wrote %d ledger events: %v -> %v", nAfter-nBefore, before, after2)
	}
	g2, _ := im2.Verify()
	for i := range g.Rooms {
		if g.Rooms[i].KernelMaxRev != g2.Rooms[i].KernelMaxRev || g.Rooms[i].KernelLines != g2.Rooms[i].KernelLines {
			t.Errorf("second pass moved room %s", g.Rooms[i].Room)
		}
	}
	if rep2.Counts["rooms"]["skipped"] != 2 {
		t.Errorf("second pass rooms %v", rep2.Counts["rooms"])
	}

	// A restart rebuilds every store from the ledger to the same state.
	k2, err := NewRehearsalKernel(k.Root, testHMACKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, rid := range []string{"r1", "r2"} {
		a, _ := k.Rooms.FoldHash(rep.RoomMap[rid])
		b, _ := k2.Rooms.FoldHash(rep.RoomMap[rid])
		if a != b || a == "" {
			t.Errorf("room %s fold hash after restart %s != %s", rid, b, a)
		}
	}
	if arch, _ := k2.Meta.IsArchived(rep.RoomMap["r2"]); !arch {
		t.Error("archive flag lost on restart")
	}
}

// T-g: against a store that already holds every mirrored key (production's
// state), the import writes one share-link event (the guest's issue) and no
// revoke and no supersede.
func TestImportNeverMintsRevokesOrRotates(t *testing.T) {
	f := newFixture(t)
	k := newKernel(t)
	src := f.load(t)
	pre, err := NewImporter(k, src, filepath.Join(t.TempDir(), "seed.jsonl"), "", Options{})
	if err != nil {
		t.Fatal(err)
	}
	exp, err := pre.ExpectedLinks()
	if err != nil {
		t.Fatal(err)
	}
	pre.J.Close()
	for _, s := range sortedKeys(exp) {
		if _, err := k.Links.Import(exp[s], ""); err != nil {
			t.Fatal(err)
		}
	}
	before, _, _ := k.LedgerCounts()
	_, rep := runImport(t, k, src, filepath.Join(t.TempDir(), "j.jsonl"), "", Options{TimeShift: time.Since(f.snap)})
	after, _, _ := k.LedgerCounts()
	sl := "identity-share-links"
	if d := after[sl]["identity.share.issued"] - before[sl]["identity.share.issued"]; d != 1 {
		t.Errorf("T-g: %d share links issued, want 1 (the guest)", d)
	}
	if after[sl]["identity.share.revoked"] != 0 {
		t.Errorf("T-g: %d revokes", after[sl]["identity.share.revoked"])
	}
	if rep.Counts["links"]["verified"] != len(exp) || rep.Counts["links"]["imported-by-hash"] != 1 {
		t.Errorf("T-g: link outcomes %v", rep.Counts["links"])
	}
	raw, _ := os.ReadFile(filepath.Join(k.Root, ".cog", "ledger", sl, "events.jsonl"))
	if strings.Contains(string(raw), "superseded_link_id") {
		t.Error("T-g: the import superseded a link")
	}
}

// T-k and T-l on the fixture: rollback, Python edits, stale journal refused,
// the global-store gate, a fresh attempt serving Python's new state, and one
// kernel-only write surviving rollback and a later attempt exactly once.
func TestRollbackRetryAndExactlyOnce(t *testing.T) {
	f := newFixture(t)
	k := newKernel(t)
	shift := time.Since(f.snap)
	jdir := t.TempDir()
	jA := filepath.Join(jdir, "attempt-a.jsonl")
	_, repA := runImport(t, k, f.load(t), jA, "", Options{TimeShift: shift})

	// T-l: after admitting writes, one kernel write keyed by an id chosen now
	// (the k- prefix is never minted by Python, whose ids are m-<hex>).
	tlID := "k-tl-" + repA.Attempt
	if _, err := k.Rooms.AppendLine(repA.RoomMap["r1"], map[string]any{"id": tlID, "text": "T-l kernel-only write"}, k.Caller); err != nil {
		t.Fatal(err)
	}
	if n, _ := k.LedgerLineCount(tlID); n != 1 {
		t.Fatalf("T-l: ledger holds the write %d times", n)
	}
	// Rollback: Python restarts on its STATE (the fixture), which never saw it.
	py := f.load(t)
	rb, err := RollbackReport(k, repA.RoomMap, py)
	if err != nil {
		t.Fatal(err)
	}
	listed := 0
	for _, e := range rb {
		if e.LineID == tlID && e.Kind == "python-cannot-show" {
			listed++
		}
	}
	if listed != 1 || len(rb) != 1 {
		t.Errorf("T-l: rollback report %+v, want the write exactly once", rb)
	}
	for _, r := range py.Rooms {
		for _, h := range r.History {
			if LineID(h) == tlID {
				t.Error("T-l: Python shows the kernel-only write")
			}
		}
	}
	// Before rollback, attempt B refuses before any write: A's binding row
	// is live (StaleUnits), and nothing of B's reaches any store.
	jB := filepath.Join(jdir, "attempt-b.jsonl")
	_, ledgerBefore, _ := k.LedgerCounts()
	if _, err := NewImporter(k, f.load(t), jB, "", Options{}); !errors.Is(err, ErrStaleGlobalUnits) {
		t.Fatalf("attempt B with A's binding live = %v, want stale_global_units", err)
	}
	if _, err := os.Stat(jB); !os.IsNotExist(err) {
		t.Fatal("a refused attempt B created its journal")
	}
	if _, n, _ := k.LedgerCounts(); n != ledgerBefore {
		t.Fatalf("a refused attempt B wrote %d ledger events", n-ledgerBefore)
	}
	// D10 rollback: A's bindings retired by attempt, its guest link revoked.
	nb, nl, err := Rollback(k, jA, repA.Attempt)
	if err != nil || nb != 1 || nl != 1 {
		t.Fatalf("rollback attempt A: bindings %d links %d err %v", nb, nl, err)
	}
	if n := k.Bindings.StaleUnits("ffffffffffff"); n != 0 {
		t.Fatalf("after rollback %d stale units remain", n)
	}
	// T-e, second half: a guest key revoked in the rehearsal kernel is refused.
	if _, ok := k.Links.ResolveConnector(f.guestKey); ok {
		t.Error("T-e: a revoked guest key still resolves")
	}

	// Python runs: edits one line in place (same id) and appends one.
	var top struct {
		Rooms []map[string]any `json:"rooms"`
	}
	raw, _ := os.ReadFile(filepath.Join(f.dir, "rooms.json"))
	if err := decodeNumber(raw, &top); err != nil {
		t.Fatal(err)
	}
	h := top.Rooms[0]["history"].([]any)
	h[2].(map[string]any)["text"] = "edited by Python after the rollback"
	h[2].(map[string]any)["rev"] = json.Number("6")
	top.Rooms[0]["history"] = append(h, map[string]any{"id": "m-00000006", "kind": "me", "text": "new line", "ts": json.Number("1797000005"), "rev": json.Number("7")})
	writeJSON(t, filepath.Join(f.dir, "rooms.json"), top)

	// T-k: attempt A's journal no longer resumes.
	if _, err := NewImporter(k, f.load(t), jA, repA.Attempt, Options{}); !errors.Is(err, ErrJournalStale) {
		t.Fatalf("T-k: re-running attempt A = %v, want journal_stale", err)
	}
	// A retired attempt can never import again.
	if _, err := k.Bindings.Import(engine.ConnectorBindingImport{IDHash: strings.Repeat("a", 64), Room: repA.RoomMap["r1"],
		LastUsedAt: time.Now(), Attempt: repA.Attempt}); !errors.Is(err, engine.ErrConnectorBindingAttemptRetired) {
		t.Fatalf("import under retired attempt A = %v", err)
	}
	// After rollback B starts at once (no 24 h wait), passes the journal
	// gate too, and serves Python's new state, with nothing of A's routed.
	imB, repB := runImport(t, k, f.load(t), jB, "", Options{TimeShift: shift, PriorJournals: []string{jA}})
	if repB.Attempt == repA.Attempt || repB.RoomMap["r1"] == repA.RoomMap["r1"] {
		t.Fatal("T-k: attempt B reused attempt A's rooms")
	}
	gB, _ := imB.Verify()
	if gB.BindingsTagged != 1 || gB.BindingsStale != 0 {
		t.Errorf("attempt B bindings tagged %d stale %d, want 1 and 0", gB.BindingsTagged, gB.BindingsStale)
	}
	if !gB.OK() {
		b, _ := json.MarshalIndent(gB, "", " ")
		t.Fatalf("T-k: attempt B G2: %s", b)
	}
	var texts []string
	for _, l := range k.Rooms.LineBodies(repB.RoomMap["r1"]) {
		texts = append(texts, l.Body["text"].(string))
	}
	j := strings.Join(texts, "|")
	if !strings.Contains(j, "edited by Python after the rollback") || !strings.Contains(j, "new line") ||
		strings.Contains(j, "edited earlier") || strings.Contains(j, "T-l kernel-only write") {
		t.Errorf("T-k: attempt B serves %q", j)
	}
	// T-l, last part: the kernel-only write is still discoverable exactly once.
	if n, _ := k.LedgerLineCount(tlID); n != 1 {
		t.Errorf("T-l: after attempt B the ledger holds the write %d times", n)
	}
}
