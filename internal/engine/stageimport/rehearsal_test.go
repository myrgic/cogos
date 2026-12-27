package stageimport

// The rehearsal harness: the real importer on a FRESH copy of the sealed
// snapshot, into a scratch kernel store in the OS temp directory. It runs
// only when STAGEIMPORT_REHEARSAL_SNAPSHOT names a snapshot directory (one
// holding state/, excluded.json and MANIFEST.json), so CI never runs it.
//
// Every run copies state/ with `cp -a` into a new 0700 directory (T-k: a
// copy is never reused across runs). The copy and the kernel store are NOT
// removed afterwards: the copy holds content with live key values in it
// (§5.8), and removing it is a deletion that waits for Chaz's yes (§5.2).
// The paths are printed so they can be listed for that yes.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestRehearsalOnSnapshot(t *testing.T) {
	snap := os.Getenv("STAGEIMPORT_REHEARSAL_SNAPSHOT")
	if snap == "" {
		t.Skip("STAGEIMPORT_REHEARSAL_SNAPSHOT not set")
	}
	refs := os.Getenv("STAGEIMPORT_REHEARSAL_REFERENCES")
	hmacKey := []byte(os.Getenv("STAGEIMPORT_REHEARSAL_HMAC_KEY"))
	if len(hmacKey) < 16 {
		// The binding HMAC key is a vault item; the rehearsal does not read
		// it. A scratch key is enough: bindings are keyed by the export's
		// HMAC as given, and Resolve by raw id is not exercised here.
		hmacKey = []byte("rehearsal-scratch-binding-hmac-key")
	}
	snapAt, err := time.Parse(time.RFC3339, os.Getenv("STAGEIMPORT_REHEARSAL_SNAPSHOT_AT"))
	if err != nil {
		t.Fatalf("STAGEIMPORT_REHEARSAL_SNAPSHOT_AT must be RFC 3339: %v", err)
	}

	work, err := os.MkdirTemp("", "stageimport-rehearsal-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(work, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Logf("rehearsal dir (kept; removal waits for Chaz's yes): %s", work)
	copyDir := filepath.Join(work, "state")
	t0 := time.Now()
	if out, err := exec.Command("cp", "-a", filepath.Join(snap, "state"), copyDir).CombinedOutput(); err != nil {
		t.Fatalf("cp -a: %v %s", err, out)
	}
	copyWall := time.Since(t0)

	t0 = time.Now()
	src, err := LoadSource(copyDir, LoadOptions{ExcludedPath: filepath.Join(snap, "excluded.json"), ReferencesPath: refs, SnapshotAt: snapAt})
	if err != nil {
		t.Fatalf("LoadSource: %v", err)
	}
	loadWall := time.Since(t0)
	k, err := NewRehearsalKernel(filepath.Join(work, "kernel"), hmacKey)
	if err != nil {
		t.Fatal(err)
	}
	journal := filepath.Join(work, "import-journal.jsonl")
	shift := time.Since(snapAt)
	opt := Options{TimeShift: shift}
	im, err := NewImporter(k, src, journal, "", opt)
	if err != nil {
		t.Fatalf("NewImporter: %v", err)
	}
	t0 = time.Now()
	rep, err := im.Run()
	runWall := time.Since(t0)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t0 = time.Now()
	g, err := im.Verify()
	if err != nil {
		t.Fatal(err)
	}
	verifyWall := time.Since(t0)
	g.Manifest, _, _ = CompareManifest(src, filepath.Join(snap, "MANIFEST.json"))

	// Board encoding over the whole corpus, against board_sync.py's own
	// digest (STAGEIMPORT_REHEARSAL_BOARD_DIGEST, computed by running
	// board_sync.encode_item over the same rooms.json).
	h := sha256.New()
	for _, r := range src.Rooms {
		for _, it := range r.Board {
			enc, err := EncodeBoardItem(it)
			if err != nil {
				t.Fatal(err)
			}
			s, err := PyDumps(map[string]any{"id": it["id"], "enc": enc})
			if err != nil {
				t.Fatal(err)
			}
			h.Write([]byte(s))
			h.Write([]byte("\n"))
		}
	}
	boardDigest := hex.EncodeToString(h.Sum(nil))

	// Twice: a resume of the same attempt on the same copy writes nothing.
	_, nBefore, _ := k.LedgerCounts()
	im2, err := NewImporter(k, src, journal, rep.Attempt, opt)
	if err != nil {
		t.Fatal(err)
	}
	t0 = time.Now()
	rep2, err := im2.Run()
	secondWall := time.Since(t0)
	if err != nil {
		t.Fatal(err)
	}
	counts, nAfter, _ := k.LedgerCounts()

	// T-l on the real copy: one kernel-only write, exactly once in the
	// ledger and the rollback report, zero times in Python's STATE.
	tlID := "k-tl-" + rep.Attempt
	if _, err := k.Rooms.AppendLine(rep.RoomMap["65e38d"], map[string]any{"id": tlID, "text": "T-l rehearsal write"}, k.Caller); err != nil {
		t.Fatal(err)
	}
	tlLedger, _ := k.LedgerLineCount(tlID)
	rb, err := RollbackReport(k, rep.RoomMap, src)
	if err != nil {
		t.Fatal(err)
	}
	tlReport := 0
	for _, e := range rb {
		if e.LineID == tlID {
			tlReport++
		}
	}
	rawRooms, _ := os.ReadFile(filepath.Join(copyDir, "rooms.json"))
	tlPython := strings.Count(string(rawRooms), tlID)

	// Restart: rebuild every store from the ledger and compare fold hashes.
	t0 = time.Now()
	k2, err := NewRehearsalKernel(k.Root, hmacKey)
	if err != nil {
		t.Fatal(err)
	}
	rebuildWall := time.Since(t0)
	foldDiffs := 0
	for rid, kid := range rep.RoomMap {
		a, _ := k.Rooms.FoldHash(kid)
		b, _ := k2.Rooms.FoldHash(kid)
		if a != b || a == "" {
			foldDiffs++
			t.Errorf("room %s: fold hash differs after rebuild", rid)
		}
	}

	archived := 0
	for _, r := range src.Rooms {
		if a, _ := k.Meta.IsArchived(rep.RoomMap[r.ID]); a {
			archived++
		}
	}
	lines, board := 0, 0
	for _, r := range src.Rooms {
		lines += len(r.History)
		board += len(r.Board)
	}
	type timing struct {
		Phase string  `json:"phase"`
		Secs  float64 `json:"secs"`
		Units int     `json:"units"`
	}
	var tm []timing
	for _, p := range rep.Timings {
		tm = append(tm, timing{p.Phase, p.Wall.Seconds(), p.Units})
	}
	summary := map[string]any{
		"rehearsal_dir": work, "attempt": rep.Attempt, "manifest": rep.Manifest, "manifest_files": src.Files,
		"closed_list": map[string]any{"ok": rep.ClosedList.OK(), "entries": len(src.Entries), "excluded_expected": rep.ClosedList.Excluded,
			"absent_carry_or_secret": rep.ClosedList.Absent, "unnamed": rep.ClosedList.Unnamed},
		"rooms": len(src.Rooms), "rooms_mapped": len(rep.RoomMap), "archived_in_source": countArchived(src), "archived_in_kernel": archived,
		"lines": lines, "board_items": board,
		"timings_by_phase": tm, "copy_secs": copyWall.Seconds(), "load_secs": loadWall.Seconds(), "run_secs": runWall.Seconds(),
		"verify_secs": verifyWall.Seconds(), "second_pass_secs": secondWall.Seconds(), "rebuild_secs": rebuildWall.Seconds(),
		"counts": rep.Counts, "refused": rep.Refused,
		"g2_ok": g.OK(), "g2_rooms_failed": g.RoomsFailed, "g2_rooms_missing": g.RoomsMissing, "g2_blobs_missing": g.BlobsMissing,
		"g2_links": []int{g.LinksResolved, g.LinksExpected}, "g2_guest": g.GuestResolved,
		"bindings":               map[string]int{"imported": g.BindingsValid, "refused_expired": g.BindingsLapsed, "table_rows": g.BindingsLive},
		"work_queue_tasks_inert": g.WorkQueueItems, "work_queue_on_board": g.WorkQueueOnBrd,
		"manifest_diffs":      g.Manifest,
		"board_corpus_digest": boardDigest, "board_digest_python": os.Getenv("STAGEIMPORT_REHEARSAL_BOARD_DIGEST"),
		"second_pass":             map[string]any{"ledger_events_added": nAfter - nBefore, "rooms": rep2.Counts["rooms"], "lines": rep2.Counts["lines"]},
		"ledger_events_by_bucket": counts,
		"t_l":                     map[string]int{"kernel_ledger": tlLedger, "rollback_report": tlReport, "python_state": tlPython, "report_entries": len(rb)},
		"rebuild_fold_diffs":      foldDiffs,
	}
	var failedRows []RoomCheck
	for _, c := range g.Rooms {
		if !c.ok() {
			failedRows = append(failedRows, c)
		}
	}
	sort.Slice(failedRows, func(i, j int) bool { return failedRows[i].Room < failedRows[j].Room })
	summary["g2_failed_rows"] = failedRows
	b, _ := json.MarshalIndent(summary, "", " ")
	if p := os.Getenv("STAGEIMPORT_REHEARSAL_REPORT"); p != "" {
		_ = os.WriteFile(p, b, 0o600)
	}
	t.Logf("%s", b)
	if !g.OK() {
		t.Errorf("G2 failed")
	}
	if want := os.Getenv("STAGEIMPORT_REHEARSAL_BOARD_DIGEST"); want != "" && want != boardDigest {
		t.Errorf("board corpus digest %s != board_sync.py %s", boardDigest, want)
	}
	if nAfter != nBefore {
		t.Errorf("second pass wrote %d ledger events", nAfter-nBefore)
	}
	if tlLedger != 1 || tlReport != 1 || len(rb) != 1 || tlPython != 0 {
		t.Errorf("T-l: ledger %d, report %d of %d, python %d", tlLedger, tlReport, len(rb), tlPython)
	}
}

func countArchived(src *Source) int {
	n := 0
	for _, r := range src.Rooms {
		if r.Archived {
			n++
		}
	}
	return n
}
