package assets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/pkg/substrate/reconcile"
)

// putBlob writes a payload the way the BlobStore lays it out and, when
// withLine is set, its manifest.jsonl line.
func putBlob(t *testing.T, root string, content string, withLine bool) string {
	t.Helper()
	sum := sha256.Sum256([]byte(content))
	h := hex.EncodeToString(sum[:])
	dir := filepath.Join(BlobsDir(root), h[:2])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, h[2:]), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if withLine {
		addLine(t, root, h, int64(len(content)))
	}
	return h
}

func addLine(t *testing.T, root, h string, size int64) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(BlobsDir(root), "manifest.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	line, _ := json.Marshal(map[string]any{"hash": h, "size": size, "content_type": "application/octet-stream",
		"stored_at": "2026-12-09T00:00:00Z"})
	_, _ = f.Write(append(line, '\n'))
}

// cycle runs one full reconcile pass the way the daemon does.
func cycle(t *testing.T, p *Provider, root string) (*Snapshot, *reconcile.Plan) {
	t.Helper()
	cfg, err := p.LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	live, err := p.FetchLive(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := p.ComputePlan(cfg, live, nil)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Summary.HasChanges() {
		if _, err := p.ApplyPlan(context.Background(), plan); err != nil {
			t.Fatal(err)
		}
	}
	return live.(*Snapshot), plan
}

func rowFor(s *Snapshot, h string) *Row {
	for i := range s.Rows {
		if s.Rows[i].Hash == h {
			return &s.Rows[i]
		}
	}
	return nil
}

// treeState records every file under dir with its size, mtime and sha256.
func treeState(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		info, _ := d.Info()
		if d.IsDir() {
			out[path] = "dir|" + info.ModTime().String()
			return nil
		}
		data, _ := os.ReadFile(path)
		sum := sha256.Sum256(data)
		out[path] = info.ModTime().String() + "|" + hex.EncodeToString(sum[:])
		return nil
	})
	return out
}

func TestEmptyStore(t *testing.T) {
	root := t.TempDir()
	p := New()
	if h := p.Health(); h.Health != reconcile.HealthProgressing {
		t.Fatalf("health before any observation = %v; want Progressing", h.Health)
	}
	snap, _ := cycle(t, p, root)
	if len(snap.Rows) != 0 {
		t.Fatalf("rows = %d; want 0", len(snap.Rows))
	}
	if h := p.Health(); h.Health != reconcile.HealthHealthy {
		t.Fatalf("health = %v (%s); want Healthy", h.Health, h.Message)
	}
}

func TestDriftKinds(t *testing.T) {
	root := t.TempDir()
	good := putBlob(t, root, "good payload", true)
	orphan := putBlob(t, root, "payload with no manifest line", false)
	gone := strings.Repeat("ab", 32)
	addLine(t, root, gone, 10)
	bad := putBlob(t, root, "will be corrupted", true)
	if err := os.WriteFile(filepath.Join(BlobsDir(root), bad[:2], bad[2:]), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Non-blob entries the scan must ignore.
	_ = os.MkdirAll(filepath.Join(BlobsDir(root), ".tmp"), 0o755)
	_ = os.WriteFile(filepath.Join(BlobsDir(root), ".tmp", "ingest-123"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(BlobsDir(root), ".gitkeep"), nil, 0o644)

	p := New()
	snap, _ := cycle(t, p, root)
	if len(snap.Rows) != 4 {
		t.Fatalf("rows = %d; want 4: %+v", len(snap.Rows), snap.Rows)
	}
	if r := rowFor(snap, good); r == nil || r.Verify != VerifyOK || len(r.Drift) != 0 || r.ContentHash != "sha256:"+good {
		t.Errorf("good row = %+v", r)
	}
	if r := rowFor(snap, orphan); r == nil || r.Drift[0] != DriftNoManifestLine || r.Verify != VerifyOK {
		t.Errorf("orphan row = %+v", r)
	}
	if r := rowFor(snap, gone); r == nil || r.Present || r.Verify != VerifyMissing || r.Drift[0] != DriftNoPayload {
		t.Errorf("gone row = %+v", r)
	}
	if r := rowFor(snap, bad); r == nil || r.Verify != VerifyMismatch || r.Drift[0] != DriftHashMismatch {
		t.Errorf("bad row = %+v", r)
	}
	d := snap.Summary.Drift
	if d[DriftNoPayload] != 1 || d[DriftNoManifestLine] != 1 || d[DriftHashMismatch] != 1 {
		t.Errorf("drift summary = %v", d)
	}
	// Drift is reported, not healed: Healthy, so self-heal does not fire.
	if h := p.Health(); h.Health != reconcile.HealthHealthy || !strings.Contains(h.Message, "store drift") {
		t.Errorf("health = %+v; want Healthy with store drift in the message", h)
	}
}

func TestNeverWritesTheStore(t *testing.T) {
	root := t.TempDir()
	putBlob(t, root, "one", true)
	putBlob(t, root, "two", false)
	addLine(t, root, strings.Repeat("cd", 32), 3)
	before := treeState(t, BlobsDir(root))

	p := New()
	cycle(t, p, root)
	cycle(t, p, root)

	after := treeState(t, BlobsDir(root))
	if len(before) != len(after) {
		t.Fatalf("store file count changed: %d -> %d", len(before), len(after))
	}
	for path, st := range before {
		if after[path] != st {
			t.Errorf("store file changed during observation: %s", path)
		}
	}
	if _, err := os.Stat(ProjectionPath(root)); err != nil {
		t.Fatalf("projection not written: %v", err)
	}
}

func TestUnchangedObservationProposesNoWrite(t *testing.T) {
	root := t.TempDir()
	putBlob(t, root, "stable", true)
	p := New()
	if _, plan := cycle(t, p, root); plan.Summary.Updates != 1 {
		t.Fatalf("first cycle updates = %d; want 1", plan.Summary.Updates)
	}
	if _, plan := cycle(t, p, root); plan.Summary.HasChanges() {
		t.Fatalf("second cycle proposed a write: %+v", plan.Summary)
	}
	// A fresh provider (kernel restart) reads the projection and agrees.
	p2 := New()
	if _, plan := cycle(t, p2, root); plan.Summary.HasChanges() {
		t.Fatalf("restarted provider proposed a write: %+v", plan.Summary)
	}
	putBlob(t, root, "new arrival", true)
	if _, plan := cycle(t, p2, root); plan.Summary.Updates != 1 {
		t.Fatalf("new blob did not propose a write: %+v", plan.Summary)
	}
}

func TestVerifyBudgetSpreadsHashing(t *testing.T) {
	root := t.TempDir()
	for _, c := range []string{"aaaaaaaaaa", "bbbbbbbbbb", "cccccccccc"} {
		putBlob(t, root, c, true)
	}
	if err := os.MkdirAll(filepath.Join(root, ".cog", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 15 bytes per cycle: one 10-byte payload per cycle.
	if err := os.WriteFile(filepath.Join(root, ".cog", "config", "assets.yaml"),
		[]byte("verify_bytes_per_cycle: 15\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := New()
	for want := 1; want <= 3; want++ {
		snap, _ := cycle(t, p, root)
		if snap.Summary.Verified != want {
			t.Fatalf("after cycle %d verified = %d; want %d", want, snap.Summary.Verified, want)
		}
	}
}

func TestVerifyResultsSurviveRestartAndExpire(t *testing.T) {
	root := t.TempDir()
	h := putBlob(t, root, "payload", true)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	p := New()
	p.now = func() time.Time { return now }
	first, _ := cycle(t, p, root)
	at := rowFor(first, h).VerifiedAt

	// Restart one hour later: the seeded result is reused, not re-hashed.
	p2 := New()
	p2.now = func() time.Time { return now.Add(time.Hour) }
	snap, _ := cycle(t, p2, root)
	if got := rowFor(snap, h).VerifiedAt; got != at {
		t.Fatalf("verified_at after restart = %s; want reused %s", got, at)
	}
	// Past the 24h interval it is hashed again.
	p2.now = func() time.Time { return now.Add(25 * time.Hour) }
	snap, _ = cycle(t, p2, root)
	if got := rowFor(snap, h).VerifiedAt; got == at {
		t.Fatal("verify result was not refreshed after the interval")
	}
}

func TestLatestFallsBackToProjection(t *testing.T) {
	root := t.TempDir()
	h := putBlob(t, root, "on disk", true)
	cycle(t, New(), root)
	snap, err := New().Latest(root)
	if err != nil {
		t.Fatal(err)
	}
	if rowFor(snap, h) == nil || snap.Summary.Count != 1 {
		t.Fatalf("Latest from projection = %+v", snap)
	}
}

func TestEmptyRootUsesLastObservedRoot(t *testing.T) {
	p := New()
	if _, err := p.LoadConfig(""); err == nil {
		t.Fatal("LoadConfig(\"\") with no known root: want an error")
	}
	root := t.TempDir()
	putBlob(t, root, "x", true)
	cycle(t, p, root)
	cfg, err := p.LoadConfig("")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.(*Config).root; got != root {
		t.Fatalf("root = %q; want last observed %q", got, root)
	}
}

func TestStalePlanIsNotApplied(t *testing.T) {
	root := t.TempDir()
	putBlob(t, root, "a", true)
	p := New()
	cfg, _ := p.LoadConfig(root)
	live, _ := p.FetchLive(context.Background(), cfg)
	old, _ := p.ComputePlan(cfg, live, nil)
	putBlob(t, root, "b", true)
	live, _ = p.FetchLive(context.Background(), cfg)
	if _, err := p.ComputePlan(cfg, live, nil); err != nil {
		t.Fatal(err)
	}
	res, err := p.ApplyPlan(context.Background(), old)
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Status != reconcile.ApplySkipped {
		t.Fatalf("stale plan result = %+v; want skipped", res)
	}
	if _, ok := old.Actions[0].Details["snapshot"]; ok {
		t.Fatal("plan carries the full snapshot")
	}
}

func TestDeletedProjectionIsRewritten(t *testing.T) {
	root := t.TempDir()
	putBlob(t, root, "keep", true)
	p := New()
	cycle(t, p, root)
	if err := os.Remove(ProjectionPath(root)); err != nil {
		t.Fatal(err)
	}
	if _, plan := cycle(t, p, root); plan.Summary.Updates != 1 {
		t.Fatalf("deleted projection not rewritten: %+v", plan.Summary)
	}
	if _, err := os.Stat(ProjectionPath(root)); err != nil {
		t.Fatalf("projection missing after rewrite: %v", err)
	}
}
