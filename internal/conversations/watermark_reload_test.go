// watermark_reload_test.go — the ingest watermark survives the autonomic
// self-heal loop's LoadConfig("") and later ticks, so a new file after a full
// ingest is read as a delta, not a second full re-ingest of the source.
package conversations

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"testing"
)

// ingestLogCapture records the "conversations: delta/full ingest" log lines.
type ingestLogCapture struct {
	mu   sync.Mutex
	msgs []string
}

func (c *ingestLogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *ingestLogCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	c.msgs = append(c.msgs, r.Message)
	c.mu.Unlock()
	return nil
}
func (c *ingestLogCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *ingestLogCapture) WithGroup(string) slog.Handler      { return c }

func (c *ingestLogCapture) count(msg string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, m := range c.msgs {
		if m == msg {
			n++
		}
	}
	return n
}

func captureIngestLogs(t *testing.T) *ingestLogCapture {
	t.Helper()
	c := &ingestLogCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(c))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return c
}

func TestWatermark_SelfHealLoadConfigDoesNotDropIt(t *testing.T) {
	root, ingest, _ := deltaWorkspace(t, 3)
	p := NewProvider()
	reconcileOnce(t, p, root) // full ingest, records the watermark

	// The autonomic self-heal loop calls LoadConfig("") on every provider.
	if _, err := p.LoadConfig(""); err != nil {
		t.Fatalf("LoadConfig(\"\"): %v", err)
	}
	p.mu.Lock()
	wm, gotRoot := p.watermarks["hermes-x"], p.root
	p.mu.Unlock()
	if wm == nil {
		t.Fatal("LoadConfig(\"\") dropped the in-memory watermark")
	}
	if gotRoot != root {
		t.Fatalf("LoadConfig(\"\") changed root to %q, want %q", gotRoot, root)
	}

	// A new file in the source: the next cycle must ingest only it.
	logs := captureIngestLogs(t)
	writeIngestDir(t, ingest, "hermes-x", "20261009", []string{deltaRec("s9-new", "new-1", "a new session")})
	reconcileOnce(t, p, root)

	if n := logs.count("conversations: full ingest"); n != 0 {
		t.Fatalf("new file after a full ingest took the full path %d time(s), want a delta", n)
	}
	if n := logs.count("conversations: delta ingest"); n != 1 {
		t.Fatalf("delta ingests = %d, want 1", n)
	}
	if got := indexSnapshot(p)["hermes-x/s9-new"]; len(got) != 1 {
		t.Fatalf("new session turns = %v, want 1", got)
	}
}

func TestWatermark_LaterTickDoesNotReloadFromDisk(t *testing.T) {
	root, ingest, _ := deltaWorkspace(t, 3)
	p := NewProvider()
	reconcileOnce(t, p, root)

	// Lose the file on disk (an external writer, a partial copy). The
	// provider's own marks stay authoritative for the workspace it serves.
	if err := os.Remove(watermarkPath(root)); err != nil {
		t.Fatal(err)
	}
	logs := captureIngestLogs(t)
	writeIngestDir(t, ingest, "hermes-x", "20261009", []string{deltaRec("s9-new", "new-1", "a new session")})
	reconcileOnce(t, p, root)

	if n := logs.count("conversations: full ingest"); n != 0 {
		t.Fatalf("full ingests = %d, want 0 (delta from the in-memory mark)", n)
	}
	if _, err := os.Stat(watermarkPath(root)); err != nil {
		t.Fatalf("watermark not re-saved after the delta: %v", err)
	}
}

func TestWatermark_NewRootLoadsItsOwnFile(t *testing.T) {
	rootA, _, _ := deltaWorkspace(t, 2)
	rootB, _, _ := deltaWorkspace(t, 2)
	p := NewProvider()
	reconcileOnce(t, p, rootA)

	// Seed B's file with A's marks, then point the provider at B: it must
	// read B's file rather than carry A's in-memory marks over.
	if err := saveWatermarks(rootB, map[string]*sourceWatermark{}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.LoadConfig(rootB); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	n, wroot := len(p.watermarks), p.watermarksRoot
	p.mu.Unlock()
	if wroot != rootB || n != 0 {
		t.Fatalf("after switching root: watermarksRoot=%q marks=%d, want %q and 0", wroot, n, rootB)
	}
}
