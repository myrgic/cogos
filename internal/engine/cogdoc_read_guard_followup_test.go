package engine

// Follow-up review of the content-read guard: the ledger-family MCP tools,
// the block store, the narrowed deny list, Windows names, per-search roots
// and ripgrep's config file.

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const guardBlobMarker = "FAKE-BLOB-GUARD-PROBE-c41d"

// callDeferred calls a deferred tool the way cog_tool_invoke does, so the
// scope gate applied at registration runs.
func callDeferred(t *testing.T, m *MCPServer, name string, req *mcp.CallToolRequest, args any) string {
	t.Helper()
	h, ok := m.deferredHandlers[name]
	if !ok {
		t.Fatalf("%s: not a deferred tool", name)
	}
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	res, err := h(context.Background(), req, raw)
	if err != nil {
		return "TOOL ERROR: " + err.Error()
	}
	return extractTextContent(res)
}

// Item 1: the ledger tools answered a write-only grant.
func TestLedgerFamilyTools_NeedLedgerRead(t *testing.T) {
	t.Parallel()
	root := makeWorkspace(t)
	m := guardTestServer(t, root)
	appendTestEvent(t, root, "sess-guard", "insight.captured", map[string]interface{}{"summary": guardLedgerMarker}, "")

	gated := map[string]any{
		"cog_read_ledger":       map[string]any{"session_id": "sess-guard"},
		"cog_read_events":       map[string]any{},
		"cog_tail_events":       map[string]any{"max_events": 1, "max_duration": "1s"},
		"cog_read_tool_calls":   map[string]any{"include_args": true, "include_output": true},
		"cog_tail_tool_calls":   map[string]any{},
		"cog_read_conversation": map[string]any{"session_id": "sess-guard"},
		"cog_search_traces":     map[string]any{"substring": "PROBE"},
	}
	for name, args := range gated {
		for _, req := range []*mcp.CallToolRequest{stampedRequest(ScopeWrite), stampedRequest(ScopeWrite, ScopeBlocksRead), nil} {
			text := callDeferred(t, m, name, req, args)
			if strings.Contains(text, guardLedgerMarker) {
				t.Errorf("%s without ledger:read: ledger content returned", name)
			}
			if !strings.Contains(text, "refused") || !strings.Contains(text, ScopeLedgerRead) {
				t.Errorf("%s without ledger:read: %.200q, want a ledger:read refusal", name, text)
			}
		}
	}
	// With the scope (or node-root) they answer.
	for _, scopes := range [][]string{{ScopeWrite, ScopeLedgerRead}, {nodeRootScope}} {
		for _, name := range []string{"cog_read_ledger", "cog_read_events"} {
			if text := callDeferred(t, m, name, stampedRequest(scopes...), gated[name]); !strings.Contains(text, guardLedgerMarker) {
				t.Errorf("%s with %v: %.300q, want the ledger content", name, scopes, text)
			}
		}
	}
	// The stdio operator keeps full reads.
	op := guardTestServer(t, root)
	op.stdioOperator.Store(true)
	if text := callDeferred(t, op, "cog_read_events", nil, gated["cog_read_events"]); !strings.Contains(text, guardLedgerMarker) {
		t.Errorf("stdio operator cog_read_events: %.300q, want the ledger content", text)
	}
}

// The kernel log and the raw kernel.yaml are admin reads over HTTP
// (GET /v1/kernel-log, GET /v1/config?include_raw_yaml); the MCP tools that
// return them need admin too.
func TestKernelLogAndRawConfigTools_NeedAdmin(t *testing.T) {
	t.Parallel()
	root := makeWorkspace(t)
	m := guardTestServer(t, root)
	m.cfg.EnableConfigMutation = true
	writeProbeFile(t, filepath.Join(root, ".cog", "run", "kernel.log.jsonl"), `{"level":"INFO","msg":"`+guardLedgerMarker+`"}`+"\n")
	writeProbeFile(t, filepath.Join(root, ".cog", "config", "kernel.yaml"), "port: 6931\n# "+guardLedgerMarker+"\n")

	for _, req := range []*mcp.CallToolRequest{stampedRequest(ScopeWrite), stampedRequest(ScopeWrite, ScopeLedgerRead), nil} {
		if text := callDeferred(t, m, "cog_tail_kernel_log", req, map[string]any{}); strings.Contains(text, guardLedgerMarker) || !strings.Contains(text, ScopeAdmin) {
			t.Errorf("cog_tail_kernel_log without admin: %.200q, want an admin refusal", text)
		}
		text := callDeferred(t, m, "cog_read_config", req, map[string]any{"include_raw_yaml": true})
		if strings.Contains(text, guardLedgerMarker) || !strings.Contains(text, "refused") {
			t.Errorf("cog_read_config include_raw_yaml without admin: %.200q, want a refusal", text)
		}
	}
	// Without the raw file, cog_read_config keeps its own gate only.
	if text := callDeferred(t, m, "cog_read_config", stampedRequest(ScopeWrite), map[string]any{}); strings.Contains(text, "refused") {
		t.Errorf("cog_read_config without include_raw_yaml: %.200q, want the effective config", text)
	}
	for _, scopes := range [][]string{{ScopeWrite, ScopeAdmin}, {nodeRootScope}} {
		if text := callDeferred(t, m, "cog_tail_kernel_log", stampedRequest(scopes...), map[string]any{}); !strings.Contains(text, guardLedgerMarker) {
			t.Errorf("cog_tail_kernel_log with %v: %.300q, want the log", scopes, text)
		}
		if text := callDeferred(t, m, "cog_read_config", stampedRequest(scopes...), map[string]any{"include_raw_yaml": true}); !strings.Contains(text, guardLedgerMarker) {
			t.Errorf("cog_read_config include_raw_yaml with %v: %.300q, want the raw file", scopes, text)
		}
	}
}

// Item 2: the file tools read stored chats out of .cog/blobs, which
// GET /v1/blobs and /v1/blocks gate behind blocks:read.
func TestBlockStore_NeedsBlocksRead(t *testing.T) {
	t.Parallel()
	root := makeWorkspace(t)
	m := guardTestServer(t, root)
	blob := filepath.Join(root, ".cog", "blobs", "ab", "abcdef0123456789")
	writeProbeFile(t, blob, guardBlobMarker)

	for _, scopes := range [][]string{{ScopeWrite}, {ScopeWrite, ScopeLedgerRead}} {
		req := stampedRequest(scopes...)
		for _, res := range []string{"abstract", "full"} {
			text := toolOut(m.toolReadFile(context.Background(), req, readFileInput{Path: blob, Res: res}))
			if strings.Contains(text, guardBlobMarker) || !strings.Contains(text, ScopeBlocksRead) {
				t.Errorf("cog_read_file blob %v res=%s: %.200q, want a blocks:read refusal", scopes, res, text)
			}
		}
		for _, p := range []string{"", ".cog", ".cog/blobs"} {
			text := toolOut(m.toolGrepFiles(context.Background(), req, grepFilesInput{Pattern: "BLOB-GUARD", Path: p, Res: "full"}))
			if strings.Contains(text, guardBlobMarker) || strings.Contains(text, "abcdef0123456789") {
				t.Errorf("cog_grep_files %q %v: blob returned: %.200q", p, scopes, text)
			}
		}
		if text := toolOut(m.toolReadCogdoc(context.Background(), req, readCogdocInput{URI: "cog:kernel/blobs/ab/abcdef0123456789"})); strings.Contains(text, guardBlobMarker) {
			t.Errorf("cog_read_cogdoc blob %v: blob returned", scopes)
		}
		for _, name := range []string{"cog_assets_list", "cog_assets_get"} {
			if text := callDeferred(t, m, name, req, map[string]any{"hash": "abcdef0123456789"}); !strings.Contains(text, "refused") {
				t.Errorf("%s %v: %.200q, want a blocks:read refusal", name, scopes, text)
			}
		}
	}
	// blocks:read reads it, through both file tools.
	req := stampedRequest(ScopeWrite, ScopeBlocksRead)
	if text := toolOut(m.toolReadFile(context.Background(), req, readFileInput{Path: blob, Res: "full"})); !strings.Contains(text, guardBlobMarker) {
		t.Errorf("cog_read_file blob with blocks:read: %.200q, want the blob", text)
	}
	if text := toolOut(m.toolGrepFiles(context.Background(), req, grepFilesInput{Pattern: "BLOB-GUARD", Path: ".cog/blobs", Res: "full"})); !strings.Contains(text, guardBlobMarker) {
		t.Errorf("cog_grep_files blob with blocks:read: %.200q, want the blob", text)
	}
	if text := callDeferred(t, m, "cog_assets_list", req, map[string]any{}); strings.Contains(text, "refused") {
		t.Errorf("cog_assets_list with blocks:read: %.200q", text)
	}
}

// Item 3: the narrowed rules, and the false positives the blind review found.
func TestContentPathClass_DenyListNarrowing(t *testing.T) {
	t.Parallel()
	for rel, want := range map[string]contentClass{
		// Directory names refused only inside .cog or a dot-directory.
		"project/secrets/readme.md":     contentOrdinary,
		"pkg/vault/client.go":           contentOrdinary,
		"docs/credentials/howto.md":     contentOrdinary,
		".cog/secrets/x":                contentSecret,
		".cog/mem/vault/x.md":           contentSecret,
		".config/app/secrets/x":         contentSecret,
		"project/.github/credentials/x": contentSecret,
		"project/credentials":           contentSecret, // a file named credentials still is
		// .pem: a key name is refused; any other .pem is judged by content.
		"certs/fulcio_roots.pem": contentOrdinary,
		"certs/ca-bundle.pem":    contentOrdinary,
		"tls/private.pem":        contentSecret,
		"tls/server-key.pem":     contentSecret,
		"tls/privkey.pem":        contentSecret,
		"tls/server.key":         contentSecret,
		// Committed env templates read; real env files don't.
		".env.example":           contentOrdinary,
		"deploy/prod.env.sample": contentOrdinary,
		".env.template":          contentOrdinary,
		"deploy/prod.env":        contentSecret,
		".env.local":             contentSecret,
		// .cog/config token files by exact name.
		".cog/config/tokenizer.yaml":    contentOrdinary,
		".cog/config/token-budget.yaml": contentOrdinary,
		".cog/config/token":             contentSecret,
		".cog/config/slack/token.txt":   contentSecret,
		".cog/config/slack/tokens.yaml": contentSecret,
		"docs/token.json":               contentOrdinary, // only under .cog/config
		// Sequences anchor on the trailing components.
		"docs/git/config":                         contentOrdinary,
		".kube/cache/discovery.json":              contentOrdinary,
		".kube/config.bak":                        contentSecret,
		"vendor/x/.hermes/profiles/a/config.yaml": contentSecret,
		".hermes/profiles/a/notes.md":             contentOrdinary,
		".claude/settings.json":                   contentOrdinary,
		// The block store.
		".cog/blobs/ab/abcdef": contentBlocks,
		".cog/mem/blobs/x.md":  contentOrdinary,
	} {
		if got := contentPathClass(rel, false); got != want {
			t.Errorf("%s: class %v, want %v", rel, got, want)
		}
	}
	for rel, want := range map[string]contentClass{
		".cog/blobs":             contentBlocks,
		"project/secrets":        contentOrdinary,
		".config/secrets":        contentSecret,
		".config/github-copilot": contentSecret,
		".local/share/keyrings":  contentSecret,
		"library/keychains":      contentSecret,
		".oci":                   contentSecret,
	} {
		if got := contentPathClass(rel, true); got != want {
			t.Errorf("dir %s: class %v, want %v", rel, got, want)
		}
	}
}

const testCertPEM = "-----BEGIN CERTIFICATE-----\nMIIBszCCAVmgAwIBAgIUFAKEFAKE\n-----END CERTIFICATE-----\n"

// Item 3: a .pem is refused by content when its name doesn't say "key".
func TestContentReads_PEMJudgedByContent(t *testing.T) {
	t.Parallel()
	root := makeWorkspace(t)
	m := guardTestServer(t, root)
	certs := filepath.Join(root, "certs")
	writeProbeFile(t, filepath.Join(certs, "fulcio_roots.pem"), testCertPEM)
	// A bundle whose key comes after its certificate, past one read buffer.
	bundle := testCertPEM + strings.Repeat("# padding\n", 7000) + "-----BEGIN EC PRIVATE KEY-----\n" + guardSecretMarker + "\n-----END EC PRIVATE KEY-----\n"
	writeProbeFile(t, filepath.Join(certs, "bundle.pem"), bundle)
	mustSymlink(t, filepath.Join(certs, "bundle.pem"), filepath.Join(root, "notes.txt"))
	mustSymlink(t, filepath.Join(root, "docs-key.txt"), filepath.Join(certs, "renamed.pem"))
	writeProbeFile(t, filepath.Join(root, "docs-key.txt"), "-----BEGIN OPENSSH PRIVATE KEY-----\n"+guardSecretMarker+"\n")

	req := stampedRequest(ScopeWrite)
	if text := toolOut(m.toolReadFile(context.Background(), req, readFileInput{Path: "certs/fulcio_roots.pem", Res: "full"})); !strings.Contains(text, "BEGIN CERTIFICATE") {
		t.Errorf("certificate: %.200q, want it read", text)
	}
	for _, p := range []string{"certs/bundle.pem", "notes.txt", "certs/renamed.pem"} {
		for _, res := range []string{"abstract", "full"} {
			if text := toolOut(m.toolReadFile(context.Background(), req, readFileInput{Path: p, Res: res})); strings.Contains(text, guardSecretMarker) || !strings.Contains(text, "refused") {
				t.Errorf("%s res=%s: %.200q, want a refusal", p, res, text)
			}
		}
	}
	for _, rg := range []bool{true, false} {
		gm := guardTestServer(t, root)
		gm.grepWithoutRipgrep = !rg
		text := toolOut(gm.toolGrepFiles(context.Background(), req, grepFilesInput{Pattern: "BEGIN", Path: "certs", Res: "full"}))
		if strings.Contains(text, guardSecretMarker) || strings.Contains(text, "bundle.pem") || strings.Contains(text, "renamed.pem") {
			t.Errorf("grep rg=%v: key returned: %.300q", rg, text)
		}
		if !strings.Contains(text, "fulcio_roots.pem") {
			t.Errorf("grep rg=%v: %.300q, want the certificate", rg, text)
		}
	}
}

// Item 4: NTFS alternate data streams and 8.3 short names. Not parallel: it
// flips the package-wide switch, and parallel tests resume only after every
// sequential test has finished.
func TestContentPathClass_WindowsNames(t *testing.T) {
	prev := contentGuardWindowsNames
	contentGuardWindowsNames = true
	t.Cleanup(func() { contentGuardWindowsNames = prev })
	for rel, want := range map[string]contentClass{
		"docs/note.md:hidden":    contentSecret,
		"docs/note.md::$DATA":    contentSecret,
		".cog/VAULT~1/node-root": contentSecret,
		"PROGRA~2/x.md":          contentSecret,
		"docs/SECRET~1.YAM":      contentSecret,
		"docs/notes-2.md":        contentOrdinary,
		"docs/approx~value.md":   contentOrdinary,
		"src/main.go":            contentOrdinary,
	} {
		if got := contentPathClass(rel, false); got != want {
			t.Errorf("%s: class %v, want %v", rel, got, want)
		}
	}
	contentGuardWindowsNames = false
	if got := contentPathClass("docs/note.md:hidden", false); got != contentOrdinary {
		t.Errorf("off Windows a colon is an ordinary name byte: class %v", got)
	}
}

// Item 5: a search reads the workspace registry once, not once per file.
// Not parallel: it reads a package-wide counter.
func TestToolGrepFiles_RootsComputedOncePerCall(t *testing.T) {
	root := makeWorkspace(t)
	for i := 0; i < 40; i++ {
		writeProbeFile(t, filepath.Join(root, "docs", "n"+string(rune('a'+i%26))+string(rune('a'+i/26))+".md"), "match-me\n")
	}
	for _, rg := range []bool{true, false} {
		m := guardTestServer(t, root)
		m.grepWithoutRipgrep = !rg
		before := contentReadRootsCalls.Load()
		text := toolOut(m.toolGrepFiles(context.Background(), stampedRequest(ScopeWrite), grepFilesInput{Pattern: "match-me", Path: "docs", MaxResults: 100}))
		if got := contentReadRootsCalls.Load() - before; got != 1 {
			t.Errorf("rg=%v: contentReadRoots called %d times, want 1", rg, got)
		}
		if !strings.Contains(text, `"match_count":40`) {
			t.Errorf("rg=%v: %.200q, want 40 matches", rg, text)
		}
	}
}

// Item 6: ripgrep's config file is ignored, so RIPGREP_CONFIG_PATH in the
// kernel's environment can't add --pre (run a program) or --hidden.
// Not parallel: it sets an environment variable.
func TestToolGrepFiles_RipgrepConfigIgnored(t *testing.T) {
	if _, err := exec.LookPath("rg"); err != nil {
		t.Skip("ripgrep not installed")
	}
	root := makeWorkspace(t)
	writeProbeFile(t, filepath.Join(root, "docs", "a.md"), "needle\n")
	writeProbeFile(t, filepath.Join(root, ".hiddendir", "b.md"), "needle "+guardSecretMarker+"\n")
	scratch := t.TempDir()
	sentinel := filepath.Join(scratch, "pre-ran")
	pre := filepath.Join(scratch, "pre.sh")
	if err := os.WriteFile(pre, []byte("#!/bin/sh\ntouch '"+sentinel+"'\ncat \"$1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(scratch, "rgrc")
	if err := os.WriteFile(cfgPath, []byte("--pre="+pre+"\n--hidden\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RIPGREP_CONFIG_PATH", cfgPath)
	m := guardTestServer(t, root)
	text := toolOut(m.toolGrepFiles(context.Background(), stampedRequest(ScopeWrite), grepFilesInput{Pattern: "needle", Res: "full"}))
	if _, err := os.Stat(sentinel); err == nil {
		t.Errorf("the config's --pre program ran")
	}
	if strings.Contains(text, guardSecretMarker) {
		t.Errorf("the config's --hidden applied: %.200q", text)
	}
	if !strings.Contains(text, "docs/a.md") {
		t.Errorf("%.200q, want docs/a.md", text)
	}
}
