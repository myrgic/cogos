// transcript_search_test.go — tests for Provider.SearchTurns (myrgic/cogos#650).
package conversations

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// Index.Search walks sessions in lexical id order. SearchTurns must return
// newest first regardless of that order, and honour the limit.
func TestSearchTurns_NewestFirstAcrossSessions(t *testing.T) {
	p, root := newTestProvider(t)
	srcDir := t.TempDir()
	const needle = "stigmergy coordination"

	// Session "aaa..." is lexically first but older. "fff..." is newer.
	older := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	newer := "ffffffff-ffff-ffff-ffff-ffffffffffff"
	writeJSONLFixture(t, srcDir, older, []string{
		makeUserRecord("u-old", "", older, "old note about "+needle, "2026-05-01T10:00:00Z"),
	})
	writeJSONLFixture(t, srcDir, newer, []string{
		makeUserRecord("u-new", "", newer, "new note about "+needle, "2026-05-20T10:00:00Z"),
	})
	writeObservatoryConfig(t, root, []string{srcDir})

	ctx := context.Background()
	cfgAny, _ := p.LoadConfig(root)
	liveAny, _ := p.FetchLive(ctx, cfgAny)
	plan, _ := p.ComputePlan(cfgAny, liveAny, nil)
	_, _ = p.ApplyPlan(ctx, plan)

	found, err := p.SearchTurns(context.Background(), needle, 0)
	hits := found.Hits
	if err != nil {
		t.Fatalf("SearchTurns: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("want 2 hits, got %d", len(hits))
	}
	if hits[0].SessionID != newer {
		t.Errorf("first hit session = %s, want newest %s", hits[0].SessionID, newer)
	}

	capped, err := p.SearchTurns(context.Background(), needle, 1)
	if err != nil || len(capped.Hits) != 1 || capped.Hits[0].SessionID != newer {
		t.Errorf("limit=1 should return only the newest hit, got %+v err=%v", capped, err)
	}
}

// Before the index is loaded, SearchTurns must return ErrIndexNotInitialised,
// not an empty slice. The caller reports that as "unavailable".
func TestSearchTurns_UninitialisedIndexErrors(t *testing.T) {
	p, _ := newTestProvider(t)
	found, err := p.SearchTurns(context.Background(), "anything", 10)
	if !errors.Is(err, ErrIndexNotInitialised) {
		t.Fatalf("err = %v, want ErrIndexNotInitialised", err)
	}
	if found.Hits != nil {
		t.Errorf("hits = %v, want nil", found.Hits)
	}
}

// A blank query matches nothing and is not an error.
func TestSearchTurns_BlankQueryIsEmpty(t *testing.T) {
	p, root := newTestProvider(t)
	srcDir := t.TempDir()
	sid := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	writeJSONLFixture(t, srcDir, sid, []string{
		makeUserRecord("u1", "", sid, "some text", "2026-05-10T12:00:00Z"),
	})
	writeObservatoryConfig(t, root, []string{srcDir})
	ctx := context.Background()
	cfgAny, _ := p.LoadConfig(root)
	liveAny, _ := p.FetchLive(ctx, cfgAny)
	plan, _ := p.ComputePlan(cfgAny, liveAny, nil)
	_, _ = p.ApplyPlan(ctx, plan)

	found, err := p.SearchTurns(context.Background(), "   ", 10)
	if err != nil || len(found.Hits) != 0 {
		t.Errorf("blank query: hits=%v err=%v, want empty and nil", found.Hits, err)
	}
}

// A source-scoped transcript URI must resolve to exactly the turn it names. The
// index keys source sessions as "<source>/<sid>", and the URI must not double the
// source. The index is built directly with UpsertSession so the real key shape
// is exercised.
func TestSourceScopedURI_ResolvesToExactTurn(t *testing.T) {
	const source = "hermes-cog"
	const sid = "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"
	const uuid = "u-src-1"
	key := source + "/" + sid

	idx, err := NewIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	meta := SessionMeta{SessionID: key, Source: source, FirstTurnAt: ts, LastTurnAt: ts}
	turns := []Turn{
		{SessionID: key, TurnIndex: 0, UUID: uuid, Role: RoleUser,
			Text: "sourced transcript phrase quokka", Timestamp: ts},
		{SessionID: key, TurnIndex: 1, UUID: "a-src-1", Role: RoleAssistant,
			Text: "an unrelated reply", Timestamp: ts.Add(time.Minute)},
	}
	if err := idx.UpsertSession(meta, turns); err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}

	hits := idx.Search("quokka", time.Time{}, time.Time{}, "", "", 10)
	if len(hits) != 1 {
		t.Fatalf("setup: want 1 hit, got %d", len(hits))
	}
	// This is what the adapter builds from a hit: bare sid after the source.
	bare := hits[0].SessionID[len(source)+1:]
	uri := "cog:conversations/" + source + "/" + bare + "#id-" + hits[0].UUID
	if want := "cog:conversations/" + source + "/" + sid + "#id-" + uuid; uri != want {
		t.Fatalf("URI = %q, want %q", uri, want)
	}

	resolved, err := ResolveConversationURI(uri, idx)
	if err != nil {
		t.Fatalf("ResolveConversationURI(%q): %v", uri, err)
	}
	if resolved.Count != 1 || len(resolved.Turns) != 1 || resolved.Turns[0].UUID != uuid {
		t.Fatalf("resolved %d turns, want exactly uuid %q: %+v", resolved.Count, uuid, resolved.Turns)
	}
}

// A Claude Code session has no source. Its URI uses the whole-observatory form
// and must resolve to the exact turn.
func TestCCURI_ResolvesToExactTurn(t *testing.T) {
	const sid = "cccccccc-1111-cccc-cccc-cccccccccccc"
	const uuid = "u-cc-1"
	idx, err := NewIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	meta := SessionMeta{SessionID: sid, FirstTurnAt: ts, LastTurnAt: ts}
	turns := []Turn{{SessionID: sid, TurnIndex: 0, UUID: uuid, Role: RoleUser,
		Text: "cc transcript phrase numbat", Timestamp: ts}}
	if err := idx.UpsertSession(meta, turns); err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}
	uri := "cog:conversations#id-" + uuid
	resolved, err := ResolveConversationURI(uri, idx)
	if err != nil {
		t.Fatalf("ResolveConversationURI(%q): %v", uri, err)
	}
	if resolved.Count != 1 || resolved.Turns[0].UUID != uuid {
		t.Fatalf("resolved %+v, want exactly uuid %q", resolved.Turns, uuid)
	}
}

// newSearchIndex is an index on disk of n sessions of a few turns each, their
// times shuffled and overlapping, with nothing in the cache.
func newSearchIndex(t testing.TB, n int, text func(session, turn int) string) *Index {
	t.Helper()
	idx, err := NewIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewSource(1))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for s := range n {
		id := fmt.Sprintf("session-%04d", s)
		start := base.Add(time.Duration(r.Intn(n)) * time.Hour)
		meta := SessionMeta{SessionID: id, FirstTurnAt: start}
		var turns []Turn
		for i := range 4 {
			at := start.Add(time.Duration(i) * 5 * time.Hour)
			turns = append(turns, Turn{SessionID: id, TurnIndex: i, UUID: fmt.Sprintf("%s-%d", id, i), Role: RoleUser, Text: text(s, i), Timestamp: at})
			meta.LastTurnAt = at
		}
		if err := idx.UpsertSession(meta, turns); err != nil {
			t.Fatal(err)
		}
	}
	idx.cache.clear()
	return idx
}

// Stopping early and skipping files must not change the answer: it is the one
// a scan of every turn gives.
func TestSearchNewest_SameAsFullScan(t *testing.T) {
	texts := []string{
		"Merge Authority is the owner's", "nothing to see", `a "quoted phrase" <b>bold</b> & more`,
		"line one\nmerge on line two", "caf\u00e9 au lait, STRASSE", `C:\path\to\merge`, "authority alone",
	}
	idx := newSearchIndex(t, 60, func(s, i int) string { return texts[(s*3+i)%len(texts)] })
	for _, q := range []string{"merge", "merge authority", `"quoted phrase"`, `<b>`, "&", "CAF\u00c9", `\path`, "strasse", "absent", "merge absent"} {
		want := idx.Search(q, time.Time{}, time.Time{}, "", "", 0)
		sort.SliceStable(want, func(i, j int) bool {
			if !want[i].Timestamp.Equal(want[j].Timestamp) {
				return want[i].Timestamp.After(want[j].Timestamp)
			}
			return want[i].SessionID < want[j].SessionID
		})
		if len(want) == 0 != strings.Contains(q, "absent") {
			t.Fatalf("setup: %q has %d matches", q, len(want))
		}
		for _, limit := range []int{0, 1, 4, 1000} {
			w := want
			if limit > 0 && len(w) > limit {
				w = w[:limit]
			}
			got := idx.searchNewest(context.Background(), q, limit)
			if got.Partial || len(got.Hits) != len(w) || len(w) > 0 && !reflect.DeepEqual(got.Hits, w) {
				t.Errorf("%q limit %d: %d hits, want %d; partial %v", q, limit, len(got.Hits), len(w), got.Partial)
			}
		}
	}
}

// A search that has its answer reads no older session, and one whose words
// are nowhere decodes no session at all.
func TestSearchNewest_ReadsLittle(t *testing.T) {
	idx := newSearchIndex(t, 60, func(int, int) string { return "merge" })
	decoded := 0
	loadTurnsFileHook = func(string) { decoded++ }
	defer func() { loadTurnsFileHook = nil }()
	if got := idx.searchNewest(context.Background(), "merge", 4); len(got.Hits) != 4 || decoded > 15 {
		t.Errorf("%d hits from %d of 60 sessions", len(got.Hits), decoded)
	}
	decoded = 0
	if got := idx.searchNewest(context.Background(), "merge absent", 4); len(got.Hits) != 0 || decoded != 0 {
		t.Errorf("%d hits, %d sessions decoded for a word that is nowhere", len(got.Hits), decoded)
	}
}

// When time runs out the search says how far back it got, and that is true:
// every match after Since is there.
func TestSearchNewest_OutOfTime(t *testing.T) {
	idx := newSearchIndex(t, 60, func(int, int) string { return "merge" })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	decoded := 0
	loadTurnsFileHook = func(string) {
		if decoded++; decoded == 10 {
			cancel()
		}
	}
	defer func() { loadTurnsFileHook = nil }()
	got := idx.searchNewest(ctx, "merge", 0)
	loadTurnsFileHook = nil
	if !got.Partial || got.Since.IsZero() || decoded != 10 {
		t.Fatalf("partial %v since %v after %d sessions", got.Partial, got.Since, decoded)
	}
	count := func(hits []SearchHit) (n int) {
		for _, h := range hits {
			if h.Timestamp.After(got.Since) {
				n++
			}
		}
		return n
	}
	if g, w := count(got.Hits), count(idx.Search("merge", time.Time{}, time.Time{}, "", "", 0)); g != w || g == 0 {
		t.Errorf("%d matches after Since, a full scan has %d", g, w)
	}
}

// A conversation whose recorded turns are gone or damaged is counted, not
// taken for one without the words, and the rest is still searched.
func TestSearchNewest_CountsWhatItCouldNotRead(t *testing.T) {
	for _, q := range []string{"merge", "absent"} {
		idx := newSearchIndex(t, 6, func(int, int) string { return "merge" })
		for id, meta := range idx.sessions {
			meta.TurnCount = 4
			idx.sessions[id] = meta
		}
		if err := os.Remove(idx.turnsPath("session-0001")); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(idx.turnsPath("session-0002"), 40); err != nil {
			t.Fatal(err)
		}
		want := 0
		if q == "merge" {
			want = 4 * 4
		}
		if got := idx.searchNewest(context.Background(), q, 0); got.Unread != 2 || got.Partial || len(got.Hits) != want {
			t.Errorf("%s: %d unread, partial %v, %d hits; want 2, false, %d", q, got.Unread, got.Partial, len(got.Hits), want)
		}
	}
}
