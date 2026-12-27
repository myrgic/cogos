// context_blocks_maintenance.go — maintenance windows in the foveated context.
package engine

import (
	"log/slog"
	"time"

	"github.com/myrgic/cogos/internal/maintenance"
)

// buildMaintenanceBlock tells the agent which maintenance windows are open,
// stale or scheduled. Returns nil when none is declared, so a workspace
// without windows pays nothing. The block is tier 0: dropping it under budget
// pressure would hide what still needs asking, not only what is allowed.
func buildMaintenanceBlock(workspaceRoot string, now time.Time) *ContextBlock {
	set, err := maintenance.Load(workspaceRoot)
	if err != nil {
		slog.Warn("maintenance: cannot read windows", "err", err)
		return nil
	}
	content := maintenance.Render(set, now)
	if content == "" {
		return nil
	}
	block := NewBlock(BlockMaintenance, content)
	return &block
}
