//go:build !windows

package engine

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fixtureProfile = `providers:
  cogos:
    base_url: %s/v1
    api_key: ${env:COGOS_HERMES_GRANT}
secrets:
  command:
    enabled: true
    command: %q
    override_existing: %s
model:
  default: claude-opus-5-5
  provider: cogos
`

// writeHermesProfile writes a profile whose secrets helper is a fake script
// printing COGOS_HERMES_GRANT=<token>. The script path is returned.
func writeHermesProfile(t *testing.T, home, baseURL, token, override string) string {
	t.Helper()
	helper := filepath.Join(home, "helper.sh")
	writeFileMode(t, helper, "#!/bin/sh\necho COGOS_HERMES_GRANT="+token+"\n", 0o755)
	cfg := filepath.Join(home, ".hermes", "profiles", "cog", "config.yaml")
	writeFileMode(t, cfg, sprintfProfile(baseURL, helper, override), 0o600)
	return cfg
}

func sprintfProfile(baseURL, helper, override string) string {
	s := fixtureProfile
	s = strings.Replace(s, "%s/v1", baseURL+"/v1", 1)
	s = strings.Replace(s, "%q", `"`+helper+`"`, 1)
	s = strings.Replace(s, "%s", override, 1)
	return s
}

func noEnv(string) string { return "" }

// ${env:VAR} resolved via the helper; grant not in the ledger -> foreign, no false 401 claim from a literal "${env:...}".
func TestExternalClient_ResolvesEnvRefViaHelperAndClassifiesForeign(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_grant"}}`))
	}))
	defer srv.Close()
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeHermesProfile(t, home, srv.URL, secretCanary, "true")
	root := t.TempDir()
	kernelYAMLFromURL(t, root, srv.URL)
	writeGrantLedger(t, root, [3]string{"node-root", "some-other-token", "identity.grant.issued"})

	opts := DoctorOptions{RunHelpers: true, hermes: &hermesProfileCache{helper: map[string]helperResult{}, getenv: noEnv}}
	g := &DoctorGroup{Name: "t"}
	doctorExternalClientsToKernelWithHome(g, root, opts, home)

	if gotAuth != "Bearer "+secretCanary {
		t.Fatalf("kernel saw %q, want the helper's resolved value (not the literal reference)", gotAuth)
	}
	d := allDetail(g)
	if strings.Contains(d, secretCanary) {
		t.Fatalf("output leaks the grant:\n%s", d)
	}
	for _, want := range []string{"NOT issued by this kernel", "sha256:" + grantFingerprint(secretCanary), "another node"} {
		if !strings.Contains(d, want) {
			t.Errorf("missing %q in:\n%s", want, d)
		}
	}
}

func TestExternalClient_UnresolvableEnvRefIsUnknownNotFail(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg := filepath.Join(home, ".hermes", "profiles", "cog", "config.yaml")
	writeFileMode(t, cfg, "providers:\n  cogos:\n    base_url: http://127.0.0.1:6931/v1\n    api_key: ${env:COGOS_HERMES_GRANT}\n", 0o600)
	g := &DoctorGroup{Name: "t"}
	doctorExternalClientsToKernelWithHome(g, t.TempDir(), DoctorOptions{hermes: &hermesProfileCache{helper: map[string]helperResult{}, getenv: noEnv}}, home)
	c := groupCheck(g, "external client: ~/.hermes")
	if c == nil || c.Status != StatusUnknown || !strings.Contains(c.Detail, "not resolvable") {
		t.Fatalf("got %s", allDetail(g))
	}
}

func TestResolve_OverrideExistingPrecedence(t *testing.T) {
	c := &hermesProfileCache{helper: map[string]helperResult{}, getenv: func(string) string { return "from-env" },
		run: func(string, time.Duration) (map[string]string, error) {
			return map[string]string{"V": "from-helper"}, nil
		}}
	p := hermesProfile{Path: "p", SecretsEnabled: true, SecretsCommand: "x"}
	if v, how, _, _ := c.resolve(p, "${env:V}"); v != "from-env" || how != "process env" {
		t.Fatalf("default precedence: %q %q", v, how)
	}
	p.OverrideExisting = true
	if v, how, _, _ := c.resolve(p, "${env:V}"); v != "from-helper" || !strings.Contains(how, "override_existing") {
		t.Fatalf("override precedence: %q %q", v, how)
	}
}

func envOnly(k, v string) func(string) string {
	return func(n string) string {
		if n == k {
			return v
		}
		return ""
	}
}

// a shell that shadows the helper's grant must not make the external-client
// probe FAIL; the probe sends the helper's value like the hygiene check.
func TestExternalClient_ShellShadowProbesHelperValue(t *testing.T) {
	const liveTok, staleTok = "live-token-aaaa", "old-token-bbbb"
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if gotAuth != "Bearer "+liveTok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_grant"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeHermesProfile(t, home, srv.URL, liveTok, "false")
	root := t.TempDir()
	kernelYAMLFromURL(t, root, srv.URL)
	writeGrantLedger(t, root, [3]string{"node-root", liveTok, "identity.grant.issued"})
	opts := DoctorOptions{RunHelpers: true, hermes: &hermesProfileCache{helper: map[string]helperResult{}, getenv: envOnly("COGOS_HERMES_GRANT", staleTok)}}
	g := &DoctorGroup{Name: "t"}
	doctorExternalClientsToKernelWithHome(g, root, opts, home)
	if gotAuth != "Bearer "+liveTok {
		t.Fatalf("probe sent the shell's value, want the helper's:\n%s", allDetail(g))
	}
	for _, c := range g.Checks {
		if c.Status == StatusFail {
			t.Fatalf("shell-dependent FAIL:\n%s", allDetail(g))
		}
	}
}

// a value that exists only in this shell yields WARN scoped to the shell.
func TestExternalClient_ShellOnlyStaleGrantWarns(t *testing.T) {
	const liveTok, staleTok = "live-token-aaaa", "old-token-bbbb"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_grant"}}`))
	}))
	defer srv.Close()
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeFileMode(t, filepath.Join(home, ".hermes", "profiles", "cog", "config.yaml"),
		"providers:\n  cogos:\n    base_url: "+srv.URL+"/v1\n    api_key: ${env:COGOS_HERMES_GRANT}\n", 0o600)
	root := t.TempDir()
	kernelYAMLFromURL(t, root, srv.URL)
	writeGrantLedger(t, root, [3]string{"node-root", liveTok, "identity.grant.issued"})
	opts := DoctorOptions{hermes: &hermesProfileCache{helper: map[string]helperResult{}, getenv: envOnly("COGOS_HERMES_GRANT", staleTok)}}
	g := &DoctorGroup{Name: "t"}
	doctorExternalClientsToKernelWithHome(g, root, opts, home)
	c := groupCheck(g, "external client: ~/.hermes")
	if c == nil || c.Status != StatusWarn || !strings.Contains(c.Detail, "THIS shell") {
		t.Fatalf("want WARN scoped to this shell:\n%s", allDetail(g))
	}
	if strings.Contains(allDetail(g), staleTok) {
		t.Fatalf("leak")
	}
}

func TestResolve_ProfileDotenvBeatsHelperUnlessOverride(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, ".hermes", "profiles", "cog", "config.yaml")
	writeFileMode(t, filepath.Join(filepath.Dir(cfg), ".env"), "V=from-dotenv\n", 0o600)
	c := &hermesProfileCache{helper: map[string]helperResult{}, getenv: func(string) string { return "from-env" },
		run: func(string, time.Duration) (map[string]string, error) {
			return map[string]string{"V": "from-helper"}, nil
		}}
	p := hermesProfile{Name: "cog", Path: cfg, SecretsEnabled: true, SecretsCommand: "x"}
	if v, how, _, _ := c.resolve(p, "${env:V}"); v != "from-dotenv" || !strings.HasPrefix(how, ".env") {
		t.Fatalf("profile .env must win: %q %q", v, how)
	}
	p.OverrideExisting = true
	if v, how, _, _ := c.resolve(p, "${env:V}"); v != "from-helper" || !strings.Contains(how, "override_existing") {
		t.Fatalf("override_existing helper must win: %q %q", v, how)
	}
}

func TestRunHermesSecretsHelper_TimeoutKillsGrandchildren(t *testing.T) {
	start := time.Now()
	_, err := runHermesSecretsHelper("sleep 30 & sleep 30; echo X=1", 500*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("want timeout, got %v", err)
	}
	if el := time.Since(start); el > 8*time.Second {
		t.Fatalf("timeout not enforced on grandchildren: took %s", el)
	}
}

func TestRunHermesSecretsHelper_OutputCapped(t *testing.T) {
	vals, err := runHermesSecretsHelper("echo A=1; head -c 3000000 /dev/zero | tr '\\0' 'x'", 5*time.Second)
	if err != nil || vals["A"] != "1" {
		t.Fatalf("got %v %v", vals, err)
	}
}

func TestLoadHermesProfiles_HelperTimeoutSeconds(t *testing.T) {
	home := t.TempDir()
	writeFileMode(t, filepath.Join(home, ".hermes", "profiles", "cog", "config.yaml"),
		"secrets:\n  command:\n    enabled: true\n    command: x\n    helper_timeout_seconds: 7\n", 0o600)
	if p := loadHermesProfiles(home); len(p) != 1 || p[0].HelperTimeout != 7*time.Second {
		t.Fatalf("got %+v", p)
	}
}

func TestRedactKeyRef_NeverEchoesLiteralPart(t *testing.T) {
	for _, raw := range []string{"SECRETLITERALPART${env:NOPE_UNSET_VAR}", "sk-literal-key"} {
		if out := redactKeyRef(raw); strings.Contains(out, "SECRETLITERAL") || strings.Contains(out, "sk-literal") {
			t.Errorf("leak: %q", out)
		}
	}
	if out := redactKeyRef("${env:COGOS_HERMES_GRANT}"); out != "${env:COGOS_HERMES_GRANT}" {
		t.Errorf("pure ref should render as is: %q", out)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	writeFileMode(t, filepath.Join(home, ".hermes", "profiles", "p", "config.yaml"),
		"providers:\n  cogos:\n    base_url: http://127.0.0.1:6931/v1\n    api_key: SECRETLITERALPART${env:NOPE_UNSET_VAR}\n", 0o600)
	targets := collectHermesProfileTargetsWith(home, &hermesProfileCache{helper: map[string]helperResult{}, getenv: noEnv})
	for _, tg := range targets {
		if strings.Contains(tg.credRef, "SECRETLITERALPART") {
			t.Fatalf("credRef leaks: %q", tg.credRef)
		}
	}
}

// the helper prints a stale grant and the shell exports the SAME value
// (a shell Hermes spawned). The profile is broken; the verdict must not
// depend on the shell, so the check FAILs.
func TestExternalClient_ShellEqualsStaleHelperStillFails(t *testing.T) {
	const liveTok, staleTok = "live-token-aaaa", "old-token-bbbb"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+liveTok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_grant"}}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	for _, shell := range []string{staleTok, ""} {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("STAGE_STATE", "")
		t.Setenv("COGOS_HERMES_GRANT", shell)
		writeHermesProfile(t, home, srv.URL, staleTok, "false")
		root := t.TempDir()
		kernelYAMLFromURL(t, root, srv.URL)
		writeGrantLedger(t, root, [3]string{"node-root", liveTok, "identity.grant.issued"})
		g := &DoctorGroup{Name: "t"}
		doctorExternalClientsToKernelWithHome(g, root, DoctorOptions{RunHelpers: true}, home)
		if ec := groupCheck(g, "external client: ~/.hermes"); ec == nil || ec.Status != StatusFail {
			t.Errorf("shell=%q: external client should FAIL, got %+v", shell, ec)
		}
	}
}

// the foreign-grant fix text names the target's own source, not the
// hermes surface with an empty path.
func TestGrantProvenanceClause_ForeignNamesTargetSurface(t *testing.T) {
	root := t.TempDir()
	writeGrantLedger(t, root, [3]string{"node-root", "live-token-aaaa", "identity.grant.issued"})
	ledger := loadGrantLedger(root)
	tgt := externalClientTarget{
		source:  "~/.claude.json (mcpServers.cogos)",
		headers: map[string]string{"Authorization": "Bearer foreign-token-zzzz"},
	}
	out := grantProvenanceClause(tgt, ledger)
	if strings.Contains(out, "hermes") || strings.Contains(out, "in ;") {
		t.Errorf("wrong surface / empty path: %s", out)
	}
	if !strings.Contains(out, "~/.claude.json") {
		t.Errorf("target source not named: %s", out)
	}
}

// Without --run-helpers (or with --skip-network) a profile's secrets.command is
// never run, and a key only it can settle is UNKNOWN, not guessed from the
// shell or a .env the helper would override.
func TestHermesHelper_RunsOnlyWhenAsked(t *testing.T) {
	probed := false
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { probed = true }))
	defer srv.Close()
	for _, tc := range []struct {
		name     string
		opts     DoctorOptions
		override string
		dotenv   bool
		want     string
	}{
		{"default", DoctorOptions{}, "false", false, "--run-helpers"},
		{"default, helper overrides .env", DoctorOptions{}, "true", true, "--run-helpers"},
		{"skip-network wins", DoctorOptions{RunHelpers: true, SkipNetwork: true}, "true", false, "--skip-network"},
	} {
		home := t.TempDir()
		t.Setenv("HOME", home)
		cfg := writeHermesProfile(t, home, srv.URL, secretCanary, tc.override)
		marker := filepath.Join(home, "ran")
		writeFileMode(t, filepath.Join(home, "helper.sh"), "#!/bin/sh\ntouch '"+marker+"'\n", 0o755)
		if tc.dotenv {
			writeFileMode(t, filepath.Join(filepath.Dir(cfg), ".env"), "COGOS_HERMES_GRANT="+secretCanary+"\n", 0o600)
		}
		tc.opts.hermes = &hermesProfileCache{helper: map[string]helperResult{}, getenv: envOnly("COGOS_HERMES_GRANT", secretCanary)}
		root := t.TempDir()
		kernelYAMLFromURL(t, root, srv.URL)
		g := &DoctorGroup{Name: "t"}
		doctorExternalClientsToKernelWithHome(g, root, tc.opts, home)
		if fileExists(marker) {
			t.Errorf("%s: the helper ran", tc.name)
		}
		c := groupCheck(g, "external client: ~/.hermes")
		if c == nil || c.Status != StatusUnknown || !strings.Contains(c.Detail, tc.want) {
			t.Errorf("%s: want UNKNOWN naming %s, got:\n%s", tc.name, tc.want, allDetail(g))
		}
		if strings.Contains(allDetail(g), secretCanary) {
			t.Errorf("%s: output leaks the grant", tc.name)
		}
	}
	if probed {
		t.Error("the kernel was probed with a key doctor could not settle")
	}
}
