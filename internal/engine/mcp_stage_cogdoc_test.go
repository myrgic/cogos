package engine

import (
	"encoding/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestStageReadCogdocSearchRoundtrip(t *testing.T) {
	m, root := newToolSetTestServer(t)
	name := filepath.Join(root, ".cog", "mem", "semantic", "fixture.cog.md")
	writeTestFile(t, name, "# Fixture\n## Chosen Section\nzebrafish "+strings.Repeat("é", 300)+"\n### Child\nchild\n## Other\nseparate\n")
	srv := serveWithToolSets(t, m)
	var search struct {
		Results []struct{ Path, URI string }
	}
	if err := json.Unmarshal([]byte(probeResultText(callStageTool(t, srv.URL, "memory_search", map[string]any{"query": "zebrafish"}))), &search); err != nil || len(search.Results) != 1 {
		t.Fatalf("search = %+v, err = %v", search, err)
	}
	for _, p := range []string{search.Results[0].Path, search.Results[0].URI, ".cog/mem/semantic/fixture.cog.md", "semantic/fixture.cog.md"} {
		var out struct {
			Path, Content, Section string
			TotalChars             int `json:"total_chars"`
			Truncated, Readable    bool
		}
		res := callStageTool(t, srv.URL, "read_cogdoc", map[string]any{"path": p + "#chosen-section", "max_chars": 200})
		if err := json.Unmarshal([]byte(probeResultText(res)), &out); err != nil {
			t.Fatal(err)
		}
		if out.Path != "semantic/fixture.cog.md" || !out.Readable || !out.Truncated || out.TotalChars != len([]rune("## Chosen Section\nzebrafish "+strings.Repeat("é", 300)+"\n### Child\nchild")) || out.Section != "chosen-section" || len([]rune(out.Content)) != 200 {
			t.Fatalf("unexpected read for %q: %+v", p, out)
		}
		b, _ := json.Marshal(res.StructuredContent)
		var sc map[string]string
		if err := json.Unmarshal(b, &sc); err != nil || sc["result"] != probeResultText(res) {
			t.Fatalf("structured result mismatch: %s", b)
		}
	}
	other := probeResultText(callStageTool(t, srv.URL, "read_cogdoc", map[string]any{"path": search.Results[0].URI + "#chosen-section", "section": "Other"}))
	if !strings.Contains(other, "separate") || strings.Contains(other, "zebrafish") {
		t.Fatalf("explicit section did not override fragment: %s", other)
	}
}

func TestStageReadCogdocReadOnlyContract(t *testing.T) {
	m, root := newToolSetTestServer(t)
	writeTestFile(t, filepath.Join(root, ".cog", "mem", "fixture.md"), "# One\nbody\n")
	srv := serveWithToolSets(t, m)
	stage := listToolsAs(t, srv.URL, strp(string(MCPToolSetStage)))
	i := slices.IndexFunc(stage, func(tl *mcp.Tool) bool { return tl.Name == "read_cogdoc" })
	if i < 0 || stage[i].Annotations == nil || !stage[i].Annotations.ReadOnlyHint {
		t.Fatal("missing read-only Stage advertisement")
	}
	if slices.Contains(sortedToolNames(stage), "cog_read_cogdoc") {
		t.Fatal("operator read unexpectedly present on Stage")
	}
	for _, tc := range []struct{ path, section, want string }{
		{"absent.md", "", "no such cogdoc"},
		{"fixture.md", "missing", "no section missing"},
		{"fixture.pdf", "", `"readable": false`},
	} {
		res := callStageTool(t, srv.URL, "read_cogdoc", map[string]any{"path": tc.path, "section": tc.section})
		if got := probeResultText(res); !strings.Contains(got, tc.want) {
			t.Errorf("%s: %s", tc.path, got)
		}
	}
}
