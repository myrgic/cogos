package stageimport

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/engine"
)

// D10: every binding row an import writes carries the attempt's id (nonempty,
// valid for the binding store), and G2 checks it.
func TestEveryImportedBindingIsAttemptTagged(t *testing.T) {
	f := newFixture(t)
	k := newKernel(t)
	im, rep := runImport(t, k, f.load(t), filepath.Join(t.TempDir(), "j.jsonl"), "", Options{TimeShift: time.Since(f.snap)})
	if rep.Attempt == "" {
		t.Fatal("empty attempt id")
	}
	rows, err := im.BindingImports()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("fixture has no bindings")
	}
	for name, in := range rows {
		if in.Attempt != rep.Attempt {
			t.Errorf("binding %s: attempt %q, want %q", name, in.Attempt, rep.Attempt)
		}
	}
	by := k.Bindings.LiveByAttempt()
	if by[""] != 0 {
		t.Errorf("%d untagged live rows after import", by[""])
	}
	if by[rep.Attempt] != rep.Counts["bindings"]["imported"] || by[rep.Attempt] == 0 {
		t.Errorf("live rows of this attempt %d, imported %d", by[rep.Attempt], rep.Counts["bindings"]["imported"])
	}
	g, err := im.Verify()
	if err != nil {
		t.Fatal(err)
	}
	if g.BindingsTagged != g.BindingsValid || g.BindingsStale != 0 || !g.OK() {
		t.Errorf("G2 bindings tagged %d valid %d stale %d ok %v", g.BindingsTagged, g.BindingsValid, g.BindingsStale, g.OK())
	}
}

// D10, the retry with an untagged row: a live row with no attempt (written
// by a caller that does not track attempts, or a pre-#789 ledger) counts as
// stale for every attempt. Rolling back attempt A does not remove it (it was
// never A's), so attempt B is refused before any write. Only RetireUntagged
// clears it, and then B starts.
func TestUntaggedBindingIsStaleAndNotRetiredByAttempt(t *testing.T) {
	f := newFixture(t)
	k := newKernel(t)
	shift := time.Since(f.snap)
	jdir := t.TempDir()
	jA := filepath.Join(jdir, "a.jsonl")
	_, repA := runImport(t, k, f.load(t), jA, "", Options{TimeShift: shift})

	untagged := engine.ConnectorBindingImport{IDHash: strings.Repeat("b", 64), Room: repA.RoomMap["r1"], LastUsedAt: time.Now()}
	if _, err := k.Bindings.Import(untagged); err != nil {
		t.Fatal(err)
	}
	if n := k.Bindings.StaleUnits(repA.Attempt); n != 1 {
		t.Fatalf("untagged row: StaleUnits(A) = %d, want 1 (untagged counts as stale even for A)", n)
	}
	nb, _, err := Rollback(k, jA, repA.Attempt)
	if err != nil || nb != 1 {
		t.Fatalf("rollback A retired %d bindings (%v), want only A's 1", nb, err)
	}
	if by := k.Bindings.LiveByAttempt(); by[""] != 1 {
		t.Fatalf("rollback of A touched the untagged row: %v", by)
	}

	jB := filepath.Join(jdir, "b.jsonl")
	_, before, _ := k.LedgerCounts()
	_, err = NewImporter(k, f.load(t), jB, "", Options{TimeShift: shift, PriorJournals: []string{jA}})
	if !errors.Is(err, ErrStaleGlobalUnits) {
		t.Fatalf("attempt B with an untagged row live = %v, want stale_global_units", err)
	}
	if _, serr := os.Stat(jB); !os.IsNotExist(serr) {
		t.Fatal("refused attempt B created its journal")
	}
	if _, after, _ := k.LedgerCounts(); after != before {
		t.Fatalf("refused attempt B wrote %d ledger events", after-before)
	}

	if n, err := k.Bindings.RetireUntagged(); err != nil || n != 1 {
		t.Fatalf("RetireUntagged = %d %v", n, err)
	}
	imB, repB := runImport(t, k, f.load(t), jB, "", Options{TimeShift: shift, PriorJournals: []string{jA}})
	g, err := imB.Verify()
	if err != nil {
		t.Fatal(err)
	}
	if !g.OK() || g.BindingsStale != 0 || k.Bindings.LiveByAttempt()[repB.Attempt] != 1 {
		t.Fatalf("attempt B after RetireUntagged: ok %v stale %d by %v", g.OK(), g.BindingsStale, k.Bindings.LiveByAttempt())
	}
}

// A malformed attempt id is refused at construction (review round 2), before
// the journal or any store is written, not in the bindings phase.
func TestMalformedAttemptRefusedUpFront(t *testing.T) {
	f := newFixture(t)
	k := newKernel(t)
	j := filepath.Join(t.TempDir(), "j.jsonl")
	_, before, _ := k.LedgerCounts()
	for _, bad := range []string{"ZZ", "abc", "ABCDEF12", strings.Repeat("a", 65)} {
		if _, err := NewImporter(k, f.load(t), j, bad, Options{}); err == nil {
			t.Errorf("attempt %q accepted", bad)
		}
	}
	if _, err := os.Stat(j); !os.IsNotExist(err) {
		t.Error("a refused attempt created its journal")
	}
	if _, after, _ := k.LedgerCounts(); after != before {
		t.Errorf("refused attempts wrote %d ledger events", after-before)
	}
}

// D9, hardened after review: the importer's view cannot be type-asserted back
// to anything that returns legacy bytes or writes the bag.
func TestStageImportMetaViewHidesLegacy(t *testing.T) {
	k := newKernel(t)
	var v any = k.Meta
	if _, ok := v.(interface {
		Legacy(string, string) ([]byte, bool, error)
	}); ok {
		t.Error("the importer's view exposes Legacy by type assertion")
	}
	if _, ok := v.(interface {
		SetLegacy(string, string, []byte, string, string) error
	}); ok {
		t.Error("the importer's view exposes SetLegacy by type assertion")
	}
	if _, ok := v.(interface {
		Get(string) (engine.RoomMeta, error)
	}); ok {
		t.Error("the importer's view exposes Get by type assertion")
	}
}
