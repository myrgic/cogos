// mcp_session_timeout_test.go — idle MCP sessions are closed (myrgic/cogos#755).
//
// Before #755 the streamable-HTTP handler was built with nil options, so the
// go-sdk never closed an idle session: every client that went away without a
// DELETE left a session, its read goroutine, and its correlation entry behind
// for the life of the kernel.
package engine

import (
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPSessionTimeoutResolution(t *testing.T) {
	def := time.Duration(DefaultMCPSessionTimeoutSeconds) * time.Second
	cases := []struct {
		name string
		cfg  *Config
		want time.Duration
	}{
		{"nil config uses default", nil, def},
		{"zero uses default", &Config{}, def},
		{"positive overrides", &Config{MCPSessionTimeoutSeconds: 90}, 90 * time.Second},
		{"negative disables", &Config{MCPSessionTimeoutSeconds: -1}, 0},
	}
	for _, c := range cases {
		if got := mcpSessionTimeout(c.cfg); got != c.want {
			t.Errorf("%s: mcpSessionTimeout = %v, want %v", c.name, got, c.want)
		}
	}
}

func liveSessionCount(m *MCPServer) int {
	n := 0
	for range m.server.Sessions() {
		n++
	}
	return n
}

// TestMCPIdleSessionClosedAndCorrelationForgotten drives the kernel's real
// handler (m.handler) over HTTP: a client registers, goes idle past the
// timeout, and the session, its correlation entry, and its server-side
// goroutines are gone. The client's next call fails (404 → must re-init).
func TestMCPIdleSessionClosedAndCorrelationForgotten(t *testing.T) {
	root := t.TempDir()
	cfg := &Config{WorkspaceRoot: root, CogDir: root + "/.cog", MCPSessionTimeoutSeconds: 1}
	nucleus := &Nucleus{Name: "timeout-nucleus"}
	m := NewMCPServer(cfg, nucleus, NewProcess(cfg, nucleus))
	m.SetSessionsBackend(NewBusSessionManager(root), NewSessionRegistry(), NewHandoffRegistry())

	httpSrv := httptest.NewServer(m.handler)
	t.Cleanup(httpSrv.Close)

	ctx := t.Context()
	client := mcp.NewClient(&mcp.Implementation{Name: "timeout-test", Version: "1"}, nil)
	session, err := client.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: httpSrv.URL + "/"}, nil)
	if err != nil {
		t.Fatalf("client.Connect: %v", err)
	}
	defer session.Close()

	reg, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "cog_register_session",
		Arguments: map[string]any{
			"session_id": "test-timeout-harness",
			"workspace":  root,
			"role":       "agent",
		},
	})
	if err != nil {
		t.Fatalf("cog_register_session: %v", err)
	}

	transportID := session.ID()
	if _, ok := m.resolveTransportSession(transportID); !ok {
		text := ""
		for _, c := range reg.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				text += tc.Text
			}
		}
		t.Fatalf("correlation for transport %q not recorded after register; register said: %s", transportID, text)
	}
	if n := liveSessionCount(m); n != 1 {
		t.Fatalf("live sessions after connect = %d, want 1", n)
	}

	// Go idle. The handler's timer fires 1 s after the last request ends.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		_, stillCorrelated := m.resolveTransportSession(transportID)
		if liveSessionCount(m) == 0 && !stillCorrelated {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if n := liveSessionCount(m); n != 0 {
		t.Fatalf("live sessions after idle timeout = %d, want 0", n)
	}
	if _, ok := m.resolveTransportSession(transportID); ok {
		t.Fatalf("correlation for transport %q survived session close", transportID)
	}

	// The expired session ID is no longer valid on the server.
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "cog_list_sessions"}); err == nil {
		t.Fatalf("call on expired session succeeded; want an error so the client re-initializes")
	}
}
