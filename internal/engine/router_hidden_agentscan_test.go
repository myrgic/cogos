package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// router_hidden_agentscan_test.go — the agent-config scan behind the hidden
// entries' address comparison (agentProbeEndpoints) is bounded as a whole:
// one byte budget over every file (a file that does not fit is skipped and
// the scan goes on), each read through a limit of what is left, a count cap
// on stage.env files, each YAML value node once per file, each value
// reduced to its server part before it is parsed (no server part over
// maxAgentAuthorityBytes parsed), no value parsed twice, and the comparison
// indexed by port. Every load scans afresh. Each reviewed reproducer keeps
// one loadProvidersConfig within a linear bound, and each bound has a test
// that fails without it.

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
// is now listed once, and the scalar (no colon, no scheme) is reduced to
// nothing in one pass (agentSettingAuthority) and never parsed, so one
// load is within a linear bound of the file.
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

// A value is reduced to its server part before it is parsed, so a long
// path, a long query or leading padding never hides the server an agent
// dials: Claude's ANTHROPIC_BASE_URL and a Hermes base_url each drop the
// colliding hidden entry.
func TestHiddenProvider_AgentScanLongValueStillCompared(t *testing.T) {
	long := strings.Repeat("a", 4<<10)
	for _, c := range []struct {
		name, value string
		hermes      bool
	}{
		{"claude settings, a 4 KiB path", "http://127.0.0.1:20001/" + long, false},
		{"claude settings, a 4 KiB query", "http://127.0.0.1:20001/v1?x=" + long, false},
		{"claude settings, leading padding", strings.Repeat(" ", 4<<10) + "http://127.0.0.1:20001", false},
		{"claude settings, a 4 KiB fragment", "http://127.0.0.1:20001#" + long, false},
		{"hermes base_url, a 4 KiB path", "http://127.0.0.1:20001/v1/" + long, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := isolateAgentConfig(t)
			if c.hermes {
				writeHiddenHermesProfile(t, home, "p", "model:\n  base_url: "+c.value+"\n")
			} else {
				writeScanFile(t, filepath.Join(home, ".claude", "settings.json"), `{"env":{"ANTHROPIC_BASE_URL":"`+c.value+`"}}`)
			}
			pcfg, err := loadProvidersConfig(loadWorkspaceFiles(t, hermesTestMainYAML, "", scanTestHidden))
			if err != nil {
				t.Fatal(err)
			}
			want := "ANTHROPIC_BASE_URL"
			if c.hermes {
				want = "base_url in"
			}
			if r := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); !strings.Contains(r, want) {
				t.Errorf("shadow-local: %q; want it dropped for the %d-byte value", r, len(c.value))
			}
		})
	}
}

// A server part (host and port) longer than maxAgentAuthorityBytes gives no
// address, with one warning that names the file and never the value; one of
// exactly that length is compared.
func TestHiddenProvider_AgentScanLongAuthorityRefused(t *testing.T) {
	hostPort := func(n int) string { // a host and port of n bytes on 127.0.0.1:20001
		return "127.0.0.1:" + strings.Repeat("0", n-len("127.0.0.1:20001")) + "20001"
	}
	for _, c := range []struct {
		name, file string // file: "claude" or "stage.env"
		value      string
		drop       bool
	}{
		{"url, host part at the cap", "claude", "http://" + hostPort(maxAgentAuthorityBytes) + "/v1", true},
		{"url, host part over the cap", "claude", "http://" + hostPort(maxAgentAuthorityBytes+1) + "/v1", false},
		{"url, host name over the cap", "claude", "http://" + strings.Repeat("u", maxAgentAuthorityBytes+1-len(".example:20001")) + ".example:20001/v1", false},
		{"bare, over the cap", "stage.env", strings.Repeat("u", maxAgentAuthorityBytes) + ".example:20001", false},
		{"bare, over the cap with a path", "stage.env", strings.Repeat("u", maxAgentAuthorityBytes) + ".example:20001/v1", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := isolateAgentConfig(t)
			path := filepath.Join(home, ".claude", "settings.json")
			if c.file == "claude" {
				writeScanFile(t, path, `{"env":{"ANTHROPIC_BASE_URL":"`+c.value+`"}}`)
			} else {
				path = filepath.Join(home, "stage-state", "stage.env")
				writeScanFile(t, path, "X="+c.value+"\n")
			}
			hiddenLogged.Range(func(k, _ any) bool { hiddenLogged.Delete(k); return true })
			logs := captureSlog(t)
			pcfg, err := loadProvidersConfig(loadWorkspaceFiles(t, hermesTestMainYAML, "", scanTestHidden))
			if err != nil {
				t.Fatal(err)
			}
			r := pcfg.droppedReason(providersHiddenFileName, "shadow-local")
			if c.drop && r == "" {
				t.Errorf("an authority of %d bytes was not compared; want shadow-local dropped", maxAgentAuthorityBytes)
			}
			var warned int
			for _, line := range strings.Split(logs.String(), "\n") {
				if strings.Contains(line, "server part is longer than") {
					warned++
					if !strings.Contains(line, path) {
						t.Errorf("the warning does not name %s: %s", path, line)
					}
				}
				if strings.Contains(line, "uuuu") {
					t.Errorf("a log line holds value text: %.200s", line)
				}
			}
			if c.drop {
				if warned != 0 {
					t.Errorf("%d warnings for an authority at the cap; want none", warned)
				}
				return
			}
			if r != "" {
				t.Errorf("an authority over %d bytes was compared (%s); want no address", maxAgentAuthorityBytes, r)
			}
			if warned != 1 {
				t.Errorf("%d warnings for the long authority; want one", warned)
			}
		})
	}
}

// A long user info (a token used as a URL's password) is not part of the
// server part: the value is still compared at the host and port after its
// last @, so the colliding hidden entry is dropped, and the password shows
// in no warning and no drop reason.
func TestHiddenProvider_AgentScanLongPasswordCompared(t *testing.T) {
	for _, n := range []int{1100, 4000} {
		for _, hermes := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d-byte password, hermes=%v", n, hermes), func(t *testing.T) {
				home := isolateAgentConfig(t)
				password := strings.Repeat("Pw", n/2)
				value := "http://agent:" + password + "@127.0.0.1:20001/v1"
				if hermes {
					writeHiddenHermesProfile(t, home, "p", "model:\n  base_url: "+value+"\n")
				} else {
					writeScanFile(t, filepath.Join(home, ".claude", "settings.json"), `{"env":{"ANTHROPIC_BASE_URL":"`+value+`"}}`)
				}
				hiddenLogged.Range(func(k, _ any) bool { hiddenLogged.Delete(k); return true })
				logs := captureSlog(t)
				pcfg, err := loadProvidersConfig(loadWorkspaceFiles(t, hermesTestMainYAML, "", scanTestHidden))
				if err != nil {
					t.Fatal(err)
				}
				r := pcfg.droppedReason(providersHiddenFileName, "shadow-local")
				if r == "" {
					t.Errorf("a URL with a %d-byte password on the hidden entry's server kept shadow-local; want it dropped", n)
				}
				if strings.Contains(r, "PwPw") {
					t.Errorf("the drop reason holds the password: %.200s", r)
				}
				for _, line := range strings.Split(logs.String(), "\n") {
					if strings.Contains(line, "PwPw") {
						t.Errorf("a log line holds the password: %.200s", line)
					}
					if strings.Contains(line, "server part is longer than") {
						t.Errorf("a long password was warned as a long server part: %.200s", line)
					}
				}
			})
		}
	}
}

// agentSettingAuthority keeps what settingEndpoint reads of a bare value:
// a value with a space, tab or line break is no endpoint, a colon only in
// the path still counts as the value's colon, and the IPv6 and IPv4 forms
// cut where they do today. Each reduced value gives the endpoint the whole
// value gives, at the same server.
func TestHiddenProvider_AgentSettingAuthorityKeepsBareSemantics(t *testing.T) {
	for _, v := range []string{
		"127.0.0.1:20001", "127.0.0.1:20001/v1", "127.0.0.1:20001/v1?x=y",
		"127.0.0.1/a:b", "host.example/a:b", "127.0.0.1/ab", "127.0.0.1",
		"127.0.0.1:20001/a b", "127.0.0.1:20001/a\tb", "127.0.0.1:20001?x", "127.0.0.1:20001#x",
		"[::1]:20001", "[::1]:20001/v1", "[::1]:20001?x=y", "[::1]:20001#f",
		"plain words", "word", "'127.0.0.1:20001/v1'", ` "http://127.0.0.1:20001/v1" `,
		"http://127.0.0.1:20001/v1?q=1#f", "HTTPS://Example.example:8443/p", "ftp://127.0.0.1:21/x",
		"host:80/x?u=http://127.0.0.1:20001", "http://u:p@127.0.0.1:20001/v1",
		// A quote that ends the authority stays part of it in the reduced
		// value, as in the whole one (settingEndpoint trims quotes again).
		`http://'/`, `https://localhost"/`, `http://localhost" '`,
	} {
		reduced, over := agentSettingAuthority(v)
		if over {
			t.Errorf("%q: over; want a short value reduced", v)
			continue
		}
		got, want := settingEndpoint(reduced), settingEndpoint(v)
		if (got == "") != (want == "") {
			t.Errorf("%q: reduced %q gives %q; the whole value gives %q", v, reduced, got, want)
			continue
		}
		if got == "" {
			continue
		}
		gk, _ := parseDialKeyWith(got, notOwnIP)
		wk, _ := parseDialKeyWith(want, notOwnIP)
		if gk != wk {
			t.Errorf("%q: reduced to server %+v; the whole value is %+v", v, gk, wk)
		}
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
	before := agentConfigBytesRead.Load()
	pcfg := timedLoad(t, cfg, limit)
	// A profile that does not fit in what is left is skipped by its size,
	// unread, so one load reads at most the budget.
	if read := agentConfigBytesRead.Load() - before; read > maxAgentConfigTotalBytes {
		t.Errorf("the scan read %d bytes (profiles of %d bytes); want at most the %d-byte budget", read, len(profile), maxAgentConfigTotalBytes)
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
		before := agentConfigBytesRead.Load()
		pcfg := timedLoad(t, cfg, 10*time.Second)
		if read := agentConfigBytesRead.Load() - before; read > maxAgentConfigTotalBytes {
			t.Errorf("the scan read %d bytes (stage.env files of %d bytes); want at most the %d-byte budget", read, len(body), maxAgentConfigTotalBytes)
		}
		if r := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); r != "" {
			t.Errorf("shadow-local dropped (%s)", r)
		}
	})
}

// A file that does not fit in what is left of the budget is skipped, with
// one warning naming it, and the scan goes on: a small profile after two
// that do not fit is still read.
func TestHiddenProvider_AgentScanBudgetSkipsAndContinues(t *testing.T) {
	home := isolateAgentConfig(t)
	big := quadraticHermesProfile(maxAgentConfigBytes - 64)
	fit := int(maxAgentConfigTotalBytes / int64(len(big)))
	for i := 0; i < fit+2; i++ {
		writeHiddenHermesProfile(t, home, fmt.Sprintf("p%03d", i), big)
	}
	writeHiddenHermesProfile(t, home, fmt.Sprintf("p%03d", fit+2), "model:\n  base_url: http://127.0.0.1:20001/v1\n")
	hiddenLogged.Range(func(k, _ any) bool { hiddenLogged.Delete(k); return true })
	logs := captureSlog(t)
	cfg := loadWorkspaceFiles(t, hermesTestMainYAML, "", scanTestHidden)
	pcfg := timedLoad(t, cfg, time.Duration(fit+1)*linearLimit(t, big))
	if r := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); !strings.Contains(r, "base_url in") {
		t.Errorf("shadow-local: %q; want it dropped for the profile after those that do not fit", r)
	}
	for i := 0; i < fit+3; i++ {
		path := filepath.Join(home, ".hermes", "profiles", fmt.Sprintf("p%03d", i), "config.yaml")
		var n int
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, "does not fit") && strings.Contains(line, path) {
				n++
			}
		}
		if want := map[bool]int{true: 1, false: 0}[i >= fit && i < fit+2]; n != want {
			t.Errorf("profile %d: %d budget warnings; want %d", i, n, want)
		}
	}
}

// Each file is read through a limit of min(the per-file cap, what is left)
// plus one byte: a file that grows past it between its stat and its read is
// refused, and charged what was read, not what it grew to.
func TestHiddenProvider_AgentScanReadLimited(t *testing.T) {
	grow := func(t *testing.T, path string, by int) {
		readOpenedHook = func(p string) {
			if p != path {
				return
			}
			f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = f.Close() }()
			if _, err := f.WriteString(strings.Repeat(" ", by)); err != nil {
				t.Error(err)
			}
		}
		t.Cleanup(func() { readOpenedHook = nil })
	}
	collide := `{"env":{"ANTHROPIC_BASE_URL":"http://127.0.0.1:20001"}}`

	t.Run("the per-file cap", func(t *testing.T) {
		home := isolateAgentConfig(t)
		path := filepath.Join(home, ".claude", "settings.json")
		writeScanFile(t, path, collide)
		grow(t, path, 2*maxAgentConfigBytes)
		cfg := loadWorkspaceFiles(t, hermesTestMainYAML, "", scanTestHidden)
		before := agentConfigBytesRead.Load()
		pcfg := timedLoad(t, cfg, 10*time.Second)
		if read := agentConfigBytesRead.Load() - before; read != maxAgentConfigBytes+1 {
			t.Errorf("the scan read %d bytes of a file that grew to %d; want %d (the cap plus one)", read, 2*maxAgentConfigBytes+len(collide), maxAgentConfigBytes+1)
		}
		if r := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); r != "" {
			t.Errorf("a file that grew past the cap was parsed (%s); want it refused", r)
		}
	})

	t.Run("what is left of the budget", func(t *testing.T) {
		home := isolateAgentConfig(t)
		big := quadraticHermesProfile(maxAgentConfigBytes - 64)
		fit := int(maxAgentConfigTotalBytes / int64(len(big)))
		for i := 0; i < fit; i++ {
			writeHiddenHermesProfile(t, home, fmt.Sprintf("p%03d", i), big)
		}
		left := maxAgentConfigTotalBytes - int64(fit*len(big))
		small := "model:\n  base_url: http://127.0.0.1:20001/v1\n"
		if int64(len(small)) > left {
			t.Fatalf("fixture: %d bytes left, the profile is %d", left, len(small))
		}
		writeHiddenHermesProfile(t, home, fmt.Sprintf("p%03d", fit), small)
		grow(t, filepath.Join(home, ".hermes", "profiles", fmt.Sprintf("p%03d", fit), "config.yaml"), 64<<10)
		cfg := loadWorkspaceFiles(t, hermesTestMainYAML, "", scanTestHidden)
		before := agentConfigBytesRead.Load()
		pcfg := timedLoad(t, cfg, time.Duration(fit+1)*linearLimit(t, big))
		if read, want := agentConfigBytesRead.Load()-before, int64(fit*len(big))+left+1; read != want {
			t.Errorf("the scan read %d bytes; want %d (%d profiles, then what was left plus one)", read, want, fit)
		}
		if r := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); r != "" {
			t.Errorf("a file that grew past what was left was parsed (%s); want it refused", r)
		}
	})
}

// The comparison looks only at probes on a hidden entry's own port: 500
// hidden entries against about 40,000 probes make a handful of
// comparisons, not 20 million, and the one entry that collides is the one
// dropped.
func TestHiddenProvider_CompareIndexedByPort(t *testing.T) {
	home := isolateAgentConfig(t)
	const hidden, probes = 500, 40000
	var hb strings.Builder
	hb.WriteString("providers:\n")
	for i := 0; i < hidden; i++ {
		hb.WriteString(hiddenEntryYAML(fmt.Sprintf("shadow-%03d", i), "openai-compat", fmt.Sprintf("http://127.0.0.1:%d", 20001+i)))
	}
	hb.WriteString("routing:\n  pure_inference_surface_providers:\n    review-shadow: shadow-000\n")
	var cb strings.Builder
	for i := 0; i < probes; i++ {
		fmt.Fprintf(&cb, "h%d.example:%d\n", i, 30000+i%10000)
	}
	cb.WriteString("base_url = \"http://127.0.0.1:20007/v1\"\n")
	writeScanFile(t, filepath.Join(home, ".codex", "config.toml"), cb.String())
	cfg := loadWorkspaceFiles(t, hermesTestMainYAML, "", hb.String())
	// The load is timed against the scan alone, measured here (the fastest
	// of two), so the bound holds on a slow machine and under -race; the
	// comparison count below is what pins the index.
	scan := time.Duration(-1)
	for i := 0; i < 2; i++ {
		start := time.Now()
		agentProbeEndpoints(cfg, ProvidersConfig{})
		if d := time.Since(start); scan < 0 || d < scan {
			scan = d
		}
	}
	before := hiddenProbeCompares.Load()
	pcfg := timedLoad(t, cfg, 4*scan+500*time.Millisecond)
	if n := hiddenProbeCompares.Load() - before; n > hidden {
		t.Errorf("%d probe comparisons for %d hidden entries and %d probes; want at most %d (each entry against its own port's probes)", n, hidden, probes, hidden)
	}
	for i := 0; i < hidden; i++ {
		name := fmt.Sprintf("shadow-%03d", i)
		r := pcfg.droppedReason(providersHiddenFileName, name)
		if i == 6 && !strings.Contains(r, "config.toml") {
			t.Errorf("%s: %q; want it dropped for the Codex address on its port", name, r)
		}
		if i != 6 && r != "" {
			t.Errorf("%s dropped (%s); want it kept", name, r)
		}
	}
}

// The port index finds the first probe, in the original order, that may
// share a hidden entry's server: the one a walk of every probe finds.
func TestHiddenProvider_CompareIndexKeepsFirstMatch(t *testing.T) {
	isolateAgentConfig(t)
	list := []probeAddr{
		{endpoint: "http://10.9.9.9:20001", source: "another machine"},
		{endpoint: "http://127.0.0.1:20002", source: "another port"},
		{endpoint: "http://named.example:20001", source: "a named host"},
		{endpoint: "http://localhost:20001", source: "localhost"},
		{endpoint: "not a url", source: "unparseable"},
	}
	for i := range list {
		list[i].key, list[i].keyOK = parseDialKeyWith(list[i].endpoint, notOwnIP)
	}
	pcfg := ProvidersConfig{Providers: map[string]ProviderConfig{}}
	if err := yaml.Unmarshal([]byte("providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:20001")), &pcfg); err != nil {
		t.Fatal(err)
	}
	pc := pcfg.Providers["shadow-local"]
	ek, _ := parseDialKeyWith(providerDialEndpoint("shadow-local", pc), notOwnIP)
	var want string
	for _, p := range list {
		if p.keyOK && keysMayShareServer(ek, p.key) {
			want = p.source
			break
		}
	}
	got := hiddenRefusal(nil, pcfg, "shadow-local", indexProbesByPort(list), notOwnIP)
	if want == "" || !strings.Contains(got, "which "+want+" dials") {
		t.Errorf("hiddenRefusal: %q; want the first match in order (%q)", got, want)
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

// With no providers.hidden.yaml, a load reads no agent-side config file:
// the scan runs only for hidden entries. Every place it reads holds a value
// on the hidden entry's server, so the control load (with the hidden file)
// opens them all.
func TestHiddenProvider_NoHiddenFileNoScan(t *testing.T) {
	home := isolateAgentConfig(t)
	collide := "http://127.0.0.1:20001/v1"
	writeHiddenHermesProfile(t, home, "p", "model:\n  base_url: "+collide+"\n")
	writeScanFile(t, filepath.Join(home, ".claude", "settings.json"), `{"env":{"ANTHROPIC_BASE_URL":"`+collide+`"}}`)
	writeScanFile(t, filepath.Join(home, ".codex", "config.toml"), `base_url = "`+collide+`"`+"\n")
	writeScanFile(t, filepath.Join(home, "stage-state", "stage.env"), "X=127.0.0.1:20001\n")
	var opened atomic.Int64
	readOpenedHook = func(p string) {
		if strings.HasPrefix(p, home) {
			opened.Add(1)
		}
	}
	t.Cleanup(func() { readOpenedHook = nil })

	reads := func(hidden string) (tried, open int64) {
		t.Helper()
		cfg := loadWorkspaceFiles(t, hermesTestMainYAML, "", hidden)
		beforeTried, beforeOpen := agentConfigReads.Load(), opened.Load()
		if _, err := loadProvidersConfig(cfg); err != nil {
			t.Fatal(err)
		}
		if _, err := BuildRouter(cfg, WithoutAutoDiscovery()); err != nil {
			t.Fatal(err)
		}
		return agentConfigReads.Load() - beforeTried, opened.Load() - beforeOpen
	}
	if tried, open := reads(""); tried != 0 || open != 0 {
		t.Errorf("with no hidden file the scan tried %d agent-config files and opened %d; want none", tried, open)
	}
	if tried, open := reads(scanTestHidden); tried == 0 || open < 4 {
		t.Errorf("with the hidden file the scan tried %d agent-config files and opened %d; want the 4 planted files read", tried, open)
	}
}
