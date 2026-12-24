package engine

import (
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/ircrelay"
)

// The test listener selects the catalog; no production door or grant is added.
func TestMCPIrcOnlyCatalog(t *testing.T) {
	t.Setenv("COG_STAGE_IRC_CONFIG", "")
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	session := connectAs(t, srv.URL, strp(string(MCPToolSetIRC)))
	listed, err := session.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := sortedToolNames(listed.Tools); !slices.Equal(got, []string{"irc_send", "irc_sync"}) || listed.NextCursor != "" {
		t.Fatalf("IRC catalog: names=%v next=%q", got, listed.NextCursor)
	}
	caps := session.InitializeResult().Capabilities
	if caps.Resources != nil || caps.Prompts != nil {
		t.Fatal("IRC exposed private resource or prompt capability")
	}
	for _, name := range []string{"list_rooms", "post_message", "cog_read_file", "cog_tool_invoke"} {
		_, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: map[string]any{}})
		if err == nil || !strings.Contains(err.Error(), "unknown tool") {
			t.Errorf("call %s: want unknown tool, got %v", name, err)
		}
	}
	// Catalog access alone is neither channel access nor permission to send.
	for _, name := range []string{"irc_sync", "irc_send"} {
		args := map[string]any{"channel": stageIRCChannel}
		if name == "irc_send" {
			args["request_id"] = "synthetic-request-id"
			args["text"] = "fixture"
		}
		got, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || !got.IsError || probeResultText(got) != ircrelay.ErrDenied.Error() {
			t.Fatalf("%s without grant: %v, %v", name, got, err)
		}
	}
}
