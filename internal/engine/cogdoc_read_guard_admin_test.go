package engine

// The kernel's own config (kernel.yaml) and log (kernel.log.jsonl) are admin
// reads on their own routes (GET /v1/config?include_raw_yaml,
// GET /v1/kernel-log). The raw content readers ask for admin for them too,
// decided on the file as opened, so no alias, symlink or rotation reaches
// them with less. Everything here is in-process and synthetic: grants minted
// on the test server's own registry, files written under a temp workspace,
// loopback only.

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const guardAdminMarker = "FAKE-KERNEL-ADMIN-PROBE-5e0a"

func TestContentReads_KernelConfigAndLogNeedAdmin(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	root := srv.cfg.WorkspaceRoot
	files := []string{
		".cog/config/kernel.yaml",
		".cog/config/kernel.yaml.bak-20261224T000000",
		".cog/run/kernel.log.jsonl",
		".cog/run/kernel.log.jsonl.1",
	}
	for _, rel := range files {
		writeProbeFile(t, filepath.Join(root, filepath.FromSlash(rel)), "# "+guardAdminMarker+"\n")
	}
	// A symlink to each from an ordinary memory path.
	mustSymlink(t, filepath.Join(root, ".cog", "config", "kernel.yaml"), filepath.Join(root, ".cog", "mem", "semantic", "kconf-link.md"))
	mustSymlink(t, filepath.Join(root, ".cog", "run", "kernel.log.jsonl"), filepath.Join(root, ".cog", "mem", "semantic", "klog-link.md"))
	// An ordinary file beside kernel.yaml stays an ordinary read.
	writeProbeFile(t, filepath.Join(root, ".cog", "config", "notes.yaml"), "ordinary config notes\n")

	uris := []string{
		"cog:conf/kernel.yaml",
		"cog:config/kernel.yaml",
		"cog://conf/kernel.yaml",
		"cog:kernel/config/kernel.yaml",
		"cog:canonical/config/kernel.yaml",
		"cog:conf/kernel.yaml.bak-20261224T000000",
		"cog:kernel/run/kernel.log.jsonl",
		"cog:canonical/run/kernel.log.jsonl",
		"cog:kernel/run/kernel.log.jsonl.1",
		"cog:mem/semantic/kconf-link.md",
		"cog:mem/semantic/klog-link.md",
	}
	// Spellings the resolver refuses or does not map onto the file (it
	// rejects "..", an absolute path, and escapes a "." segment): they must
	// not read either.
	traversal := []string{
		"cog:conf/./kernel.yaml",
		"cog:conf//kernel.yaml",
		"cog:kernel/run/./kernel.log.jsonl",
		"cog:mem/../config/kernel.yaml",
		"cog:kernel/mem/../config/kernel.yaml",
		"cog:kernel/run/../run/kernel.log.jsonl",
	}

	write := mintScopedTestGrant(t, srv, "adm-write", ScopeWrite)
	writeLedger := mintScopedTestGrant(t, srv, "adm-ledger", ScopeWrite, ScopeLedgerRead)
	writeLedgerBlocks := mintScopedTestGrant(t, srv, "adm-lb", ScopeWrite, ScopeLedgerRead, ScopeBlocksRead)
	writeAdmin := mintScopedTestGrant(t, srv, "adm-admin", ScopeWrite, ScopeAdmin)
	node := mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScopes()...)

	for _, uri := range append(append([]string{}, uris...), traversal...) {
		path := "/v1/cogdoc/read?uri=" + url.QueryEscape(uri)
		for name, tok := range map[string]string{"write": write, "write+ledger:read": writeLedger, "write+ledger:read+blocks:read": writeLedgerBlocks} {
			if _, body := doStateRead(t, ts, http.MethodGet, path, tok, "", ""); strings.Contains(body, guardAdminMarker) || strings.Contains(body, `"exists":true`) {
				t.Errorf("/v1/cogdoc/read %s as %s: %.160q, want no content", uri, name, body)
			}
		}
	}
	for _, uri := range uris {
		path := "/v1/cogdoc/read?uri=" + url.QueryEscape(uri)
		if got, body := doStateRead(t, ts, http.MethodGet, path, write, "", ""); got != http.StatusForbidden || !strings.Contains(body, ScopeAdmin) {
			t.Errorf("/v1/cogdoc/read %s as write: %d %.160q, want 403 naming admin", uri, got, body)
		}
		for name, tok := range map[string]string{"write+admin": writeAdmin, "node-root": node} {
			if got, body := doStateRead(t, ts, http.MethodGet, path, tok, "", ""); got != http.StatusOK || !strings.Contains(body, guardAdminMarker) {
				t.Errorf("/v1/cogdoc/read %s as %s: %d %.160q, want the content", uri, name, got, body)
			}
		}
	}
	if got, body := doStateRead(t, ts, http.MethodGet, "/v1/cogdoc/read?uri="+url.QueryEscape("cog:conf/notes.yaml"), write, "", ""); got != http.StatusOK || !strings.Contains(body, "ordinary config notes") {
		t.Errorf("/v1/cogdoc/read cog:conf/notes.yaml as write: %d %.160q, want the content", got, body)
	}

	// /memory/read through a symlink in memory.
	for _, link := range []string{"semantic/kconf-link.md", "semantic/klog-link.md"} {
		if got, body := doStateRead(t, ts, http.MethodGet, "/memory/read?path="+link, writeLedger, "", ""); got != http.StatusForbidden || strings.Contains(body, guardAdminMarker) {
			t.Errorf("/memory/read %s as write+ledger:read: %d, want 403", link, got)
		}
		if got, body := doStateRead(t, ts, http.MethodGet, "/memory/read?path="+link, writeAdmin, "", ""); got != http.StatusOK || !strings.Contains(body, guardAdminMarker) {
			t.Errorf("/memory/read %s as write+admin: %d %.160q, want the content", link, got, body)
		}
	}

	// MCP: cog_read_cogdoc, cog_read_file and cog_grep_files ask the same.
	m := NewMCPServer(srv.cfg, makeNucleus("Cog", "tester"), srv.process)
	refused := []*mcp.CallToolRequest{
		stampedRequest(ScopeWrite),
		stampedRequest(ScopeWrite, ScopeLedgerRead),
		stampedRequest(ScopeWrite, ScopeLedgerRead, ScopeBlocksRead),
		nil, // in-process: no caller grant
	}
	allowed := map[string]*mcp.CallToolRequest{
		"write+admin": stampedRequest(ScopeWrite, ScopeAdmin),
		"node-root":   stampedRequest(nodeRootScope),
	}
	for _, uri := range uris {
		for _, req := range refused {
			if text := toolOut(m.toolReadCogdoc(context.Background(), req, readCogdocInput{URI: uri})); strings.Contains(text, guardAdminMarker) || !strings.Contains(text, ScopeAdmin) {
				t.Errorf("cog_read_cogdoc %s without admin: %.160q, want an admin refusal", uri, text)
			}
		}
		for name, req := range allowed {
			if text := toolOut(m.toolReadCogdoc(context.Background(), req, readCogdocInput{URI: uri})); !strings.Contains(text, guardAdminMarker) {
				t.Errorf("cog_read_cogdoc %s as %s: %.160q, want the content", uri, name, text)
			}
		}
	}
	for _, uri := range traversal {
		for _, req := range append(refused, allowed["write+admin"]) {
			if text := toolOut(m.toolReadCogdoc(context.Background(), req, readCogdocInput{URI: uri})); strings.Contains(text, guardAdminMarker) {
				t.Errorf("cog_read_cogdoc %s: content returned", uri)
			}
		}
	}
	for _, rel := range files {
		for _, req := range refused {
			if text := toolOut(m.toolReadFile(context.Background(), req, readFileInput{Path: rel, Res: "full"})); strings.Contains(text, guardAdminMarker) {
				t.Errorf("cog_read_file %s without admin: content returned", rel)
			}
		}
		if text := toolOut(m.toolReadFile(context.Background(), allowed["write+admin"], readFileInput{Path: rel, Res: "full"})); !strings.Contains(text, guardAdminMarker) {
			t.Errorf("cog_read_file %s as write+admin: %.160q, want the content", rel, text)
		}
	}
	for _, rg := range []bool{true, false} {
		gm := NewMCPServer(srv.cfg, makeNucleus("Cog", "tester"), srv.process)
		gm.grepWithoutRipgrep = !rg
		for _, p := range []string{".cog", ".cog/config", ".cog/run"} {
			text := toolOut(gm.toolGrepFiles(context.Background(), stampedRequest(ScopeWrite, ScopeLedgerRead), grepFilesInput{Pattern: "KERNEL-ADMIN", Path: p, Res: "full", MaxResults: 100}))
			if strings.Contains(text, guardAdminMarker) || strings.Contains(text, "kernel.yaml") || strings.Contains(text, "kernel.log.jsonl") {
				t.Errorf("grep rg=%v %s without admin: %.200q, want nothing from the kernel's config or log", rg, p, text)
			}
		}
		text := toolOut(gm.toolGrepFiles(context.Background(), stampedRequest(ScopeWrite, ScopeAdmin), grepFilesInput{Pattern: "KERNEL-ADMIN", Path: ".cog", Res: "full", MaxResults: 100}))
		if !strings.Contains(text, guardAdminMarker) {
			t.Errorf("grep rg=%v as write+admin: %.200q, want the kernel's config and log", rg, text)
		}
	}
}

func TestContentPathClass_KernelConfigAndLog(t *testing.T) {
	t.Parallel()
	for rel, want := range map[string]contentClass{
		".cog/config/kernel.yaml":              contentAdmin,
		".cog/config/Kernel.YAML":              contentAdmin, // folded
		".cog/config/kernel.yaml.":             contentAdmin, // trailing dot trimmed
		".cog/config/kernel.yaml.bak-20261224": contentAdmin,
		".cog/run/kernel.log.jsonl":            contentAdmin | contentLedger,
		".cog/run/kernel.log.jsonl.3":          contentAdmin | contentLedger,
		".cog/run/x/.cog/config/kernel.yaml":   contentAdmin | contentLedger,
		".cog/config/sub/kernel.yaml":          contentOrdinary,
		".cog/config/kernel.yml":               contentOrdinary,
		".cog/config/notes.yaml":               contentOrdinary,
		".cog/run/sub/kernel.log.jsonl":        contentLedger,
		".cog/run/turns.jsonl":                 contentLedger,
		"config/kernel.yaml":                   contentOrdinary,
		"docs/kernel.yaml":                     contentOrdinary,
		".cog/config/kernel.local.yaml":        contentSecret,
		".cog/var/logs/serve.log":              contentLedger,
		".cog/kernel.yaml":                     contentOrdinary,
	} {
		if got := contentPathClass(rel, false); got != want {
			t.Errorf("%s: class %v, want %v", rel, got, want)
		}
	}
	// A directory is never the admin class: a search judges each file.
	for _, rel := range []string{".cog/config", ".cog/run", ".cog/config/kernel.yaml"} {
		if got := contentPathClass(rel, true); got&contentAdmin != 0 {
			t.Errorf("%s as a directory: class %v, want no admin class", rel, got)
		}
	}
}
