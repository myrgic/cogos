package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// router_hidden_agentscan_test.go — the agent-config scan behind the hidden
// entries' address comparison (agentProbeEndpoints) is bounded as a whole:
// one byte budget over every file, a count cap on stage.env files, each YAML
// value node once per file, no value over maxAgentConfigValueBytes parsed as
// an endpoint, no value parsed twice, and a per-process cache keyed by the
// files' identity. Each reviewed reproducer keeps one loadProvidersConfig
// within a linear bound, and each bound has a test that fails without it.

const scanTestHidden = "providers:\n  shadow-local:\n    type: openai-compat\n    endpoint: http://127.0.0.1:20001\n    model: example-model\n    routable: false\n" + mappingYAML

// scanScalar is a long plain scalar that is not a URL: parsing it as a bare
// endpoint runs hostOfSetting's regex over all of it.
func scanScalar(n int) string { return "abc" + strings.Repeat("1", n-3) }

const scanScalarLen = 900 << 10

// scanMergeFanoutProfile: big: &B <scalar>, then
// model: {<<: [{base_url: *B} x n]}.
func scanMergeFanoutProfile(n int) string {
	items := make([]string, n)
	for i := range items {
		items[i] = "{base_url: *B}"
	}
	return "big: &B " + scanScalar(scanScalarLen) + "\nmodel:\n  <<: [" + strings.Join(items, ", ") + "]\n"
}

// scanProvidersAliasProfile: x: &M {base_url: &B <scalar>}, then n
// providers, each *M.
func scanProvidersAliasProfile(n int) string {
	var b strings.Builder
	b.WriteString("x: &M {base_url: &B " + scanScalar(scanScalarLen) + "}\nproviders:\n")
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "  p%d: *M\n", i)
	}
	return b.String()
}

// scanHookMergeFanout: cogdoc_review: {<<: [{ollama_endpoint: *B} x n]}.
func scanHookMergeFanout(n int) string {
	items := make([]string, n)
	for i := range items {
		items[i] = "{ollama_endpoint: *B}"
	}
	return "big: &B " + scanScalar(scanScalarLen) + "\ncogdoc_review:\n  <<: [" + strings.Join(items, ", ") + "]\n"
}

func writeScanFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, body)
}

func hookConfigPath(root string) string {
	return filepath.Join(root, ".cog", "hooks", "hook-config.yaml")
}

func laneStageEnvPath(home string, i int) string {
	return filepath.Join(home, ".hermes", "profiles", fmt.Sprintf("p%03d", i), "lanes", "runs", "stage", "stage.env")
}

// timedLoad runs one loadProvidersConfig and fails when it takes more than
// limit.
func timedLoad(t *testing.T, cfg *Config, limit time.Duration) ProvidersConfig {
	t.Helper()
	start := time.Now()
	pcfg, err := loadProvidersConfig(cfg)
	took := time.Since(start)
	if err != nil {
		t.Fatalf("loadProvidersConfig: %v", err)
	}
	t.Logf("loadProvidersConfig: %s (limit %s)", took, limit)
	if took > limit {
		t.Errorf("loadProvidersConfig took %s; want at most %s", took, limit)
	}
	if _, ok := pcfg.Providers["main"]; !ok {
		t.Errorf("main missing from the loaded config")
	}
	return pcfg
}

// The attack reproducers: one long scalar referenced through merges or
// aliases, in a Hermes profile (model merge fan-out, providers alias
// fan-out) and in hook-config.yaml. Each used to cost one regex pass over
// the scalar per reference (seconds to minutes per load); each value node
// is now listed once and a value that long is never parsed, so one load is
// within a linear bound of the file.
func TestHiddenProvider_AgentScanAliasFanoutBounded(t *testing.T) {
	cases := []struct {
		name, body string
		hook       bool
	}{
		{"model merge fan-out x1000", scanMergeFanoutProfile(1000), false},
		{"providers alias fan-out x128", scanProvidersAliasProfile(128), false},
		{"hook-config merge fan-out x100", scanHookMergeFanout(100), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			home := isolateAgentConfig(t)
			if len(c.body) > maxAgentConfigBytes {
				t.Fatalf("fixture is %d bytes, over the per-file cap", len(c.body))
			}
			cfg := loadWorkspaceFiles(t, hermesTestMainYAML, "", scanTestHidden)
			path := filepath.Join(home, ".hermes", "profiles", "p", "config.yaml")
			if c.hook {
				path = hookConfigPath(cfg.WorkspaceRoot)
			}
			writeScanFile(t, path, c.body)

			// Each value node once: the scalar is one value, not one per
			// reference.
			var listed int
			if c.hook {
				listed = len(hookConfigEndpoints(path, []byte(c.body)))
			} else {
				listed = len(hermesProfileFileAddrs(path, []byte(c.body)))
			}
			if listed != 1 {
				t.Errorf("the walk listed %d values; want 1 (each value node once per file)", listed)
			}

			pcfg := timedLoad(t, cfg, linearLimit(t, c.body))
			if r := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); r != "" {
				t.Errorf("shadow-local dropped (%s); the scalar is no endpoint", r)
			}
		})
	}
}

// A value longer than maxAgentConfigValueBytes is never parsed as an
// endpoint, even one that would collide; a shorter one is.
func TestHiddenProvider_AgentScanLongValueSkipped(t *testing.T) {
	for _, c := range []struct {
		pad  int
		drop bool
	}{{100, true}, {maxAgentConfigValueBytes, false}} {
		t.Run(fmt.Sprint(c.pad), func(t *testing.T) {
			home := isolateAgentConfig(t)
			writeHiddenHermesProfile(t, home, "p", "model:\n  base_url: http://127.0.0.1:20001/v1/"+strings.Repeat("a", c.pad)+"\n")
			pcfg, err := loadProvidersConfig(loadWorkspaceFiles(t, hermesTestMainYAML, "", scanTestHidden))
			if err != nil {
				t.Fatal(err)
			}
			r := pcfg.droppedReason(providersHiddenFileName, "shadow-local")
			if c.drop && !strings.Contains(r, "base_url in") {
				t.Errorf("a %d-byte padded base_url: %q; want shadow-local dropped for it", c.pad, r)
			}
			if !c.drop && r != "" {
				t.Errorf("a base_url over %d bytes was parsed (%s); want it skipped", maxAgentConfigValueBytes, r)
			}
		})
	}
}

// A value repeated across sources is parsed and listed once, under the
// first source.
func TestHiddenProvider_AgentScanValueDeduped(t *testing.T) {
	eps := agentEndpointsOf([]configValue{
		{value: "127.0.0.1:20001", source: "first"},
		{value: "127.0.0.1:20001", source: "second"},
		{value: "http://127.0.0.1:20002", source: "third"},
		{value: "http://127.0.0.1:20002", source: "fourth"},
	})
	if len(eps) != 2 || eps[0].source != "first" || eps[1].source != "third" {
		t.Errorf("agentEndpointsOf: %+v; want each value once, under its first source", eps)
	}
}

// The delta reproducer: 64 Hermes profiles, each the 1 MiB hex-key file.
// Every profile used to be parsed on every load (about 12s); the total
// budget stops the scan after maxAgentConfigTotalBytes, so one load parses
// at most that much YAML.
func TestHiddenProvider_AgentScanProfilesTotalBudget(t *testing.T) {
	home := isolateAgentConfig(t)
	profile := quadraticHermesProfile(maxAgentConfigBytes - 64)
	for i := 0; i < maxAgentHermesProfiles; i++ {
		writeHiddenHermesProfile(t, home, fmt.Sprintf("p%03d", i), profile)
	}
	cfg := loadWorkspaceFiles(t, hermesTestMainYAML, "", scanTestHidden)
	fit := int(maxAgentConfigTotalBytes / int64(len(profile)))
	limit := time.Duration(fit+1) * linearLimit(t, profile)
	before := agentConfigReads.Load()
	pcfg := timedLoad(t, cfg, limit)
	// The fixed files (all missing here) are tried first, and the first
	// profile that does not fit is read and dropped unparsed.
	fixed := int64(len(planAgentScan(cfg, ProvidersConfig{}).files) - maxAgentHermesProfiles)
	if read := agentConfigReads.Load() - before; read > fixed+int64(fit)+1 {
		t.Errorf("the scan read %d files (%d fixed, then profiles of %d bytes); want at most %d profiles (a %d-byte budget)", read, fixed, len(profile), fit+1, maxAgentConfigTotalBytes)
	}
	if r := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); r != "" {
		t.Errorf("shadow-local dropped (%s)", r)
	}

	// The fixed files come first: a collision in Claude's settings is
	// still read when the profiles would spend the budget.
	writeScanFile(t, filepath.Join(home, ".claude", "settings.json"), `{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:20001"}}`)
	pcfg = timedLoad(t, cfg, limit)
	if r := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); !strings.Contains(r, "ANTHROPIC_BASE_URL") {
		t.Errorf("shadow-local: %q; want it dropped for Claude's settings, read before the profiles", r)
	}
}

// stage.env files: at most maxAgentStageEnvFiles are read, in path order,
// and many large ones stay within the total budget.
func TestHiddenProvider_AgentScanStageEnvBounded(t *testing.T) {
	t.Run("count", func(t *testing.T) {
		home := isolateAgentConfig(t)
		for i := 0; i < 100; i++ {
			writeScanFile(t, laneStageEnvPath(home, i), "X=http://127.0.0.1:19000\n")
		}
		cfg := loadWorkspaceFiles(t, hermesTestMainYAML, "", scanTestHidden)
		collide := "X=http://127.0.0.1:20001\n"
		writeScanFile(t, laneStageEnvPath(home, 99), collide)
		pcfg, err := loadProvidersConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if r := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); r != "" {
			t.Errorf("stage.env 100 of 100 was read (%s); want at most %d read", r, maxAgentStageEnvFiles)
		}
		writeScanFile(t, laneStageEnvPath(home, 10), collide)
		if pcfg, err = loadProvidersConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if r := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); !strings.Contains(r, "stage.env") {
			t.Errorf("shadow-local: %q; want it dropped for an early stage.env", r)
		}
	})
	t.Run("size", func(t *testing.T) {
		home := isolateAgentConfig(t)
		body := "X=" + scanScalar(maxAgentConfigBytes-16) + "\n"
		for i := 0; i < maxAgentStageEnvFiles; i++ {
			writeScanFile(t, laneStageEnvPath(home, i), body)
		}
		cfg := loadWorkspaceFiles(t, hermesTestMainYAML, "", scanTestHidden)
		before := agentConfigReads.Load()
		pcfg := timedLoad(t, cfg, 10*time.Second)
		fixed := int64(len(planAgentScan(cfg, ProvidersConfig{}).files) - maxAgentStageEnvFiles + 1)
		if read, fit := agentConfigReads.Load()-before, maxAgentConfigTotalBytes/int64(len(body)); read > fixed+fit+1 {
			t.Errorf("the scan read %d files (%d fixed, then stage.env files of %d bytes); want at most %d stage.env files", read, fixed, len(body), fit+1)
		}
		if r := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); r != "" {
			t.Errorf("shadow-local dropped (%s)", r)
		}
	})
}

// setOld gives path an mtime outside the scan cache's racy window.
func setOld(t *testing.T, path string, age time.Duration) {
	t.Helper()
	at := time.Now().Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// The scan's result is cached per process by the identity of every file it
// would read: a second load with the files unchanged reads none of them,
// and a file changed, touched, appearing or vanishing is read again. A file
// changed within the racy window is not cached. With no hidden file the
// scan and the cache do not run.
func TestHiddenProvider_AgentScanCache(t *testing.T) {
	home := isolateAgentConfig(t)
	profile := filepath.Join(home, ".hermes", "profiles", "p", "config.yaml")
	collide := "model:\n  base_url: http://127.0.0.1:20001/v1\n"
	writeScanFile(t, profile, collide)
	setOld(t, profile, time.Hour)
	cfg := loadWorkspaceFiles(t, hermesTestMainYAML, "", scanTestHidden)

	load := func(step string, wantDrop, wantRead bool) {
		t.Helper()
		before := agentConfigReads.Load()
		pcfg, err := loadProvidersConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
		read := agentConfigReads.Load() - before
		if wantRead && read == 0 {
			t.Errorf("%s: no file read; want the scan to run again", step)
		}
		if !wantRead && read != 0 {
			t.Errorf("%s: %d files read; want a cache hit with no reads", step, read)
		}
		r := pcfg.droppedReason(providersHiddenFileName, "shadow-local")
		if wantDrop != (r != "") {
			t.Errorf("%s: shadow-local dropped=%v (%q); want %v", step, r != "", r, wantDrop)
		}
	}
	load("first load", true, true)
	load("second load", true, false)
	load("third load", true, false)

	writeTestFile(t, profile, "model:\n  base_url: http://127.0.0.1:19001/v1\n")
	setOld(t, profile, 30*time.Minute)
	load("after a change", false, true)
	load("after a change, again", false, false)

	setOld(t, profile, 20*time.Minute)
	load("after a touch", false, true)

	other := filepath.Join(home, ".hermes", "profiles", "q", "config.yaml")
	writeScanFile(t, other, collide)
	setOld(t, other, time.Hour)
	load("after a profile appears", true, true)
	load("after a profile appears, again", true, false)

	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	load("after a profile vanishes", false, true)
	load("after a profile vanishes, again", false, false)

	// A fixed file (Claude's settings) appearing and vanishing.
	settings := filepath.Join(home, ".claude", "settings.json")
	writeScanFile(t, settings, `{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:20001"}}`)
	setOld(t, settings, time.Hour)
	load("after a settings file appears", true, true)
	load("after a settings file appears, again", true, false)
	if err := os.Remove(settings); err != nil {
		t.Fatal(err)
	}
	load("after a settings file vanishes", false, true)

	// A file modified within the racy window is read on every load.
	writeTestFile(t, profile, collide)
	load("racy", true, true)
	load("racy, again", true, true)
	setOld(t, profile, time.Hour)

	// Concurrent loads agree (and, under -race, do not race).
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pcfg, err := loadProvidersConfig(cfg)
			if err != nil {
				t.Error(err)
				return
			}
			if r := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); r == "" {
				t.Error("a concurrent load kept shadow-local")
			}
		}()
	}
	wg.Wait()
	load("after concurrent loads", true, false)

	// No hidden file: neither the scan nor the cache runs.
	agentScanCache.reset()
	before := agentConfigReads.Load()
	if _, err := loadProvidersConfig(loadWorkspaceFiles(t, hermesTestMainYAML, "", "")); err != nil {
		t.Fatal(err)
	}
	if read := agentConfigReads.Load() - before; read != 0 {
		t.Errorf("with no hidden file the scan read %d files; want none", read)
	}
	if agentScanCache.key != "" {
		t.Errorf("with no hidden file the scan cache was filled")
	}
}

// A profile with a %TAG directive is skipped before it is parsed (yaml.v3
// expands the prefix while it parses): it gives no address.
func TestHiddenProvider_AgentScanTagDirectiveSkipped(t *testing.T) {
	body := "%TAG !e! tag:example.com,2000:\n---\nmodel: {base_url: http://127.0.0.1:20001/v1}\n"
	if _, why := agentYAMLShape([]byte(body)); !strings.Contains(why, "%TAG") {
		t.Errorf("agentYAMLShape: %q; want the %%TAG directive refused", why)
	}
	if got := hermesProfileFileAddrs("p/config.yaml", []byte(body)); len(got) != 0 {
		t.Errorf("a %%TAG profile gave %v; want no address", got)
	}
}

// A mapping of more than maxAgentYAMLMappingKeys keys is refused on its
// own, in a file far below the node limit; one of that many keys is read.
func TestHiddenProvider_AgentScanMappingKeysLimit(t *testing.T) {
	profile := func(n int) string {
		var b strings.Builder
		b.WriteString("providers:\n")
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "  p%d: {base_url: 'http://127.0.0.1:%d'}\n", i, 20000+i)
		}
		return b.String()
	}
	over := profile(maxAgentYAMLMappingKeys + 1)
	if _, why := agentYAMLShape([]byte(over)); !strings.Contains(why, "keys") {
		t.Errorf("agentYAMLShape with %d keys: %q; want the mapping refused", maxAgentYAMLMappingKeys+1, why)
	}
	if got := hermesProfileFileAddrs("p/config.yaml", []byte(over)); len(got) != 0 {
		t.Errorf("a profile over the key limit gave %d addresses; want none", len(got))
	}
	if got := hermesProfileFileAddrs("p/config.yaml", []byte(profile(maxAgentYAMLMappingKeys))); len(got) != maxAgentYAMLMappingKeys {
		t.Errorf("a profile at the key limit gave %d addresses; want %d", len(got), maxAgentYAMLMappingKeys)
	}
}

// A file of more than maxAgentYAMLNodes nodes is refused on its own, with
// no mapping near the key limit.
func TestHiddenProvider_AgentScanNodeLimit(t *testing.T) {
	body := "model: {base_url: http://127.0.0.1:20001/v1}\njunk:\n" + strings.Repeat("- x\n", maxAgentYAMLNodes)
	if _, why := agentYAMLShape([]byte(body)); !strings.Contains(why, "nodes") {
		t.Errorf("agentYAMLShape: %q; want the file refused for its node count", why)
	}
	if got := hermesProfileFileAddrs("p/config.yaml", []byte(body)); len(got) != 0 {
		t.Errorf("a profile over the node limit gave %v; want no address", got)
	}
	small := "model: {base_url: http://127.0.0.1:20001/v1}\njunk:\n" + strings.Repeat("- x\n", maxAgentYAMLNodes/2)
	if got := hermesProfileFileAddrs("p/config.yaml", []byte(small)); len(got) != 1 {
		t.Errorf("a profile under the node limit gave %v; want its base_url", got)
	}
}
