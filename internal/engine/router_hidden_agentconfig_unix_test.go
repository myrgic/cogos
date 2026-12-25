//go:build unix

package engine

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// readAgentConfig reads only a regular file of at most maxAgentConfigBytes:
// a FIFO (with no writer), a directory, a symlink to a device and an
// oversized file are each skipped promptly as not readable, and a regular
// file (also through a symlink) reads in full.
func TestHiddenProvider_AgentConfigReadBounded(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo.toml")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	sub := filepath.Join(dir, "settings.json")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	dev := filepath.Join(dir, "dev.json")
	if err := os.Symlink(os.DevNull, dev); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(dir, "big.toml")
	writeTestFile(t, big, strings.Repeat("#", maxAgentConfigBytes+1))
	small := filepath.Join(dir, "small.toml")
	writeTestFile(t, small, "base_url = \"http://127.0.0.1:18300\"\n")
	link := filepath.Join(dir, "link.toml")
	if err := os.Symlink(small, link); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, path, why string
	}{
		{"fifo", fifo, "not a regular file"},
		{"directory", sub, "not a regular file"},
		{"device", dev, "not a regular file"},
		{"oversized", big, "larger than"},
		{"regular", small, ""},
		{"symlink to a regular file", link, ""},
	} {
		type res struct {
			data []byte
			err  error
		}
		done := make(chan res, 1)
		go func() {
			d, err := readAgentConfig(c.path)
			done <- res{d, err}
		}()
		select {
		case r := <-done:
			if c.why == "" {
				if r.err != nil || !strings.Contains(string(r.data), "18300") {
					t.Errorf("%s: %q, %v; want the file's content", c.name, r.data, r.err)
				}
				continue
			}
			if r.err == nil || !strings.Contains(r.err.Error(), c.why) {
				t.Errorf("%s: %d bytes, %v; want it skipped (%s)", c.name, len(r.data), r.err, c.why)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: readAgentConfig still blocked after 5s", c.name)
		}
	}
}

// With every agent-side config file the comparison reads replaced by a FIFO
// nothing writes to, a hidden file that loads still loads promptly, and the
// FIFOs give no address (the entry is kept).
func TestHiddenProvider_AgentConfigFIFOsDoNotBlockLoad(t *testing.T) {
	home := isolateAgentConfig(t)
	cfg := loadWorkspaceFiles(t, "providers:\n  pi-agent:\n    type: pi\n    options: {provider: lmstudio}\nrouting: {}\n", "",
		"providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:18301")+mappingYAML)
	for _, p := range []string{
		filepath.Join(home, ".codex", "config.toml"),
		filepath.Join(home, ".claude", "settings.json"),
		filepath.Join(cfg.WorkspaceRoot, ".claude", "settings.json"),
		filepath.Join(cfg.WorkspaceRoot, ".claude", "settings.local.json"),
		filepath.Join(home, "stage-state", "stage.env"),
		filepath.Join(home, ".hermes", "profiles", "lane", "config.yaml"),
		filepath.Join(home, ".hermes", "profiles", "lane", "lanes", "runs", "stage", "stage.env"),
		filepath.Join(cfg.WorkspaceRoot, ".cog", "hooks", "hook-config.yaml"),
		filepath.Join(home, ".pi", "agent", "models.json"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(p, 0o600); err != nil {
			t.Skipf("mkfifo: %v", err)
		}
	}
	type res struct {
		pcfg ProvidersConfig
		err  error
	}
	done := make(chan res, 1)
	go func() {
		pcfg, err := loadProvidersConfig(cfg)
		done <- res{pcfg, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("loadProvidersConfig: %v", r.err)
		}
		if why := r.pcfg.droppedReason(providersHiddenFileName, "shadow-local"); why != "" {
			t.Errorf("hidden entry dropped: %s; want it kept (FIFOs give no address)", why)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("loadProvidersConfig still blocked on a FIFO after 5s")
	}
}
