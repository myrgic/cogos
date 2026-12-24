package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Amendment 1 §6: the kernel's CW- binding table, with Python's sliding
// 24-hour idle expiry (mcp_connector.py _live_binding / _touch_binding).

var testBindingHMACKey = []byte("synthetic-binding-hmac-key-0123456789")

type bindingClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *bindingClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *bindingClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestBindingStore(t *testing.T, root string) (*ConnectorBindingStore, *bindingClock) {
	t.Helper()
	st, err := NewConnectorBindingStore(root, testBindingHMACKey)
	if err != nil {
		t.Fatal(err)
	}
	clk := &bindingClock{t: time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)}
	st.now = clk.now
	return st, clk
}

const (
	tbID     = "CW-1A2B"
	tbClient = "https://claude.ai/oauth/claude-code-client-metadata"
)

var tbOAuth = ConnectorBindingCaller{} // any non-guest door

func importBinding(t *testing.T, st *ConnectorBindingStore, id string, lastUsed time.Time) *ConnectorBinding {
	t.Helper()
	b, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash(id), Room: "a1b2c3", Client: tbClient,
		Session: "seat-1", BoardHash: "c6882931cbf8cf75", LastUsedAt: lastUsed})
	if err != nil {
		t.Fatalf("import %s: %v", id, err)
	}
	return b
}

// The brief's core case: imported with 2 hours left on its clock, used once,
// it then has a full 24 hours left from the moment of use. A fixed expiry
// (from import, or from Python's ts) would leave it about 2 hours.
func TestConnectorBindings_SlidingNotFixed(t *testing.T) {
	st, clk := newTestBindingStore(t, "")
	now := clk.now()
	b := importBinding(t, st, tbID, now.Add(-22*time.Hour)) // 2 h left
	if left := b.ExpiresAt().Sub(now); left != 2*time.Hour {
		t.Fatalf("imported with %v left, want exactly 2h (the expiry it had on Python, carried over)", left)
	}

	clk.advance(90 * time.Minute) // 30 min left
	if _, err := st.Resolve(tbID, tbOAuth); err != nil {
		t.Fatalf("resolve with 30 min left: %v", err)
	}
	used, err := st.Touch(tbID, tbOAuth)
	if err != nil {
		t.Fatalf("touch: %v", err)
	}
	if left := used.ExpiresAt().Sub(clk.now()); left != ConnectorBindingTTL {
		t.Fatalf("after one use %v left, want a full %v from the use", left, ConnectorBindingTTL)
	}

	// Past the ORIGINAL expiry (import + 2h) it still answers: the window slid.
	clk.advance(3 * time.Hour)
	if _, err := st.Resolve(tbID, tbOAuth); err != nil {
		t.Fatalf("past the original expiry, after a use: %v (expiry did not slide)", err)
	}
	// And 24 h after the last use (plus a tick) it lapses.
	clk.advance(21*time.Hour + time.Nanosecond)
	if _, err := st.Resolve(tbID, tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
		t.Fatalf("24h+ idle after the last use: err=%v, want unknown", err)
	}
}

// Every use keeps it alive indefinitely; only idleness ends it.
func TestConnectorBindings_RepeatedUseNeverLapses(t *testing.T) {
	st, clk := newTestBindingStore(t, "")
	importBinding(t, st, tbID, clk.now())
	for day := 0; day < 7; day++ {
		clk.advance(23 * time.Hour)
		if _, err := st.Touch(tbID, tbOAuth); err != nil {
			t.Fatalf("day %d: %v", day, err)
		}
	}
	if _, err := st.Resolve(tbID, tbOAuth); err != nil {
		t.Fatalf("after a week of daily use: %v", err)
	}
}

// Python's boundary: refused only when idle > TTL, so exactly 24 h is live.
func TestConnectorBindings_Boundary(t *testing.T) {
	st, clk := newTestBindingStore(t, "")
	importBinding(t, st, tbID, clk.now())
	clk.advance(ConnectorBindingTTL)
	if _, err := st.Resolve(tbID, tbOAuth); err != nil {
		t.Fatalf("idle exactly 24h: %v, want live (Python: now - ts > TTL)", err)
	}
	clk.advance(time.Nanosecond)
	if _, err := st.Resolve(tbID, tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
		t.Fatalf("idle 24h+1ns: %v, want unknown", err)
	}
}

// Resolve alone does not slide (Python slides only after the whole room
// check passes); Touch does.
func TestConnectorBindings_ResolveDoesNotSlide(t *testing.T) {
	st, clk := newTestBindingStore(t, "")
	importBinding(t, st, tbID, clk.now().Add(-23*time.Hour))
	clk.advance(30 * time.Minute)
	b, err := st.Resolve(tbID, tbOAuth)
	if err != nil {
		t.Fatal(err)
	}
	if left := b.ExpiresAt().Sub(clk.now()); left != 30*time.Minute {
		t.Fatalf("resolve changed the expiry: %v left, want 30m", left)
	}
	clk.advance(31 * time.Minute)
	if _, err := st.Resolve(tbID, tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
		t.Fatalf("resolve-only binding outlived its window: %v", err)
	}
}

// Imported already expired: refused at import, nothing written, and the id
// answers unknown (T-b).
func TestConnectorBindings_ExpiredImportRefused(t *testing.T) {
	root := t.TempDir()
	st, clk := newTestBindingStore(t, root)
	_, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash(tbID), Room: "a1b2c3", Client: tbClient,
		LastUsedAt: clk.now().Add(-ConnectorBindingTTL - time.Second)})
	if !errors.Is(err, ErrConnectorBindingExpired) {
		t.Fatalf("import of an expired binding: %v, want ErrConnectorBindingExpired", err)
	}
	if st.Len() != 0 {
		t.Fatal("an expired binding was stored")
	}
	if _, err := os.Stat(filepath.Join(root, ".cog", "ledger", connectorBindingsLedgerSession, "events.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("an expired import wrote the ledger: %v", err)
	}
	if _, err := st.Resolve(tbID, tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
		t.Fatalf("resolve: %v, want unknown", err)
	}
}

// An expired binding is never revived by a touch.
func TestConnectorBindings_TouchCannotRevive(t *testing.T) {
	st, clk := newTestBindingStore(t, "")
	importBinding(t, st, tbID, clk.now())
	clk.advance(25 * time.Hour)
	if _, err := st.Touch(tbID, tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
		t.Fatalf("touch on an expired binding: %v, want unknown", err)
	}
	if _, err := st.Resolve(tbID, tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
		t.Fatal("an expired binding came back after a touch")
	}
}

// A valid binding resolves to its room and keeps every imported field.
func TestConnectorBindings_ResolveValid(t *testing.T) {
	st, clk := newTestBindingStore(t, "")
	importBinding(t, st, tbID, clk.now().Add(-time.Hour))
	b, err := st.Resolve(tbID, tbOAuth)
	if err != nil {
		t.Fatal(err)
	}
	if b.Room != "a1b2c3" || b.Client != tbClient || b.Session != "seat-1" || b.BoardHash != "c6882931cbf8cf75" {
		t.Fatalf("resolved %+v", b)
	}
	if b.IDHash == tbID || strings.Contains(b.IDHash, "1A2B") {
		t.Fatal("the table holds the raw id")
	}
	for _, bad := range []string{"CW-1A2C", "cw-1a2b", "CW-1A2B ", "KB-1A2B", ""} {
		if _, err := st.Resolve(bad, tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
			t.Errorf("%q: %v, want unknown", bad, err)
		}
	}
}

// §6 draft 6 seat check, Python's only: a guest caller resolves only the
// bindings that guest minted, a guest's binding resolves for no one else (§6),
// every other caller resolves any non-guest binding, and
// the recorded client is carried as data, never compared (so the 2 live
// entries with no client keep resolving). Every refusal is the same unknown.
func TestConnectorBindings_SeatScope(t *testing.T) {
	st, clk := newTestBindingStore(t, "")
	now := clk.now()
	mk := func(id, client, guest string) {
		if _, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash(id), Room: "a1b2c3", Client: client,
			Guest: guest, LastUsedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	mk("CW-0001", tbClient, "")
	mk("CW-0002", "", "")      // no client recorded
	mk("CW-0003", "", "vroku") // minted by a guest connector
	nonGuest := ConnectorBindingCaller{}
	rook := ConnectorBindingCaller{GuestPID: "vroku"}
	stranger := ConnectorBindingCaller{GuestPID: "someone"}
	for _, c := range []struct {
		id     string
		caller ConnectorBindingCaller
		ok     bool
	}{
		{"CW-0001", nonGuest, true},  // any client, any non-guest door: client not compared
		{"CW-0002", nonGuest, true},  // no client: resolves as it does on Python
		{"CW-0003", nonGuest, false}, // §6: a guest binding resolves only for that guest (Python let a non-guest through; no live guest binding exists)
		{"CW-0001", rook, false},     // a guest only reaches its own bindings
		{"CW-0002", rook, false},
		{"CW-0003", rook, true},
		{"CW-0003", stranger, false},
	} {
		_, err := st.Resolve(c.id, c.caller)
		if (err == nil) != c.ok {
			t.Errorf("%s as %+v: err=%v, want ok=%v", c.id, c.caller, err, c.ok)
		}
		if err != nil && !errors.Is(err, ErrConnectorBindingUnknown) {
			t.Errorf("%s as %+v: refusal %v is not the uniform unknown", c.id, c.caller, err)
		}
		if !c.ok {
			if _, err := st.Touch(c.id, c.caller); err == nil {
				t.Errorf("%s as %+v: touch admitted", c.id, c.caller)
			}
		}
	}
}

// A last use in the future is clamped to now on import and on replay: no
// binding enters with more than a full TTL.
func TestConnectorBindings_FutureLastUseClamped(t *testing.T) {
	root := t.TempDir()
	st, clk := newTestBindingStore(t, root)
	b := importBinding(t, st, tbID, clk.now().Add(10*time.Hour))
	if left := b.ExpiresAt().Sub(clk.now()); left != ConnectorBindingTTL {
		t.Fatalf("future last use: %v left, want exactly %v", left, ConnectorBindingTTL)
	}
	re, err := rebuildConnectorBindingStoreAt(root, testBindingHMACKey, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	re.now = clk.now
	clk.advance(ConnectorBindingTTL + time.Second)
	if _, err := re.Resolve(tbID, tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
		t.Fatalf("rebuilt binding outlived a full TTL: %v", err)
	}
}

// Import is idempotent by HMAC (an interrupted import re-runs as is), and an
// invalid row is refused.
func TestConnectorBindings_ImportIdempotentAndValidated(t *testing.T) {
	root := t.TempDir()
	st, clk := newTestBindingStore(t, root)
	a := importBinding(t, st, tbID, clk.now().Add(-time.Hour))
	b := importBinding(t, st, tbID, clk.now().Add(-time.Hour))
	if a != b || st.Len() != 1 {
		t.Fatalf("re-import made a second row (len %d)", st.Len())
	}
	raw, _ := os.ReadFile(filepath.Join(root, ".cog", "ledger", connectorBindingsLedgerSession, "events.jsonl"))
	if n := strings.Count(string(raw), "connector.binding.imported"); n != 1 {
		t.Fatalf("re-import wrote %d import events, want 1", n)
	}
	h := st.IDHash("CW-9999")
	for name, in := range map[string]ConnectorBindingImport{
		"raw id not hmac": {IDHash: "CW-9999", Room: "a1b2c3", LastUsedAt: clk.now()},
		"bad room":        {IDHash: h, Room: "../etc", LastUsedAt: clk.now()},
		"bad guest":       {IDHash: h, Room: "a1b2c3", Guest: "Not An Actor!", LastUsedAt: clk.now()},
		"no last use":     {IDHash: h, Room: "a1b2c3"},
	} {
		if _, err := st.Import(in); err == nil {
			t.Errorf("%s: imported", name)
		}
	}
	if _, err := NewConnectorBindingStore("", nil); err == nil {
		t.Fatal("a store with no HMAC key was built")
	}
}

// The ledger carries no raw id, and a rebuild restores rows and their last
// persisted use: a slide recorded in the ledger survives a restart, and a
// restart can only shorten (never lengthen) a binding's life.
func TestConnectorBindings_LedgerRebuild(t *testing.T) {
	root := t.TempDir()
	st, clk := newTestBindingStore(t, root)
	importBinding(t, st, tbID, clk.now().Add(-23*time.Hour))
	importBinding(t, st, "CW-00FF", clk.now().Add(-23*time.Hour))
	clk.advance(10 * time.Minute) // past the 5-min persist interval: this slide is written
	if _, err := st.Touch(tbID, tbOAuth); err != nil {
		t.Fatal(err)
	}
	slidAt := clk.now()
	clk.advance(time.Minute) // within the interval: in memory only
	if _, err := st.Touch(tbID, tbOAuth); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(root, ".cog", "ledger", connectorBindingsLedgerSession, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{tbID, "CW-00FF", "1A2B", "00FF"} {
		if strings.Contains(string(raw), id) {
			t.Fatalf("the ledger holds the raw binding id %q", id)
		}
	}
	if n := strings.Count(string(raw), "connector.binding.touched"); n != 1 {
		t.Fatalf("%d touch events, want 1 (rate-limited to one per 5 min)", n)
	}

	re, err := rebuildConnectorBindingStoreAt(root, testBindingHMACKey, clk.now)
	if err != nil {
		t.Fatal(err)
	}
	re.now = clk.now
	b, err := re.Resolve(tbID, tbOAuth)
	if err != nil {
		t.Fatalf("after rebuild: %v", err)
	}
	if !b.LastUsedAt.Equal(slidAt) {
		t.Fatalf("rebuilt last use %v, want the persisted slide %v", b.LastUsedAt, slidAt)
	}
	// CW-00FF was never used: it keeps its imported clock (about 49 min left).
	clk.advance(50 * time.Minute)
	if _, err := re.Resolve("CW-00FF", tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
		t.Fatalf("unused imported binding outlived its window after rebuild: %v", err)
	}
	if _, err := re.Resolve(tbID, tbOAuth); err != nil {
		t.Fatalf("the slid binding lapsed after rebuild: %v", err)
	}
	// A different HMAC key resolves nothing: the key is the table's key.
	other, err := RebuildConnectorBindingStoreFromLedger(root, []byte("another-binding-hmac-key-000000"))
	if err != nil {
		t.Fatal(err)
	}
	other.now = clk.now
	if _, err := other.Resolve(tbID, tbOAuth); !errors.Is(err, ErrConnectorBindingUnknown) {
		t.Fatal("a store with another HMAC key resolved the binding")
	}
}

// A failed ledger append on import leaves memory untouched.
func TestConnectorBindings_ImportLedgerFailure(t *testing.T) {
	st, clk := newTestBindingStore(t, t.TempDir())
	st.appendEvent = func(string, string, *EventEnvelope) error { return errors.New("disk full") }
	_, err := st.Import(ConnectorBindingImport{IDHash: st.IDHash(tbID), Room: "a1b2c3", Client: tbClient, LastUsedAt: clk.now()})
	if !errors.Is(err, ErrConnectorBindingsLedgerAppendFailed) || st.Len() != 0 {
		t.Fatalf("err=%v len=%d", err, st.Len())
	}
}

// The bucket is reserved: no session id can splice events into it through
// AppendEvent, while the store's own path still writes it.
func TestConnectorBindings_LedgerBucketReserved(t *testing.T) {
	root := t.TempDir()
	env := &EventEnvelope{HashedPayload: EventPayload{Type: "connector.binding.imported",
		Timestamp: time.Now().UTC().Format(time.RFC3339), SessionID: connectorBindingsLedgerSession}}
	for _, name := range []string{connectorBindingsLedgerSession, "Connector-Bindings"} {
		if err := AppendEvent(root, name, env); !errors.Is(err, ErrLedgerBucketReserved) {
			t.Fatalf("AppendEvent(%q) = %v, want ErrLedgerBucketReserved", name, err)
		}
	}
	st, clk := newTestBindingStore(t, root)
	importBinding(t, st, tbID, clk.now())
	if _, err := os.Stat(filepath.Join(root, ".cog", "ledger", connectorBindingsLedgerSession, "events.jsonl")); err != nil {
		t.Fatalf("the store's own write path did not write the bucket: %v", err)
	}
}

// LiveMintedSeats gives a seat with two live bindings on one room the newest
// last use of the two, whichever was minted first.
func TestConnectorBindings_LiveMintedSeatsNewestUse(t *testing.T) {
	t.Parallel()
	st, clk := newTestBindingStore(t, "")
	mint := func(seat string) string {
		t.Helper()
		id, _, err := st.Mint("a1b2c3", "", ConnectorBindingCaller{Seat: seat})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	older := mint("link:a") // used again after the newer one is minted
	mint("link:b")
	clk.advance(time.Hour)
	mint("link:a")
	bNewest := clk.now()
	mint("link:b") // never used again
	clk.advance(time.Hour)
	aNewest := clk.now()
	if _, err := st.Touch(older, ConnectorBindingCaller{Seat: "link:a"}); err != nil {
		t.Fatal(err)
	}
	clk.advance(time.Minute)
	// Map order is random: ask often enough that both orders are met.
	for i := 0; i < 50; i++ {
		got := st.LiveMintedSeats("a1b2c3")
		if len(got) != 2 || !got["link:a"].Equal(aNewest) || !got["link:b"].Equal(bNewest) {
			t.Fatalf("seats = %v, want link:a at %v and link:b at %v", got, aNewest, bNewest)
		}
	}
}
