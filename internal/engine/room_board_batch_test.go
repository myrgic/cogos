package engine

// room_board_batch_test.go - AppendBatch must leave a store exactly as N
// sequential Append calls (stopping at the first error) leave it.
//
// "Exactly" is checked at every layer the store exposes or persists:
//   - the rooms ledger file, byte for byte (both stores run on a fixed clock,
//     each in its own workspace root, so seq/prior_hash/hash all line up);
//   - FoldHash, the folded Board (reflect.DeepEqual), Spec, Entries, Heads,
//     the stored certificate list;
//   - the store a restart rebuilds from each ledger (same fold hash);
//   - this node's appender position (the next ApplyOp signs the same seq);
//   - for a failing batch: the error Append returned for the same entry, its
//     sentinel (errors.Is), and RoomBatchError.Index.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/providers/room"
)

var batchTestClock = time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)

// newBatchTestStore returns a store in its own temp root, keyed with the
// fixture's node key, on a fixed clock.
func newBatchTestStore(t *testing.T, f *roomStoreFixture) (*RoomBoardStore, string) {
	t.Helper()
	root := t.TempDir()
	st := NewRoomBoardStore(root)
	st.now = func() time.Time { return batchTestClock }
	if err := st.ConfigureNodeKey(f.certDir); err != nil {
		t.Fatalf("ConfigureNodeKey: %v", err)
	}
	return st, root
}

// batchScript builds a mixed, signed room history on the fixture's log:
// item creates, sets, appends, archives, lines, marks, agent writes, and a
// gen-2 spec in the middle (which the batch path must route through Append).
// It returns the genesis JSON and the post-genesis entries, in log order.
func batchScript(t *testing.T, f *roomStoreFixture, n int, withSpec bool) (string, []byte, []RoomBatchEntry) {
	t.Helper()
	roomID := f.declare(fmt.Sprintf("batch-%d", len(f.rooms)))
	chaz := room.Actor{Person: "chaz"}
	cog := room.Actor{Agent: "cog@node-a"}
	var out []RoomBatchEntry
	add := func(e *room.Entry) { out = append(out, RoomBatchEntry{Raw: roomJSON(t, e)}) }
	var items []string
	specAt := n / 2
	spec := roomID // the spec in force; a gen-2 spec replaces it
	app := f.apps[roomID]
	mk := func(kind room.Kind, actor room.Actor, body map[string]any) *room.Entry {
		e, err := app.Next(kind, actor, spec, body, f.hlc())
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		f.seqs[roomID]++
		return e
	}
	itemCreate := func(actor room.Actor, text string) (*room.Entry, string) {
		id, err := room.ItemID(f.key.DeviceID(), f.seqs[roomID]+1)
		if err != nil {
			t.Fatal(err)
		}
		return mk(room.KindItemCreate, actor, map[string]any{"id": id, "text": text, "section": "tasks", "state": "open"}), id
	}
	for i := 0; len(out) < n; i++ {
		if withSpec && len(out) == specAt {
			body := f.genesisBody("")
			delete(body, "name")
			body["gen"] = 2
			members := body["members"].(map[string]any)
			members["helper@node-a"] = map[string]any{"type": "agent", "role": "agent", "node": "node-a", "class": "full"}
			se := mk(room.KindSpec, chaz, body)
			add(se)
			id, err := se.ID()
			if err != nil {
				t.Fatal(err)
			}
			spec = id
			continue
		}
		switch {
		case i%7 == 0 || len(items) == 0:
			e, id := itemCreate(chaz, fmt.Sprintf("item %d", i))
			items = append(items, id)
			add(e)
		case i%7 == 1:
			add(mk(room.KindItemSet, chaz, map[string]any{"item": items[len(items)-1], "field": "state", "value": fmt.Sprintf("s%d", i)}))
		case i%7 == 2:
			add(mk(room.KindItemAppend, chaz, map[string]any{"item": items[len(items)-1], "field": "notes", "value": fmt.Sprintf("n%d", i)}))
		case i%7 == 3:
			add(mk(room.KindLine, chaz, map[string]any{"text": fmt.Sprintf("hello %d", i)}))
		case i%7 == 4:
			add(mk(room.KindLine, cog, map[string]any{"text": fmt.Sprintf("reply %d", i)}))
		case i%7 == 5:
			add(mk(room.KindMark, chaz, map[string]any{"note": "m"}))
		default:
			if len(items) > 2 {
				add(mk(room.KindItemArchive, chaz, map[string]any{"item": items[0], "closure": "done"}))
				items = items[1:]
			} else {
				add(mk(room.KindLine, chaz, map[string]any{"text": "pad"}))
			}
		}
	}
	return roomID, f.genesisJSON(roomID), out
}

// appendSequential is the reference: Append each entry in order, stopping at
// the first error. It returns the views stored, the failing index (-1 when
// none) and that error.
func appendSequential(st *RoomBoardStore, roomID string, batch []RoomBatchEntry, caller RoomCaller) ([]RoomEntryView, int, error) {
	var views []RoomEntryView
	for i, b := range batch {
		v, err := st.Append(roomID, b.Raw, b.CertDER, caller)
		if err != nil {
			return views, i, err
		}
		views = append(views, v)
	}
	return views, -1, nil
}

// assertStoresIdentical checks every observable layer of two stores for one
// room. rootA/rootB are their workspace roots.
func assertStoresIdentical(t *testing.T, roomID string, a, b *RoomBoardStore, rootA, rootB string) {
	t.Helper()
	ledger := func(root string) []byte {
		raw, err := os.ReadFile(filepath.Join(root, ".cog", "ledger", RoomsLedgerBucket, "events.jsonl"))
		if err != nil {
			t.Fatalf("read ledger: %v", err)
		}
		return raw
	}
	la, lb := ledger(rootA), ledger(rootB)
	if !bytes.Equal(la, lb) {
		t.Fatalf("ledger files differ (%d vs %d bytes, %d vs %d lines)", len(la), len(lb), bytes.Count(la, []byte("\n")), bytes.Count(lb, []byte("\n")))
	}
	ha, err := a.FoldHash(roomID)
	if err != nil {
		t.Fatalf("FoldHash a: %v", err)
	}
	hb, err := b.FoldHash(roomID)
	if err != nil {
		t.Fatalf("FoldHash b: %v", err)
	}
	if ha != hb || ha == "" {
		t.Fatalf("fold hash a=%q b=%q", ha, hb)
	}
	ba, _ := a.Board(roomID)
	bb, _ := b.Board(roomID)
	if !reflect.DeepEqual(ba, bb) {
		t.Fatalf("folded boards differ")
	}
	sa, _ := a.Spec(roomID)
	sb, _ := b.Spec(roomID)
	if !reflect.DeepEqual(sa, sb) {
		t.Fatalf("specs differ: %+v vs %+v", sa, sb)
	}
	if !reflect.DeepEqual(a.Entries(roomID), b.Entries(roomID)) {
		t.Fatalf("entries differ")
	}
	hda, _ := a.Heads(roomID)
	hdb, _ := b.Heads(roomID)
	if !reflect.DeepEqual(hda, hdb) {
		t.Fatalf("heads differ: %v vs %v", hda, hdb)
	}
	a.mu.RLock()
	b.mu.RLock()
	ca, cb := a.rooms[roomID].certs, b.rooms[roomID].certs
	da, db := a.rooms[roomID].dirty, b.rooms[roomID].dirty
	b.mu.RUnlock()
	a.mu.RUnlock()
	if !reflect.DeepEqual(ca, cb) {
		t.Fatalf("stored cert lists differ (%d vs %d)", len(ca), len(cb))
	}
	if da || db {
		t.Fatalf("a store is left dirty: a=%v b=%v", da, db)
	}
	// A restart from each ledger rebuilds the same fold.
	for name, root := range map[string]string{"a": rootA, "b": rootB} {
		resetLedgerCacheForTest()
		re, err := RebuildRoomBoardStoreFromLedger(root)
		if err != nil {
			t.Fatalf("rebuild %s: %v", name, err)
		}
		if h, _ := re.FoldHash(roomID); h != ha {
			t.Fatalf("rebuilt %s fold hash %q, want %q", name, h, ha)
		}
	}
}

// runBoth builds the same room in two stores, sequentially (a) and by one
// AppendBatch (b), and returns both plus the outcomes.
type bothResult struct {
	a, b         *RoomBoardStore
	rootA, rootB string
	seqViews     []RoomEntryView
	seqIdx       int
	seqErr       error
	batchViews   []RoomEntryView
	batchErr     error
}

func runBoth(t *testing.T, f *roomStoreFixture, roomID string, genesis []byte, batch []RoomBatchEntry, caller RoomCaller) bothResult {
	t.Helper()
	owner := RoomCaller{Actor: "chaz"}
	var r bothResult
	resetLedgerCacheForTest()
	r.a, r.rootA = newBatchTestStore(t, f)
	if _, err := r.a.Append(roomID, genesis, nil, owner); err != nil {
		t.Fatalf("genesis a: %v", err)
	}
	r.seqViews, r.seqIdx, r.seqErr = appendSequential(r.a, roomID, batch, caller)

	resetLedgerCacheForTest()
	r.b, r.rootB = newBatchTestStore(t, f)
	if _, err := r.b.Append(roomID, genesis, nil, owner); err != nil {
		t.Fatalf("genesis b: %v", err)
	}
	r.batchViews, r.batchErr = r.b.AppendBatch(roomID, batch, caller)
	resetLedgerCacheForTest()
	return r
}

func TestAppendBatchIdenticalToSequentialAppend(t *testing.T) {
	t.Cleanup(resetLedgerCacheForTest)
	for _, tc := range []struct {
		name     string
		n        int
		withSpec bool
	}{
		{"ordinary-entries", 120, false},
		{"spec-mid-batch", 120, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRoomStoreFixture(t)
			roomID, genesis, batch := batchScript(t, f, tc.n, tc.withSpec)
			r := runBoth(t, f, roomID, genesis, batch, RoomCaller{Actor: "chaz"})
			if r.seqErr != nil {
				t.Fatalf("reference sequential append failed at %d: %v", r.seqIdx, r.seqErr)
			}
			if r.batchErr != nil {
				t.Fatalf("AppendBatch: %v", r.batchErr)
			}
			if len(r.batchViews) != tc.n || !reflect.DeepEqual(r.batchViews, r.seqViews) {
				t.Fatalf("batch views (%d) differ from sequential views (%d)", len(r.batchViews), len(r.seqViews))
			}
			// Non-vacuous: the fold holds items with folded fields.
			board, _ := r.b.Board(roomID)
			if len(board.Items) < 5 {
				t.Fatalf("board holds %d items; the script should fold more", len(board.Items))
			}
			if tc.withSpec {
				if sp, _ := r.b.Spec(roomID); sp == nil || sp.Gen != 2 {
					t.Fatalf("spec after batch = %+v; want gen 2", sp)
				}
			}
			assertStoresIdentical(t, roomID, r.a, r.b, r.rootA, r.rootB)

			// Appender continuity: the next kernel-authored op lands at the
			// same seq on both stores, with the same item id.
			va, _, err := r.a.ApplyOp(roomID, "create", "", map[string]any{"text": "after"}, RoomCaller{Actor: "chaz"})
			if err != nil {
				t.Fatalf("ApplyOp a: %v", err)
			}
			vb, _, err := r.b.ApplyOp(roomID, "create", "", map[string]any{"text": "after"}, RoomCaller{Actor: "chaz"})
			if err != nil {
				t.Fatalf("ApplyOp b: %v", err)
			}
			if va.Seq != vb.Seq || va.Seq != uint64(tc.n+2) {
				t.Fatalf("ApplyOp seq a=%d b=%d; want %d", va.Seq, vb.Seq, tc.n+2)
			}
		})
	}
}

// TestAppendBatchEmptyAndReplay: an empty batch is a no-op. Replaying entries
// already stored (the whole batch again, or an entry repeated inside one batch)
// does whatever sequential Append does with it. Today that is: an exact replay
// is accepted and stored again (Append's StatusDuplicate check never fires for
// an identical entry, because Outcome.Verdict returns the stored primary's
// verdict). This test pins AppendBatch to that behaviour, whatever it is, by
// comparing against the sequential reference rather than asserting a refusal.
func TestAppendBatchEmptyAndReplay(t *testing.T) {
	t.Cleanup(resetLedgerCacheForTest)
	f := newRoomStoreFixture(t)
	roomID, genesis, batch := batchScript(t, f, 20, false)
	resetLedgerCacheForTest()
	st, _ := newBatchTestStore(t, f)
	if _, err := st.Append(roomID, genesis, nil, RoomCaller{Actor: "chaz"}); err != nil {
		t.Fatal(err)
	}
	if v, err := st.AppendBatch(roomID, nil, RoomCaller{Actor: "chaz"}); err != nil || len(v) != 0 {
		t.Fatalf("empty batch: %v %v", v, err)
	}
	if n := len(st.Entries(roomID)); n != 1 {
		t.Fatalf("empty batch changed the store: %d entries", n)
	}

	twice := append(append([]RoomBatchEntry(nil), batch...), batch...)
	inner := append(append([]RoomBatchEntry(nil), batch[:12]...), batch[4])
	inner = append(inner, batch[12:]...)
	for name, in := range map[string][]RoomBatchEntry{"whole-batch-twice": twice, "entry-repeated-inside": inner} {
		t.Run(name, func(t *testing.T) {
			r := runBoth(t, f, roomID, genesis, in, RoomCaller{Actor: "chaz"})
			if (r.seqErr == nil) != (r.batchErr == nil) {
				t.Fatalf("sequential err %v, batch err %v", r.seqErr, r.batchErr)
			}
			if r.seqErr != nil {
				var be *RoomBatchError
				if !errors.As(r.batchErr, &be) || be.Index != r.seqIdx || be.Err.Error() != r.seqErr.Error() {
					t.Fatalf("batch err %v; sequential %d %v", r.batchErr, r.seqIdx, r.seqErr)
				}
			}
			if len(r.batchViews) != len(r.seqViews) || (len(r.seqViews) > 0 && !reflect.DeepEqual(r.batchViews, r.seqViews)) {
				t.Fatalf("views: batch %d, sequential %d", len(r.batchViews), len(r.seqViews))
			}
			assertStoresIdentical(t, roomID, r.a, r.b, r.rootA, r.rootB)
		})
	}
}

// TestAppendBatchPartialFailure: the batch stops at the first entry Append
// would refuse; everything before it is stored, nothing from it on is, and the
// error is the one Append returns for that entry.
func TestAppendBatchPartialFailure(t *testing.T) {
	t.Cleanup(resetLedgerCacheForTest)
	const n, bad = 40, 23
	for _, tc := range []struct {
		name     string
		sentinel error
		corrupt  func(t *testing.T, f *roomStoreFixture, roomID string, batch []RoomBatchEntry) []RoomBatchEntry
		caller   RoomCaller
	}{
		{
			name: "rejected-entry", sentinel: ErrRoomInvalid,
			// An item.set on an item that does not exist: item_unknown. The
			// entry is otherwise well formed and continues the log, so the
			// entries after it hold on a rejected predecessor.
			corrupt: func(t *testing.T, f *roomStoreFixture, roomID string, batch []RoomBatchEntry) []RoomBatchEntry {
				app := rebuiltAppender(t, f, roomID, batch[:bad])
				e, err := app.Next(room.KindItemSet, room.Actor{Person: "chaz"}, roomID,
					map[string]any{"item": "nosuch-1", "field": "state", "value": "x"}, f.hlc())
				if err != nil {
					t.Fatal(err)
				}
				out := append(append([]RoomBatchEntry(nil), batch[:bad]...), RoomBatchEntry{Raw: roomJSON(t, e)})
				return append(out, batch[bad:]...)
			},
		},
		{
			name: "held-seq-gap", sentinel: ErrRoomHeld,
			// Drop one entry: the next one's prev is unknown (held seq_gap).
			corrupt: func(t *testing.T, f *roomStoreFixture, roomID string, batch []RoomBatchEntry) []RoomBatchEntry {
				return append(append([]RoomBatchEntry(nil), batch[:bad]...), batch[bad+1:]...)
			},
		},
		{
			name: "malformed-json", sentinel: ErrRoomInvalid,
			corrupt: func(t *testing.T, f *roomStoreFixture, roomID string, batch []RoomBatchEntry) []RoomBatchEntry {
				out := append(append([]RoomBatchEntry(nil), batch[:bad]...), RoomBatchEntry{Raw: []byte(`{"kind":`)})
				return append(out, batch[bad:]...)
			},
		},
		{
			name: "wrong-room", sentinel: ErrRoomInvalid,
			corrupt: func(t *testing.T, f *roomStoreFixture, roomID string, batch []RoomBatchEntry) []RoomBatchEntry {
				other := f.declare("elsewhere")
				e := f.mk(other, room.KindLine, room.Actor{Person: "chaz"}, map[string]any{"text": "x"})
				out := append(append([]RoomBatchEntry(nil), batch[:bad]...), RoomBatchEntry{Raw: roomJSON(t, e)})
				return append(out, batch[bad:]...)
			},
		},
		{
			name: "out-of-order", sentinel: ErrRoomHeld,
			// batch[bad+1] is batch[bad]'s successor; swapped, the successor
			// comes first. Append holds it (its prev is not stored yet). A
			// joint fold would accept both, so the run must stop at it.
			corrupt: func(t *testing.T, f *roomStoreFixture, roomID string, batch []RoomBatchEntry) []RoomBatchEntry {
				out := append([]RoomBatchEntry(nil), batch...)
				out[bad], out[bad+1] = out[bad+1], out[bad]
				return out
			},
		},
		{
			name: "non-member", sentinel: ErrRoomNotMember, caller: RoomCaller{Actor: "mallory"},
			corrupt: func(t *testing.T, f *roomStoreFixture, roomID string, batch []RoomBatchEntry) []RoomBatchEntry {
				return batch
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRoomStoreFixture(t)
			roomID, genesis, batch := batchScript(t, f, n, false)
			batch = tc.corrupt(t, f, roomID, batch)
			caller := tc.caller
			if caller.Actor == "" {
				caller = RoomCaller{Actor: "chaz"}
			}
			want := bad
			if tc.name == "non-member" {
				want = 0
			}
			r := runBoth(t, f, roomID, genesis, batch, caller)
			if r.seqErr == nil || r.seqIdx != want {
				t.Fatalf("reference: sequential failed at %d (%v); test expects %d", r.seqIdx, r.seqErr, want)
			}
			var be *RoomBatchError
			if !errors.As(r.batchErr, &be) {
				t.Fatalf("AppendBatch error %v is not a *RoomBatchError", r.batchErr)
			}
			if be.Index != r.seqIdx {
				t.Fatalf("batch stopped at %d; sequential at %d", be.Index, r.seqIdx)
			}
			if !errors.Is(r.batchErr, tc.sentinel) || !errors.Is(r.seqErr, tc.sentinel) {
				t.Fatalf("errors: batch %v, sequential %v; want both %v", r.batchErr, r.seqErr, tc.sentinel)
			}
			if be.Err.Error() != r.seqErr.Error() {
				t.Fatalf("wrapped error %q != Append's %q", be.Err, r.seqErr)
			}
			if len(r.batchViews) != want || len(r.seqViews) != want || (want > 0 && !reflect.DeepEqual(r.batchViews, r.seqViews)) {
				t.Fatalf("stored views: batch %d, sequential %d; want %d", len(r.batchViews), len(r.seqViews), want)
			}
			if got := len(r.b.Entries(roomID)); got != want+1 {
				t.Fatalf("store holds %d entries; want genesis + %d", got, want)
			}
			assertStoresIdentical(t, roomID, r.a, r.b, r.rootA, r.rootB)
			// Resuming after the failure point converges with sequential.
			if tc.name == "rejected-entry" || tc.name == "held-seq-gap" || tc.name == "non-member" || tc.name == "out-of-order" {
				return // the rest of the batch cannot land without the missing entry
			}
			rest := batch[be.Index+1:]
			resetLedgerCacheForTest()
			_, _, errA := appendSequential(r.a, roomID, rest, caller)
			resetLedgerCacheForTest()
			_, errB := r.b.AppendBatch(roomID, rest, caller)
			if errA != nil || errB != nil {
				t.Fatalf("resume: sequential %v, batch %v", errA, errB)
			}
			ha, _ := r.a.FoldHash(roomID)
			hb, _ := r.b.FoldHash(roomID)
			if ha != hb {
				t.Fatalf("resumed fold hashes differ")
			}
		})
	}
}

// rebuiltAppender returns an appender on the fixture's log positioned after
// genesis + prefix (a second writer of the same log, for forging test cases).
func rebuiltAppender(t *testing.T, f *roomStoreFixture, roomID string, prefix []RoomBatchEntry) *room.Appender {
	t.Helper()
	app := room.NewAppender(roomID, f.key.DeviceID(), f.key.priv)
	if err := app.Observe(f.gens[roomID]); err != nil {
		t.Fatal(err)
	}
	for _, b := range prefix {
		e, err := room.ParseEntry(b.Raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := app.Observe(e); err != nil {
			t.Fatal(err)
		}
	}
	return app
}

// TestAppendBatchEquivocationTwinMatchesSequential: two entries at the same
// (log, seq) in one batch. Evaluated together both are rejected (equivocation),
// but Append accepts the first and refuses only the second. The batch path must
// not let the later twin refuse the earlier one: it stores the first and stops
// at the second, as Append does.
func TestAppendBatchEquivocationTwinMatchesSequential(t *testing.T) {
	t.Cleanup(resetLedgerCacheForTest)
	f := newRoomStoreFixture(t)
	roomID, genesis, batch := batchScript(t, f, 30, false)
	app := rebuiltAppender(t, f, roomID, batch[:10])
	twin, err := app.Next(room.KindLine, room.Actor{Person: "chaz"}, roomID, map[string]any{"text": "the other branch"}, f.hlc())
	if err != nil {
		t.Fatal(err)
	}
	in := append(append([]RoomBatchEntry(nil), batch[:11]...), RoomBatchEntry{Raw: roomJSON(t, twin)})
	in = append(in, batch[11:]...)
	r := runBoth(t, f, roomID, genesis, in, RoomCaller{Actor: "chaz"})
	if r.seqErr == nil || r.seqIdx != 11 || !errors.Is(r.seqErr, ErrRoomInvalid) {
		t.Fatalf("reference: sequential failed at %d (%v); want 11, equivocation", r.seqIdx, r.seqErr)
	}
	var be *RoomBatchError
	if !errors.As(r.batchErr, &be) || be.Index != 11 || be.Err.Error() != r.seqErr.Error() {
		t.Fatalf("batch error %v; want index 11 and %q", r.batchErr, r.seqErr)
	}
	if len(r.batchViews) != 11 {
		t.Fatalf("batch stored %d; want 11", len(r.batchViews))
	}
	assertStoresIdentical(t, roomID, r.a, r.b, r.rootA, r.rootB)
}

// TestAppendBatchLedgerFailureMidRun: a ledger write that fails partway
// through a run stores exactly the entries whose events landed, leaves memory
// equal to what a restart rebuilds, and reports the failing index.
func TestAppendBatchLedgerFailureMidRun(t *testing.T) {
	t.Cleanup(resetLedgerCacheForTest)
	f := newRoomStoreFixture(t)
	roomID, genesis, batch := batchScript(t, f, 30, false)
	resetLedgerCacheForTest()
	st, root := newBatchTestStore(t, f)
	if _, err := st.Append(roomID, genesis, nil, RoomCaller{Actor: "chaz"}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	real := st.appendEvent
	st.appendEvent = func(ws, bucket string, env *EventEnvelope) error {
		calls++
		if calls == 18 {
			return errors.New("disk full (test)")
		}
		return real(ws, bucket, env)
	}
	views, err := st.AppendBatch(roomID, batch, RoomCaller{Actor: "chaz"})
	var be *RoomBatchError
	if !errors.As(err, &be) || be.Index != 17 || !errors.Is(err, ErrRoomLedgerFailed) {
		t.Fatalf("err = %v; want RoomBatchError index 17 wrapping ErrRoomLedgerFailed", err)
	}
	if len(views) != 17 || len(st.Entries(roomID)) != 18 {
		t.Fatalf("views %d, entries %d; want 17 and genesis+17", len(views), len(st.Entries(roomID)))
	}
	live, _ := st.FoldHash(roomID)
	resetLedgerCacheForTest()
	re, rerr := RebuildRoomBoardStoreFromLedger(root)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if h, _ := re.FoldHash(roomID); h != live || len(re.Entries(roomID)) != 18 {
		t.Fatalf("rebuilt store disagrees with memory after a ledger failure")
	}
	// The store keeps working: the rest of the batch lands.
	st.appendEvent = real
	if _, err := st.AppendBatch(roomID, batch[17:], RoomCaller{Actor: "chaz"}); err != nil {
		t.Fatalf("resume after ledger failure: %v", err)
	}
	if n := len(st.Entries(roomID)); n != 31 {
		t.Fatalf("entries after resume = %d; want 31", n)
	}
}

// TestAppendBatchWakesWaiters: a held read waiting on the room is woken by a
// batch and sees every entry of it.
func TestAppendBatchWakesWaiters(t *testing.T) {
	t.Cleanup(resetLedgerCacheForTest)
	f := newRoomStoreFixture(t)
	roomID, genesis, batch := batchScript(t, f, 15, false)
	resetLedgerCacheForTest()
	st, _ := newBatchTestStore(t, f)
	if _, err := st.Append(roomID, genesis, nil, RoomCaller{Actor: "chaz"}); err != nil {
		t.Fatal(err)
	}
	after, _ := st.Heads(roomID)
	done := make(chan []RoomEntryView, 1)
	go func() {
		got, _, _ := st.WaitAfter(t.Context(), roomID, after, 10*time.Second)
		done <- got
	}()
	time.Sleep(50 * time.Millisecond)
	if _, err := st.AppendBatch(roomID, batch, RoomCaller{Actor: "chaz"}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if len(got) != 15 {
			t.Fatalf("waiter saw %d entries; want all 15", len(got))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("waiter was not woken by AppendBatch")
	}
}

// TestAppendBatchLaterEntryCannotRescueEarlier: a joint fold of a batch can
// accept an entry that Append refuses, when a LATER entry of the batch changes
// the verdict of something already stored. Here:
//
//	stored: genesis, L (chaz's line), S (cog's reply to L)          [node-a]
//	batch:  C = sage@node-b's floor.claim on L, with S in its past  [node-b]
//	        T = a second node-a entry at S's seq (equivocation twin of S)
//
// Append refuses C (claim_after_reply: S already answered L). Folded together
// with T, S is rejected as an equivocation, so the joint fold ACCEPTS C. The
// batch path must not trust that fold for C: it must store nothing and report
// index 0 with Append's own error.
func TestAppendBatchLaterEntryCannotRescueEarlier(t *testing.T) {
	t.Cleanup(resetLedgerCacheForTest)
	f := newRoomStoreFixture(t)
	peer, err := LoadNodeDeviceKey(filepath.Join(filepath.Dir(f.certDir), "node-b"))
	if err != nil {
		t.Fatalf("load node-b key: %v", err)
	}
	roomID := f.declare("rescue")
	genesis := f.genesisJSON(roomID)
	l := f.mk(roomID, room.KindLine, room.Actor{Person: "chaz"}, map[string]any{"text": "anyone there"})
	lID, _ := l.ID()
	// Fork node-a's log after L, before S is written.
	fork := room.NewAppender(roomID, f.key.DeviceID(), f.key.priv)
	_ = fork.Observe(f.gens[roomID])
	_ = fork.Observe(l)
	sEntry := f.mk(roomID, room.KindLine, room.Actor{Agent: "cog@node-a"}, map[string]any{"text": "here", "in_reply_to": lID})
	twin, err := fork.Next(room.KindLine, room.Actor{Person: "chaz"}, roomID, map[string]any{"text": "a fork"}, f.hlc())
	if err != nil {
		t.Fatal(err)
	}
	pa := room.NewAppender(roomID, peer.DeviceID(), peer.priv)
	for _, e := range []*room.Entry{f.gens[roomID], l, sEntry} {
		_ = pa.Observe(e)
	}
	claim, err := pa.Next(room.KindFloorClaim, room.Actor{Agent: "sage@node-b"}, roomID,
		map[string]any{"line": lID, "default": false, "fallback": false, "name_hit": false}, f.hlc())
	if err != nil {
		t.Fatal(err)
	}
	stored := []RoomBatchEntry{{Raw: roomJSON(t, l)}, {Raw: roomJSON(t, sEntry)}}
	batch := []RoomBatchEntry{{Raw: roomJSON(t, claim), CertDER: peer.certDER}, {Raw: roomJSON(t, twin)}}

	// Precondition, so the test is not vacuous: the joint fold of stored +
	// batch really does accept C.
	{
		all := []*room.Entry{f.gens[roomID], l, sEntry, claim, twin}
		out, _, _, err := foldRoom(roomID, all, [][]byte{f.key.certDER, peer.certDER}, f.key.DeviceID())
		if err != nil {
			t.Fatal(err)
		}
		if v := out.Verdicts[3]; v.Status != room.StatusAccepted {
			t.Fatalf("precondition: joint fold verdict for C = %v %s; want accepted", v.Status, v.Code)
		}
	}

	owner := RoomCaller{Actor: "chaz"}
	r := runBoth(t, f, roomID, genesis, append(append([]RoomBatchEntry(nil), stored...), batch...), owner)
	if r.seqErr == nil || r.seqIdx != 2 {
		t.Fatalf("reference: sequential failed at %d (%v); want 2 (C refused)", r.seqIdx, r.seqErr)
	}
	var be *RoomBatchError
	if !errors.As(r.batchErr, &be) || be.Index != 2 || be.Err.Error() != r.seqErr.Error() {
		t.Fatalf("batch error %v; want index 2 and %q", r.batchErr, r.seqErr)
	}
	assertStoresIdentical(t, roomID, r.a, r.b, r.rootA, r.rootB)
}

// TestAppendBatchGenesisFirst: a batch may open with the room's genesis (the
// importer's shape: create the room and its history in one call).
func TestAppendBatchGenesisFirst(t *testing.T) {
	t.Cleanup(resetLedgerCacheForTest)
	f := newRoomStoreFixture(t)
	roomID, genesis, batch := batchScript(t, f, 50, false)
	in := append([]RoomBatchEntry{{Raw: genesis}}, batch...)
	resetLedgerCacheForTest()
	a, rootA := newBatchTestStore(t, f)
	if _, idx, err := appendSequential(a, roomID, in, RoomCaller{Actor: "chaz"}); err != nil {
		t.Fatalf("sequential failed at %d: %v", idx, err)
	}
	resetLedgerCacheForTest()
	b, rootB := newBatchTestStore(t, f)
	if v, err := b.AppendBatch(roomID, in, RoomCaller{Actor: "chaz"}); err != nil || len(v) != 51 {
		t.Fatalf("AppendBatch: %d views, %v", len(v), err)
	}
	resetLedgerCacheForTest()
	assertStoresIdentical(t, roomID, a, b, rootA, rootB)
}

// multiLogScript is a room written on two logs: node-a (this node) and node-b
// (the peer, whose certificate is delivered with its first entry). Every
// node-b entry depends on the node-a entry just before it, so the batch
// exercises deps, a foreign certificate, and the rec.certs commit path.
// It returns the genesis JSON, the batch (in causal order), and the peer cert.
func multiLogScript(t *testing.T, f *roomStoreFixture, n int) (string, []byte, []RoomBatchEntry, []byte, []*room.Entry) {
	t.Helper()
	peer, err := LoadNodeDeviceKey(filepath.Join(filepath.Dir(f.certDir), "node-b"))
	if err != nil {
		t.Fatalf("load node-b key: %v", err)
	}
	roomID := f.declare(fmt.Sprintf("multi-%d", len(f.rooms)))
	pa := room.NewAppender(roomID, peer.DeviceID(), peer.priv)
	_ = pa.Observe(f.gens[roomID])
	var out []RoomBatchEntry
	var es []*room.Entry
	certSent := false
	for len(out) < n {
		a := f.mk(roomID, room.KindLine, room.Actor{Person: "chaz"}, map[string]any{"text": fmt.Sprintf("a%d", len(out))})
		out, es = append(out, RoomBatchEntry{Raw: roomJSON(t, a)}), append(es, a)
		_ = pa.Observe(a)
		if len(out) >= n {
			break
		}
		b, err := pa.Next(room.KindLine, room.Actor{Person: "vroku"}, roomID, map[string]any{"text": fmt.Sprintf("b%d", len(out))}, f.hlc())
		if err != nil {
			t.Fatal(err)
		}
		if len(b.Deps) == 0 {
			t.Fatal("peer entry carries no deps; the script would not exercise them")
		}
		be := RoomBatchEntry{Raw: roomJSON(t, b)}
		if !certSent {
			be.CertDER = peer.certDER
			certSent = true
		}
		out, es = append(out, be), append(es, b)
		// node-a's next entry depends on the peer's, so both logs interleave.
		_ = f.apps[roomID].Observe(b)
	}
	return roomID, f.genesisJSON(roomID), out, peer.certDER, es
}

// TestAppendBatchMultiLogDepsAndForeignCert: a two-log history with deps both
// ways and a foreign certificate delivered mid-batch lands identically to
// sequential Append, including the stored cert list.
func TestAppendBatchMultiLogDepsAndForeignCert(t *testing.T) {
	t.Cleanup(resetLedgerCacheForTest)
	f := newRoomStoreFixture(t)
	roomID, genesis, batch, peerCert, _ := multiLogScript(t, f, 60)
	r := runBoth(t, f, roomID, genesis, batch, RoomCaller{Admin: true})
	if r.seqErr != nil || r.batchErr != nil {
		t.Fatalf("sequential %v (at %d), batch %v", r.seqErr, r.seqIdx, r.batchErr)
	}
	if len(r.batchViews) != 60 {
		t.Fatalf("batch stored %d; want 60", len(r.batchViews))
	}
	r.b.mu.RLock()
	has := hasCertDER(r.b.rooms[roomID].certs, peerCert)
	r.b.mu.RUnlock()
	if !has {
		t.Fatal("the peer certificate was not recorded on the room")
	}
	assertStoresIdentical(t, roomID, r.a, r.b, r.rootA, r.rootB)
}

// TestAppendBatchCertDeliveredLater: the peer's first entry arrives WITHOUT
// its certificate and the second carries it. Append holds the first
// (cert_missing). A joint fold would hold the certificate and accept both, so
// the run must stop at the first peer entry and let Append decide it.
func TestAppendBatchCertDeliveredLater(t *testing.T) {
	t.Cleanup(resetLedgerCacheForTest)
	f := newRoomStoreFixture(t)
	roomID, genesis, batch, peerCert, _ := multiLogScript(t, f, 20)
	// batch[1] is the first peer entry (it carries the cert); batch[3] the
	// second. Move the cert from the first to the second.
	if batch[1].CertDER == nil {
		t.Fatal("script: batch[1] should carry the peer cert")
	}
	batch[1].CertDER = nil
	batch[3].CertDER = peerCert
	// Precondition, so the test is not vacuous: the joint fold accepts batch[1].
	{
		var all []*room.Entry
		all = append(all, f.gens[roomID])
		for _, b := range batch[:4] {
			e, err := room.ParseEntry(b.Raw)
			if err != nil {
				t.Fatal(err)
			}
			all = append(all, e)
		}
		out, _, _, err := foldRoom(roomID, all, [][]byte{f.key.certDER, peerCert}, f.key.DeviceID())
		if err != nil {
			t.Fatal(err)
		}
		if v := out.Verdicts[2]; v.Status != room.StatusAccepted {
			t.Fatalf("precondition: joint fold verdict for batch[1] = %v %s; want accepted", v.Status, v.Code)
		}
	}
	r := runBoth(t, f, roomID, genesis, batch, RoomCaller{Admin: true})
	// Append's error for a cert-missing entry is ErrRoomInvalid "no verdict
	// for entry" (Evaluate does not index wire-held entries in byID), not
	// ErrRoomHeld. AppendBatch must match Append, whatever Append says.
	if r.seqErr == nil || r.seqIdx != 1 {
		t.Fatalf("reference: sequential failed at %d (%v); want 1 (cert not yet delivered)", r.seqIdx, r.seqErr)
	}
	var be *RoomBatchError
	if !errors.As(r.batchErr, &be) || be.Index != 1 || be.Err.Error() != r.seqErr.Error() {
		t.Fatalf("batch error %v; want index 1 and %q", r.batchErr, r.seqErr)
	}
	assertStoresIdentical(t, roomID, r.a, r.b, r.rootA, r.rootB)
}

// TestAppendBatchDepNotYetStored: a peer entry whose dep is a node-a entry
// that comes LATER in the batch. Append holds it (deps_unheld); a joint fold
// would accept it once the dep is in the set.
func TestAppendBatchDepNotYetStored(t *testing.T) {
	t.Cleanup(resetLedgerCacheForTest)
	f := newRoomStoreFixture(t)
	roomID, genesis, batch, _, _ := multiLogScript(t, f, 20)
	// batch[4] is node-a's 3rd entry, batch[5] the peer entry that depends on
	// it. Its prev (batch[3]) is earlier, so only the dep is out of order.
	// Moving batch[5] before batch[4] keeps node-a's own log in order.
	in := append([]RoomBatchEntry(nil), batch[:4]...)
	in = append(in, batch[5], batch[4])
	in = append(in, batch[6:]...)
	r := runBoth(t, f, roomID, genesis, in, RoomCaller{Admin: true})
	if r.seqErr == nil || r.seqIdx != 4 || !errors.Is(r.seqErr, ErrRoomHeld) {
		t.Fatalf("reference: sequential failed at %d (%v); want 4, held", r.seqIdx, r.seqErr)
	}
	var be *RoomBatchError
	if !errors.As(r.batchErr, &be) || be.Index != 4 || be.Err.Error() != r.seqErr.Error() {
		t.Fatalf("batch error %v; want index 4 and %q", r.batchErr, r.seqErr)
	}
	assertStoresIdentical(t, roomID, r.a, r.b, r.rootA, r.rootB)
}
