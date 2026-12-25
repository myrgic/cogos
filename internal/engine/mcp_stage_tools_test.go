// mcp_stage_tools_test.go — the native Stage connector tools match their
// Python twins (stage-python mcp_connector.py at 611027f) as an external
// seat sees them: through the kernel's real /mcp handler, as the stage set.
package engine

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// pythonMemorySearchTool is FastMCP's tools/list entry for the Python
// memory_search, captured from mcp 1.30.0 (the version in stage-python's
// venv) by registering the tool's source from mcp_connector.py:390-422 on a
// bare FastMCP and dumping list_tools() with exclude_none.
const pythonMemorySearchTool = `{"name": "memory_search", "title": "Search node memory", "description": "Search this node's memory (delegates to ` + "`cog memory search`" + `, == cog-cli cog_query). Returns JSON:\n    {query, count, results: [{path, score, title, uri}, ...]} capped at ` + "`limit`" + `.", "inputSchema": {"properties": {"query": {"title": "Query", "type": "string"}, "limit": {"default": 5, "title": "Limit", "type": "integer"}}, "required": ["query"], "title": "memory_searchArguments", "type": "object"}, "outputSchema": {"properties": {"result": {"title": "Result", "type": "string"}}, "required": ["result"], "title": "memory_searchOutput", "type": "object"}, "annotations": {"title": "Search node memory", "readOnlyHint": true, "destructiveHint": false}}`

func asJSONValue(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestStageSetListsExactlyTheNativeStageTools(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)

	got := sortedToolNames(listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))))
	want := slices.Sorted(slices.Values(stageToolNames))
	if !slices.Equal(got, want) {
		t.Fatalf("stage catalog = %v, want %v", got, want)
	}
	// Operators keep every tool, the Stage ones included.
	op := sortedToolNames(listToolsAs(t, srv.URL, nil))
	for _, name := range stageToolNames {
		if !slices.Contains(op, name) {
			t.Errorf("operator catalog lacks %s", name)
		}
	}
}

// The entry is FastMCP's but for the description, which says what the kernel's
// search does and returns.
func TestStageMemorySearchToolListMatchesPython(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)

	var tool *mcp.Tool
	for _, tl := range listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))) {
		if tl.Name == "memory_search" {
			tool = tl
		}
	}
	if tool == nil {
		t.Fatal("memory_search not listed for the stage set")
	}
	var want any
	if err := json.Unmarshal([]byte(pythonMemorySearchTool), &want); err != nil {
		t.Fatal(err)
	}
	for _, say := range []string{"kind", "match", "readable", "excerpt", "read_cogdoc"} {
		if !strings.Contains(tool.Description, say) {
			t.Errorf("description does not mention %s: %s", say, tool.Description)
		}
	}
	want.(map[string]any)["description"] = tool.Description
	gotJSON, _ := json.Marshal(tool)
	wantJSON, _ := json.Marshal(want)
	if got := asJSONValue(t, tool); string(stageCanonJSON(t, got)) != string(wantJSON) {
		t.Errorf("tools/list entry differs from Python's\n got: %s\nwant: %s", gotJSON, wantJSON)
	}
}

// stageCanonJSON re-marshals a decoded value; encoding/json sorts map keys, so two
// equal values print the same.
func stageCanonJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func callStageTool(t *testing.T, url, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	session := connectAs(t, url, strp(string(MCPToolSetStage)))
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s as stage: %v", name, err)
	}
	if res.IsError {
		t.Fatalf("%s as stage: tool error %q", name, probeResultText(res))
	}
	return res
}

func TestStageMemorySearchCallShape(t *testing.T) {
	m, root := newToolSetTestServer(t)
	// No constellation index in the test workspace, so SearchMemory takes
	// its substring walk: every hit scores 0, which the Python tool printed
	// as 0 (the daemon's JSON carried 0, and json.loads read an int).
	for _, name := range []string{"alpha", "beta", "gamma"} {
		writeTestFile(t, filepath.Join(root, ".cog", "mem", "semantic", name+".cog.md"),
			"---\ntitle: \"Note "+name+"\"\n---\nzebrafish marker\n")
	}
	srv := serveWithToolSets(t, m)

	res := callStageTool(t, srv.URL, "memory_search", map[string]any{"query": "zebrafish", "limit": 2})
	text := probeResultText(res)

	// Python's json.dumps form: ", " and ": " separators, key order kept.
	if !strings.HasPrefix(text, `{"query": "zebrafish", "count": 2, "results": [{"path": "`) {
		t.Fatalf("result text = %s", text)
	}
	var body struct {
		Query   string           `json:"query"`
		Count   int              `json:"count"`
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal([]byte(text), &body); err != nil {
		t.Fatalf("result is not JSON: %v\n%s", err, text)
	}
	if body.Count != 2 || len(body.Results) != 2 {
		t.Fatalf("count=%d results=%d, want 2 (limit)", body.Count, len(body.Results))
	}
	for _, r := range body.Results {
		keys := slices.Sorted(func(yield func(string) bool) {
			for k := range r {
				if !yield(k) {
					return
				}
			}
		})
		if !slices.Equal(keys, []string{"kind", "match", "path", "readable", "score", "title", "uri"}) {
			t.Errorf("result keys = %v", keys)
		}
		if !strings.HasPrefix(r["uri"].(string), "cog:mem/semantic/") {
			t.Errorf("uri = %v", r["uri"])
		}
	}
	if !strings.Contains(text, `"score": 0,`) {
		t.Errorf("integral score not printed as 0: %s", text)
	}

	// structuredContent is FastMCP's {"result": <the same text>}.
	sc, _ := json.Marshal(res.StructuredContent)
	var structured map[string]string
	if err := json.Unmarshal(sc, &structured); err != nil || structured["result"] != text || len(structured) != 1 {
		t.Errorf("structuredContent = %s, want {\"result\": <text>}", sc)
	}

	// Default limit is 5, and limit is clamped to at least 1.
	if got := probeResultText(callStageTool(t, srv.URL, "memory_search", map[string]any{"query": "zebrafish"})); !strings.Contains(got, `"count": 3,`) {
		t.Errorf("default limit: %s", got)
	}
	if got := probeResultText(callStageTool(t, srv.URL, "memory_search", map[string]any{"query": "zebrafish", "limit": 0})); !strings.Contains(got, `"count": 1,`) {
		t.Errorf("limit 0 should clamp to 1: %s", got)
	}
}

func TestStageMemorySearchBlankQuery(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	// Python's str.strip() also trims 0x1c-0x1f, which unicode.IsSpace does not.
	for _, q := range []string{"", "   ", "\t\n", "\u001c", "\u001f", " \u001d\u001e\u3000"} {
		if got := probeResultText(callStageTool(t, srv.URL, "memory_search", map[string]any{"query": q})); got != "error: query required" {
			t.Errorf("query %q: %q", q, got)
		}
	}
}

// callStageToolRaw sends the arguments as exact JSON bytes, so a value such
// as 10**30 reaches the kernel as written.
func callStageToolRaw(t *testing.T, url, name, args string) *mcp.CallToolResult {
	t.Helper()
	session := connectAs(t, url, strp(string(MCPToolSetStage)))
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: json.RawMessage(args)})
	if err != nil {
		t.Fatalf("%s as stage: %v", name, err)
	}
	return res
}

// FastMCP's pydantic coerces limit leniently; the kernel must answer the
// same calls with a normal result, not a schema-validation tool error.
func TestStageMemorySearchLenientLimit(t *testing.T) {
	m, root := newToolSetTestServer(t)
	for _, name := range []string{"alpha", "beta", "gamma"} {
		writeTestFile(t, filepath.Join(root, ".cog", "mem", "semantic", name+".cog.md"),
			"---\ntitle: \"Note "+name+"\"\n---\nzebrafish marker\n")
	}
	srv := serveWithToolSets(t, m)
	ok := []struct {
		limit string
		count int
	}{
		{`"2"`, 2},                             // numeric string
		{`" +2 "`, 2},                          // pydantic trims and takes a sign
		{`"2.0"`, 2},                           // integral fraction
		{`true`, 1},                            // bool is int: True == 1
		{`false`, 1},                           // False == 0, clamped to 1
		{`1000000000000000`, 3},                // 10**15, clamped to 50 (3 hits exist)
		{`1000000000000000000000000000000`, 3}, // 10**30
		{`"1000000000000000000000000000000"`, 3},
		{`1e15`, 3},
		{`2.0`, 2},
	}
	for _, c := range ok {
		res := callStageToolRaw(t, srv.URL, "memory_search", `{"query": "zebrafish", "limit": `+c.limit+`}`)
		got := probeResultText(res)
		if res.IsError || !strings.Contains(got, fmt.Sprintf(`"count": %d,`, c.count)) {
			t.Errorf("limit %s: isError=%v %s, want count %d", c.limit, res.IsError, got, c.count)
		}
	}
	// Both sides refuse these: null, a fraction, non-numeric strings.
	for _, limit := range []string{`null`, `2.5`, `"2.5"`, `"abc"`, `"true"`, `[2]`, `1e30`} {
		if res := callStageToolRaw(t, srv.URL, "memory_search", `{"query": "zebrafish", "limit": `+limit+`}`); !res.IsError {
			t.Errorf("limit %s: want a tool error, got %s", limit, probeResultText(res))
		}
	}
	// query must still be a string, and is required.
	for _, args := range []string{`{"limit": 2}`, `{"query": 5}`, `{"query": null}`} {
		if res := callStageToolRaw(t, srv.URL, "memory_search", args); !res.IsError {
			t.Errorf("args %s: want a tool error, got %s", args, probeResultText(res))
		}
	}
}

// Each want is what pydantic-core 2.50 (mcp 1.30 FastMCP) made of the value,
// clamped to 1..50 by the tool; -1 means a validation error.
func TestPyLaxIntMatchesPydantic(t *testing.T) {
	digits := func(n int) string { return strings.Repeat("1", n) }
	cases := []struct {
		in   string
		want int
	}{
		{`5`, 5}, {`"5"`, 5}, {`" 5 "`, 5}, {`"5.0"`, 5}, {`"5.00"`, 5}, {`"+5"`, 5},
		{`"-3"`, 1}, {`"5_0"`, 50}, {`"1_0.0"`, 10}, {`"05"`, 5}, {`"00"`, 1}, {`"-0"`, 1},
		{`"\u00a05"`, 5}, {`"\u30005"`, 5}, {`"\u20285"`, 5}, {`"\u00855"`, 5}, {`"5\u000b"`, 5},
		{`true`, 1}, {`false`, 1}, {`-1`, 1}, {`-0`, 1}, {`1E1`, 10}, {`1.0E+1`, 10}, {`-0.0`, 1},
		{`9223372036854774784.0`, 50}, {`-9223372036854774784.0`, 1}, {`9223372036854775808`, 50},
		{`"` + digits(4300) + `"`, 50}, {`"-` + digits(4299) + `"`, 1}, {`"0000` + digits(4300) + `"`, 50},
		{`"5.5"`, -1}, {`"1e1"`, -1}, {`"0x10"`, -1}, {`"\u0665"`, -1}, {`"abc"`, -1}, {`""`, -1},
		{`"true"`, -1}, {`"5."`, -1}, {`".5e1"`, -1}, {`"_5"`, -1}, {`"5__0"`, -1}, {`"5_"`, -1},
		{`"+ 5"`, -1}, {`"5 .0"`, -1}, {`"1.0_0"`, -1}, {`"\u001c5"`, -1}, {`"\u200b5"`, -1},
		{`"\ufeff5"`, -1}, {`"5\u0000"`, -1}, {`"[5]"`, -1}, {`null`, -1}, {`[5]`, -1}, {`{}`, -1},
		{`5.5`, -1}, {`1e30`, -1}, {`9.3e18`, -1}, {`-9223372036854775808.0`, -1}, {`1e400`, -1},
		{`"` + digits(4301) + `"`, -1}, {`"-` + digits(4300) + `"`, -1}, {`"` + digits(4301) + `.0"`, -1},
	}
	for _, c := range cases {
		got, err := pyLaxInt(json.RawMessage(c.in))
		if err != nil {
			got = -1
		}
		if got != c.want {
			label := c.in
			if len(label) > 40 {
				label = label[:40] + "..."
			}
			t.Errorf("pyLaxInt(%s) = %d (err %v), want %d", label, got, err, c.want)
		}
	}
}

func TestStageMemorySearchClipsLikePython(t *testing.T) {
	if got := clipRunes(strings.Repeat("é", 301), 300); len([]rune(got)) != 300 {
		t.Errorf("clipRunes kept %d runes, want 300", len([]rune(got)))
	}
	if got := stageScore(0.5); got != 0.5 {
		t.Errorf("stageScore(0.5) = %v", got)
	}
	if got := stageScore(1.0); got != int64(1) {
		t.Errorf("stageScore(1.0) = %#v, want int64(1)", got)
	}
	if got := stageScore("x"); got != nil {
		t.Errorf("stageScore(string) = %v, want nil", got)
	}
}

// Each want string is Python 3.12 json.dumps of the same value.
func TestPyJSONMatchesPythonDumps(t *testing.T) {
	cases := []struct {
		in   any
		want string
	}{
		{pyObj{{"query", "a\"b\\c\n"}, {"count", 0}, {"results", []any{}}, {"error", "x"}},
			`{"query": "a\"b\\c\n", "count": 0, "results": [], "error": "x"}`},
		{pyObj{{"query", "café ☕ 𝄞 \u0001 \u007f"}, {"count", 2}, {"results", []pyObj{
			{{"path", "/p"}, {"score", 0.5}, {"title", "t"}, {"uri", "cog:mem/x"}},
			{{"path", ""}, {"score", nil}, {"title", ""}, {"uri", ""}},
		}}},
			`{"query": "caf\u00e9 \u2615 \ud834\udd1e \u0001 \u007f", "count": 2, "results": [{"path": "/p", "score": 0.5, "title": "t", "uri": "cog:mem/x"}, {"path": "", "score": null, "title": "", "uri": ""}]}`},
		{pyObj{{"n", []any{0, 1.0, 0.123, 1e-05, 1.5e16, 123456789.0, 2.5e-07, 1e16, 9999999999999998.0}}},
			`{"n": [0, 1.0, 0.123, 1e-05, 1.5e+16, 123456789.0, 2.5e-07, 1e+16, 9999999999999998.0]}`},
	}
	for i, c := range cases {
		if got := pyJSON(c.in); got != c.want {
			t.Errorf("case %d:\n got %s\nwant %s", i, got, c.want)
		}
	}
}
