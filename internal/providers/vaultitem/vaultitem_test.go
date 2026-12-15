package vaultitem

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	for _, ok := range []string{"slack/myrgic/cog-bot", "slack/x"} {
		if err := Check(ok, "slack/"); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"github/token", "slack/../github", "-slack/x", "Slack/x", "slack/x y", ""} {
		if err := Check(bad, "slack/"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// fakeVault writes a stand-in for the vault CLI under root.
func fakeVault(t *testing.T, body string) string {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ScriptPath), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

const script = `import sys
items = {"slack/ok": "fake-value-1", "slack/nl": "fake-value-2\n"}
if len(sys.argv) != 3 or sys.argv[1] != "get":
    sys.exit(2)
v = items.get(sys.argv[2])
if v is None:
    sys.stderr.write("cog-vault: item '%s' not found\n" % sys.argv[2])
    sys.exit(1)
sys.stdout.write(v)
`

func TestCLIReadsValue(t *testing.T) {
	read := CLI(fakeVault(t, script))
	for item, want := range map[string]string{"slack/ok": "fake-value-1", "slack/nl": "fake-value-2"} {
		got, err := read(context.Background(), item)
		if err != nil || got != want {
			t.Fatalf("%s: %q %v", item, got, err)
		}
	}
}

func TestCLIMissingItem(t *testing.T) {
	_, err := CLI(fakeVault(t, script))(context.Background(), "slack/missing")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing item error %v", err)
	}
}

func TestCLINoScript(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	if _, err := CLI(t.TempDir())(context.Background(), "slack/ok"); err == nil {
		t.Fatal("no error without the vault CLI")
	}
}
