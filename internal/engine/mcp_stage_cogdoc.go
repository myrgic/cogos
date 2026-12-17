package engine

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const stagePDFGap = "PDF gap: raw PDFs are NOT text-indexed and NOT readable through this connector. kind=pdf hits are matched on FILENAME only (content unsearched); only kind=cogdoc hits are content-searched and readable with read_cogdoc."

type stageReadCogdocIn struct {
	Path     string `json:"path"`
	Section  string `json:"section,omitempty"`
	MaxChars *int   `json:"max_chars,omitempty"`
}

func (m *MCPServer) registerStageCogdocTools() {
	addScopedTool(m, &mcp.Tool{
		Name: "read_cogdoc", Title: "Read cogdoc",
		Description:  "Read one Markdown CogDoc under this node's memory. Pass the path or URI from search, optionally with #heading or section. Returns content, total_chars and truncated. Raw PDFs are not readable.",
		Annotations:  &mcp.ToolAnnotations{Title: "Read cogdoc", ReadOnlyHint: true, DestructiveHint: stageBool(false)},
		OutputSchema: stageTextOutputSchema("read_cogdoc"),
	}, withToolObserver(m, "read_cogdoc", m.toolStageReadCogdoc))
}

func (m *MCPServer) toolStageReadCogdoc(_ context.Context, _ *mcp.CallToolRequest, in stageReadCogdocIn) (*mcp.CallToolResult, any, error) {
	return stageTextResult(stageReadCogdocText(m.cfg.WorkspaceRoot, in))
}

func stageReadCogdocText(workspace string, in stageReadCogdocIn) string {
	p, frag, _ := strings.Cut(strings.TrimFunc(in.Path, pyIsSpace), "#")
	section := in.Section
	if section == "" {
		section = frag
	}
	section = strings.TrimFunc(section, pyIsSpace)
	for _, prefix := range []string{"cog://mem/", "cog:mem/", ".cog/mem/", `.cog\mem\`} {
		if strings.HasPrefix(p, prefix) {
			p = strings.TrimPrefix(p, prefix)
			break
		}
	}
	mem := filepath.Join(workspace, ".cog", "mem")
	if !filepath.IsAbs(p) {
		p = filepath.Join(mem, p)
	}
	rel, ok := stageMemoryRelative(mem, p)
	if !ok {
		return pyJSON(pyObj{{"error", "path outside memory"}})
	}
	rootPath, err := filepath.EvalSymlinks(mem)
	if err != nil {
		return pyJSON(pyObj{{"path", filepath.ToSlash(rel)}, {"error", "memory unavailable"}})
	}
	// Resolve the configured memory root and the document's canonical name
	// for the legacy response. Use os.Root for the actual I/O so containment
	// still holds if the filesystem changes after this check.
	full, err := filepath.EvalSymlinks(filepath.Join(rootPath, rel))
	if err == nil {
		if rel, ok = stageMemoryRelative(rootPath, full); !ok {
			return pyJSON(pyObj{{"error", "path outside memory"}})
		}
	}
	displayPath := filepath.ToSlash(rel)
	ext := strings.ToLower(filepath.Ext(rel))
	if ext == ".pdf" {
		return pyJSON(pyObj{{"path", displayPath}, {"kind", "pdf"}, {"readable", false}, {"error", stagePDFGap}})
	}
	if err != nil || ext != ".md" {
		return pyJSON(pyObj{{"path", displayPath}, {"error", "no such cogdoc"}})
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return pyJSON(pyObj{{"path", displayPath}, {"error", "memory unavailable"}})
	}
	defer root.Close()
	info, err := root.Stat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return pyJSON(pyObj{{"path", displayPath}, {"error", "no such cogdoc"}})
	}
	data, err := root.ReadFile(rel)
	if err != nil {
		return pyJSON(pyObj{{"path", displayPath}, {"error", "could not read cogdoc"}})
	}
	content := strings.ToValidUTF8(string(data), "\uFFFD")
	if section != "" {
		var found bool
		content, found = stageCogdocSection(content, section)
		if !found {
			return pyJSON(pyObj{{"path", displayPath}, {"error", "no section " + section}})
		}
	}
	capChars := 8000
	if in.MaxChars != nil {
		capChars = max(200, min(*in.MaxChars, 40000))
	}
	runes := []rune(content)
	total := len(runes)
	return pyJSON(pyObj{{"path", displayPath}, {"kind", "cogdoc"}, {"readable", true}, {"section", section},
		{"content", string(runes[:min(total, capChars)])}, {"truncated", total > capChars}, {"total_chars", total}})
}

func stageMemoryRelative(root, full string) (string, bool) {
	rel, err := filepath.Rel(root, full)
	return rel, err == nil && rel != "." && filepath.IsLocal(rel)
}

var stageCogdocHeading = regexp.MustCompile(`^(#{1,6})[\t ]+(.*)$`)

func stageCogdocSlug(s string) string {
	return strings.Trim(strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return unicode.ToLower(r)
		}
		return ' '
	}, s), " ")
}

func stageCogdocSection(content, section string) (string, bool) {
	normal := func(s string) string { return strings.Join(strings.Fields(stageCogdocSlug(s)), "-") }
	want := normal(section)
	lines := strings.Split(content, "\n")
	start, level := -1, 0
	for i, line := range lines {
		h := stageCogdocHeading.FindStringSubmatch(line)
		if h == nil {
			continue
		}
		if start < 0 {
			if normal(h[2]) == want {
				start, level = i, len(h[1])
			}
		} else if len(h[1]) <= level {
			return strings.Join(lines[start:i], "\n"), true
		}
	}
	if start < 0 {
		return "", false
	}
	return strings.Join(lines[start:], "\n"), true
}
