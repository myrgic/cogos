package engine

import (
	"bytes"
	"encoding/base64"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestRoomMeta(t *testing.T, root string) *RoomMetaStore {
	t.Helper()
	st, err := OpenRoomMetaStore(root)
	if err != nil {
		t.Fatalf("OpenRoomMetaStore: %v", err)
	}
	return st
}

func mustArchived(t *testing.T, st *RoomMetaStore, room string) bool {
	t.Helper()
	a, err := st.IsArchived(room)
	if err != nil {
		t.Fatalf("IsArchived(%s): %v", room, err)
	}
	return a
}

const (
	testHashA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testHashB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// A room never written is open and unknown; archive and unarchive are explicit
// and survive a reopen.
func TestRoomMeta_ArchiveIsExplicitAndDurable(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	st := openTestRoomMeta(t, root)
	if m, err := st.Get("r-open"); err != nil || m.Known || m.Archived {
		t.Fatalf("fresh room = %+v, %v; want unknown and open", m, err)
	}
	if _, err := st.SetArchived("r-old", true, "importer", "snapshot says archived"); err != nil {
		t.Fatalf("archive: %v", err)
	}
	if !mustArchived(t, st, "r-old") {
		t.Fatal("not archived after SetArchived(true)")
	}
	// A repeat writes nothing.
	before, _ := os.ReadFile(roomMetaLogPath(root))
	if _, err := st.SetArchived("r-old", true, "importer", "again"); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(roomMetaLogPath(root))
	if !bytes.Equal(before, after) {
		t.Error("a no-op archive wrote to the log")
	}
	st2 := openTestRoomMeta(t, root)
	if !mustArchived(t, st2, "r-old") {
		t.Fatal("archived flag lost across reopen")
	}
	if got, _ := st2.ArchivedRooms(); len(got) != 1 || got[0] != "r-old" {
		t.Errorf("ArchivedRooms = %v", got)
	}
	if _, err := st2.SetArchived("r-old", false, "chaz", "explicit unarchive"); err != nil {
		t.Fatal(err)
	}
	st3 := openTestRoomMeta(t, root)
	if mustArchived(t, st3, "r-old") {
		t.Fatal("explicit unarchive lost across reopen")
	}
}

// The core constraint: no import or write path other than SetArchived(false)
// clears the flag, live or after replay. Covers every write method, with
// Archived:false imports carrying fresh legacy data and files, plus a
// randomized sequence of non-unarchive writes.
func TestRoomMeta_ArchivedNeverReopensThroughImportOrWrites(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	st := openTestRoomMeta(t, root)
	const room = "65e38d"
	if _, err := st.Import(room, RoomMetaImport{Archived: true}, "importer", "pass 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Import(room, RoomMetaImport{
		Archived: false,
		Legacy:   map[string][]byte{"work_queue": []byte(`[{"task":"x"}]`)},
		Files:    []RoomFile{{BlobHash: testHashA, Name: "a.png"}},
	}, "importer", "pass 2, snapshot no longer flags it"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetLegacy(room, "pad", []byte("p"), "importer", "pad"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddFile(room, RoomFile{BlobHash: testHashB, Name: "b.txt"}, "importer", "file"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetArchived(room, true, "importer", "re-archive is a no-op"); err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(777))
	for i := 0; i < 200; i++ {
		switch rng.Intn(4) {
		case 0:
			_, _ = st.Import(room, RoomMetaImport{Archived: rng.Intn(2) == 0,
				Legacy: map[string][]byte{"k" + string(rune('a'+rng.Intn(20))): {byte(rng.Intn(255) + 1)}}}, "fuzz", "import")
		case 1:
			_ = st.SetLegacy(room, "k"+string(rune('a'+rng.Intn(20))), []byte{byte(rng.Intn(255) + 1)}, "fuzz", "legacy")
		case 2:
			h := strings.Repeat(string("0123456789abcdef"[rng.Intn(16)]), 64)
			_, _ = st.AddFile(room, RoomFile{BlobHash: h, Name: "f" + string(rune('a'+rng.Intn(20)))}, "fuzz", "file")
		case 3:
			_, _ = st.SetArchived(room, true, "fuzz", "archive")
		}
		if !mustArchived(t, st, room) {
			t.Fatalf("step %d: room un-archived by a non-unarchive write", i)
		}
	}
	st2 := openTestRoomMeta(t, root)
	if !mustArchived(t, st2, room) {
		t.Fatal("room un-archived by replay")
	}
	if v, ok, _ := st2.Legacy(room, "work_queue"); !ok || string(v) != `[{"task":"x"}]` {
		t.Errorf("legacy work_queue = %q, %v", v, ok)
	}
	// The ledger holds exactly one archive transition and no unarchive.
	raw, _ := os.ReadFile(roomMetaLogPath(root))
	if n := strings.Count(string(raw), `"op":"unarchive"`); n != 0 {
		t.Errorf("log has %d unarchive changes; want 0", n)
	}
}

// Replay applies a log line through the live validation, so a hand-edited
// import line cannot clear the flag, and an unarchive of an open room (or a
// double archive) makes the log fail to open rather than silently fold.
func TestRoomMeta_ReplayIsStrict(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	st := openTestRoomMeta(t, root)
	if _, err := st.SetArchived("r1", true, "importer", "a"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Import("r1", RoomMetaImport{Legacy: map[string][]byte{"work_queue": []byte("q")}}, "importer", "b"); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(roomMetaLogPath(root))
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("log has %d lines; want 2", len(lines))
	}
	if !mustArchived(t, openTestRoomMeta(t, root), "r1") {
		t.Fatal("replay of an archive + Archived:false import is not archived")
	}

	for name, body := range map[string]string{
		"garbage":            lines[0] + "\n{not json\n",
		"wrong type":         strings.Replace(lines[0], RoomMetaEventType, "board.entry", 1) + "\n",
		"double archive":     lines[0] + "\n" + lines[0] + "\n",
		"unknown field":      strings.Replace(lines[0], `"op":"archive"`, `"op":"archive","execute":true`, 1) + "\n",
		"unarchive open":     strings.Replace(lines[0], `"op":"archive"`, `"op":"unarchive"`, 2) + "\n",
		"duplicate legacy":   lines[0] + "\n" + lines[1] + "\n" + lines[1] + "\n",
		"bad room in change": strings.Replace(lines[0], `"room":"r1"`, `"room":"R1"`, 2) + "\n",
	} {
		dir := t.TempDir()
		p := roomMetaLogPath(dir)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte(body), 0o644)
		if _, err := OpenRoomMetaStore(dir); err == nil {
			t.Errorf("%s: corrupt log opened", name)
		}
	}

	// A torn final fragment is cut off and the store opens.
	dir := t.TempDir()
	p := roomMetaLogPath(dir)
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	_ = os.WriteFile(p, []byte(lines[0]+"\n{\"hashed_pay"), 0o644)
	st3, err := OpenRoomMetaStore(dir)
	if err != nil {
		t.Fatalf("torn tail: %v", err)
	}
	if !mustArchived(t, st3, "r1") {
		t.Error("torn tail lost the whole line before it")
	}
	if got, _ := os.ReadFile(p); string(got) != lines[0]+"\n" {
		t.Errorf("torn tail not cut: %q", got)
	}
}

// Imports are additive and idempotent: identical content is skipped, different
// content for a present key/file is a conflict that writes nothing.
func TestRoomMeta_ImportIdempotentAndConflicting(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	st := openTestRoomMeta(t, root)
	imp := RoomMetaImport{
		Legacy: map[string][]byte{"work_queue": []byte(`[1]`)},
		Files: []RoomFile{
			{ID: "f1", BlobHash: testHashA, Name: "photo.jpg", Kind: "upload", ContentType: "image/jpeg", Size: 10, Meta: []byte(`{"w":1}`)},
			{BlobHash: testHashA, Name: "photo-copy.jpg"}, // same blob, other name: a second record
		},
	}
	if _, err := st.Import("r2", imp, "importer", "first"); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(roomMetaLogPath(root))
	if _, err := st.Import("r2", imp, "importer", "rerun"); err != nil {
		t.Fatalf("identical re-import: %v", err)
	}
	if after, _ := os.ReadFile(roomMetaLogPath(root)); !bytes.Equal(before, after) {
		t.Error("identical re-import wrote to the log")
	}
	bad := RoomMetaImport{Legacy: map[string][]byte{"work_queue": []byte(`[2]`)}}
	if _, err := st.Import("r2", bad, "importer", "different"); !errors.Is(err, ErrRoomMetaConflict) {
		t.Errorf("different legacy: err = %v; want conflict", err)
	}
	badFile := RoomMetaImport{Files: []RoomFile{{ID: "f1", BlobHash: testHashB, Name: "photo.jpg"}}}
	if _, err := st.Import("r2", badFile, "importer", "different"); !errors.Is(err, ErrRoomMetaConflict) {
		t.Errorf("different file: err = %v; want conflict", err)
	}
	if after, _ := os.ReadFile(roomMetaLogPath(root)); !bytes.Equal(before, after) {
		t.Error("a refused import wrote to the log")
	}
	files, _ := openTestRoomMeta(t, root).Files("r2")
	if len(files) != 2 || files[0].ID != "f1" || string(files[0].Meta) != `{"w":1}` || files[1].Name != "photo-copy.jpg" {
		t.Errorf("files after reopen = %+v", files)
	}
	// SetLegacy is the explicit replace.
	if err := st.SetLegacy("r2", "work_queue", []byte(`[2]`), "importer", "replace"); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := openTestRoomMeta(t, root).Legacy("r2", "work_queue"); string(v) != `[2]` {
		t.Errorf("legacy after replace = %q", v)
	}
}

func TestRoomMeta_FileValidationAndBlobCheck(t *testing.T) {
	t.Parallel()
	st := openTestRoomMeta(t, t.TempDir())
	for name, f := range map[string]RoomFile{
		"short hash":  {BlobHash: "abc", Name: "x"},
		"upper hash":  {BlobHash: strings.ToUpper(testHashA), Name: "x"},
		"no name":     {BlobHash: testHashA},
		"nul name":    {BlobHash: testHashA, Name: "a\x00b"},
		"bad kind":    {BlobHash: testHashA, Name: "x", Kind: "Up Load"},
		"neg size":    {BlobHash: testHashA, Name: "x", Size: -1},
		"huge meta":   {BlobHash: testHashA, Name: "x", Meta: make([]byte, maxRoomFileMetaBytes+1)},
		"long id":     {ID: strings.Repeat("i", maxRoomFileIDBytes+1), BlobHash: testHashA, Name: "x"},
		"long name":   {BlobHash: testHashA, Name: strings.Repeat("n", maxRoomFileNameBytes+1)},
		"long ctype ": {BlobHash: testHashA, Name: "x", ContentType: strings.Repeat("c", 256)},
	} {
		if _, err := st.AddFile("r3", f, "t", "t"); !errors.Is(err, ErrRoomMetaInvalid) {
			t.Errorf("%s: err = %v; want invalid", name, err)
		}
	}
	for _, room := range []string{"", "R3", "../x", ".x", strings.Repeat("a", 129)} {
		if _, err := st.SetArchived(room, true, "t", "t"); !errors.Is(err, ErrRoomMetaInvalid) {
			t.Errorf("room %q: err = %v; want invalid", room, err)
		}
	}
	if err := st.SetLegacy("r3", "Work Queue", []byte("x"), "t", "t"); !errors.Is(err, ErrRoomMetaInvalid) {
		t.Errorf("bad legacy key: %v", err)
	}
	if err := st.SetLegacy("r3", "work_queue", nil, "t", "t"); !errors.Is(err, ErrRoomMetaInvalid) {
		t.Errorf("empty legacy value: %v", err)
	}
	if _, err := st.SetArchived("r3", true, "", "t"); !errors.Is(err, ErrRoomMetaInvalid) {
		t.Errorf("no changed_by: %v", err)
	}

	bs := NewBlobStore(t.TempDir())
	if err := bs.Init(); err != nil {
		t.Fatal(err)
	}
	have, err := bs.Store([]byte("real content"), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	st.RequireBlobs(bs.Exists)
	if _, err := st.AddFile("r3", RoomFile{BlobHash: testHashA, Name: "gone.txt"}, "t", "t"); !errors.Is(err, ErrRoomMetaBlobMissing) {
		t.Errorf("missing blob: err = %v", err)
	}
	if _, err := st.Import("r3", RoomMetaImport{Archived: true, Files: []RoomFile{{BlobHash: testHashA, Name: "gone.txt"}}}, "t", "t"); !errors.Is(err, ErrRoomMetaBlobMissing) {
		t.Errorf("import with missing blob: err = %v", err)
	}
	if a, _ := st.IsArchived("r3"); a {
		t.Error("a refused import still archived the room (import must be atomic)")
	}
	if _, err := st.AddFile("r3", RoomFile{BlobHash: have, Name: "real.txt", ContentType: "text/plain"}, "t", "t"); err != nil {
		t.Errorf("present blob: %v", err)
	}
}

// Write-ahead and fail closed: memory changes only after append+fsync; a
// failure breaks the store, and IsArchived answers an error, never "open".
func TestRoomMeta_WriteAheadAndFailClosed(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	st := openTestRoomMeta(t, root)
	var calls []string
	realAppend, realSync := st.appendEvent, st.syncFile
	st.appendEvent = func(ws, bucket string, env *EventEnvelope) error {
		if bucket != RoomMetaLedgerBucket {
			t.Errorf("appended to bucket %q", bucket)
		}
		if len(calls) == 0 && st.rooms["r4"] != nil {
			t.Error("memory changed before the append")
		}
		calls = append(calls, "append")
		return realAppend(ws, bucket, env)
	}
	st.syncFile = func(p string) error {
		if len(calls) == 1 && st.rooms["r4"] != nil {
			t.Error("memory changed before the fsync")
		}
		calls = append(calls, "sync")
		return realSync(p)
	}
	if _, err := st.SetArchived("r4", true, "t", "t"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, ",") != "append,sync" {
		t.Fatalf("calls = %v", calls)
	}
	st.syncFile = func(string) error { return errors.New("disk gone") }
	if _, err := st.SetArchived("r4", false, "t", "t"); !errors.Is(err, ErrRoomMetaUnavailable) {
		t.Fatalf("failing fsync: err = %v", err)
	}
	if !st.rooms["r4"].archived {
		t.Error("memory changed after a failed fsync")
	}
	if _, err := st.IsArchived("r4"); !errors.Is(err, ErrRoomMetaUnavailable) {
		t.Errorf("IsArchived on a broken store: err = %v; want unavailable", err)
	}
	if _, err := st.ArchivedRooms(); !errors.Is(err, ErrRoomMetaUnavailable) {
		t.Errorf("ArchivedRooms on a broken store: %v", err)
	}
	if _, _, err := st.Legacy("r4", "x"); !errors.Is(err, ErrRoomMetaUnavailable) {
		t.Errorf("Legacy on a broken store: %v", err)
	}
	st.syncFile = realSync
	if err := st.SetLegacy("r4", "x", []byte("y"), "t", "t"); !errors.Is(err, ErrRoomMetaUnavailable) {
		t.Errorf("write on a broken store: %v", err)
	}
}

// Only the store writes its bucket: AppendEvent refuses it in any case
// spelling, and the /v1/ledger/append allowlist does not include it.
func TestRoomMeta_BucketReserved(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, id := range []string{RoomMetaLedgerBucket, "Room-Meta", "ROOM-META"} {
		env := &EventEnvelope{HashedPayload: EventPayload{Type: RoomMetaEventType, Timestamp: nowISO(), SessionID: id}}
		if err := AppendEvent(root, id, env); !errors.Is(err, ErrLedgerBucketReserved) {
			t.Errorf("AppendEvent(%q): err = %v; want reserved", id, err)
		}
	}
	if _, err := resolveLedgerAppendBucket(RoomMetaLedgerBucket); err == nil {
		t.Error("/v1/ledger/append would accept the room-meta bucket")
	}
}

// ─── the inert proof ─────────────────────────────────────────────────────────

// stageWorkQueueSentinel is a real-shaped Stage work_queue (jobs.py
// work_queue_state): a task that was running, a queued sonnet task, a fresh
// one with a parent. The task text carries a unique sentinel so any copy of it
// anywhere is findable.
const stageWorkQueueSentinel = "INERT-SENTINEL-7f3c9e1d"

func stageWorkQueueJSON() []byte {
	return []byte(`[{"task":"` + stageWorkQueueSentinel + ` rebuild the importer and commit","cid":"m2339090","was_running":true,"agent":"b-3867a2"},` +
		`{"task":"` + stageWorkQueueSentinel + ` run go test ./... and push","cid":"m2339091","model":"sonnet","runtime":"hermes","model_id":"claude-sonnet"},` +
		`{"task":"` + stageWorkQueueSentinel + ` open a PR","cid":"m2339092","fresh":true,"parent":"b-3867a2"}]`)
}

// Dynamic proof. A workspace holding an archived room whose legacy bag carries
// a real-shaped work_queue is booted as a full kernel Server. Nothing runs:
// the run board is empty, no managed session exists, the room board holds no
// room, and no file under the workspace other than the store's own bucket
// gains the sentinel. In the bucket itself the sentinel never appears in
// clear (the bag is base64), and no live event subscriber hears of it.
func TestRoomMeta_LegacyWorkQueueIsInert_KernelBoot(t *testing.T) {
	// Not parallel: registers a global broker.
	b := NewEventBroker(EventBrokerOptions{})
	RegisterBroker(b)
	t.Cleanup(func() { UnregisterBroker(b) })

	root := makeWorkspace(t)
	st := openTestRoomMeta(t, root)
	wq := stageWorkQueueJSON()
	if _, err := st.Import("65e38d", RoomMetaImport{
		Archived: true,
		Legacy:   map[string][]byte{"work_queue": wq},
		Files:    []RoomFile{{ID: "u1", BlobHash: testHashA, Name: "notes.md", Kind: "upload"}},
	}, "importer", "stage snapshot"); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(roomMetaLogPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(stageWorkQueueSentinel)) || bytes.Contains(raw, []byte(`"was_running"`)) {
		t.Fatal("the work_queue appears in clear in the ledger; it must be opaque bytes")
	}
	if !bytes.Contains(raw, []byte(base64.StdEncoding.EncodeToString(wq))) {
		t.Fatal("the work_queue bytes are not in the ledger as base64")
	}
	for _, env := range b.RingReplay(EventFilter{}, time.Time{}) {
		if env.HashedPayload.Type == RoomMetaEventType {
			t.Fatal("a room-meta change was published to live subscribers")
		}
	}

	snapshot := func() map[string][]byte {
		out := map[string][]byte{}
		_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() {
				out[p], _ = os.ReadFile(p)
			}
			return nil
		})
		return out
	}
	pre := snapshot()

	cfg := makeConfig(t, root)
	srv := NewServer(cfg, makeNucleus("Test", "unit-tester"), NewProcess(cfg, makeNucleus("Test", "unit-tester")))
	// Give any boot-time goroutine a moment to act on what it found.
	time.Sleep(300 * time.Millisecond)

	if srv.runBoard == nil {
		t.Fatal("server has no run board")
	}
	if runs := srv.runBoard.List(RunFilter{}); len(runs) != 0 {
		t.Fatalf("booting with a legacy work_queue produced %d runs", len(runs))
	}
	if srv.managedSessions != nil {
		if s := srv.managedSessions.List(); len(s) != 0 {
			t.Fatalf("booting with a legacy work_queue started %d managed sessions", len(s))
		}
	}
	if srv.roomBoard != nil && len(srv.roomBoard.Rooms()) != 0 {
		t.Fatalf("room metadata created board rooms: %v", srv.roomBoard.Rooms())
	}
	for p, data := range snapshot() {
		if p == roomMetaLogPath(root) {
			if !bytes.Equal(data, pre[p]) {
				t.Error("booting the kernel changed the room-meta log")
			}
			continue
		}
		if bytes.Contains(data, []byte(stageWorkQueueSentinel)) {
			t.Errorf("the work_queue sentinel reached %s", p)
		}
		if bytes.Contains(data, []byte(base64.StdEncoding.EncodeToString(wq))) && !bytes.Equal(data, pre[p]) {
			t.Errorf("the encoded work_queue was copied into %s", p)
		}
	}
	// And the store still returns it byte for byte, archived.
	st2 := openTestRoomMeta(t, root)
	if v, ok, _ := st2.Legacy("65e38d", "work_queue"); !ok || !bytes.Equal(v, wq) {
		t.Error("the work_queue did not round-trip byte for byte")
	}
	if !mustArchived(t, st2, "65e38d") {
		t.Error("room not archived after boot")
	}
}

// Static proof. Parses every non-test Go file under internal/, pkg/ and cmd/
// and checks: (1) nothing outside room_meta.go names the store, its
// constructor or its legacy accessor, so no kernel code path can reach the
// bag; (2) inside room_meta.go, every expression that touches legacy bytes is
// an argument only to copy/compare/size calls (append, bytes.Equal, len, the
// key/size validator) or the whole-change json.Marshal; never to a decoder,
// a dispatcher or anything else. A new reader of the bag fails this test.
func TestRoomMeta_LegacyBagHasNoReaders_Static(t *testing.T) {
	t.Parallel()
	repo, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var self *ast.File
	storeNames := map[string]bool{
		"RoomMetaStore": true, "OpenRoomMetaStore": true, "newRoomMetaStore": true,
		"RoomMetaImport": true, "roomMetaChange": true, "RoomMetaLedgerBucket": true,
		"RoomMetaEventType": true, "roomMetaLogPath": true,
		// The views hold the store in an unexported field: naming one outside
		// this file could type-assert an interface back to it.
		"stageImportMetaView": true, "roomFilesView": true, "roomFilesWriterView": true,
	}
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
			f, perr := parser.ParseFile(fset, p, nil, 0)
			if perr != nil {
				t.Errorf("parse %s: %v", p, perr)
				return nil
			}
			rel, _ := filepath.Rel(repo, p)
			if rel == filepath.Join("internal", "engine", "room_meta.go") {
				self = f
				return nil
			}
			ast.Inspect(f, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok || !storeNames[id.Name] {
					return true
				}
				// ledger.go may name the bucket constant to reserve it.
				if rel == filepath.Join("internal", "engine", "ledger.go") && id.Name == "RoomMetaLedgerBucket" {
					return true
				}
				t.Errorf("%s names %s: the room metadata store is reachable from kernel code", fset.Position(id.Pos()), id.Name)
				return true
			})
			return nil
		})
	}
	if self == nil {
		t.Fatal("room_meta.go not found")
	}
	// The walk below tracks the bag by its field names; reflection or unsafe
	// could read it without naming them, so neither may be imported here.
	for _, imp := range self.Imports {
		switch strings.Trim(imp.Path.Value, `"`) {
		case "reflect", "unsafe", "encoding/gob":
			t.Errorf("room_meta.go imports %s: a reader could reach the legacy bag without naming it", imp.Path.Value)
		}
	}

	// Taint tracking over room_meta.go. Sources: the bag's fields (selectors
	// legacy, Legacy, LegacyMap) and SetLegacy's value parameter. Any local
	// assigned from a tainted expression, or bound as the VALUE of a range
	// over one, is tainted too (to a fixpoint), so an alias such as
	// `d := rec.legacy[k]; json.Unmarshal(d, &x)` is caught. Range keys are
	// not tainted: keys are names, not contents. A tainted expression may
	// only be an argument to a copy/compare/size call or to commitLocked (the
	// durability path, itself in this file and walked here), and may only be
	// returned from Legacy, the bag's one accessor (which the reference half
	// above keeps unreachable from kernel code).
	tainted := map[string]bool{}
	ast.Inspect(self, func(n ast.Node) bool {
		if fd, ok := n.(*ast.FuncDecl); ok && fd.Name.Name == "SetLegacy" {
			for _, fl := range fd.Type.Params.List {
				for _, nm := range fl.Names {
					if nm.Name == "value" {
						tainted["value"] = true
					}
				}
			}
		}
		return true
	})
	if !tainted["value"] {
		t.Fatal("SetLegacy has no value parameter; update this test's taint sources")
	}
	// carries reports whether evaluating e yields (a copy of) legacy bytes.
	// A call carries only when it is append (a copy); every other call's
	// result is not bag content (len, bytes.Equal, checkLegacy and
	// commitLocked return sizes, bools and errors), and passing bag bytes to
	// any non-allowed call is flagged separately below.
	var carries func(e ast.Node) bool
	carries = func(e ast.Node) bool {
		found := false
		ast.Inspect(e, func(n ast.Node) bool {
			if found {
				return false
			}
			switch x := n.(type) {
			case *ast.CallExpr:
				if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "append" {
					for _, a := range x.Args {
						if carries(a) {
							found = true
						}
					}
				}
				return false
			case *ast.BinaryExpr:
				// A comparison or logical op yields a bool, not bag content.
				switch x.Op {
				case token.EQL, token.NEQ, token.LAND, token.LOR, token.LSS, token.GTR, token.LEQ, token.GEQ:
					return false
				}
			case *ast.SelectorExpr:
				switch x.Sel.Name {
				case "legacy", "Legacy", "LegacyMap":
					found = true
				}
			case *ast.Ident:
				if tainted[x.Name] {
					found = true
				}
			}
			return !found
		})
		return found
	}
	touchesLegacy := carries
	for changed := true; changed; {
		changed = false
		mark := func(e ast.Expr) {
			if id, ok := e.(*ast.Ident); ok && id.Name != "_" && !tainted[id.Name] {
				tainted[id.Name], changed = true, true
			}
		}
		ast.Inspect(self, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				for i, r := range x.Rhs {
					if !carries(r) {
						continue
					}
					if len(x.Rhs) == len(x.Lhs) {
						mark(x.Lhs[i])
					} else {
						mark(x.Lhs[0]) // v, ok := m[k]: only v is bag content
					}
				}
			case *ast.ValueSpec:
				for i, v := range x.Values {
					if carries(v) && i < len(x.Names) {
						mark(x.Names[i])
					}
				}
			case *ast.RangeStmt:
				if x.Value != nil && carries(x.X) {
					mark(x.Value)
				}
			}
			return true
		})
	}
	// st.commitLocked is the durability path (validate, base64 JSON in the
	// ledger, apply); it is itself in this file and inspected by this walk.
	allowed := map[string]bool{"append": true, "len": true, "bytes.Equal": true, "checkLegacy": true, "st.commitLocked": true}
	for _, decl := range self.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.ReturnStmt:
				if fd.Name.Name == "Legacy" {
					return true
				}
				for _, r := range x.Results {
					if touchesLegacy(r) {
						t.Errorf("%s: %s returns legacy bytes; only Legacy may", fset.Position(x.Pos()), fd.Name.Name)
					}
				}
			case *ast.CallExpr:
				name := ""
				switch fn := x.Fun.(type) {
				case *ast.Ident:
					name = fn.Name
				case *ast.SelectorExpr:
					if id, ok := fn.X.(*ast.Ident); ok {
						name = id.Name + "." + fn.Sel.Name
					} else {
						name = "?." + fn.Sel.Name
					}
				}
				for _, a := range x.Args {
					if touchesLegacy(a) && !allowed[name] {
						t.Errorf("%s: legacy bytes passed to %s; the bag must stay inert (copy, compare, size only)",
							fset.Position(x.Pos()), name)
					}
				}
			}
			return true
		})
	}
}

// File sizes survive replay exactly up to 2^53 (the ledger's float64
// numbers); anything larger is refused rather than silently rounded.
func TestRoomMeta_FileSizeExactAcrossReplay(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	st := openTestRoomMeta(t, root)
	if _, err := st.AddFile("r5", RoomFile{BlobHash: testHashA, Name: "over.bin", Size: int64(1)<<53 + 1}, "t", "t"); !errors.Is(err, ErrRoomMetaInvalid) {
		t.Fatalf("size above 2^53: err = %v; want invalid", err)
	}
	const big = int64(1) << 53
	if _, err := st.AddFile("r5", RoomFile{BlobHash: testHashA, Name: "big.bin", Size: big}, "t", "t"); err != nil {
		t.Fatal(err)
	}
	files, err := openTestRoomMeta(t, root).Files("r5")
	if err != nil || len(files) != 1 || files[0].Size != big {
		t.Fatalf("after reopen files = %+v, %v; want Size %d", files, err, big)
	}
}

// One snapshot listing the same record twice imports it once; two different
// records with one identity are a conflict that writes nothing.
func TestRoomMeta_ImportDuplicateWithinSnapshot(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	st := openTestRoomMeta(t, root)
	f := RoomFile{ID: "u1", BlobHash: testHashA, Name: "a.txt"}
	if _, err := st.Import("r6", RoomMetaImport{Files: []RoomFile{f, f}}, "t", "t"); err != nil {
		t.Fatalf("identical duplicate in one import: %v", err)
	}
	if files, _ := st.Files("r6"); len(files) != 1 {
		t.Fatalf("files = %+v; want one", files)
	}
	g := f
	g.Name = "b.txt"
	if _, err := st.Import("r7", RoomMetaImport{Archived: true, Files: []RoomFile{f, g}}, "t", "t"); !errors.Is(err, ErrRoomMetaConflict) {
		t.Fatalf("differing duplicate: err = %v; want conflict", err)
	}
	if m, _ := st.Get("r7"); m.Known {
		t.Errorf("a refused import recorded something: %+v", m)
	}
}

// Archiving is non-destructive: a room's legacy bag and files index read back
// unchanged while archived, after a reopen, and after an explicit unarchive.
// This is the kernel's answer to the Python Stage's bundle-before-archive
// rule: archive here only sets a flag, so there is nothing to bundle first.
func TestRoomMeta_ArchiveKeepsRoomContent(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	st := openTestRoomMeta(t, root)
	const room = "9a78c1"
	files := []RoomFile{
		{BlobHash: testHashA, Name: "a.png", Kind: "upload", Size: 3, Meta: []byte(`{"w":1}`)},
		{BlobHash: testHashB, Name: "b.txt", Kind: "artifact"},
	}
	if err := st.SetLegacy(room, "work_queue", []byte(`[{"task":"keep"}]`), "importer", "seed"); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if _, err := st.AddFile(room, f, "importer", "seed"); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := func(s *RoomMetaStore) ([]byte, []RoomFile) {
		t.Helper()
		v, ok, err := s.Legacy(room, "work_queue")
		if err != nil || !ok {
			t.Fatalf("Legacy = %q, %v, %v", v, ok, err)
		}
		fs, err := s.Files(room)
		if err != nil {
			t.Fatalf("Files: %v", err)
		}
		return v, fs
	}
	wantLegacy, wantFiles := snapshot(st)
	check := func(label string, s *RoomMetaStore) {
		t.Helper()
		gotLegacy, gotFiles := snapshot(s)
		if !bytes.Equal(gotLegacy, wantLegacy) {
			t.Errorf("%s: legacy = %q, want %q", label, gotLegacy, wantLegacy)
		}
		if len(gotFiles) != len(wantFiles) {
			t.Fatalf("%s: %d files, want %d", label, len(gotFiles), len(wantFiles))
		}
		for i := range wantFiles {
			if !gotFiles[i].equal(wantFiles[i]) {
				t.Errorf("%s: file %d = %+v, want %+v", label, i, gotFiles[i], wantFiles[i])
			}
		}
	}

	if _, err := st.SetArchived(room, true, "chaz", "archive"); err != nil {
		t.Fatal(err)
	}
	check("archived", st)
	st2 := openTestRoomMeta(t, root)
	if !mustArchived(t, st2, room) {
		t.Fatal("archive lost across reopen")
	}
	check("archived, reopened", st2)
	if _, err := st2.SetArchived(room, false, "chaz", "restore"); err != nil {
		t.Fatal(err)
	}
	check("unarchived", st2)
	check("unarchived, reopened", openTestRoomMeta(t, root))
}
