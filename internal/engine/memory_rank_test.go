// memory_rank_test.go — what a memory search finds and in which order. Each
// case is a fault seen through the live Stage connector on 2026-12-24.
package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// newRankWorkspace is newIndexedWorkspace's schema with these documents, each
// also on disk so read_cogdoc's rule can be asked about it.
func newRankWorkspace(t *testing.T, docs map[string][2]string) string {
	t.Helper()
	root := newIndexedWorkspace(t)
	db, err := sql.Open("sqlite3", filepath.Join(root, ".cog", ".state", "constellation.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for rel, d := range docs {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("---\ntitle: x\n---\n"+d[1]), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO documents (id, path, type, title, created, sector, status, content, content_hash, indexed_at, file_mtime)
			VALUES (?, ?, 'note', ?, '2026-01-01', 'semantic', 'active', ?, 'h', '2026-01-01', '2026-01-01')`, rel, path, d[0], d[1]); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO documents_fts (id, title, content, tags, sector, type) VALUES (?, ?, ?, '', 'semantic', 'note')`, rel, d[0], d[1]); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func rankedPaths(t *testing.T, root, query string, opts memorySearchOpts) (paths, matches []string) {
	t.Helper()
	if opts.Limit == 0 {
		opts.Limit = 5
	}
	out, err := searchMemoryResults(root, query, opts)
	if err != nil {
		t.Fatalf("%q: %v", query, err)
	}
	hits, _ := out["results"].([]map[string]any)
	last := 2.0
	for _, h := range hits {
		rel, _ := filepath.Rel(root, h["path"].(string))
		paths = append(paths, filepath.ToSlash(rel))
		matches = append(matches, h["match"].(string))
		score := h["score"].(float64)
		if score <= 0 || score > 1 || score > last {
			t.Errorf("%q: score %v after %v", query, score, last)
		}
		last = score
	}
	return paths, matches
}

var rankDocs = func() map[string][2]string {
	filler := strings.Repeat("Notes on gardens, weather and travel. ", 30)
	return map[string][2]string{
		".cog/mem/working/tunnel.cog.md": {"Stage tunnel: restart gap",
			"The tunnel has one connector. Restart it with systemctl. " + filler},
		".cog/mem/semantic/trust.cog.md": {"Trust protocol",
			"How nodes vouch for one another. " + filler},
		".cog/mem/semantic/mentions.cog.md": {"Weekly digest",
			strings.Repeat("The trust fund reviewed a protocol. ", 12)},
		"architecture/adrs/task.cog.md": {"ADR-057: Task primitive", "One task, one claim. " + filler},
		".cog/mem/working/sweep.cog.md": {"Citation sweep", strings.Repeat("See ADR-057 again. ", 10)},
		".cog/mem/semantic/observations/conversations/claude-code/a.cog.md": {"You are reviewing a change to the lantern renderer",
			strings.Repeat("lantern renderer ", 20)},
		".cog/mem/semantic/lantern.cog.md": {"Lantern renderer design",
			"The lantern renderer draws in two passes. " + filler},
	}
}()

func TestMemoryRankFindsWhatWasAsked(t *testing.T) {
	root := newRankWorkspace(t, rankDocs)
	for _, tc := range []struct{ name, query, first, match string }{
		{"a question needs only its meaningful words", "how do I restart the stage tunnel?", ".cog/mem/working/tunnel.cog.md", "all"},
		{"one word the document lacks", "stage tunnel restart walkthrough", ".cog/mem/working/tunnel.cog.md", "partial"},
		{"one misspelt word", "tunel restart systemctl", ".cog/mem/working/tunnel.cog.md", "partial"},
		{"a title match beats many mentions", "trust protocol", ".cog/mem/semantic/trust.cog.md", "all"},
		{"an identifier in a title beats citations of it", "ADR-057", "architecture/adrs/task.cog.md", "all"},
		{"a written document beats a session record", "lantern renderer", ".cog/mem/semantic/lantern.cog.md", "all"},
		{"a file name not in any text", "stage-tunnel-systemctl", ".cog/mem/working/tunnel.cog.md", "partial"},
		{"a quoted phrase", `"nodes vouch"`, ".cog/mem/semantic/trust.cog.md", "all"},
	} {
		paths, matches := rankedPaths(t, root, tc.query, memorySearchOpts{})
		if len(paths) == 0 || paths[0] != tc.first {
			t.Errorf("%s: %q = %v, want %s first", tc.name, tc.query, paths, tc.first)
			continue
		}
		if matches[0] != tc.match {
			t.Errorf("%s: %q match = %s, want %s", tc.name, tc.query, matches[0], tc.match)
		}
	}
}

// Loosening must not bring back the filler of #575: nothing matches a word
// that does not occur, and the caller's own expression is taken as written.
func TestMemoryRankDoesNotInventMatches(t *testing.T) {
	root := newRankWorkspace(t, rankDocs)
	for _, q := range []string{"zzqxnonceterm", "zzqx qqzx", "v9.99.99", `"tunnel nodes"`, `"trust" "zzqx"`, "—", "-", ""} {
		if paths, _ := rankedPaths(t, root, q, memorySearchOpts{}); len(paths) != 0 {
			t.Errorf("%q = %v, want nothing", q, paths)
		}
	}
	paths, _ := rankedPaths(t, root, "vouch OR systemctl", memorySearchOpts{})
	slices.Sort(paths)
	if want := []string{".cog/mem/semantic/trust.cog.md", ".cog/mem/working/tunnel.cog.md"}; !slices.Equal(paths, want) {
		t.Errorf("OR = %v, want %v", paths, want)
	}
}

// Input that is FTS5 syntax must stay a search, not become an error.
func TestMemoryRankTakesAnyInput(t *testing.T) {
	root := newRankWorkspace(t, rankDocs)
	for _, q := range []string{`tunnel " restart`, "tunnel (restart)", "tunnel* restart", "title:tunnel restart", "NEAR(tunnel restart)",
		"tunnel AND restart", "NOT tunnel", "tunnel {restart}", "^tunnel restart", "what's the tunnel’s restart", "tunnel\x00restart now",
		"💥 tunnel restart", "\xff\xfe tunnel restart", strings.Repeat("tunnel restart ", 200)} {
		if _, err := searchMemoryResults(root, q, memorySearchOpts{Limit: 5}); err != nil {
			t.Errorf("%.40q: %v", q, err)
		}
	}
}

// Research notes used to be cut out of a finished top 20, so a word common
// elsewhere hid them.
func TestResearchSearchScopeIsNotCrowdedOut(t *testing.T) {
	docs := map[string][2]string{".cog/mem/semantic/research/note.cog.md": {"A paper",
		"One mention of quillwork. " + strings.Repeat("Other matters entirely. ", 60)}}
	for i := range 40 {
		docs[fmt.Sprintf(".cog/mem/working/q%02d.cog.md", i)] = [2]string{"Quillwork", strings.Repeat("quillwork ", 20)}
	}
	docs["architecture/quillwork.cog.md"] = [2]string{"Quillwork quillwork", "quillwork"}
	root := newRankWorkspace(t, docs)
	cfg := makeConfig(t, root)
	nucleus := makeNucleus("Cog", "tester")
	srv := serveWithToolSets(t, NewMCPServer(cfg, nucleus, NewProcess(cfg, nucleus)))
	search := func(args map[string]any) (out struct {
		Count   int
		Results []struct{ Path, Match, Excerpt string }
	}) {
		t.Helper()
		if err := json.Unmarshal([]byte(probeResultText(callStageTool(t, srv.URL, "research_search", args))), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	got := search(map[string]any{"query": "quillwork"})
	if got.Count != 1 || got.Results[0].Path != "semantic/research/note.cog.md" || !strings.Contains(got.Results[0].Excerpt, "quillwork") {
		t.Errorf("scope research = %+v", got)
	}
	// Scope all is the memory corpus, and a limit over 20 is honoured.
	if got := search(map[string]any{"query": "quillwork", "scope": "all", "limit": 50}); got.Count != 41 {
		t.Errorf("scope all: count = %d, want 41", got.Count)
	}
}

// A transcript hit used to come back with every field but its URI blank, and
// a document's text must reach only those who may open it.
func TestStageMemorySearchExcerptsFollowReadAccess(t *testing.T) {
	root := newRankWorkspace(t, map[string][2]string{
		".cog/mem/working/open.cog.md":  {"Open note", "The harbourlight plan is open."},
		"architecture/plan.cog.md":      {"Owner\nplan", "The harbourlight plan of the owner."},
		".cog/config/settings.cog.md":   {"Settings", "The harbourlight plan has a secret."},
		".cog/mem/working/other.cog.md": {"Other", "Nothing here."},
	})
	withSearcher(t, &fakeSearcher{hits: []TranscriptHit{{URI: "cog:conversations#id-1", Role: "user", Excerpt: "about the\nharbourlight plan",
		SessionTitle: "Planning call", Timestamp: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}}})

	type result struct {
		Path, Title, Kind, Match, Excerpt, Role, Timestamp string
		Readable                                           bool
	}
	search := func(owner bool, limit int) map[string]result {
		t.Helper()
		var out struct{ Results []result }
		text := stageMemorySearchText(context.Background(), root, stageMemorySearchIn{Query: "harbourlight plan", Limit: limit}, owner)
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatalf("%v: %s", err, text)
		}
		by := map[string]result{}
		for _, r := range out.Results {
			by[filepath.Base(r.Path)] = r
			if cog, _ := stageFindCogdoc(root, r.Path, owner); r.Readable && cog.rel == "" {
				t.Errorf("readable but not found: %+v", r)
			}
		}
		return by
	}

	owner, other := search(true, 5), search(false, 5)
	for name, tc := range map[string]struct {
		got  result
		text bool
	}{
		"owner, memory": {owner["open.cog.md"], true}, "owner, workspace": {owner["plan.cog.md"], true}, "owner, config": {owner["settings.cog.md"], false},
		"other, memory": {other["open.cog.md"], true}, "other, workspace": {other["plan.cog.md"], false}, "other, config": {other["settings.cog.md"], false},
	} {
		if tc.got.Kind != "cogdoc" || tc.got.Readable != tc.text || strings.Contains(tc.got.Excerpt, "harbourlight") != tc.text {
			t.Errorf("%s: %+v, want text %v", name, tc.got, tc.text)
		}
	}
	if got := owner["plan.cog.md"].Title; got != "Owner plan" {
		t.Errorf("title = %q, want it on one line", got)
	}
	turn := owner["."]
	if turn.Kind != "transcript" || turn.Title != "Planning call" || turn.Excerpt != "about the harbourlight plan" || turn.Role != "user" ||
		turn.Timestamp != "2026-12-01T00:00:00Z" || turn.Readable {
		t.Errorf("owner's transcript hit = %+v", turn)
	}
	if turn := other["."]; turn.Kind != "transcript" || turn.Excerpt != "" || turn.Title != "Conversation turn" {
		t.Errorf("another caller's transcript hit = %+v", turn)
	}
	// A transcript takes a share of the owner's answer, never the only place.
	if one := search(true, 1); len(one) != 1 || one["."].Kind != "" {
		t.Errorf("limit 1 = %+v, want one document", one)
	}
	if stageCallerIsOwner(WithMCPToolSet(context.Background(), MCPToolSetStage)) {
		t.Error("a caller without attribution counts as the owner")
	}
}
