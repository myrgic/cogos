package engine

import (
	"context"
	"encoding/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/sdk/constellation"
	"os"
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

// A heading with an explicit anchor is found by its title, by its anchor and
// by both together; the section still ends at the next heading of its level.
func TestStageReadCogdocSectionAnchor(t *testing.T) {
	_, root := newToolSetTestServer(t)
	writeTestFile(t, filepath.Join(root, ".cog", "mem", "anchored.md"),
		"# Doc\n## Disposition policy {#disposition}\nkept\n### Classes {#disposition-classes}\nfour\n## Plain {braces}\nother\n")
	for _, tc := range []struct{ section, want string }{
		{"disposition", "## Disposition policy {#disposition}\nkept\n### Classes {#disposition-classes}\nfour"},
		{"Disposition policy", "## Disposition policy {#disposition}\nkept\n### Classes {#disposition-classes}\nfour"},
		{"disposition-policy-disposition", "## Disposition policy {#disposition}\nkept\n### Classes {#disposition-classes}\nfour"},
		{"disposition-classes", "### Classes {#disposition-classes}\nfour"},
		{"Plain", ""},
		{"Plain braces", "## Plain {braces}\nother\n"},
	} {
		got := readCogdocAs(t, root, "anchored.md", tc.section, true)
		if got.Content != tc.want || (tc.want == "") != (got.Error != "") {
			t.Errorf("section %q = %+v, want %q", tc.section, got, tc.want)
		}
	}
	if got := readCogdocAs(t, root, "anchored.md#disposition", "", true); !strings.Contains(got.Content, "kept") {
		t.Errorf("#disposition = %+v", got)
	}
}

// indexStageCogdocs writes files (workspace-relative) and builds the real
// index over them, with architecture/ declared as an extra root and
// .cog/workers/ excluded.
func indexStageCogdocs(t *testing.T, root string, files map[string]string) {
	t.Helper()
	files[".cog/config/cogdocs.yaml"] = "requiredPaths: [architecture/]\nexcludePaths: [.cog/workers/]\n"
	for rel, body := range files {
		name := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, name, body)
	}
	c, err := constellation.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.IndexWorkspace(); err != nil {
		t.Fatal(err)
	}
}

func stageTestCogdoc(title, body string) string {
	return "---\ntitle: " + title + "\ntype: note\n---\n" + body + "\n"
}

type stageReadReply struct {
	Path, Content, Error, Kind string
	Readable                   bool
}

func readCogdocAs(t *testing.T, root, path, section string, owner bool) stageReadReply {
	t.Helper()
	var out stageReadReply
	text := stageReadCogdocText(root, stageReadCogdocIn{Path: path, Section: section}, owner)
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("%s: %v\n%s", path, err, text)
	}
	return out
}

// Every document hit memory_search returns opens by its uri and by its path,
// through the real sign-in door, for an owner seat. The legacy claude.ai
// caller sees the same hits and still opens only those under .cog/mem.
func TestStageReadCogdocOpensEverySearchHit(t *testing.T) {
	e := newOAuthDoorEnv(t, nil)
	want := map[string]string{
		"cog:mem/semantic/note.cog.md":                 ".cog/mem/semantic/note.cog.md",
		"cog:docs/guide.cog.md":                        ".cog/docs/guide.cog.md",
		"cog:adr/choice.cog.md":                        ".cog/adr/choice.cog.md",
		"cog://workspace/.cog/conf/spec/format.cog.md": ".cog/conf/spec/format.cog.md",
		"cog://workspace/architecture/adrs/one.cog.md": "architecture/adrs/one.cog.md",
	}
	files := map[string]string{}
	for uri, rel := range want {
		files[rel] = stageTestCogdoc("T", "zebrafish body of "+uri)
	}
	indexStageCogdocs(t, e.s.cfg.WorkspaceRoot, files)

	for _, tc := range []struct {
		name, client, redirect, verifier string
		owner                            bool
	}{
		{"owner seat", stageOAuthDuetClient, doorClaudeCB, doorVerifierAlt, true},
		{"legacy claude.ai", stageOAuthClaudeAIClient, doorClaudeCB, testVerifier, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e.t = t
			sess, _ := e.connect(e.signIn(tc.client, tc.redirect, tc.verifier).AccessToken)
			call := func(name string, args map[string]any, out any) {
				t.Helper()
				res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal([]byte(probeResultText(res)), out); err != nil {
					t.Fatalf("%s: %v\n%s", name, err, probeResultText(res))
				}
			}
			var found struct {
				Results []struct{ Path, URI string }
			}
			call("memory_search", map[string]any{"query": "zebrafish", "limit": 20}, &found)
			if len(found.Results) != len(want) {
				t.Fatalf("search returned %+v, want the %d documents", found.Results, len(want))
			}
			for _, hit := range found.Results {
				if _, ok := want[hit.URI]; !ok {
					t.Errorf("unexpected hit uri %q", hit.URI)
				}
				opens := tc.owner || strings.HasPrefix(hit.URI, "cog:mem/")
				for _, name := range []string{hit.URI, hit.Path} {
					var got stageReadReply
					call("read_cogdoc", map[string]any{"path": name}, &got)
					if got.Readable != opens || strings.Contains(got.Content, "zebrafish") != opens {
						t.Errorf("read %q = %+v, want readable %v", name, got, opens)
					}
					if !opens && got.Error != "path outside memory" {
						t.Errorf("read %q error = %q, want path outside memory", name, got.Error)
					}
				}
			}
		})
	}
}

func TestStageReadCogdocNameForms(t *testing.T) {
	_, root := newToolSetTestServer(t)
	indexStageCogdocs(t, root, map[string]string{
		".cog/mem/semantic/note.cog.md": stageTestCogdoc("Note", "note body"),
		".cog/mem/semantic/plain.md":    "plain body\n",
		".cog/mem/shared/both.cog.md":   stageTestCogdoc("Mem", "memory copy"),
		"architecture/one.cog.md":       stageTestCogdoc("One", "# Part\none body\n# Rest\nrest body"),
		"shared/both.cog.md":            stageTestCogdoc("Other", "workspace copy"),
	})
	const one = "cog://workspace/architecture/one.cog.md"
	for _, tc := range []struct{ name, path, content string }{
		{one, one, "one body"},
		{"cog://workspace/architecture/one", one, "one body"},
		{"architecture/one.cog.md", one, "one body"},
		{"architecture/one", one, "one body"},
		{"cog:mem/semantic/note", "semantic/note.cog.md", "note body"},
		{"semantic/plain", "semantic/plain.md", "plain body"},
		{"cog://mem/semantic/plain.md", "semantic/plain.md", "plain body"},
		{"cog://workspace/.cog/mem/semantic/note.cog.md", "semantic/note.cog.md", "note body"},
		{"shared/both.cog.md", "shared/both.cog.md", "memory copy"},
	} {
		if got := readCogdocAs(t, root, tc.name, "", true); !got.Readable || got.Path != tc.path || !strings.Contains(got.Content, tc.content) {
			t.Errorf("read %q = %+v", tc.name, got)
		}
	}
	if got := readCogdocAs(t, root, "cog://workspace/architecture/one#part", "", true); !strings.Contains(got.Content, "one body") || strings.Contains(got.Content, "rest body") {
		t.Errorf("section read = %+v", got)
	}

	// A workspace reached through a symlink: hits carry the resolved path.
	link := filepath.Join(t.TempDir(), "ws")
	if err := os.Symlink(root, link); err != nil {
		t.Skip(err)
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"architecture/one.cog.md", ".cog/mem/semantic/note.cog.md"} {
		if got := readCogdocAs(t, link, filepath.Join(real, filepath.FromSlash(rel)), "", true); !got.Readable {
			t.Errorf("resolved path %q through a linked workspace = %+v", rel, got)
		}
	}
}

// Naming a refused document directly does not open it, for the owner, in any
// form, whether or not the index holds it.
func TestStageReadCogdocRefusals(t *testing.T) {
	_, root := newToolSetTestServer(t)
	const secret = "zebrafish-secret"
	refused := []string{
		// Indexed (the indexer walks .cog), still refused.
		".cog/vault/key.cog.md", ".cog/secrets/key.cog.md", ".cog/credentials/key.cog.md",
		".cog/run/scratch.cog.md", ".cog/config/identity.cog.md", ".cog/ledger/s1/entry.cog.md",
		".cog/state/x.cog.md", ".cog/node/x.cog.md", ".cog/approvals/x.cog.md", ".cog/observatory/x.cog.md",
		"architecture/vault/key.cog.md",
		// Never indexed.
		".cog/.state/x.cog.md", ".cog/workers/r1/doc.cog.md", "elsewhere/doc.cog.md", ".cog/docs/hidden.cog.md",
		"architecture/plain.md", "architecture/data.cog.yaml", "architecture/data.cog.hcl",
		".cog/run/events.jsonl", ".cog/ledger/s1/events.jsonl", ".cog/config/kernel.yaml", "architecture/.env",
	}
	files := map[string]string{"architecture/ok.cog.md": stageTestCogdoc("OK", "fine")}
	for _, rel := range refused {
		files[rel] = stageTestCogdoc("S", secret)
	}
	files[".cog/docs/hidden.cog.md"] = "---\ntitle: S\nstatus: deprecated\n---\n" + secret + "\n"
	indexStageCogdocs(t, root, files)
	if got := readCogdocAs(t, root, "architecture/ok.cog.md", "", true); !got.Readable {
		t.Fatalf("control document = %+v", got)
	}

	// Links: out of the workspace, and an indexed name onto a refused file.
	outside := filepath.Join(t.TempDir(), "out.cog.md")
	writeTestFile(t, outside, stageTestCogdoc("S", secret))
	for name, target := range map[string]string{
		"architecture/escape.cog.md":     outside,
		".cog/mem/semantic/escape.md":    outside,
		"architecture/to-vault.cog.md":   filepath.Join(root, ".cog", "vault", "key.cog.md"),
		".cog/mem/semantic/to-vault.md":  filepath.Join(root, ".cog", "vault", "key.cog.md"),
		"architecture/to-ledger.cog.md":  filepath.Join(root, ".cog", "ledger", "s1", "events.jsonl"),
		".cog/mem/semantic/to-config.md": filepath.Join(root, ".cog", "config", "kernel.yaml"),
	} {
		if err := os.Symlink(target, filepath.Join(root, filepath.FromSlash(name))); err != nil {
			t.Skip(err)
		}
		refused = append(refused, name)
	}
	c, err := constellation.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.IndexWorkspace(); err != nil {
		t.Fatal(err)
	}

	for _, rel := range refused {
		names := []string{rel, "cog://workspace/" + rel, "cog://workspace/architecture/../" + rel, filepath.Join(root, filepath.FromSlash(rel))}
		names = append(names, strings.TrimSuffix(rel, ".cog.md"), strings.TrimPrefix(rel, ".cog/"))
		for _, name := range names {
			if got := readCogdocAs(t, root, name, "", true); got.Readable || got.Error == "" || got.Content != "" {
				t.Errorf("read %q = %+v, want a refusal", name, got)
			}
		}
	}
	// A refused document reads exactly like one that isn't there.
	there := readCogdocAs(t, root, "cog://workspace/.cog/vault/key", "", true)
	absent := readCogdocAs(t, root, "cog://workspace/.cog/vault/kex", "", true)
	if there.Error != absent.Error || strings.Replace(there.Path, "key", "kex", 1) != absent.Path {
		t.Errorf("refused document %+v differs from an absent one %+v", there, absent)
	}
	for _, name := range []string{
		"../" + filepath.Base(filepath.Dir(outside)) + "/out.cog.md", outside, "", ".", "/",
		"cog://workspace/../out.cog.md", "cog://workspace/architecture/../../out.cog.md",
		"cog:mem/../docs/hidden.cog.md", "cog:mem/../../architecture/ok.cog.md", "../../architecture/ok.cog.md",
		"cog:docs/../vault/key.cog.md",
	} {
		if got := readCogdocAs(t, root, name, "", true); got.Error != "path outside memory" {
			t.Errorf("read %q = %+v, want path outside memory", name, got)
		}
	}

	// No index: nothing outside .cog/mem can be a hit, so nothing opens.
	if err := os.RemoveAll(filepath.Join(root, ".cog", ".state")); err != nil {
		t.Fatal(err)
	}
	if got := readCogdocAs(t, root, "architecture/ok.cog.md", "", true); got.Readable {
		t.Errorf("read without an index = %+v", got)
	}
}

func TestStageCallerIsOwner(t *testing.T) {
	stage := WithMCPToolSet(context.Background(), MCPToolSetStage)
	seat := stageOAuthAttribution(stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthDotClient})
	guest, who, client := seat, seat, seat
	guest.Guest = "guest1"
	who.Who = "someone"
	client.ClientID = "https://example.com/client.json"
	for name, tc := range map[string]struct {
		ctx  context.Context
		want bool
	}{
		"operator":            {context.Background(), true},
		"owner seat":          {withStageAttribution(stage, seat), true},
		"no attribution":      {stage, false},
		"unnamed tool set":    {WithMCPToolSet(context.Background(), ""), false},
		"legacy claude.ai":    {withStageAttribution(stage, stageOAuthAttribution(stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthClaudeAIClient})), false},
		"guest":               {withStageAttribution(stage, guest), false},
		"non-owner principal": {withStageAttribution(stage, who), false},
		"unregistered client": {withStageAttribution(stage, client), false},
		"other actor":         {withStageAttribution(stage, stageOAuthAttribution(stageOAuthPrincipal{Actor: "someone", ClientID: stageOAuthDotClient})), false},
	} {
		if got := stageCallerIsOwner(tc.ctx); got != tc.want {
			t.Errorf("%s: owner = %v, want %v", name, got, tc.want)
		}
	}
}

// A document longer than one call may return is read to its end by following
// next_offset, whole and within a section.
func TestStageReadCogdocReadsOnToTheEnd(t *testing.T) {
	m, root := newToolSetTestServer(t)
	section := "## Long\n" + strings.Repeat("é1234567\n", 5500) + "the end"
	doc := "# Doc\nintro\n" + section
	writeTestFile(t, filepath.Join(root, ".cog", "mem", "long.md"), doc)
	srv := serveWithToolSets(t, m)

	type page struct {
		Content            string
		Truncated          bool
		TotalChars, Offset int
		NextOffset         *int
	}
	read := func(args map[string]any) (p page) {
		t.Helper()
		args["path"] = "long.md"
		var raw struct {
			Content    string
			Truncated  bool
			TotalChars int  `json:"total_chars"`
			Offset     int  `json:"offset"`
			NextOffset *int `json:"next_offset"`
		}
		if err := json.Unmarshal([]byte(probeResultText(callStageTool(t, srv.URL, "read_cogdoc", args))), &raw); err != nil {
			t.Fatal(err)
		}
		return page(raw)
	}
	for _, tc := range []struct{ section, want string }{{"", doc}, {"Long", section}} {
		var got strings.Builder
		offset, calls := 0, 0
		for {
			p := read(map[string]any{"section": tc.section, "max_chars": 40000, "offset": offset})
			if calls++; calls > 5 || p.Offset != offset || p.TotalChars != len([]rune(tc.want)) || p.Truncated != (p.NextOffset != nil) {
				t.Fatalf("section %q, call %d at %d: %d chars, %+v", tc.section, calls, offset, len([]rune(p.Content)), p.NextOffset)
			}
			got.WriteString(p.Content)
			if p.NextOffset == nil {
				break
			}
			offset = *p.NextOffset
		}
		if got.String() != tc.want || calls != 2 {
			t.Errorf("section %q: the %d parts are not the text", tc.section, calls)
		}
	}
	total := len([]rune(doc))
	for offset, want := range map[int]int{-5: 0, total: total} {
		if p := read(map[string]any{"offset": offset}); p.Offset != want {
			t.Errorf("offset %d read from %d, want %d", offset, p.Offset, want)
		}
	}
	// The document was cut shorter between two parts.
	for _, offset := range []int{total + 1, 1 << 40} {
		got := probeResultText(callStageTool(t, srv.URL, "read_cogdoc", map[string]any{"path": "long.md", "offset": offset}))
		if !strings.Contains(got, "offset is past the end") || strings.Contains(got, `"content"`) {
			t.Errorf("offset %d of %d: %.200s", offset, total, got)
		}
	}
}

// A section that is not there is answered with the ones that are.
func TestStageReadCogdocNamesTheSections(t *testing.T) {
	m, root := newToolSetTestServer(t)
	writeTestFile(t, filepath.Join(root, ".cog", "mem", "doc.md"), "# One\nbody\n## Two things {#two}\nmore\n")
	srv := serveWithToolSets(t, m)
	var out struct {
		Error    string
		Sections []string
	}
	text := probeResultText(callStageTool(t, srv.URL, "read_cogdoc", map[string]any{"path": "doc.md", "section": "Too"}))
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.Error != "no section Too" || !slices.Equal(out.Sections, []string{"One", "Two things {#two}"}) {
		t.Fatalf("%v: %s", err, text)
	}
	for _, s := range out.Sections {
		if got := probeResultText(callStageTool(t, srv.URL, "read_cogdoc", map[string]any{"path": "doc.md", "section": s})); strings.Contains(got, `"error"`) {
			t.Errorf("section %q was offered and does not open: %s", s, got)
		}
	}
	for n, want := range map[int]bool{stageCogdocHeadingsMax: false, stageCogdocHeadingsMax + 1: true} {
		got, more := stageCogdocHeadings(strings.Repeat("# h\n", n))
		if len(got) != stageCogdocHeadingsMax || more != want {
			t.Errorf("%d headings: %d listed, more %v", n, len(got), more)
		}
	}
}
