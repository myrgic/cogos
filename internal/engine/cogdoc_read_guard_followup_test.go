package engine

// Follow-up review of the content-read guard: the ledger-family MCP tools,
// the block store, the narrowed deny list, Windows names, per-search roots
// and ripgrep's config file.

import (
	"context"
	"encoding/json"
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
	writeProbeFile(t, filepath.Join(root, ".cog", "run", "kernel.log.jsonl"), `{"level":"INFO","msg":"`+guardLedgerMarker+`"}`+"\n")

	gated := map[string]any{
		"cog_read_ledger":       map[string]any{"session_id": "sess-guard"},
		"cog_read_events":       map[string]any{},
		"cog_tail_events":       map[string]any{"max_events": 1, "max_duration": "1s"},
		"cog_read_tool_calls":   map[string]any{"include_args": true, "include_output": true},
		"cog_tail_tool_calls":   map[string]any{},
		"cog_tail_kernel_log":   map[string]any{},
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
		for _, name := range []string{"cog_read_ledger", "cog_read_events", "cog_tail_kernel_log"} {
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
