//go:build unix

package engine

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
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

// providers.hidden.yaml itself is read only when it is a regular file: a
// FIFO nothing writes to, or a symlink to a device, returns promptly as a
// broken file (no hidden provider, the mapping lost), and boot and general
// routing are exactly as with no hidden file.
func TestHiddenProvider_HiddenFileNotRegularDoesNotBlock(t *testing.T) {
	isolateAgentConfig(t)
	mainSrv, _ := fakeModelServer(t, "main-model", false)
	providers := "providers:\n  main:\n    type: openai-compat\n    endpoint: " + mainSrv.URL + "\n    model: main-model\nrouting:\n  default: main\n"
	ctl, err := BuildRouter(loadWorkspaceFiles(t, providers, "", ""), WithoutAutoDiscovery())
	if err != nil {
		t.Fatalf("control BuildRouter: %v", err)
	}
	want := registeredNames(ctl)
	dev := "/dev/zero"
	if _, err := os.Stat(dev); err != nil {
		dev = os.DevNull
	}
	for _, c := range []struct {
		name string
		make func(path string) error
	}{
		{"fifo", func(path string) error { return syscall.Mkfifo(path, 0o600) }},
		{"symlink to a device", func(path string) error { return os.Symlink(dev, path) }},
	} {
		cfg := loadWorkspaceFiles(t, providers, "", "")
		if err := c.make(filepath.Join(cfg.WorkspaceRoot, ".cog", "config", providersHiddenFileName)); err != nil {
			t.Skipf("%s: %v", c.name, err)
		}
		type res struct {
			pcfg  ProvidersConfig
			names []string
			route string
			err   error
		}
		done := make(chan res, 1)
		go func() {
			var r res
			if r.pcfg, r.err = loadProvidersConfig(cfg); r.err != nil {
				done <- r
				return
			}
			rt, err := BuildRouter(cfg, WithoutAutoDiscovery())
			if err != nil {
				r.err = err
				done <- r
				return
			}
			r.names = registeredNames(rt)
			p, _, err := rt.Route(context.Background(), &CompletionRequest{})
			if r.err = err; err == nil {
				r.route = p.Name()
			}
			done <- r
		}()
		select {
		case r := <-done:
			if r.err != nil {
				t.Fatalf("%s: %v", c.name, r.err)
			}
			if !strings.Contains(r.pcfg.hiddenBroken, "not a regular file") || !r.pcfg.hiddenMappingLost {
				t.Errorf("%s: broken %q (lost %v); want it refused as not a regular file", c.name, r.pcfg.hiddenBroken, r.pcfg.hiddenMappingLost)
			}
			for n, pc := range r.pcfg.Providers {
				if !pc.IsRoutable() {
					t.Errorf("%s: hidden provider %q loaded", c.name, n)
				}
			}
			if !reflect.DeepEqual(r.names, want) || r.route != "main" {
				t.Errorf("%s: registered %v, route %q; want %v and main, as with no hidden file", c.name, r.names, r.route, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: load still blocked after 5s", c.name)
		}
	}
}

// With no providers.hidden.yaml, doctor's placement check reads a bracketed
// stage.env value as on main: hostOfSetting reads no host from it, so it is
// not scanned, and the check is the OK line main gives. The hidden path
// reads brackets with its own parser (bracketedSettingHost), not this one.
func TestHiddenProvider_PlacementBracketedStageEnvAsOnMain(t *testing.T) {
	root, home := placementFixture(t)
	writeFileMode(t, filepath.Join(root, ".cog", "conf", "registry", "machines", "laptop.yaml"), "hostname: Mac.localdomain\naddress: 2001:db8::10\n", 0o644)
	writeFileMode(t, filepath.Join(home, ".hermes", "profiles", "cog", "lanes", "runs", "stage", "stage.env"),
		"STAGE_TTS=[2001:db8::10]:7860\nSTAGE_X=[2001:db8::99]:7860\nSTAGE_L=[::1]:7860\n", 0o644)
	g := &DoctorGroup{Name: "t"}
	doctorPlacementDependencies(g, root, DoctorOptions{host: newFakeProc(t).host(home)})
	const want = "0 non-loopback endpoint setting(s) scanned (providers*.yaml, stage.env, Hermes model/provider base_urls); none resolve to a node outside always_on [server]"
	if len(g.Checks) != 1 || g.Checks[0].Status != StatusOK || g.Checks[0].Detail != want {
		t.Fatalf("placement checks:\n%s\nwant one OK line, as on main: %s", allDetail(g), want)
	}
}

// An agent-config file that exists but cannot be read gives no address and
// one warning, naming the file and the fixed reason "unreadable" and never
// the error text; a missing file is skipped silently. Root ignores mode
// bits, so this runs only as another user.
func TestHiddenProvider_AgentConfigUnreadableWarned(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode bits")
	}
	home := isolateAgentConfig(t)
	path := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, `{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:20001"}}`)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	hiddenLogged.Range(func(k, _ any) bool { hiddenLogged.Delete(k); return true })
	logs := captureSlog(t)
	cfg := loadWorkspaceFiles(t, hermesTestMainYAML, "", scanTestHidden)
	for i := 0; i < 2; i++ {
		if _, err := loadProvidersConfig(cfg); err != nil {
			t.Fatal(err)
		}
	}
	var warned int
	for _, line := range strings.Split(logs.String(), "\n") {
		if !strings.Contains(line, "agent config skipped") {
			continue
		}
		if !strings.Contains(line, path) {
			t.Errorf("a missing or other file was warned about: %.300s", line)
			continue
		}
		warned++
		if !strings.Contains(line, "unreadable") {
			t.Errorf("the warning does not give the reason \"unreadable\": %.300s", line)
		}
		if strings.Contains(line, "permission") || strings.Contains(line, "denied") {
			t.Errorf("the warning holds error text: %.300s", line)
		}
	}
	if warned != 1 {
		t.Errorf("%d warnings for the unreadable %s over two loads; want one", warned, path)
	}
}
