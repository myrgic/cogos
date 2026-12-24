// serve_stage_ui_listeners_native_test.go — the rebase finding on #793: a
// stage_ui_listeners entry with native_doors + upstream: none (stage-next's
// real config) must build and wire native doors, exactly as the primary does.
// Before the fix it came up with NO doors and said nothing.
package engine

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The primary proxies to a Python stand-in with native_doors off (today's
// :7873); the stage-next entry is native_doors + upstream: none. stage-next's
// key door answers an MCP initialize + tools/list natively with the stage
// catalog, the shared MCP server is wired, the primary still proxies, and
// stage-next's own proxy count stays 0.
func TestStageUIListeners_NativeDoorsOnSecondListener(t *testing.T) {
	py, pyHits := stubUpstream(t, "python")
	var nextAddr string
	f := newNativeFixtureWithEntries(t, func(c *Config) {
		c.StageUI = StageUIConfig{Addr: "127.0.0.1:0", Upstream: py.URL, PublicHost: k5PublicHost}
		c.StageUIListeners = []StageUIListenerConfig{{Name: "stage-next", UpstreamSet: true, StageUI: StageUIConfig{
			Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone, PublicHost: k5PublicHost, NativeDoors: true,
			ConnectorActor: DefaultStageConnectorActor,
		}}}
	})
	nextAddr = f.s.stageUIListenerAddr("stage-next")
	if nextAddr == "" {
		t.Fatal("stage-next did not start")
	}
	if f.m.stageWiring().Load() == nil {
		t.Fatal("stage-next (native_doors + upstream: none) did not wire the shared MCP server's stage backend")
	}

	c := mcp.NewClient(&mcp.Implementation{Name: "second-listener-test", Version: "1"}, nil)
	sess, err := c.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint:   "http://" + nextAddr + "/mcp-connector/" + nativeKeyWeb + "/mcp",
		HTTPClient: f.client(),
	}, nil)
	if err != nil {
		t.Fatalf("initialize on stage-next's key door: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	tools, err := sess.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatalf("tools/list on stage-next: %v", err)
	}
	var names []string
	for _, tl := range tools.Tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	want := slices.Clone(stageToolNames)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("stage-next tools/list = %v, want exactly the native stage set %v", names, want)
	}
	if n := upstreamStatsOf(t, nextAddr).Requests[stageUpstreamProxy]; n != 0 {
		t.Fatalf("stage-next proxy count %d, want 0", n)
	}

	// The primary is unchanged: no native doors there, it proxies.
	f.s.stageUIMu.Lock()
	primary := f.s.stageUIAddr
	f.s.stageUIMu.Unlock()
	req, _ := http.NewRequest(http.MethodGet, "http://"+primary+"/v1/other", nil)
	resp, err := f.client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "python") || pyHits.Load() == 0 {
		t.Fatalf("primary: %d %q (python hits %d), want the proxied stand-in", resp.StatusCode, b, pyHits.Load())
	}
}

// newNativeFixtureWithEntries is newNativeFixtureWith with the listener config
// replaced wholesale (primary and entries) before startStageUI runs.
func newNativeFixtureWithEntries(t *testing.T, tune func(*Config)) *nativeFixture {
	t.Helper()
	nativeFixtureServerTune = func(s *Server) { tune(s.cfg) }
	defer func() { nativeFixtureServerTune = nil }()
	return newNativeFixtureWith(t, StageUIUpstreamNone, false, nil)
}

// nativeFixtureServerTune, when set, edits the fixture's Server before its
// listeners start (newNativeFixtureWith). Tests here are not parallel.
var nativeFixtureServerTune func(*Server)
