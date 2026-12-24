package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Amendment 1 §5.6: every importer write carries its attempt id, a rollback
// retires every unit the attempt wrote, and a later attempt refuses to start
// while another attempt's units are live.

const (
	attA = "a1a1a1a1" // synthetic attempt ids, lowercase hex
	attB = "b2b2b2b2"
	// The room shared by the synthetic bindings below.
	retireRoom = "a1b2c3"
)

// importAttempt imports one binding under an attempt and fails the test on error.
func importAttempt(t *testing.T, st *ConnectorBindingStore, id, attempt, room string, lastUsed time.Time) *ConnectorBinding {
	t.Helper()
	b, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash(id), Room: room, Client: tbClient,
		Session: "seat-1", BoardHash: "c6882931cbf8cf75", Attempt: attempt, LastUsedAt: lastUsed})
	if err != nil {
		t.Fatalf("import %s under %q: %v", id, attempt, err)
	}
	return b
}

func readBindingsLedger(t *testing.T, root string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, ".cog", "ledger", connectorBindingsLedgerSession, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// The hazard and its fix, end to end: attempt A writes three bindings and is
// rolled back; the restart replays the ledger; attempt B then imports with
// no stale copy served.
func TestConnectorBindings_RollbackRetireThenRetry(t *testing.T) {
	root := t.TempDir()
	st, clk := newTestBindingStore(t, root)
	now := clk.now()
	const x, y, z = "CW-0A0A", "CW-0B0B", "CW-0C0C"

	for _, id := range []string{x, y, z} {
		importAttempt(t, st, id, attA, retireRoom, now.Add(-time.Hour))
	}
	// The hazard: while A is live, B sees 3 stale units and cannot import X.
	if got := st.StaleUnits(attB); got != 3 {
		t.Fatalf("before retire: StaleUnits(B) = %d, want 3", got)
	}
	if _, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash(x), Room: "d4e5f6", Client: tbClient,
		Attempt: attB, LastUsedAt: now}); !errors.Is(err, ErrConnectorBindingStaleAttempt) {
		t.Fatalf("before retire: import of X under B: %v, want ErrConnectorBindingStaleAttempt", err)
	}

	// Roll A back.
	if n, err := st.RetireAttempt(attA); n != 3 || err != nil {
		t.Fatalf("RetireAttempt(A) = %d, %v; want 3, nil", n, err)
	}

	// Restart from the ledger, with the clock unchanged.
	re, err := rebuildConnectorBindingStoreAt(root, testBindingHMACKey, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	re.now = clk.now
	for _, id := range []string{x, y, z} {
		if _, err := re.Resolve(id, tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
			t.Fatalf("after restart: Resolve(%s) = %v, want unknown", id, err)
		}
		if _, err := re.Touch(id, tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
			t.Fatalf("after restart: Touch(%s) = %v, want unknown", id, err)
		}
	}
	if got := re.StaleUnits(attB); got != 0 {
		t.Fatalf("after restart: StaleUnits(B) = %d, want 0", got)
	}

	// Attempt B imports X with a new room and a later last use, and Y with
	// the same room and last use as before. It does not import Z.
	xLastUsed := now.Add(-10 * time.Minute)
	importAttempt(t, re, x, attB, "d4e5f6", xLastUsed)
	importAttempt(t, re, y, attB, retireRoom, now.Add(-time.Hour))

	checkB := func(label string, s *ConnectorBindingStore) {
		t.Helper()
		bx, err := s.Resolve(x, tbOAuth)
		if err != nil {
			t.Fatalf("%s: Resolve(X): %v", label, err)
		}
		if bx.Room != "d4e5f6" {
			t.Fatalf("%s: X resolves to room %q, want B's d4e5f6", label, bx.Room)
		}
		if want := xLastUsed.Add(ConnectorBindingTTL); !bx.ExpiresAt().Equal(want) {
			t.Fatalf("%s: X expires %v, want B's %v", label, bx.ExpiresAt(), want)
		}
		by, err := s.Resolve(y, tbOAuth)
		if err != nil {
			t.Fatalf("%s: Resolve(Y): %v", label, err)
		}
		if by.Room != retireRoom {
			t.Fatalf("%s: Y resolves to room %q, want %q", label, by.Room, retireRoom)
		}
		if _, err := s.Resolve(z, tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
			t.Fatalf("%s: Z: %v, want unknown", label, err)
		}
	}
	checkB("after B's imports", re)

	// A second restart gives the same answers.
	re2, err := rebuildConnectorBindingStoreAt(root, testBindingHMACKey, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	re2.now = clk.now
	checkB("after second restart", re2)
	if got := re2.StaleUnits(attB); got != 0 {
		t.Fatalf("after second restart: StaleUnits(B) = %d, want 0", got)
	}
}

// Retire is write-ahead: when the append fails, nothing changes in memory.
func TestConnectorBindings_RetireIsWriteAhead(t *testing.T) {
	st, clk := newTestBindingStore(t, t.TempDir())
	importAttempt(t, st, "CW-0A0A", attA, retireRoom, clk.now())
	importAttempt(t, st, "CW-0B0B", attA, retireRoom, clk.now())
	st.appendEvent = func(string, string, *EventEnvelope) error { return errors.New("disk full") }

	n, err := st.RetireAttempt(attA)
	if !errors.Is(err, ErrConnectorBindingsLedgerAppendFailed) || n != 0 {
		t.Fatalf("RetireAttempt with a failing ledger = %d, %v; want 0 and ErrConnectorBindingsLedgerAppendFailed", n, err)
	}
	for _, id := range []string{"CW-0A0A", "CW-0B0B"} {
		if _, err := st.Resolve(id, tbOAuth); err != nil {
			t.Fatalf("%s no longer resolves after a failed retire: %v", id, err)
		}
	}
	if got := st.StaleUnits(attB); got != 2 {
		t.Fatalf("StaleUnits(B) = %d after a failed retire, want 2", got)
	}
	// A is not retired: its own import still returns the held row.
	if _, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash("CW-0A0A"), Room: retireRoom, Client: tbClient,
		Attempt: attA, LastUsedAt: clk.now()}); err != nil {
		t.Fatalf("same-attempt import after a failed retire: %v", err)
	}
}

// Retire is idempotent and writes exactly one ledger event; the retirement
// survives a restart, so a second retire after the rebuild writes nothing.
func TestConnectorBindings_RetireIdempotentSingleEvent(t *testing.T) {
	root := t.TempDir()
	st, clk := newTestBindingStore(t, root)
	importAttempt(t, st, "CW-0A0A", attA, retireRoom, clk.now())
	importAttempt(t, st, "CW-0B0B", attA, retireRoom, clk.now())

	if n, err := st.RetireAttempt(attA); n != 2 || err != nil {
		t.Fatalf("first retire = %d, %v; want 2, nil", n, err)
	}
	if n, err := st.RetireAttempt(attA); n != 0 || err != nil {
		t.Fatalf("second retire = %d, %v; want 0, nil", n, err)
	}
	if c := strings.Count(readBindingsLedger(t, root), "connector.binding.attempt_retired"); c != 1 {
		t.Fatalf("%d retire events in the ledger, want exactly 1", c)
	}

	re, err := rebuildConnectorBindingStoreAt(root, testBindingHMACKey, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	re.now = clk.now
	if n, err := re.RetireAttempt(attA); n != 0 || err != nil {
		t.Fatalf("retire after rebuild = %d, %v; want 0, nil", n, err)
	}
	if c := strings.Count(readBindingsLedger(t, root), "connector.binding.attempt_retired"); c != 1 {
		t.Fatalf("%d retire events after a rebuild-and-retire, want 1", c)
	}
}

// A retired attempt can never import again, before or after a restart.
func TestConnectorBindings_RetiredAttemptCannotImport(t *testing.T) {
	root := t.TempDir()
	st, clk := newTestBindingStore(t, root)
	importAttempt(t, st, "CW-0A0A", attA, retireRoom, clk.now())
	if _, err := st.RetireAttempt(attA); err != nil {
		t.Fatal(err)
	}
	importsBefore := strings.Count(readBindingsLedger(t, root), "connector.binding.imported")

	attemptImport := func(s *ConnectorBindingStore, id string) error {
		_, err := s.Import(ConnectorBindingImport{IDHash: s.IDHash(id), Room: retireRoom, Client: tbClient,
			Attempt: attA, LastUsedAt: clk.now()})
		return err
	}
	if err := attemptImport(st, "CW-0A0A"); !errors.Is(err, ErrConnectorBindingAttemptRetired) {
		t.Fatalf("re-import of a retired row: %v, want ErrConnectorBindingAttemptRetired", err)
	}
	if err := attemptImport(st, "CW-0B0B"); !errors.Is(err, ErrConnectorBindingAttemptRetired) {
		t.Fatalf("new row under a retired attempt: %v, want ErrConnectorBindingAttemptRetired", err)
	}
	// The retired check comes before the expiry check: a row that would also
	// be expired still gets the retired error, not ErrConnectorBindingExpired.
	_, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash("CW-0D0D"), Room: retireRoom, Client: tbClient,
		Attempt: attA, LastUsedAt: clk.now().Add(-25 * time.Hour)})
	if !errors.Is(err, ErrConnectorBindingAttemptRetired) || errors.Is(err, ErrConnectorBindingExpired) {
		t.Fatalf("expired row under a retired attempt: %v, want ErrConnectorBindingAttemptRetired", err)
	}

	re, err := rebuildConnectorBindingStoreAt(root, testBindingHMACKey, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	re.now = clk.now
	if err := attemptImport(re, "CW-0B0B"); !errors.Is(err, ErrConnectorBindingAttemptRetired) {
		t.Fatalf("after rebuild: %v, want ErrConnectorBindingAttemptRetired", err)
	}
	if n := strings.Count(readBindingsLedger(t, root), "connector.binding.imported"); n != importsBefore {
		t.Fatalf("refused imports wrote the ledger: %d import events, want %d", n, importsBefore)
	}
}

// Replay ignores an import that names an attempt already retired in the log
// (a log written outside the store's own checks must still not revive it).
func TestConnectorBindings_ReplayIgnoresImportAfterRetire(t *testing.T) {
	root := t.TempDir()
	st, clk := newTestBindingStore(t, root)
	importAttempt(t, st, "CW-0A0A", attA, retireRoom, clk.now())
	if _, err := st.RetireAttempt(attA); err != nil {
		t.Fatal(err)
	}
	// Append an import tagged with the retired attempt, bypassing Import.
	late := &ConnectorBinding{IDHash: st.IDHash("CW-0C0C"), Room: retireRoom, Client: tbClient,
		Attempt: attA, CreatedAt: clk.now(), LastUsedAt: clk.now()}
	if err := st.appendLocked("connector.binding.imported", bindingData(late), clk.now()); err != nil {
		t.Fatal(err)
	}

	re, err := rebuildConnectorBindingStoreAt(root, testBindingHMACKey, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	re.now = clk.now
	if _, err := re.Resolve("CW-0C0C", tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
		t.Fatalf("replayed import under a retired attempt resolved: %v", err)
	}
	if re.Len() != 0 {
		t.Fatalf("replay holds %d rows, want 0", re.Len())
	}
}

// Attempt ids are validated: retire refuses empty and malformed ids, and
// Import refuses a malformed one.
func TestConnectorBindings_AttemptValidation(t *testing.T) {
	st, clk := newTestBindingStore(t, "")
	for _, bad := range []string{"", "A1B2C3D4", "abc123", "xyz12345", "a1b2c3d4 ", "g1b2c3d4", strings.Repeat("a", 65)} {
		if _, err := st.RetireAttempt(bad); !errors.Is(err, ErrConnectorBindingAttemptInvalid) {
			t.Errorf("RetireAttempt(%q) = %v, want ErrConnectorBindingAttemptInvalid", bad, err)
		}
	}
	if _, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash("CW-0A0A"), Room: retireRoom,
		Attempt: "A1B2C3D4", LastUsedAt: clk.now()}); err == nil {
		t.Error("Import accepted an upper-case attempt id")
	}
	if _, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash("CW-0A0A"), Room: retireRoom,
		Attempt: "abc", LastUsedAt: clk.now()}); err == nil {
		t.Error("Import accepted a too-short attempt id")
	}
	// The empty attempt is still accepted by Import (existing callers).
	if _, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash("CW-0A0A"), Room: retireRoom,
		LastUsedAt: clk.now()}); err != nil {
		t.Errorf("Import with no attempt: %v", err)
	}
}

// Rows of other attempts and untagged rows are untouched by a retire.
func TestConnectorBindings_RetireLeavesOtherRowsAlone(t *testing.T) {
	st, clk := newTestBindingStore(t, t.TempDir())
	now := clk.now()
	importAttempt(t, st, "CW-0A0A", attA, retireRoom, now)
	importAttempt(t, st, "CW-0B0B", attB, retireRoom, now)
	if _, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash("CW-0C0C"), Room: retireRoom, Client: tbClient,
		LastUsedAt: now}); err != nil {
		t.Fatal(err)
	}

	if n, err := st.RetireAttempt(attA); n != 1 || err != nil {
		t.Fatalf("retire A = %d, %v; want 1, nil", n, err)
	}
	for _, id := range []string{"CW-0B0B", "CW-0C0C"} {
		if _, err := st.Resolve(id, tbOAuth); err != nil {
			t.Fatalf("%s was touched by the retire of A: %v", id, err)
		}
	}
	if got := st.StaleUnits(attB); got != 1 {
		t.Errorf("StaleUnits(B) = %d, want 1 (the untagged row)", got)
	}
	if got := st.LiveByAttempt(); len(got) != 2 || got[attB] != 1 || got[""] != 1 {
		t.Errorf("LiveByAttempt = %v, want map[%s:1 :1]", got, attB)
	}
}

// StaleUnits counts only live rows: an expired row of another attempt is
// not stale, and an untagged row is stale against any non-empty attempt.
func TestConnectorBindings_StaleUnitsCountsLiveOnly(t *testing.T) {
	st, clk := newTestBindingStore(t, t.TempDir())
	now := clk.now()
	importAttempt(t, st, "CW-0A0A", attA, retireRoom, now)
	importAttempt(t, st, "CW-0C0C", attA, retireRoom, now.Add(-23*time.Hour))
	if _, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash("CW-0B0B"), Room: retireRoom, Client: tbClient,
		LastUsedAt: now}); err != nil {
		t.Fatal(err)
	}
	clk.advance(2 * time.Hour) // CW-0C0C is now idle 25 h: expired

	if got := st.StaleUnits(attB); got != 2 {
		t.Errorf("StaleUnits(B) = %d, want 2 (live A row and live untagged row)", got)
	}
	if got := st.StaleUnits(attA); got != 1 {
		t.Errorf("StaleUnits(A) = %d, want 1 (the live untagged row)", got)
	}
	if got := st.LiveByAttempt(); len(got) != 2 || got[attA] != 1 || got[""] != 1 {
		t.Errorf("LiveByAttempt = %v, want map[%s:1 :1]", got, attA)
	}
}

// A touch persisted before its attempt was retired does not revive the row
// on rebuild.
func TestConnectorBindings_TouchBeforeRetireDoesNotRevive(t *testing.T) {
	root := t.TempDir()
	st, clk := newTestBindingStore(t, root)
	importAttempt(t, st, "CW-0A0A", attA, retireRoom, clk.now().Add(-time.Hour))
	clk.advance(10 * time.Minute)
	if _, err := st.Touch("CW-0A0A", tbOAuth); err != nil { // persisted: past the 5-min interval
		t.Fatal(err)
	}
	if c := strings.Count(readBindingsLedger(t, root), "connector.binding.touched"); c != 1 {
		t.Fatalf("%d touch events, want 1", c)
	}
	if _, err := st.RetireAttempt(attA); err != nil {
		t.Fatal(err)
	}

	re, err := rebuildConnectorBindingStoreAt(root, testBindingHMACKey, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	re.now = clk.now
	if _, err := re.Resolve("CW-0A0A", tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
		t.Fatalf("a touched-then-retired row came back on rebuild: %v", err)
	}
}

// The retire event carries the attempt and a count, never a raw binding id.
func TestConnectorBindings_RetireLedgerHoldsNoRawID(t *testing.T) {
	root := t.TempDir()
	st, clk := newTestBindingStore(t, root)
	ids := []string{"CW-1A2B", "CW-00FF"}
	for _, id := range ids {
		importAttempt(t, st, id, attA, retireRoom, clk.now())
	}
	if _, err := st.RetireAttempt(attA); err != nil {
		t.Fatal(err)
	}
	raw := readBindingsLedger(t, root)
	if !strings.Contains(raw, "connector.binding.attempt_retired") || !strings.Contains(raw, attA) {
		t.Fatal("the retire event is missing from the ledger")
	}
	for _, id := range append(ids, "1A2B", "00FF") {
		if strings.Contains(raw, id) {
			t.Fatalf("the ledger holds the raw binding id %q", id)
		}
	}
}

// A touch does not change a row's attempt tag: the tag survives the slide,
// so the row is still counted under its attempt and retired with it.
func TestConnectorBindings_TouchKeepsAttemptTag(t *testing.T) {
	st, clk := newTestBindingStore(t, t.TempDir())
	importAttempt(t, st, "CW-0A0A", attA, retireRoom, clk.now())
	clk.advance(10 * time.Minute)
	if _, err := st.Touch("CW-0A0A", tbOAuth); err != nil {
		t.Fatalf("touch: %v", err)
	}
	if got := st.LiveByAttempt()[attA]; got != 1 {
		t.Fatalf("LiveByAttempt()[A] = %d after a touch, want 1", got)
	}
	if n, err := st.RetireAttempt(attA); n != 1 || err != nil {
		t.Fatalf("RetireAttempt(A) = %d, %v; want 1, nil", n, err)
	}
	if _, err := st.Resolve("CW-0A0A", tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
		t.Fatalf("Resolve after retire: %v, want unknown", err)
	}
	if _, err := st.Touch("CW-0A0A", tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
		t.Fatalf("Touch after retire: %v, want unknown", err)
	}
}

// Attempt A's row for X expires; attempt B then imports X with its own room
// and last use. B's row must win, through a replay and through a retire of A.
func TestConnectorBindings_LaterAttemptReplacesExpiredRowAcrossReplay(t *testing.T) {
	root := t.TempDir()
	st, clk := newTestBindingStore(t, root)
	const x = "CW-0A0A"
	importAttempt(t, st, x, attA, retireRoom, clk.now().Add(-time.Hour))
	clk.advance(25 * time.Hour) // A's row is now expired
	bLast := clk.now()
	importAttempt(t, st, x, attB, "d4e5f6", bLast)

	check := func(label string, s *ConnectorBindingStore) {
		t.Helper()
		b, err := s.Resolve(x, tbOAuth)
		if err != nil {
			t.Fatalf("%s: Resolve(X): %v", label, err)
		}
		if b.Room != "d4e5f6" {
			t.Fatalf("%s: X resolves to room %q, want B's d4e5f6", label, b.Room)
		}
		if want := bLast.Add(ConnectorBindingTTL); !b.ExpiresAt().Equal(want) {
			t.Fatalf("%s: X expires %v, want B's %v", label, b.ExpiresAt(), want)
		}
	}
	check("after B's import", st)

	re, err := rebuildConnectorBindingStoreAt(root, testBindingHMACKey, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	check("after rebuild", re)

	if n, err := re.RetireAttempt(attA); n != 0 || err != nil {
		t.Fatalf("RetireAttempt(A) = %d, %v; want 0 (A's row was replaced), nil", n, err)
	}
	check("after retire of A", re)
	if got := re.LiveByAttempt(); len(got) != 1 || got[attB] != 1 {
		t.Fatalf("LiveByAttempt after retire of A = %v, want only B:1", got)
	}

	re2, err := rebuildConnectorBindingStoreAt(root, testBindingHMACKey, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	check("after retire and rebuild", re2)
	if got := re2.LiveByAttempt(); len(got) != 1 || got[attB] != 1 {
		t.Fatalf("LiveByAttempt after retire and rebuild = %v, want only B:1", got)
	}
}

// A live row of another attempt refuses an import under a new attempt, and
// an untagged import over it, with no write and no change to the row.
func TestConnectorBindings_ImportRefusedWhileOtherAttemptLive(t *testing.T) {
	root := t.TempDir()
	st, clk := newTestBindingStore(t, root)
	const x = "CW-0A0A"
	importAttempt(t, st, x, attA, retireRoom, clk.now())
	linesBefore := strings.Count(readBindingsLedger(t, root), "\n")

	if _, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash(x), Room: "d4e5f6", Client: tbClient,
		Attempt: attB, LastUsedAt: clk.now()}); !errors.Is(err, ErrConnectorBindingStaleAttempt) {
		t.Fatalf("import of X under B: %v, want ErrConnectorBindingStaleAttempt", err)
	}
	if _, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash(x), Room: "d4e5f6", Client: tbClient,
		LastUsedAt: clk.now()}); !errors.Is(err, ErrConnectorBindingStaleAttempt) {
		t.Fatalf("untagged import of X over A's live row: %v, want ErrConnectorBindingStaleAttempt", err)
	}
	if n := strings.Count(readBindingsLedger(t, root), "\n"); n != linesBefore {
		t.Fatalf("refused imports appended %d ledger lines, want 0", n-linesBefore)
	}
	b, err := st.Resolve(x, tbOAuth)
	if err != nil {
		t.Fatalf("Resolve(X): %v", err)
	}
	if b.Room != retireRoom || b.Attempt != attA {
		t.Fatalf("X = room %q attempt %q, want room %q attempt %q", b.Room, b.Attempt, retireRoom, attA)
	}
}

// RetireUntagged removes the untagged rows (live or expired) and nothing else,
// survives a rebuild, and does not block later untagged imports.
func TestConnectorBindings_RetireUntagged(t *testing.T) {
	root := t.TempDir()
	st, clk := newTestBindingStore(t, root)
	now := clk.now()
	const u1, u2, a1 = "CW-0A0A", "CW-0B0B", "CW-0C0C"
	untagged := func(s *ConnectorBindingStore, id string) {
		t.Helper()
		if _, err := s.Import(ConnectorBindingImport{IDHash: s.IDHash(id), Room: retireRoom, Client: tbClient,
			LastUsedAt: clk.now()}); err != nil {
			t.Fatalf("untagged import of %s: %v", id, err)
		}
	}
	untagged(st, u1)
	untagged(st, u2)
	importAttempt(t, st, a1, attA, retireRoom, now)
	if got := st.StaleUnits(attB); got != 3 {
		t.Fatalf("before: StaleUnits(B) = %d, want 3", got)
	}

	if n, err := st.RetireUntagged(); n != 2 || err != nil {
		t.Fatalf("RetireUntagged = %d, %v; want 2, nil", n, err)
	}
	if got := st.StaleUnits(attB); got != 1 {
		t.Fatalf("after: StaleUnits(B) = %d, want 1", got)
	}
	if _, err := st.Resolve(a1, tbOAuth); err != nil {
		t.Fatalf("A's row no longer resolves: %v", err)
	}
	if _, err := st.Resolve(u1, tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
		t.Fatalf("untagged row %s resolves after RetireUntagged: %v", u1, err)
	}

	re, err := rebuildConnectorBindingStoreAt(root, testBindingHMACKey, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	re.now = clk.now
	if got := re.StaleUnits(attB); got != 1 {
		t.Fatalf("after rebuild: StaleUnits(B) = %d, want 1", got)
	}
	if _, err := re.Resolve(a1, tbOAuth); err != nil {
		t.Fatalf("after rebuild: A's row does not resolve: %v", err)
	}
	if _, err := re.Resolve(u2, tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
		t.Fatalf("after rebuild: untagged row %s resolves: %v", u2, err)
	}

	// A new untagged import after the retire succeeds.
	untagged(st, "CW-0D0D")
	if _, err := st.Resolve("CW-0D0D", tbOAuth); err != nil {
		t.Fatalf("new untagged row does not resolve: %v", err)
	}
	if n, err := st.RetireUntagged(); n != 1 || err != nil {
		t.Fatalf("RetireUntagged of the new row = %d, %v; want 1, nil", n, err)
	}

	// With no untagged rows the call appends nothing.
	linesBefore := strings.Count(readBindingsLedger(t, root), "\n")
	if n, err := st.RetireUntagged(); n != 0 || err != nil {
		t.Fatalf("no-op RetireUntagged = %d, %v; want 0, nil", n, err)
	}
	if n := strings.Count(readBindingsLedger(t, root), "\n"); n != linesBefore {
		t.Fatalf("no-op RetireUntagged appended %d ledger lines, want 0", n-linesBefore)
	}
	if c := strings.Count(readBindingsLedger(t, root), "connector.binding.untagged_retired"); c != 2 {
		t.Fatalf("%d untagged_retired events, want 2", c)
	}
}

// RetireUntagged is write-ahead: a failed append leaves the untagged rows in place.
func TestConnectorBindings_RetireUntaggedAppendFailure(t *testing.T) {
	st, clk := newTestBindingStore(t, t.TempDir())
	if _, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash("CW-0A0A"), Room: retireRoom, Client: tbClient,
		LastUsedAt: clk.now()}); err != nil {
		t.Fatal(err)
	}
	st.appendEvent = func(string, string, *EventEnvelope) error { return errors.New("disk full") }

	n, err := st.RetireUntagged()
	if !errors.Is(err, ErrConnectorBindingsLedgerAppendFailed) || n != 0 {
		t.Fatalf("RetireUntagged with a failing ledger = %d, %v; want 0 and ErrConnectorBindingsLedgerAppendFailed", n, err)
	}
	if _, err := st.Resolve("CW-0A0A", tbOAuth); err != nil {
		t.Fatalf("untagged row gone after a failed append: %v", err)
	}
	if got := st.StaleUnits(attB); got != 1 {
		t.Fatalf("StaleUnits(B) = %d after a failed append, want 1", got)
	}
}
