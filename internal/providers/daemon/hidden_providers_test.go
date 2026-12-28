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

const daemonBase = `# routable entries only; routable: false belongs in providers.hidden.yaml
providers:
  main:
    type: mlx-supervised
    endpoint: http://127.0.0.1:18080
    model: acme/routable-7b
    options:
      model_state: {manage: true, model: main-model, context_length: 4096}
  moved:
    type: mlx-supervised
    endpoint: http://127.0.0.1:18081
    model: example-model
    routable: false
    options:
      model_state: {manage: true, model: example-model, context_length: 4096}
  tuned:
    type: mlx-supervised
    endpoint: http://127.0.0.1:18082
    model: example-model
    options:
      model_state: {manage: true, model: example-model, context_length: 4096}
  said-true:
    type: mlx-supervised
    endpoint: http://127.0.0.1:18083
    model: example-model
    routable: true
    options:
      model_state: {manage: true, model: example-model, context_length: 4096}
  quoted:
    type: mlx-supervised
    endpoint: http://127.0.0.1:18084
    model: example-model
    routable: "true"
    options:
      model_state: {manage: true, model: example-model, context_length: 4096}
`

func daemonNames(root string) map[string]string {
	out := map[string]string{}
	for _, e := range loadModelStateEntries(root) {
		out["ms:"+e.name] = e.endpoint
	}
	for _, e := range loadMLXEntries(root) {
		out["mlx:"+e.name] = e.endpoint
	}
	return out
}

// The engine drops an entry whose routable value is anything but the YAML
// boolean true outside providers.hidden.yaml (and, for one in
// providers.yaml, the overlay entry of the same name), and keeps one saying
// routable: true as on main; the daemon readers skip exactly the dropped
// entries, so a dropped entry is neither kept loaded nor reported in kernel
// health. A dropped overlay entry leaves the base entry as it is.
func TestDaemonReadersSkipRoutableKeyEntries(t *testing.T) {
	root := writeProvidersFiles(t, daemonBase, `providers:
  moved:
    type: mlx-supervised
    endpoint: http://127.0.0.1:18091
    options:
      model_state: {manage: true, model: example-model, context_length: 4096}
  tuned:
    endpoint: http://127.0.0.1:18092
    routable: false
  main:
    type: mlx-supervised
    endpoint: http://127.0.0.1:18093
    routable: true
    options:
      model_state: {manage: true, model: main-model, context_length: 4096}
`)
	got := daemonNames(root)
	if got["mlx:main"] != "http://127.0.0.1:18093" {
		t.Errorf("main endpoint = %q; want the overlay saying routable: true merged as on main", got["mlx:main"])
	}
	for _, k := range []string{"ms:main", "mlx:main", "ms:tuned", "mlx:tuned", "ms:said-true", "mlx:said-true"} {
		if _, ok := got[k]; !ok {
			t.Errorf("missing %s: %v", k, got)
		}
	}
	if got["mlx:tuned"] != "http://127.0.0.1:18082" {
		t.Errorf("tuned endpoint = %q; want the base entry (the overlay entry carries routable)", got["mlx:tuned"])
	}
	for _, k := range []string{"ms:moved", "mlx:moved", "ms:quoted", "mlx:quoted"} {
		if _, ok := got[k]; ok {
			t.Errorf("dropped entry read: %s", k)
		}
	}
}

// Comments and model names that contain "routable" change nothing, and a
// broken overlay is skipped exactly as before, whatever it says.
func TestDaemonReadersRoutableWordBehavesAsMain(t *testing.T) {
	const plain = `providers:
  main:
    type: mlx-supervised
    endpoint: http://127.0.0.1:18080
    model: acme/routable-7b
    options:
      model_state: {manage: true, model: main-model, context_length: 4096}
`
	want := daemonNames(writeProvidersFiles(t, plain, ""))
	if len(want) != 2 {
		t.Fatalf("control: %v", want)
	}
	for name, local := range map[string]string{
		"comment in base":           "",
		"broken overlay, comment":   "# nothing here is non-routable\nproviders:\n  main: {timeout: 5\n",
		"broken overlay, routable":  "providers:\n  main: {routable: false\n",
		"broken overlay, type only": "providers:\n  main: [routable]\n",
	} {
		base := plain
		if name == "comment in base" {
			base = "# every entry here is routable\n" + plain
		}
		got := daemonNames(writeProvidersFiles(t, base, local))
		if len(got) != len(want) {
			t.Errorf("%s: %v; want %v", name, got, want)
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s: %s = %q; want %q", name, k, got[k], v)
			}
		}
	}
}
