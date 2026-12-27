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
	requirePython(t)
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
	read := CLI(fakeVault(t, script), "slack/")
	for item, want := range map[string]string{"slack/ok": "fake-value-1", "slack/nl": "fake-value-2"} {
		got, err := read(context.Background(), item)
		if err != nil || got != want {
			t.Fatalf("%s: %q %v", item, got, err)
		}
	}
}

func TestCLIMissingItem(t *testing.T) {
	_, err := CLI(fakeVault(t, script), "slack/")(context.Background(), "slack/missing")
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing item error %v", err)
	}
}

func TestCLINoScript(t *testing.T) {
	requirePython(t)
	if _, err := CLI(t.TempDir(), "slack/")(context.Background(), "slack/ok"); err == nil {
		t.Fatal("no error without the vault CLI")
	}
}

// requirePython skips without python3 locally, but fails in CI, where a
// skip would hide that the vault path never ran.
func requirePython(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("python3 is required for the vault CLI tests in CI")
		}
		t.Skip("python3 not available")
	}
}

func TestCLIRefusesItemsOutsidePrefix(t *testing.T) {
	read := CLI(fakeVault(t, script), "slack/")
	for _, item := range []string{"github/token", "slack/../github/token"} {
		if _, err := read(context.Background(), item); err == nil {
			t.Fatalf("read %q outside the prefix", item)
		}
	}
}

func TestCLIDoesNotPassOnStderr(t *testing.T) {
	read := CLI(fakeVault(t, "import sys\nsys.stderr.write('leaked-fake-secret\\n')\nsys.exit(3)\n"), "slack/")
	_, err := read(context.Background(), "slack/ok")
	if err == nil || strings.Contains(err.Error(), "leaked-fake-secret") || !strings.Contains(err.Error(), "exited 3") {
		t.Fatalf("error %v", err)
	}
}

func TestCLIIgnoresCallerCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if v, err := CLI(fakeVault(t, script), "slack/")(ctx, "slack/ok"); err != nil || v != "fake-value-1" {
		t.Fatalf("cancelled caller: %q %v", v, err)
	}
}

func TestLimitedBufferDropsPartialValue(t *testing.T) {
	b := limitedBuffer{limit: 4}
	_, _ = b.Write([]byte("abc"))
	_, _ = b.Write([]byte("defg"))
	if !b.over || b.Len() != 0 {
		t.Fatalf("over %v len %d", b.over, b.Len())
	}
}
