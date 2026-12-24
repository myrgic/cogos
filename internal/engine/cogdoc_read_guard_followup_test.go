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
