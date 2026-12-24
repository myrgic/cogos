package stageimportop

import (
	"path/filepath"
	"testing"

	"github.com/myrgic/cogos/internal/approval"
)

// The rollback renames exactly the file the importer writes and the kernel's
// approval broker loads at boot: one path, not two that happen to agree.
func TestImportedHoldsFileIsTheApprovalPath(t *testing.T) {
	root := t.TempDir()
	if got, want := filepath.Join(root, ImportedHoldsFile), approval.ImportedHoldsPath(root); got != want {
		t.Fatalf("rollback renames %s, the importer writes %s", got, want)
	}
}
