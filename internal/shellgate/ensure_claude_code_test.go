// ensure_claude_code_test.go runs scripts/test-ensure-claude-code.sh, so the
// CI test job exercises the check that nothing setup downloads for Claude Code
// runs before it is verified.
package shellgate

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

func TestEnsureClaudeCodeVerifiesDownload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the setup scripts are for macOS and Linux")
	}
	if _, err := exec.LookPath("gpg"); err != nil {
		if os.Getenv("CI") != "" && runtime.GOOS == "linux" {
			t.Fatal("gpg not installed: CI must exercise the verification, not skip it")
		}
		t.Skip("gpg not installed")
	}
	out, err := exec.Command("bash", filepath.Join(repoRoot(t), "scripts", "test-ensure-claude-code.sh")).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	t.Logf("%s", out)
}
