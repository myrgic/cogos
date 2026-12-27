package engine

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type stageResearchSearchIn struct {
	Query string  `json:"query"`
	Limit *int    `json:"limit,omitempty"`
	Scope *string `json:"scope,omitempty"`
}

// stageResearchDirs are the directories under .cog/mem of scope research, and
// stageAllDirs that of scope all: everything there, and nothing outside.
var (
	stageResearchDirs = []string{"semantic/research/", "semantic/observations/arxiv/"}
	stageAllDirs      = []string{""}
)

func (m *MCPServer) registerStageResearchSearch() {
	addScopedTool(m, &mcp.Tool{
		Name: "research_search", Title: "Search research library",
		Description:  "Search memory CogDocs in plain words: scope research (default) searches research notes and paper notes, and scope all everything under .cog/mem. Neither searches the architecture documents (RFCs, ADRs) or conversations: use memory_search for those. Best match first; match is all when a document has every meaningful word and partial when it has only some. PDF matches are filename-only.",
		Annotations:  &mcp.ToolAnnotations{Title: "Search research library", ReadOnlyHint: true, DestructiveHint: stageBool(false)},
		OutputSchema: stageTextOutputSchema("research_search"),
	}, withToolObserver(m, "research_search", m.toolStageResearchSearch))
}

func (m *MCPServer) toolStageResearchSearch(ctx context.Context, _ *mcp.CallToolRequest, in stageResearchSearchIn) (*mcp.CallToolResult, any, error) {
	if strings.TrimFunc(in.Query, pyIsSpace) == "" {
		return stageTextResult("error: query required")
	}
	scope, limit := "research", 5
	if in.Scope != nil {
		scope = *in.Scope
	}
	if scope != "research" && scope != "all" {
		return stageTextResult("error: scope must be 'research' or 'all'")
	}
	if in.Limit != nil {
		limit = max(1, min(*in.Limit, 50))
	}
	base := pyObj{{"query", in.Query}, {"scope", scope}, {"pdf_gap", stagePDFGap}}
	// Research Search contains only CogDocs, not transcript hits from the
	// general connector search. In particular a transcript pointer is not
	// a path that the Stage CogDoc reader can open.
	//
	// The scope is part of the question to the index. Cutting the scope out of
	// a finished top 20 lost research notes whenever other documents filled it.
	dirs := stageAllDirs
	if scope == "research" {
		dirs = stageResearchDirs
	}
	bag, err := searchMemoryResults(m.cfg.WorkspaceRoot, in.Query, memorySearchOpts{Limit: max(limit, stageMemorySearchWindow), MemDirs: dirs, Excerpts: true})
	if err != nil {
		return stageTextResult(pyJSON(append(base, pyObj{{"count", 0}, {"results", []pyObj{}}, {"error", "memory index unavailable"}}...)))
	}
	hits, _ := bag["results"].([]map[string]any)
	results := make([]pyObj, 0, limit)
	memRoot := filepath.Join(m.cfg.WorkspaceRoot, ".cog", "mem")
	for _, h := range hits {
		rel, ok := stageMemoryRelative(memRoot, stageHitString(h, "path"))
		if !ok || !strings.EqualFold(filepath.Ext(rel), ".md") {
			continue
		}
		rel = filepath.ToSlash(rel)
		results = append(results, pyObj{{"path", rel}, {"score", stageScore(h["score"])},
			{"title", stageHitTitle(h, "title")}, {"uri", stageHitString(h, "uri")},
			{"kind", "cogdoc"}, {"searchable", true}, {"readable", true},
			{"match", stageHitString(h, "match")}, {"excerpt", clipRunes(stageHitString(h, "excerpt"), stageExcerptRunes)}})
		if len(results) >= limit {
			break
		}
	}
	pdfStatus := "not needed"
	if len(results) < limit {
		pdfs, status := stageResearchPDFFilenames(ctx, m.cfg.WorkspaceRoot, in.Query, limit-len(results))
		results = append(results, pdfs...)
		pdfStatus = status
	}
	return stageTextResult(pyJSON(append(base, pyObj{{"count", len(results)}, {"window", len(hits)},
		{"results", results}, {"pdf_coverage", pdfStatus}}...)))
}

// Only the legacy PDF directories are walked. Do not open PDF files or
// follow symlinks. A bounded walk can report partial filename coverage.
func stageResearchPDFFilenames(ctx context.Context, workspace, query string, limit int) ([]pyObj, string) {
	tokens := strings.FieldsFunc(strings.ToLower(query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '_'
	})
	if len(tokens) == 0 {
		return nil, "complete"
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return nil, "unavailable"
	}
	defer root.Close()
	tree := root.FS()
	var found []pyObj
	const maxEntries = 10000
	entries := 0
	status := "complete"
	stop := errors.New("filename walk stopped")
	for _, dir := range []string{".cog/mem/working", "research"} {
		err := fs.WalkDir(tree, dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if !(path == dir && errors.Is(err, fs.ErrNotExist)) {
					status = "partial"
				}
				return nil
			}
			entries++
			if ctx.Err() != nil || entries > maxEntries {
				status = "partial"
				return stop
			}
			if !d.Type().IsRegular() || !strings.EqualFold(filepath.Ext(d.Name()), ".pdf") {
				return nil
			}
			name := strings.ToLower(d.Name())
			for _, token := range tokens {
				if !strings.Contains(name, token) {
					return nil
				}
			}
			found = append(found, pyObj{{"path", path}, {"score", nil}, {"title", clipRunes(d.Name()[:len(d.Name())-4], 200)},
				{"uri", ""}, {"kind", "pdf"}, {"searchable", false}, {"readable", false}})
			if len(found) == limit {
				status = "limit reached"
				return stop
			}
			return nil
		})
		if err != nil {
			break
		}
	}
	return found, status
}
