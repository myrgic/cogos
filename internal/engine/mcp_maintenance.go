// mcp_maintenance.go — cog_read_maintenance_windows: maintenance windows for
// agents that do not get the foveated context. Read-only on purpose: a window
// relaxes what agents ask about, so no MCP tool declares one.
package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/myrgic/cogos/internal/maintenance"
)

type readMaintenanceInput struct{}

func (m *MCPServer) registerMaintenanceTool() {
	trackToolDeferred(m, &mcp.Tool{
		Name: "cog_read_maintenance_windows",
		Description: "Read the org and constellation maintenance windows declared in this workspace, " +
			"each with its state now (active, scheduled or stale), and guidance on what they allow. " +
			"Check it before asking for approval to restart or change a shared service, and again before each such action. " +
			"Fallback: cogos maintenance list",
	}, withToolObserver(m, "cog_read_maintenance_windows", m.toolReadMaintenance))
}

func (m *MCPServer) toolReadMaintenance(_ context.Context, _ *mcp.CallToolRequest, _ readMaintenanceInput) (*mcp.CallToolResult, any, error) {
	set, err := maintenance.Load(m.cfg.WorkspaceRoot)
	if err != nil {
		return nil, nil, fmt.Errorf("cog_read_maintenance_windows: %w", err)
	}
	return marshalResult(maintenanceReport(set, time.Now()))
}
