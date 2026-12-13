// mcp_stage_tools.go — Stage connector tools served natively by the kernel
// on the scoped "stage" tool set (mcp_tool_sets.go).
//
// Each tool here keeps the exact name, title, annotations, arguments and
// result text of its twin on the Python Stage connector (stage-python
// mcp_connector.py, frozen at 611027f), so an existing seat sees no
// difference when the door moves to the kernel
// (docs/rfc-drafts/stage-into-the-kernel.md §9, tool-contract continuity).
// Names are the Python names, not cog_* aliases (Chaz, 2026-12-13 00:44Z,
// relayed via Cog on Duet: gap tools keep their names; tool scoping stays a
// separate server per tool set behind /mcp).
//
// Result shape. The Python tools return a str. FastMCP (mcp 1.30.0) wraps a
// str return as one TextContent holding the string, plus structuredContent
// {"result": <the string>} and an outputSchema with one required string
// property "result". stageTextResult reproduces both. The string itself is
// Python json.dumps output, written by pyJSON (mcp_stage_pyjson.go). The
// input and output schemas are set by hand to FastMCP's, so tools/list
// matches too.
//
// Registration goes through addScopedTool only, so the tool is on the
// operator server and on every set whose allow-list names it, and nowhere
// else. No non-test code calls WithMCPToolSet yet, so until the
// public-listener route lands no external caller can reach these.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stageToolNames is every tool registerStageTools adds. The stage set's
// allow-list is built from it, so a tool is offered to external seats
// exactly when it has a native implementation here.
var stageToolNames = []string{"memory_search"}

// stageTextOut is the structured twin of a Python str-returning tool.
type stageTextOut struct {
	Result string `json:"result"`
}

// stageTextResult returns text the way FastMCP returns a str: one text
// block, and the same string under structuredContent.result.
func stageTextResult(text string) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, stageTextOut{Result: text}, nil
}

// stageTextOutputSchema is FastMCP's outputSchema for a tool returning str,
// key for key (title "<tool>Output", one required string "result").
func stageTextOutputSchema(tool string) *jsonschema.Schema {
	return &jsonschema.Schema{
		Type:  "object",
		Title: tool + "Output",
		Properties: map[string]*jsonschema.Schema{
			"result": {Type: "string", Title: "Result"},
		},
		Required: []string{"result"},
	}
}

func stageBool(b bool) *bool { return &b }

// registerStageTools adds the native Stage connector tools. Called from
// registerTools.
func (m *MCPServer) registerStageTools() {
	addScopedTool(m, &mcp.Tool{
		Name:  "memory_search",
		Title: "Search node memory",
		// The Python docstring, verbatim (FastMCP serves it as the description).
		Description: "Search this node's memory (delegates to `cog memory search`, == cog-cli cog_query). Returns JSON:\n" +
			"    {query, count, results: [{path, score, title, uri}, ...]} capped at `limit`.",
		Annotations: &mcp.ToolAnnotations{Title: "Search node memory", ReadOnlyHint: true, DestructiveHint: stageBool(false)},
		// FastMCP's schema for memory_search(query: str, limit: int = 5).
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "memory_searchArguments",
			Properties: map[string]*jsonschema.Schema{
				"query": {Type: "string", Title: "Query"},
				"limit": {Type: "integer", Title: "Limit", Default: json.RawMessage("5")},
			},
			Required: []string{"query"},
		},
		OutputSchema: stageTextOutputSchema("memory_search"),
	}, withToolObserver(m, "memory_search", m.toolStageMemorySearch))
}

// stageMemorySearchIn is the call's arguments. The SDK applies the input
// schema's default before decoding, so an omitted limit arrives as 5.
type stageMemorySearchIn struct {
	Query string `json:"query"`
	Limit int    `json:"limit"`
}

// stageMemorySearchFetch is the fixed window GET /memory/search returns
// (handleMemorySearch, serve_compat.go). The Python tool reached that route
// through `cog memory search` (scripts/cog) and then cut the result to its
// own limit, so the kernel tool fetches the same window and cuts it the
// same way. A limit above 20 therefore still returns at most 20, as today.
const stageMemorySearchFetch = 20

// toolStageMemorySearch mirrors mcp_connector.py memory_search.
func (m *MCPServer) toolStageMemorySearch(_ context.Context, _ *mcp.CallToolRequest, in stageMemorySearchIn) (*mcp.CallToolResult, any, error) {
	return stageTextResult(stageMemorySearchText(m.cfg.WorkspaceRoot, in))
}

// stageMemorySearchText is the tool's result text: the same fused
// cogdoc+transcript search as GET /memory/search, cut to limit (default 5,
// clamped to 1..50), each hit projected to path, score, title and uri, in
// Python's json.dumps form.
func stageMemorySearchText(workspaceRoot string, in stageMemorySearchIn) string {
	if strings.TrimFunc(in.Query, unicode.IsSpace) == "" {
		return "error: query required"
	}
	limit := max(1, min(in.Limit, 50))

	out, err := SearchMemory(workspaceRoot, in.Query, stageMemorySearchFetch, "")
	if err != nil {
		// Python reported a failed daemon call as a non-JSON CLI answer; the
		// kernel has the real error, and keeps the same envelope.
		return pyJSON(pyObj{{"query", in.Query}, {"count", 0}, {"results", []any{}},
			{"error", fmt.Sprintf("memory search failed: %v", err)}})
	}
	fused := fuseMemorySearch(in.Query, out, stageMemorySearchFetch, true)
	hits, _ := fused["results"].([]map[string]any)

	results := make([]pyObj, 0, limit)
	for _, h := range hits {
		if len(results) >= limit {
			break
		}
		results = append(results, pyObj{
			{"path", clipRunes(stageHitString(h, "path"), 300)},
			{"score", stageScore(h["score"])},
			{"title", clipRunes(stageHitString(h, "title"), 200)},
			{"uri", clipRunes(stageHitString(h, "uri"), 300)},
		})
	}
	return pyJSON(pyObj{{"query", in.Query}, {"count", len(results)}, {"results", results}})
}

// stageScore is the score as the Python tool printed it. The score crossed
// the kernel's encoding/json (which writes an integral float as 1 or 0) and
// then Python's json.loads (which reads that as an int), so an integral
// score prints with no ".0". A missing score (transcript hits) is null.
func stageScore(v any) any {
	switch s := v.(type) {
	case float64:
		if math.IsInf(s, 0) || math.IsNaN(s) {
			return nil
		}
		if s == math.Trunc(s) && math.Abs(s) < 1<<53 {
			return int64(s)
		}
		return s
	case int:
		return s
	}
	return nil
}

// stageHitString is Python's str(h.get(k, "")) for the string fields a memory
// hit carries; a missing or non-string value reads as "".
func stageHitString(h map[string]any, k string) string {
	if s, ok := h[k].(string); ok {
		return s
	}
	return ""
}

// clipRunes is Python's s[:n]: n code points, not bytes.
func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
