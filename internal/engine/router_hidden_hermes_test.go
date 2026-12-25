package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

const hermesTestMainYAML = "providers:\n  main:\n    type: openai-compat\n    endpoint: http://127.0.0.1:18080\n    model: main-model\nrouting:\n  default: main\n"

func writeHiddenHermesProfile(t *testing.T, home, name, body string) {
	t.Helper()
	p := filepath.Join(home, ".hermes", "profiles", name, "config.yaml")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, p, body)
}

// quadraticHermesProfile is the reviewer's reproducer: "providers:" and
// then " <hex>: {}" lines, up to just under size bytes.
func quadraticHermesProfile(size int) string {
	var b strings.Builder
	b.WriteString("providers:\n")
	for i := 0; ; i++ {
		line := fmt.Sprintf(" %x: {}\n", i)
		if b.Len()+len(line) > size {
			break
		}
		b.WriteString(line)
	}
	return b.String()
}

// A Hermes profile just under the agent-config size cap whose providers
// mapping holds tens of thousands of short keys used to cost tens of
// seconds of every config load once a hidden file existed: yaml.v3's typed
// decode checks every pair of a mapping's keys for duplicates. The
// comparison now reads it as a node tree and skips it (no address), so one
// loadProvidersConfig stays within a small multiple of a linear parse of
// the profile, in time and in allocation, and the hidden entry loads.
func TestHiddenProvider_HermesProfileManyKeysBounded(t *testing.T) {
	home := isolateAgentConfig(t)
	profile := quadraticHermesProfile(maxAgentConfigBytes - 64)
	if len(profile) > maxAgentConfigBytes {
		t.Fatalf("profile is %d bytes, over the read cap", len(profile))
	}
	writeHiddenHermesProfile(t, home, "p", profile)
	cfg := loadWorkspaceFiles(t, hermesTestMainYAML, "",
		"providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:20001")+mappingYAML)

	if _, why := agentYAMLShape([]byte(profile)); !strings.Contains(why, "keys") && !strings.Contains(why, "nodes") {
		t.Fatalf("agentYAMLShape: %q; want the profile refused for its size", why)
	}

	limit := linearLimit(t, profile)
	// The allocation budget is a few linear parses of the profile.
	runtime.GC()
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(profile), &doc); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&m1)
	parseAlloc := m1.TotalAlloc - m0.TotalAlloc
	allocLimit := 4*parseAlloc + 16<<20

	runtime.GC()
	runtime.ReadMemStats(&m0)
	start := time.Now()
	pcfg, err := loadProvidersConfig(cfg)
	took := time.Since(start)
	runtime.ReadMemStats(&m1)
	if err != nil {
		t.Fatalf("loadProvidersConfig: %v", err)
	}
	t.Logf("loadProvidersConfig: %s (limit %s), %d bytes allocated (limit %d)", took, limit, m1.TotalAlloc-m0.TotalAlloc, allocLimit)
	if took > limit {
		t.Errorf("loadProvidersConfig took %s with a %d-byte Hermes profile; want at most %s (linear)", took, len(profile), limit)
	}
	if alloc := m1.TotalAlloc - m0.TotalAlloc; alloc > allocLimit {
		t.Errorf("loadProvidersConfig allocated %d bytes; want at most %d (a few parses of the profile)", alloc, allocLimit)
	}
	if r := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); r != "" {
		t.Errorf("shadow-local dropped (%s); the skipped profile gives no address", r)
	}
	if _, ok := pcfg.Providers["main"]; !ok {
		t.Errorf("main missing from the loaded config")
	}
}

// At most maxAgentHermesProfiles profiles are read, in path order: an
// address only a later profile gives is not compared.
func TestHiddenProvider_HermesProfileCountBounded(t *testing.T) {
	home := isolateAgentConfig(t)
	for i := 0; i < maxAgentHermesProfiles; i++ {
		writeHiddenHermesProfile(t, home, fmt.Sprintf("p%03d", i), "providers:\n  local:\n    base_url: http://127.0.0.1:19000/v1\n")
	}
	hidden := "providers:\n" + hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:20002") + mappingYAML
	collide := "providers:\n  local:\n    base_url: http://127.0.0.1:20002/v1\n"

	writeHiddenHermesProfile(t, home, fmt.Sprintf("p%03d", maxAgentHermesProfiles), collide)
	pcfg, err := loadProvidersConfig(loadWorkspaceFiles(t, hermesTestMainYAML, "", hidden))
	if err != nil {
		t.Fatal(err)
	}
	if r := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); r != "" {
		t.Errorf("profile %d of %d was read (%s); want only the first %d", maxAgentHermesProfiles+1, maxAgentHermesProfiles+1, r, maxAgentHermesProfiles)
	}

	// Control: the same profile within the first maxAgentHermesProfiles is read.
	writeHiddenHermesProfile(t, home, fmt.Sprintf("p%03d", maxAgentHermesProfiles-1), collide)
	pcfg, err = loadProvidersConfig(loadWorkspaceFiles(t, hermesTestMainYAML, "", hidden))
	if err != nil {
		t.Fatal(err)
	}
	if r := pcfg.droppedReason(providersHiddenFileName, "shadow-local"); !strings.Contains(r, "base_url in") {
		t.Errorf("shadow-local: %q; want it dropped for the Hermes base_url", r)
	}
}

// For ordinary profiles the node walk lists exactly the addresses, in the
// same order and with the same sources, that the earlier comparison took
// from doctor's typed decode (loadHermesProfiles).
func TestHiddenProvider_HermesProfileAddrsMatchDoctor(t *testing.T) {
	home := t.TempDir()
	profiles := map[string]string{
		"a-plain": "model:\n  default: example-model\n  provider: local\n  base_url: http://127.0.0.1:19101/v1\n" +
			"providers:\n  zeta:\n    base_url: http://127.0.0.1:19102/v1\n    api_key: ${env:FAKE_KEY}\n" +
			"  alpha:\n    base_url: http://localhost:19103\n  a-b:\n    base_url: http://127.0.0.1:19104/v1\n  empty:\n  nourl:\n    api_key: fake\n" +
			"secrets:\n  command:\n    enabled: true\n    command: printf FAKE=1\n",
		"b-scalar-model": "model: example-model\nproviders:\n  local: {base_url: 'http://127.0.0.1:19105/v1'}\n",
		"c-none":         "model:\n  base_url: None\nproviders:\n  n:\n    base_url: ~\n",
		"d-merge":        "common: &c\n  base_url: http://127.0.0.1:19106/v1\nproviders:\n  merged:\n    <<: *c\n  aliased: *c\n  \"quoted\":\n    base_url: \"http://127.0.0.1:19107/v1\"\n",
		"e-empty":        "",
		"f-flow":         "{model: {base_url: http://127.0.0.1:19108/v1}, providers: {x: {base_url: http://127.0.0.1:19109}}}\n",
	}
	for name, body := range profiles {
		writeHiddenHermesProfile(t, home, name, body)
	}
	var want []hermesProfileAddr
	for _, p := range loadHermesProfiles(home) {
		want = append(want, hermesProfileAddr{p.ModelBaseURL, "model.base_url in " + p.label()})
		names := make([]string, 0, len(p.Providers))
		for n := range p.Providers {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			want = append(want, hermesProfileAddr{p.Providers[n].BaseURL, "providers." + n + ".base_url in " + p.label()})
		}
	}
	keep := func(in []hermesProfileAddr) []string {
		var out []string
		for _, a := range in {
			if ep := settingEndpoint(a.raw); ep != "" {
				out = append(out, ep+" <- "+a.source)
			}
		}
		return out
	}
	// The walk lists each value node once per profile, so an alias of a
	// base_url another provider of the same profile already gave (d-merge's
	// aliased and merged) is listed once, under the first name; the typed
	// decode cannot tell the two apart and lists both.
	distinct := func(in []string) []string {
		seen := map[string]bool{}
		var out []string
		for _, s := range in {
			ep, src, _ := strings.Cut(s, " <- ")
			_, label, _ := strings.Cut(src, " in ")
			if k := ep + "\x00" + label; !seen[k] {
				seen[k] = true
				out = append(out, s)
			}
		}
		return out
	}
	got, exp := keep(hermesProfileAddrs(home)), distinct(keep(want))
	if strings.Join(got, "\n") != strings.Join(exp, "\n") {
		t.Errorf("node walk:\n%s\ndoctor decode:\n%s", strings.Join(got, "\n"), strings.Join(exp, "\n"))
	}
	if len(exp) < 9 {
		t.Errorf("only %d addresses from the fixtures; the comparison is too weak:\n%s", len(exp), strings.Join(exp, "\n"))
	}

	// Where the typed decode fails on a field the comparison does not read,
	// it gave no address; the walk errs toward more.
	odd := t.TempDir()
	writeHiddenHermesProfile(t, odd, "g", "secrets:\n  command:\n    enabled: [not, a, bool]\nproviders:\n  local:\n    base_url: http://127.0.0.1:19110/v1\n")
	if n := len(loadHermesProfiles(odd)); n != 0 {
		t.Fatalf("doctor decoded %d profiles; the fixture should fail its typed decode", n)
	}
	if got := keep(hermesProfileAddrs(odd)); len(got) != 1 || !strings.Contains(got[0], "19110") {
		t.Errorf("walk of a profile with a mistyped secrets field: %q; want its base_url", got)
	}
}

// A hidden entry's doctor line is labelled with providers.hidden.yaml, and
// with only hidden HTTP providers the summary says that none routable is
// declared and that the hidden ones are not counted. With no hidden file the
// summary is main's.
func TestHiddenProvider_DoctorLabelsHiddenFile(t *testing.T) {
	isolateAgentConfig(t)
	const noHTTP = "providers: {}\nrouting: {}\n"
	summary := func(cfg *Config) (map[string]string, string) {
		var dg DoctorGroup
		doctorProviderEndpoints(&dg, cfg.WorkspaceRoot, DoctorOptions{SkipNetwork: true})
		lines := map[string]string{}
		for _, ch := range dg.Checks {
			lines[ch.Name] = ch.Detail
		}
		return lines, lines["providers.yaml endpoints"]
	}
	lines, got := summary(loadWorkspaceFiles(t, noHTTP, "",
		"providers:\n"+hiddenEntryYAML("shadow-local", "openai-compat", "http://127.0.0.1:20003")+mappingYAML))
	if _, ok := lines[providersHiddenFileName+" endpoint: shadow-local (hidden; not routing health)"]; !ok {
		t.Errorf("no providers.hidden.yaml line for shadow-local; got %v", lines)
	}
	for name := range lines {
		if strings.HasPrefix(name, "providers.yaml endpoint: shadow-local") {
			t.Errorf("hidden entry labelled as providers.yaml: %q", name)
		}
	}
	if want := "no enabled HTTP-backed routable providers declared; the providers.hidden.yaml entries above are not counted"; got != want {
		t.Errorf("summary with only hidden providers: %q; want %q", got, want)
	}
	if _, got = summary(loadWorkspaceFiles(t, noHTTP, "", "")); got != "no enabled HTTP-backed providers declared" {
		t.Errorf("summary with no hidden file: %q; want main's", got)
	}
}
