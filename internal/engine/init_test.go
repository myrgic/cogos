package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunInitWritesProvidersExampleAndGitignore proves a fresh cogos init
// scaffolds the providers.example.yaml worked example and a .gitignore that
// protects providers.local.yaml.
func TestRunInitWritesProvidersExampleAndGitignore(t *testing.T) {
	root := t.TempDir()
	if err := RunInit(root); err != nil {
		t.Fatalf("RunInit: %v", err)
	}

	if _, err := os.Stat(filepath.Join(root, ".cog", "config", "providers.example.yaml")); err != nil {
		t.Fatalf("providers.example.yaml not scaffolded: %v", err)
	}

	gi, err := os.ReadFile(filepath.Join(root, ".gitignore"))
	if err != nil {
		t.Fatalf(".gitignore not written: %v", err)
	}
	for _, want := range []string{".cog/config/providers.local.yaml", ".cog/config/*.local.yaml"} {
		if !strings.Contains(string(gi), want+"\n") {
			t.Errorf(".gitignore missing %q; got:\n%s", want, gi)
		}
	}
}

// TestRunInitGitignoreIdempotent proves running init twice does not duplicate
// rules and never overwrites user content already in .gitignore.
func TestRunInitGitignoreIdempotent(t *testing.T) {
	root := t.TempDir()
	userContent := "# my rules\nnode_modules/\n*.log\n"
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(userContent), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := RunInit(root); err != nil {
		t.Fatalf("first RunInit: %v", err)
	}
	first, _ := os.ReadFile(filepath.Join(root, ".gitignore"))
	if err := RunInit(root); err != nil {
		t.Fatalf("second RunInit: %v", err)
	}
	second, _ := os.ReadFile(filepath.Join(root, ".gitignore"))

	if string(first) != string(second) {
		t.Errorf("second init changed .gitignore\nfirst:\n%s\nsecond:\n%s", first, second)
	}
	if !strings.HasPrefix(string(second), userContent) {
		t.Errorf("user content was not preserved at top of .gitignore:\n%s", second)
	}
	if n := strings.Count(string(second), ".cog/config/providers.local.yaml"); n != 1 {
		t.Errorf("providers.local.yaml rule appears %d times, want 1", n)
	}
	if n := strings.Count(string(second), initGitignoreHeader); n != 1 {
		t.Errorf("header appears %d times, want 1", n)
	}
}

// TestEnsureGitignoreAddsOnlyMissingRules proves a .gitignore that already has
// one of the rules gets only the other one appended.
func TestEnsureGitignoreAddsOnlyMissingRules(t *testing.T) {
	root := t.TempDir()
	existing := ".cog/config/providers.local.yaml\n"
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}
	added, err := ensureGitignore(root)
	if err != nil {
		t.Fatalf("ensureGitignore: %v", err)
	}
	if added != 1 {
		t.Errorf("added = %d, want 1", added)
	}
	got, _ := os.ReadFile(filepath.Join(root, ".gitignore"))
	if strings.Count(string(got), ".cog/config/providers.local.yaml") != 1 {
		t.Errorf("existing rule duplicated:\n%s", got)
	}
	if !strings.Contains(string(got), ".cog/config/*.local.yaml\n") {
		t.Errorf("missing glob rule:\n%s", got)
	}
}

// TestRouterZeroProvidersDetected proves countRegisteredProviders reports zero
// for an empty router, which is the condition that triggers the boot warning.
func TestRouterZeroProvidersDetected(t *testing.T) {
	r := NewSimpleRouter(RoutingConfig{})
	if n := countRegisteredProviders(r); n != 0 {
		t.Errorf("empty router count = %d, want 0", n)
	}
}
