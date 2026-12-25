package daemon

import (
	"os"
	"path/filepath"
	"testing"
)

func writeProvidersFiles(t *testing.T, base, local string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, ".cog", "config")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "providers.yaml"), []byte(base), 0o644); err != nil {
		t.Fatal(err)
	}
	if local != "" {
		if err := os.WriteFile(filepath.Join(dir, "providers.local.yaml"), []byte(local), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const hiddenBase = `providers:
  main:
    type: mlx-supervised
    endpoint: http://127.0.0.1:18080
    model: main-model
    options:
      model_state: {manage: true, model: main-model, context_length: 4096}
  shadow-local:
    type: mlx-supervised
    endpoint: http://127.0.0.1:18081
    model: example-model
    routable: false
    options:
      model_state: {manage: true, model: example-model, context_length: 4096}
  shadow-overlay:
    type: mlx-supervised
    endpoint: http://127.0.0.1:18082
    model: example-model
    options:
      model_state: {manage: true, model: example-model, context_length: 4096}
`

// A provider with routable: false (in the base file or set by the overlay)
// is neither kept loaded nor reported in kernel health by the daemon readers.
func TestDaemonReadersSkipHiddenProviders(t *testing.T) {
	root := writeProvidersFiles(t, hiddenBase, "providers:\n  shadow-overlay:\n    routable: false\n")
	names := func(ms []modelStateEntry, mx []mlxEntry) map[string]bool {
		out := map[string]bool{}
		for _, e := range ms {
			out["ms:"+e.name] = true
		}
		for _, e := range mx {
			out["mlx:"+e.name] = true
		}
		return out
	}
	got := names(loadModelStateEntries(root), loadMLXEntries(root))
	for _, want := range []string{"ms:main", "mlx:main"} {
		if !got[want] {
			t.Errorf("missing %s: %v", want, got)
		}
	}
	for _, bad := range []string{"ms:shadow-local", "mlx:shadow-local", "ms:shadow-overlay", "mlx:shadow-overlay"} {
		if got[bad] {
			t.Errorf("hidden entry read: %s", bad)
		}
	}
}

// A file that mentions routable and does not parse makes the readers report
// nothing, since any entry might be hidden.
func TestDaemonReadersBrokenRoutableFileReportsNothing(t *testing.T) {
	root := writeProvidersFiles(t, hiddenBase, "providers:\n  main: {routable: false\n")
	if ms, mx := loadModelStateEntries(root), loadMLXEntries(root); len(ms) != 0 || len(mx) != 0 {
		t.Errorf("model-state %d, mlx %d entries; want none", len(ms), len(mx))
	}
	// Control: a broken overlay without the key is skipped as before.
	root = writeProvidersFiles(t, hiddenBase, "providers:\n  main: {timeout: 5\n")
	if ms := loadModelStateEntries(root); len(ms) != 2 {
		t.Errorf("control: %d model-state entries; want 2", len(ms))
	}
}
