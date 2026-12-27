package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStageResearchSearchScopeAndOpen(t *testing.T) {
	m, root := newToolSetTestServer(t)
	for _, dir := range []string{".cog/mem/semantic/research", "research"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(root, ".cog/mem/semantic/research/notes.cog.md"), "# Fixture\nneedleword for the index\n")
	writeTestFile(t, filepath.Join(root, ".cog/mem/semantic/general.cog.md"), "# General\nneedleword outside research\n")
	writeTestFile(t, filepath.Join(root, "research/needleword-paper.pdf"), "not indexed")
	srv := serveWithToolSets(t, m)
	for _, tc := range []struct {
		scope      string
		docs, pdfs int
	}{{"research", 1, 1}, {"all", 2, 1}} {
		args := map[string]any{"query": "needleword"}
		if tc.scope == "all" {
			args["scope"] = "all"
		}
		var out struct {
			Scope, Error  string
			Count, Window int
			Results       []struct {
				Path, Kind           string
				Readable, Searchable bool
			}
		}
		resp := probeResultText(callStageTool(t, srv.URL, "research_search", args))
		if err := json.Unmarshal([]byte(resp), &out); err != nil || out.Error != "" || out.Scope != tc.scope || out.Count != tc.docs+tc.pdfs || out.Window != tc.docs {
			t.Fatalf("scope %s: %s (%v)", tc.scope, resp, err)
		}
		docs, pdfs := 0, 0
		for _, r := range out.Results {
			switch r.Kind {
			case "cogdoc":
				docs++
				reply := probeResultText(callStageTool(t, srv.URL, "read_cogdoc", map[string]any{"path": r.Path}))
				var opened struct {
					Readable bool
					Content  string
				}
				if err := json.Unmarshal([]byte(reply), &opened); err != nil || !opened.Readable || opened.Content == "" {
					t.Fatalf("could not open search result: %s", reply)
				}
			case "pdf":
				pdfs++
				if r.Readable || r.Searchable {
					t.Errorf("PDF must be filename-only: %+v", r)
				}
			}
		}
		if docs != tc.docs || pdfs != tc.pdfs {
			t.Fatalf("docs = %d, PDFs = %d", docs, pdfs)
		}
	}
}

func TestStageResearchSearchUnavailableIsNotEmptySuccess(t *testing.T) {
	m, root := newToolSetTestServer(t)
	if err := os.MkdirAll(filepath.Join(root, ".cog/.state"), 0755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, ".cog/.state/constellation.db"), "not a database")
	srv := serveWithToolSets(t, m)
	var out struct {
		Error string
		Count int
	}
	got := probeResultText(callStageTool(t, srv.URL, "research_search", map[string]any{"query": "needleword"}))
	if err := json.Unmarshal([]byte(got), &out); err != nil || out.Error != "memory index unavailable" || out.Count != 0 {
		t.Fatalf("bad index should be distinct from no matches: %s", got)
	}
}

func TestStageResearchSearchUsesRealIndex(t *testing.T) {
	root := newIndexedWorkspace(t)
	cfg := makeConfig(t, root)
	nucleus := makeNucleus("Cog", "tester")
	m := NewMCPServer(cfg, nucleus, NewProcess(cfg, nucleus))
	if err := os.MkdirAll(filepath.Join(root, ".cog/mem/semantic"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(root, ".cog/mem/semantic/no-status.cog.md"), "# Indexed note\nOnly this document mentions quokkapheme.\n")
	srv := serveWithToolSets(t, m)

	find := func(scope string) []string {
		t.Helper()
		text := probeResultText(callStageTool(t, srv.URL, "research_search", map[string]any{"query": "quokkapheme", "scope": scope}))
		var out struct {
			Error   string
			Results []struct{ Path string }
		}
		if err := json.Unmarshal([]byte(text), &out); err != nil || out.Error != "" {
			t.Fatalf("search response %q: %v", text, err)
		}
		paths := make([]string, 0, len(out.Results))
		for _, r := range out.Results {
			paths = append(paths, r.Path)
		}
		return paths
	}
	if got := find("research"); len(got) != 0 {
		t.Fatalf("research returned out-of-scope paths: %v", got)
	}
	got := find("all")
	if len(got) != 1 || got[0] != "semantic/no-status.cog.md" {
		t.Fatalf("all results: %v", got)
	}
	reply := probeResultText(callStageTool(t, srv.URL, "read_cogdoc", map[string]any{"path": got[0]}))
	if !strings.Contains(reply, "quokkapheme") {
		t.Fatalf("open indexed hit: %s", reply)
	}
}
