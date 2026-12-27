package engine

import (
	"context"
	"database/sql"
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
	Offset   int    `json:"offset,omitempty"`
}

func (m *MCPServer) registerStageCogdocTools() {
	addScopedTool(m, &mcp.Tool{
		Name: "read_cogdoc", Title: "Read cogdoc",
		Description: "Read one Markdown CogDoc from this node's workspace. Pass the path or URI from memory_search, or a path under .cog/mem, optionally with #heading or section. " +
			"Returns at most max_chars characters of content (default 8000, at most 40000), total_chars and truncated. " +
			"When truncated is true, call again with offset=next_offset for the rest; if total_chars has changed, the document was edited in between, so start again. A section that is not there is answered with the document's sections. Raw PDFs are not readable.",
		Annotations:  &mcp.ToolAnnotations{Title: "Read cogdoc", ReadOnlyHint: true, DestructiveHint: stageBool(false)},
		OutputSchema: stageTextOutputSchema("read_cogdoc"),
	}, withToolObserver(m, "read_cogdoc", m.toolStageReadCogdoc))
}

func (m *MCPServer) toolStageReadCogdoc(ctx context.Context, _ *mcp.CallToolRequest, in stageReadCogdocIn) (*mcp.CallToolResult, any, error) {
	return stageTextResult(stageReadCogdocText(m.cfg.WorkspaceRoot, in, stageCallerIsOwner(ctx)))
}

// stageCallerIsOwner reports whether the call acts for the owner: an operator
// (no tool set named, mcp_tool_sets.go) or a registered OAuth seat under the
// owner's principal. A guest, the legacy claude-web caller and a caller with
// no attribution are not.
func stageCallerIsOwner(ctx context.Context) bool {
	if _, scoped := MCPToolSetFromContext(ctx); !scoped {
		return true
	}
	a, ok := stageAttributionFromContext(ctx)
	if !ok || a.Guest != "" || a.Legacy || a.Who != "" {
		return false
	}
	_, seat := stageOAuthSeats[a.ClientID]
	principal, _ := a.Origin["principal"].(string)
	return seat && principal == oauthActor
}

const (
	stageCogdocOutside = "path outside memory"
	stageCogdocMissing = "no such cogdoc"
	stageCogdocNoRoot  = "memory unavailable"
)

// stageCogdocForms maps each path form memory_search emits (pathToMemURI),
// and the older memory forms, to its workspace directory. First match wins.
var stageCogdocForms = [][2]string{
	{"cog://workspace/", "."},
	{"cog://mem/", ".cog/mem"}, {"cog:mem/", ".cog/mem"}, {".cog/mem/", ".cog/mem"}, {`.cog\mem\`, ".cog/mem"},
	{"cog:docs/", ".cog/docs"}, {"cog:adr/", ".cog/adr"},
	{".cog/", ".cog"},
}

// stageCogdocFile is a document read_cogdoc may open: rel under root, both
// symlink-resolved, and the name shown to the caller.
type stageCogdocFile struct{ root, rel, display string }

// stageFindCogdoc resolves what the caller named to a readable file, or says
// why not. A bare relative path is tried under .cog/mem first, then, for the
// owner, under the workspace.
func stageFindCogdoc(workspace, name string, owner bool) (stageCogdocFile, string) {
	mem := filepath.Join(workspace, ".cog", "mem")
	if filepath.IsAbs(name) {
		// A hit's path is symlink-resolved, so it may not start with the
		// configured root.
		for _, dir := range []string{workspace, mem} {
			if real, err := filepath.EvalSymlinks(dir); err == nil {
				if rel, ok := stageMemoryRelative(real, name); ok {
					name = filepath.Join(dir, rel)
					break
				}
			}
		}
		return stageLocateCogdoc(workspace, name, owner)
	}
	for _, form := range stageCogdocForms {
		if rest, ok := strings.CutPrefix(name, form[0]); ok {
			base := filepath.Join(workspace, form[1])
			full := filepath.Join(base, rest)
			if _, ok := stageMemoryRelative(base, full); !ok {
				return stageCogdocFile{}, stageCogdocOutside
			}
			return stageLocateCogdoc(workspace, full, owner)
		}
	}
	full := filepath.Join(mem, name)
	if _, ok := stageMemoryRelative(mem, full); !ok {
		return stageCogdocFile{}, stageCogdocOutside
	}
	f, refusal := stageLocateCogdoc(workspace, full, owner)
	if refusal != "" && owner {
		if g, r := stageLocateCogdoc(workspace, filepath.Join(workspace, name), owner); r == "" {
			return g, ""
		}
	}
	return f, refusal
}

// stageLocateCogdoc applies the access rule to one absolute path. Under
// .cog/mem any Markdown file is readable, by every caller. Elsewhere in the
// workspace only the owner reads, and only what search can return
// (stageCogdocSearchable).
func stageLocateCogdoc(workspace, path string, owner bool) (stageCogdocFile, string) {
	base := filepath.Join(workspace, ".cog", "mem")
	rel, inMem := stageMemoryRelative(base, path)
	if !inMem {
		var ok bool
		base = workspace
		if rel, ok = stageMemoryRelative(base, path); !ok || !owner {
			return stageCogdocFile{}, stageCogdocOutside
		}
	}
	// A refusal shows the name as asked: naming the file the suffix probe
	// below found would tell the caller that a refused document exists.
	f := stageCogdocFile{rel: rel, display: filepath.ToSlash(rel)}
	if !inMem {
		f.display = pathToMemURI(workspace, filepath.Join(workspace, rel))
	}
	if ext := strings.ToLower(filepath.Ext(path)); ext != ".md" && ext != ".pdf" {
		for _, suffix := range []string{".cog.md", ".md"} {
			if info, err := os.Stat(path + suffix); err == nil && info.Mode().IsRegular() {
				f.rel += suffix
				break
			}
		}
	}
	// Resolve the root and the document's canonical name here. The caller
	// uses os.Root for the actual I/O so containment still holds if the
	// filesystem changes after this check.
	var err error
	if f.root, err = filepath.EvalSymlinks(base); err != nil {
		return f, stageCogdocNoRoot
	}
	full, err := filepath.EvalSymlinks(filepath.Join(f.root, f.rel))
	if err != nil {
		return f, stageCogdocMissing
	}
	if real, ok := stageMemoryRelative(f.root, full); ok && inMem {
		f.rel, f.display = real, filepath.ToSlash(real)
		if !strings.EqualFold(filepath.Ext(real), ".md") {
			return f, stageCogdocMissing
		}
		return f, ""
	}
	if !owner {
		return stageCogdocFile{}, stageCogdocOutside
	}
	asked := []string{filepath.Join(base, f.rel), filepath.Join(f.root, f.rel)}
	if f.root, err = filepath.EvalSymlinks(workspace); err != nil {
		return f, stageCogdocNoRoot
	}
	real, ok := stageMemoryRelative(f.root, full)
	if !ok {
		return stageCogdocFile{}, stageCogdocOutside
	}
	if stageCogdocPrivate(real) || !inMem && stageCogdocPrivate(f.rel) || !stageCogdocSearchable(workspace, full, asked...) {
		return f, stageCogdocMissing
	}
	f.rel, f.display = real, pathToMemURI(f.root, full)
	return f, ""
}

// stageCogdocPrivate reports whether a workspace path is in a directory that
// holds secrets, configuration or runtime state. The indexer walks all of
// .cog but .state, so a .cog.md there can be a search hit; it still does not
// open here.
func stageCogdocPrivate(rel string) bool {
	parts := strings.Split(strings.ToLower(filepath.ToSlash(rel)), "/")
	for i, part := range parts[:len(parts)-1] {
		switch part {
		case ".state", "vault", "secrets", "credentials":
			return true
		case "approvals", "blobs", "config", "etc", "ledger", "node", "observatory", "run", "state", "var":
			if i > 0 && parts[i-1] == ".cog" {
				return true
			}
		}
	}
	return false
}

// stageCogdocSearchable reports whether memory_search can return the document:
// the index itself holds a row for it, under its resolved path or the alias
// the indexer walked (sdk/constellation indexer.go), that the search query
// does not hide. Asking the index rather than repeating the indexer's roots
// and exclusions keeps read and search from drifting. No index: not readable.
func stageCogdocSearchable(workspace, full string, aliases ...string) bool {
	if !strings.HasSuffix(full, ".cog.md") {
		return false
	}
	dbPath := filepath.Join(workspace, ".cog", ".state", "constellation.db")
	if _, err := os.Stat(dbPath); err != nil {
		return false
	}
	db, err := sql.Open("sqlite3", dbPath+"?mode=ro&_journal_mode=WAL&_busy_timeout=3000")
	if err != nil {
		return false
	}
	defer db.Close()
	for _, p := range append([]string{full}, aliases...) {
		var one int
		if db.QueryRow(`SELECT 1 FROM documents WHERE path = ? AND COALESCE(status, '') != 'deprecated' LIMIT 1`, p).Scan(&one) == nil {
			return true
		}
	}
	return false
}

func stageReadCogdocText(workspace string, in stageReadCogdocIn, owner bool) string {
	p, frag, _ := strings.Cut(strings.TrimFunc(in.Path, pyIsSpace), "#")
	section := in.Section
	if section == "" {
		section = frag
	}
	section = strings.TrimFunc(section, pyIsSpace)
	f, refusal := stageFindCogdoc(workspace, p, owner)
	if refusal == stageCogdocOutside {
		return pyJSON(pyObj{{"error", refusal}})
	}
	rootPath, rel, displayPath := f.root, f.rel, f.display
	if strings.EqualFold(filepath.Ext(rel), ".pdf") {
		return pyJSON(pyObj{{"path", displayPath}, {"kind", "pdf"}, {"readable", false}, {"error", stagePDFGap}})
	}
	if refusal != "" {
		return pyJSON(pyObj{{"path", displayPath}, {"error", refusal}})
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
		text, found := stageCogdocSection(content, section)
		if !found {
			sections, more := stageCogdocHeadings(content)
			return pyJSON(pyObj{{"path", displayPath}, {"error", "no section " + section}, {"sections", sections}, {"sections_truncated", more}})
		}
		content = text
	}
	capChars := 8000
	if in.MaxChars != nil {
		capChars = max(200, min(*in.MaxChars, 40000))
	}
	runes := []rune(content)
	total := len(runes)
	if in.Offset > total {
		// Empty content would read as the end of a document that was cut
		// shorter since the last part.
		return pyJSON(pyObj{{"path", displayPath}, {"error", "offset is past the end: the text may have been edited since the last part, so start again without offset"},
			{"section", section}, {"total_chars", total}})
	}
	start := max(0, in.Offset)
	end := min(total, start+capChars)
	var next any
	if end < total {
		next = end
	}
	return pyJSON(pyObj{{"path", displayPath}, {"kind", "cogdoc"}, {"readable", true}, {"section", section},
		{"content", string(runes[start:end])}, {"truncated", end < total}, {"total_chars", total},
		{"offset", start}, {"next_offset", next}})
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

// stageCogdocAnchor is an explicit anchor at the end of a heading: {#name}.
var stageCogdocAnchor = regexp.MustCompile(`[\t ]*\{#([^{}\t ]+)\}[\t ]*$`)

// stageCogdocHeadingIs reports whether a heading's text is the section asked
// for: by its title, by its anchor, or by the two together.
func stageCogdocHeadingIs(heading, want string) bool {
	if stageCogdocNormal(heading) == want {
		return true
	}
	a := stageCogdocAnchor.FindStringSubmatchIndex(heading)
	return a != nil && (stageCogdocNormal(heading[:a[0]]) == want || stageCogdocNormal(heading[a[2]:a[3]]) == want)
}

func stageCogdocNormal(s string) string {
	return strings.Join(strings.Fields(stageCogdocSlug(s)), "-")
}

// stageCogdocHeadingsMax bounds the headings a missing section is answered with.
const stageCogdocHeadingsMax = 100

// stageCogdocHeadings is the headings a section can be asked for by, in order,
// and whether there are more than it lists.
func stageCogdocHeadings(content string) (out []any, more bool) {
	out = []any{}
	for _, line := range strings.Split(content, "\n") {
		if h := stageCogdocHeading.FindStringSubmatch(line); h != nil {
			if len(out) == stageCogdocHeadingsMax {
				return out, true
			}
			out = append(out, clipRunes(strings.TrimSpace(h[2]), 200))
		}
	}
	return out, false
}

func stageCogdocSection(content, section string) (string, bool) {
	want := stageCogdocNormal(section)
	lines := strings.Split(content, "\n")
	start, level := -1, 0
	for i, line := range lines {
		h := stageCogdocHeading.FindStringSubmatch(line)
		if h == nil {
			continue
		}
		if start < 0 {
			if stageCogdocHeadingIs(h[2], want) {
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
