// mcp_tool_sets_test.go — the kernel MCP catalog is scoped per caller
// (docs/rfc-drafts/stage-into-the-kernel.md, "One endpoint, scoped by
// caller"). Each test lists or calls through the kernel's real /mcp handler
// over HTTP, as each kind of caller: operator (no set named, as on the main
// listener), external (the stage set), and an unrecognised set.
package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// testToolSetHeader is read only by this test's wrapper, which stands in for
// a future public-listener route that marks its callers with WithMCPToolSet.
const testToolSetHeader = "X-Test-MCP-Tool-Set"

// operatorOnlyTools are tools no external caller may ever list or call.
var operatorOnlyTools = []string{
	"cog_write_config",
	"cog_rollback_config",
	"cog_read_file",
	"cog_write_cogdoc",
	"cog_dispatch_to_harness",
	"cog_tool_invoke",
	"cog_tool_search",
}

func newToolSetTestServer(t *testing.T) (*MCPServer, string) {
	t.Helper()
	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	nucleus := makeNucleus("Cog", "tester")
	m := NewMCPServer(cfg, nucleus, NewProcess(cfg, nucleus))
	return m, root
}

// serveWithToolSets mounts m.Handler() behind a wrapper that marks a request
// with the tool set named in testToolSetHeader, if the header is present.
func serveWithToolSets(t *testing.T, m *MCPServer) *httptest.Server {
	t.Helper()
	h := m.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if vals, ok := r.Header[http.CanonicalHeaderKey(testToolSetHeader)]; ok {
			set := ""
			if len(vals) > 0 {
				set = vals[0]
			}
			r = r.WithContext(WithMCPToolSet(r.Context(), MCPToolSet(set)))
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// headerTransport adds the tool-set header to every request the client sends.
type headerTransport struct {
	set  *string // nil: send no header (operator by default)
	base http.RoundTripper
}

func (ht headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if ht.set != nil {
		r = r.Clone(r.Context())
		r.Header.Set(testToolSetHeader, *ht.set)
	}
	return ht.base.RoundTrip(r)
}

func connectAs(t *testing.T, url string, set *string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "tool-set-test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   url + "/",
		HTTPClient: &http.Client{Transport: headerTransport{set: set, base: http.DefaultTransport}},
	}, nil)
	if err != nil {
		t.Fatalf("connect (set=%v): %v", set, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func listToolsAs(t *testing.T, url string, set *string) []*mcp.Tool {
	t.Helper()
	session := connectAs(t, url, set)
	res, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("tools/list (set=%v): %v", set, err)
	}
	return res.Tools
}

func sortedToolNames(tools []*mcp.Tool) []string {
	names := make([]string, 0, len(tools))
	for _, tl := range tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	return names
}

func strp(s string) *string { return &s }

// directOperatorTools lists m.server's catalog in-process, bypassing the
// HTTP dispatcher: the reference for "today's full list".
func directOperatorTools(t *testing.T, m *MCPServer) []*mcp.Tool {
	t.Helper()
	ctx := t.Context()
	ct, st := mcp.NewInMemoryTransports()
	ss, err := m.server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "direct", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("direct tools/list: %v", err)
	}
	return res.Tools
}

func TestMCPToolSetOperatorSeesFullCatalog(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)

	want, err := json.Marshal(directOperatorTools(t, m))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		set  *string
	}{
		{"no set named (main listener default)", nil},
		{"operator named explicitly", strp(string(MCPToolSetOperator))},
	} {
		tools := listToolsAs(t, srv.URL, tc.set)
		got, err := json.Marshal(tools)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != string(want) {
			t.Errorf("%s: catalog differs from the operator server's own list\n got: %v\nwant: %v",
				tc.name, sortedToolNames(tools), sortedToolNames(directOperatorTools(t, m)))
		}
		names := sortedToolNames(tools)
		for _, op := range []string{"cog_write_cogdoc", "cog_dispatch_to_harness", "cog_tool_invoke"} {
			if !slices.Contains(names, op) {
				t.Errorf("%s: operator catalog lacks %s: %v", tc.name, op, names)
			}
		}
	}
}

func TestMCPToolSetExternalSeesNoOperatorTool(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	operator := sortedToolNames(directOperatorTools(t, m))

	session := connectAs(t, srv.URL, strp(string(MCPToolSetStage)))
	res, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("tools/list as stage: %v", err)
	}
	for _, name := range sortedToolNames(res.Tools) {
		if slices.Contains(operator, name) && !m.scopes.allow[MCPToolSetStage][name] {
			t.Errorf("stage caller sees operator tool %s", name)
		}
	}
	// The stage allow-list is empty today, so the stage catalog is empty.
	if len(res.Tools) != 0 {
		t.Errorf("stage catalog = %v, want empty until Stage tools land", sortedToolNames(res.Tools))
	}
	// Resources (kernel state, nucleus, field) are operator-only too.
	if session.InitializeResult().Capabilities.Resources != nil {
		t.Errorf("stage server advertises resources")
	}
}

func TestMCPToolSetUnknownSeesNothing(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)

	for _, set := range []string{"bogus", "", "Operator", "none"} {
		tools := listToolsAs(t, srv.URL, strp(set))
		if len(tools) != 0 {
			t.Errorf("set %q sees %v, want nothing", set, sortedToolNames(tools))
		}
	}
}

func TestMCPToolSetExternalCannotCallOperatorTool(t *testing.T) {
	m, root := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)

	target := filepath.Join(root, ".cog", "mem", "semantic", "scoping-probe.cog.md")
	args := map[string]map[string]any{
		"cog_write_cogdoc": {"path": "semantic/scoping-probe.cog.md", "title": "probe", "content": "should not be written"},
		"cog_tool_invoke":  {"name": "cog_read_config", "arguments": map[string]any{}},
	}
	for _, set := range []string{string(MCPToolSetStage), "bogus"} {
		session := connectAs(t, srv.URL, strp(set))
		for _, name := range operatorOnlyTools {
			a := args[name]
			if a == nil {
				a = map[string]any{}
			}
			res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: a})
			if err == nil {
				t.Errorf("set %q: tools/call %s succeeded (isError=%v), want an unknown-tool error", set, name, res.IsError)
				continue
			}
			if !strings.Contains(err.Error(), "unknown tool") {
				t.Errorf("set %q: tools/call %s error = %v, want unknown tool", set, name, err)
			}
		}
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("external cog_write_cogdoc wrote %s (stat err %v)", target, err)
	}
}

// A session opened as one set cannot be reused by a caller of another set:
// each set has its own session table.
func TestMCPToolSetSessionNotSharedAcrossSets(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)

	op := connectAs(t, srv.URL, nil)
	body := `{"jsonrpc":"2.0","id":9,"method":"tools/list","params":{}}`
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Session-Id", op.ID())
	req.Header.Set(testToolSetHeader, string(MCPToolSetStage))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("stage caller reusing an operator session: status %d, want 404", resp.StatusCode)
	}
}

type scopedEchoIn struct {
	Text string `json:"text"`
}

// Tools registered through addScopedTool reach the sets that allow them, and
// only those; an operator tool named in an allow-list is still not served.
func TestMCPToolSetScopedRegistration(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	const set MCPToolSet = "test-external"
	m.scopes.allow[set] = map[string]bool{
		"scoped_echo":      true,
		"scoped_late":      true,
		"cog_write_config": true, // operator-only: must not leak even if listed
	}
	echo := func(_ context.Context, _ *mcp.CallToolRequest, in scopedEchoIn) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "echo:" + in.Text}}}, nil, nil
	}
	addScopedTool(m, &mcp.Tool{Name: "scoped_echo", Description: "test"}, echo)
	addScopedTool(m, &mcp.Tool{Name: "scoped_hidden", Description: "test"}, echo)
	srv := serveWithToolSets(t, m)

	if got := sortedToolNames(listToolsAs(t, srv.URL, strp(string(set)))); !slices.Equal(got, []string{"scoped_echo"}) {
		t.Fatalf("test set catalog = %v, want [scoped_echo]", got)
	}
	// Registered after the set's server was built: added to it as well.
	addScopedTool(m, &mcp.Tool{Name: "scoped_late", Description: "test"}, echo)
	session := connectAs(t, srv.URL, strp(string(set)))
	res, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := sortedToolNames(res.Tools); !slices.Equal(got, []string{"scoped_echo", "scoped_late"}) {
		t.Fatalf("test set catalog after late registration = %v", got)
	}
	call, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "scoped_echo", Arguments: map[string]any{"text": "hi"}})
	if err != nil || call.IsError {
		t.Fatalf("scoped_echo call: err=%v isError=%v", err, call != nil && call.IsError)
	}
	if tc, ok := call.Content[0].(*mcp.TextContent); !ok || tc.Text != "echo:hi" {
		t.Fatalf("scoped_echo result = %#v", call.Content)
	}

	// Operator sees scoped tools too (operator is everything).
	op := sortedToolNames(listToolsAs(t, srv.URL, nil))
	for _, name := range []string{"scoped_echo", "scoped_hidden", "scoped_late", "cog_write_cogdoc"} {
		if !slices.Contains(op, name) {
			t.Errorf("operator catalog lacks %s", name)
		}
	}
	// Stage does not list them: its allow-list is empty.
	if got := listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))); len(got) != 0 {
		t.Errorf("stage catalog = %v, want empty", sortedToolNames(got))
	}
}
