// drift_repair_test.go — first-ever coverage for searchMemoryFTSDriftRepair,
// the lazy FTS drift-repair path in mcp_stubs.go. Exercises:
//   - scope: only rows under .cog/mem/ are sampled (symmetric with mem_watcher);
//     a drifted row outside the corpus is NOT repaired.
//   - mtime drift: a row whose on-disk mtime differs from the stored mtime is
//     repaired (IndexFile called).
//   - equal-second content-hash tiebreak: a row whose mtime string matches but
//     whose content changed within the same wall-clock second is repaired.
//   - equal-second, unchanged content: no repair (no false positive).
//   - rows written by the real indexer: unchanged files are not drift, and a
//     same-second frontmatter edit is.
//   - widespread drift (> threshold): logs and skips inline repair.
//   - no indexer wired: silent no-op.
package engine

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/myrgic/cogos/sdk/constellation"
)

// recordingIndexer implements ConstellationIndexer and records the paths passed
// to IndexFile so tests can assert exactly which rows were repaired.
type recordingIndexer struct {
	mu    sync.Mutex
	calls []string
}

func (r *recordingIndexer) IndexFile(path string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, path)
	return nil
}

func (r *recordingIndexer) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.calls))
	copy(out, r.calls)
	return out
}

// withRepairIndexer swaps the package-level pkgFTSRepairIndexer for the duration
// of a test and restores it afterward. Tests using this must NOT run in parallel
// (the var is package-global).
func withRepairIndexer(t *testing.T, idx ConstellationIndexer) {
	t.Helper()
	prev := pkgFTSRepairIndexer
	pkgFTSRepairIndexer = idx
	t.Cleanup(func() { pkgFTSRepairIndexer = prev })
}

// driftFixture builds a workspace with a real constellation.db at the daemon's
// expected path and returns the workspace root. Documents are seeded via the
// provided callback so each test controls its own rows.
func driftFixture(t *testing.T, seed func(db *sql.DB, root string)) string {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, ".cog", ".state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	dbPath := filepath.Join(stateDir, "constellation.db")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()

	schema := `
CREATE TABLE documents (
    id TEXT PRIMARY KEY,
    path TEXT NOT NULL UNIQUE,
    type TEXT NOT NULL,
    title TEXT NOT NULL,
    created TEXT NOT NULL,
    updated TEXT,
    sector TEXT,
    status TEXT,
    content TEXT NOT NULL,
    content_hash TEXT NOT NULL,
    word_count INTEGER,
    line_count INTEGER,
    indexed_at TEXT NOT NULL,
    file_mtime TEXT NOT NULL
);`
	if _, err := db.Exec(schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	seed(db, root)
	return root
}

// writeMemCogdoc writes a cogdoc under root/.cog/mem/<rel> with the given body
// and returns the absolute path.
func writeMemCogdoc(t *testing.T, root, rel, body string) string {
	t.Helper()
	abs := filepath.Join(root, ".cog", "mem", rel)
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(abs, []byte(memCogdocText(body)), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	return abs
}

// memCogdocText is the full file text writeMemCogdoc writes for body.
func memCogdocText(body string) string {
	return "---\nid: x\ntype: note\ntitle: X\ncreated: 2026-01-01\n---\n\n" + body
}

// docHash is the content_hash the indexer stores for a writeMemCogdoc file: the
// SHA-256 of the whole file.
func docHash(body string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(memCogdocText(body))))
}

func insertDoc(t *testing.T, db *sql.DB, id, path, contentHash, fileMtime string) {
	t.Helper()
	_, err := db.Exec(
		`INSERT INTO documents (id, path, type, title, created, content, content_hash, indexed_at, file_mtime)
		 VALUES (?, ?, 'note', 'X', '2026-01-01', 'x', ?, '2026-01-01T00:00:00Z', ?)`,
		id, path, contentHash, fileMtime,
	)
	if err != nil {
		t.Fatalf("insert doc %s: %v", id, err)
	}
}

// TestDriftRepair_MtimeDrift: a mem cogdoc whose on-disk mtime differs from the
// stored mtime is repaired.
func TestDriftRepair_MtimeDrift(t *testing.T) {
	var absPath string
	root := driftFixture(t, func(db *sql.DB, root string) {
		absPath = writeMemCogdoc(t, root, "semantic/drifted.cog.md", "body content")
		// Stored mtime deliberately in the past → differs from the fresh file.
		insertDoc(t, db, "drifted", absPath, docHash("body content"), "2020-01-01T00:00:00Z")
	})

	idx := &recordingIndexer{}
	withRepairIndexer(t, idx)

	searchMemoryFTSDriftRepair(root)

	calls := idx.got()
	if len(calls) != 1 || calls[0] != absPath {
		t.Fatalf("expected exactly one repair of %s, got %v", absPath, calls)
	}
}

// TestDriftRepair_ScopedToMemCorpus: a drifted row OUTSIDE .cog/mem/ must NOT be
// sampled or repaired (symmetric with the mem_watcher scope).
func TestDriftRepair_ScopedToMemCorpus(t *testing.T) {
	root := driftFixture(t, func(db *sql.DB, root string) {
		// A real file outside the mem corpus, with a stale stored mtime.
		outsideDir := filepath.Join(root, ".cog", "sessions")
		if err := os.MkdirAll(outsideDir, 0o755); err != nil {
			t.Fatalf("mkdir sessions: %v", err)
		}
		outside := filepath.Join(outsideDir, "conv.cog.md")
		if err := os.WriteFile(outside, []byte("session body"), 0o644); err != nil {
			t.Fatalf("write outside: %v", err)
		}
		insertDoc(t, db, "conv", outside, "hash", "2020-01-01T00:00:00Z")
	})

	idx := &recordingIndexer{}
	withRepairIndexer(t, idx)

	searchMemoryFTSDriftRepair(root)

	if calls := idx.got(); len(calls) != 0 {
		t.Fatalf("expected no repair for out-of-corpus row, got %v", calls)
	}
}

// TestDriftRepair_EqualSecondContentChanged: mtime string matches (same second)
// but content changed → content-hash tiebreak must detect drift and repair.
func TestDriftRepair_EqualSecondContentChanged(t *testing.T) {
	var absPath string
	root := driftFixture(t, func(db *sql.DB, root string) {
		absPath = writeMemCogdoc(t, root, "semantic/samesecond.cog.md", "NEW content now")
		info, err := os.Stat(absPath)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		// Store the file's actual current mtime (so mtime strings match), but an
		// OLD content hash (content changed within the same second).
		storedMtime := info.ModTime().Format(time.RFC3339)
		insertDoc(t, db, "samesecond", absPath, docHash("OLD content before"), storedMtime)
	})

	idx := &recordingIndexer{}
	withRepairIndexer(t, idx)

	searchMemoryFTSDriftRepair(root)

	calls := idx.got()
	if len(calls) != 1 || calls[0] != absPath {
		t.Fatalf("expected content-hash tiebreak to repair %s, got %v", absPath, calls)
	}
}

// TestDriftRepair_EqualSecondContentUnchanged: mtime string matches AND content
// hash matches → no repair (no false positive from the tiebreak).
func TestDriftRepair_EqualSecondContentUnchanged(t *testing.T) {
	root := driftFixture(t, func(db *sql.DB, root string) {
		abs := writeMemCogdoc(t, root, "semantic/clean.cog.md", "stable body")
		info, err := os.Stat(abs)
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		storedMtime := info.ModTime().Format(time.RFC3339)
		insertDoc(t, db, "clean", abs, docHash("stable body"), storedMtime)
	})

	idx := &recordingIndexer{}
	withRepairIndexer(t, idx)

	searchMemoryFTSDriftRepair(root)

	if calls := idx.got(); len(calls) != 0 {
		t.Fatalf("expected no repair for unchanged doc, got %v", calls)
	}
}

// TestDriftRepair_WidespreadSkipsInline: more than the wide threshold of drifted
// rows → the function logs and returns without repairing the bulk.
func TestDriftRepair_WidespreadSkipsInline(t *testing.T) {
	root := driftFixture(t, func(db *sql.DB, root string) {
		for i := 0; i < 15; i++ { // > wideThresh (10)
			rel := fmt.Sprintf("semantic/wide-%02d.cog.md", i)
			abs := writeMemCogdoc(t, root, rel, fmt.Sprintf("body %d", i))
			insertDoc(t, db, fmt.Sprintf("wide-%02d", i), abs, docHash("stale"), "2020-01-01T00:00:00Z")
		}
	})

	idx := &recordingIndexer{}
	withRepairIndexer(t, idx)

	searchMemoryFTSDriftRepair(root)

	if calls := idx.got(); len(calls) != 0 {
		t.Fatalf("expected no inline repair when drift is widespread, got %d calls", len(calls))
	}
}

// TestDriftRepair_NoIndexerIsNoOp: with no wired indexer the function returns
// silently and does not panic even when the DB is absent.
func TestDriftRepair_NoIndexerIsNoOp(t *testing.T) {
	withRepairIndexer(t, nil)
	// A workspace with no DB at all.
	searchMemoryFTSDriftRepair(t.TempDir())
}

// withExtraCogdocRootsFunc swaps the package-level ExtraCogdocRootsFunc for
// the duration of a test and restores it afterward. Tests using this must NOT
// run in parallel (the var is package-global).
func withExtraCogdocRootsFunc(t *testing.T, fn func(string) []string) {
	t.Helper()
	prev := ExtraCogdocRootsFunc
	ExtraCogdocRootsFunc = fn
	t.Cleanup(func() { ExtraCogdocRootsFunc = prev })
}

// TestDriftRepair_WidenedRootRepaired: a drifted row under an extra
// cogdocs.yaml-declared root (outside .cog/mem/) IS sampled and repaired when
// ExtraCogdocRootsFunc reports that root — symmetric with mem_watcher's live
// coverage of the same roots (boot.go).
func TestDriftRepair_WidenedRootRepaired(t *testing.T) {
	var absPath string
	var extraRoot string
	root := driftFixture(t, func(db *sql.DB, root string) {
		extraRoot = filepath.Join(root, "architecture")
		if err := os.MkdirAll(filepath.Join(extraRoot, "adrs"), 0o755); err != nil {
			t.Fatalf("mkdir architecture: %v", err)
		}
		absPath = filepath.Join(extraRoot, "adrs", "001-foo.cog.md")
		content := "---\nid: foo\ntype: adr\ntitle: Foo\ncreated: 2026-01-01\n---\n\nbody content"
		if err := os.WriteFile(absPath, []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		// Stored mtime deliberately in the past → differs from the fresh file.
		insertDoc(t, db, "foo", absPath, docHash("body content"), "2020-01-01T00:00:00Z")
	})

	idx := &recordingIndexer{}
	withRepairIndexer(t, idx)
	withExtraCogdocRootsFunc(t, func(workspaceRoot string) []string {
		return []string{filepath.Join(workspaceRoot, "architecture")}
	})

	searchMemoryFTSDriftRepair(root)

	calls := idx.got()
	if len(calls) != 1 || calls[0] != absPath {
		t.Fatalf("expected exactly one repair of %s (under widened root %s), got %v", absPath, extraRoot, calls)
	}
}

// TestDriftRepair_ScopedToMemCorpus_WithNilExtraRootsFunc: a drifted row
// outside .cog/mem/ is still NOT repaired when ExtraCogdocRootsFunc is nil
// (degraded mode, e.g. test/CLI paths where cmd/cogos's wiring did not run) —
// widening the scope is opt-in, not automatic.
func TestDriftRepair_ScopedToMemCorpus_WithNilExtraRootsFunc(t *testing.T) {
	root := driftFixture(t, func(db *sql.DB, root string) {
		outsideDir := filepath.Join(root, "architecture")
		if err := os.MkdirAll(outsideDir, 0o755); err != nil {
			t.Fatalf("mkdir architecture: %v", err)
		}
		outside := filepath.Join(outsideDir, "adr.cog.md")
		if err := os.WriteFile(outside, []byte("adr body"), 0o644); err != nil {
			t.Fatalf("write outside: %v", err)
		}
		insertDoc(t, db, "adr", outside, "hash", "2020-01-01T00:00:00Z")
	})

	idx := &recordingIndexer{}
	withRepairIndexer(t, idx)
	withExtraCogdocRootsFunc(t, nil)

	searchMemoryFTSDriftRepair(root)

	if calls := idx.got(); len(calls) != 0 {
		t.Fatalf("expected no repair for out-of-scope row with nil ExtraCogdocRootsFunc, got %v", calls)
	}
}

// TestDriftRepair_AgreesWithIndexer runs drift repair over rows the real indexer
// wrote. The other tests store a hash of their own making, so they cannot notice
// the indexer's hash rule changing. Unchanged files must not count as drift, even
// with more of them than the widespread threshold, and a same-second edit to the
// frontmatter alone must be repaired.
func TestDriftRepair_AgreesWithIndexer(t *testing.T) {
	root := t.TempDir()
	c, err := constellation.Open(root)
	if err != nil {
		t.Fatalf("open constellation: %v", err)
	}
	defer c.Close()

	write := func(i int, title string, mtime time.Time) string {
		t.Helper()
		abs := filepath.Join(root, ".cog", "mem", "semantic", fmt.Sprintf("doc-%02d.cog.md", i))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		text := fmt.Sprintf("---\nid: doc-%02d\ntype: note\ntitle: %s\ncreated: 2026-01-01\n---\n\nbody %d\n", i, title, i)
		if err := os.WriteFile(abs, []byte(text), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := os.Chtimes(abs, mtime, mtime); err != nil {
			t.Fatalf("chtimes: %v", err)
		}
		return abs
	}

	mtime := time.Date(2026, 1, 1, 12, 0, 0, 0, time.Local)
	const docs = 15 // > wideThresh (10)
	for i := 0; i < docs; i++ {
		if err := c.IndexFile(write(i, "Before", mtime)); err != nil {
			t.Fatalf("index doc %d: %v", i, err)
		}
	}

	idx := &recordingIndexer{}
	withRepairIndexer(t, idx)

	searchMemoryFTSDriftRepair(root)
	if calls := idx.got(); len(calls) != 0 {
		t.Fatalf("unchanged indexed docs read as drifted: %v", calls)
	}

	edited := write(3, "After", mtime)
	searchMemoryFTSDriftRepair(root)
	if calls := idx.got(); len(calls) != 1 || calls[0] != edited {
		t.Fatalf("expected one repair of %s, got %v", edited, calls)
	}
}
