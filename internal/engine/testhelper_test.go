// testhelper_test.go — shared test utilities for cogos
//
// All helpers follow these conventions:
//   - Accept *testing.T as first argument
//   - Call t.Helper() immediately (so failure lines point at the caller)
//   - Use t.TempDir() for any filesystem work (auto-cleaned after test)
//   - Never sleep — use channels or context cancellation for synchronisation
package engine

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// makeWorkspace creates a minimal .cog/ workspace under a temp directory.
// It installs:
//   - .cog/config/identity.yaml (pointing at the test identity card)
//   - .cog/mem/ (empty, but walkable)
//   - .cog/ledger/ (empty)
//   - projects/cog_lab_package/identities/identity_test.md (from testdata/)
//
// Returns the workspace root path.
func makeWorkspace(t *testing.T) string {
	t.Helper()
	root := t.TempDir()

	dirs := []string{
		filepath.Join(root, ".cog", "config"),
		filepath.Join(root, ".cog", "mem", "semantic"),
		filepath.Join(root, ".cog", "ledger"),
		filepath.Join(root, "projects", "cog_lab_package", "identities"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatalf("makeWorkspace: mkdir %s: %v", d, err)
		}
	}

	writeTestFile(t, filepath.Join(root, ".cog", "config", "identity.yaml"),
		"default_identity: test\nidentity_directory: projects/cog_lab_package/identities\n")

	// Copy testdata/identity_test.md into the workspace.
	card, err := os.ReadFile("testdata/identity_test.md")
	if err != nil {
		t.Fatalf("makeWorkspace: read testdata/identity_test.md: %v", err)
	}
	writeTestFile(t, filepath.Join(root, "projects", "cog_lab_package", "identities", "identity_test.md"), string(card))

	return root
}

// makeConfig returns a Config pointing at root with safe test defaults.
// Ticker intervals are set very long so they don't fire during short tests.
// Port is set to 0 (assign dynamically where needed).
//
// WriteRouteGrantAuthDisabled is true here: the grant-auth gate
// (serve_grant_auth.go) defaults ON in production, but the overwhelming
// majority of this package's HTTP-layer tests predate that gate and
// exercise routes it now covers with no X-Cogos-Grant header — the gate's
// own behavior is covered separately and explicitly by
// serve_grant_auth_test.go, which builds its own Server and turns the gate
// back on (or mints a real grant) exactly where it wants to assert on it.
func makeConfig(t *testing.T, root string) *Config {
	t.Helper()
	return &Config{
		WorkspaceRoot:               root,
		CogDir:                      filepath.Join(root, ".cog"),
		Port:                        0,
		ConsolidationInterval:       99999,
		HeartbeatInterval:           99999,
		SalienceDaysWindow:          90,
		ToolCallValidationEnabled:   true,
		WriteRouteGrantAuthDisabled: true,
		// httptest.NewRequest("GET", "/path", nil) sets Host to example.com;
		// list it so tests driving srv.Handler() that way pass the main
		// listener's Host allowlist (serve_host_allow.go). Tests of the
		// allowlist itself build their own Config.
		AllowedHosts: []string{"example.com"},
	}
}

// makeNucleus returns a fully initialised Nucleus without touching the filesystem.
func makeNucleus(name, role string) *Nucleus {
	return &Nucleus{
		Name:          name,
		Role:          role,
		Card:          fmt.Sprintf("# %s\nRole: %s\n", name, role),
		WorkspaceRoot: "/tmp/test-workspace",
		LoadedAt:      time.Now(),
	}
}

// writeTestFile writes content to path, failing the test on any error.
func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("writeTestFile %s: %v", path, err)
	}
}

// mustLoadNucleus calls LoadNucleus and fatals the test on error.
func mustLoadNucleus(t *testing.T, cfg *Config) *Nucleus {
	t.Helper()
	n, err := LoadNucleus(cfg)
	if err != nil {
		t.Fatalf("LoadNucleus: %v", err)
	}
	return n
}

// writeSSECompletion writes a minimal one-chunk openai-compat SSE response
// carrying content as the full assistant message, followed by a terminal
// [DONE] sentinel. Used by mock /v1/chat/completions handlers that need to
// honor stream:true requests (#432: internal call sites now route
// non-interactive completions through CompleteCancelSafe, which always
// requests streaming — a mock that ignores `stream` and always returns a
// plain JSON body silently produces an empty response for these callers).
func writeSSECompletion(t *testing.T, w http.ResponseWriter, content string) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, ok := w.(http.Flusher)
	if !ok {
		t.Fatalf("writeSSECompletion: ResponseWriter does not support flushing")
	}
	fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":%q}}]}\n\n", content)
	flusher.Flush()
	fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\n")
	flusher.Flush()
	fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}
