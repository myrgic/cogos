//go:build !windows

package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Offline provenance, the override warning, and a stale inherited process grant.
func TestHermesGrantHygiene_ProvenanceOverrideAndStaleProcess(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := t.TempDir()
	const liveTok, staleTok = "live-token-aaaa", "old-token-bbbb"
	writeGrantLedger(t, root,
		[3]string{"node-root", staleTok, "identity.grant.issued"},
		[3]string{"node-root", liveTok, "identity.grant.superseded"},
	)
	writeHermesProfile(t, home, "http://127.0.0.1:6931", liveTok, "false")

	fp := newFakeProc(t)
	fp.add(10, 1000, "hermes", map[string]string{"COGOS_HERMES_GRANT": staleTok}, "/user.slice/x.service", 0)
	fp.add(11, 1000, "stage", map[string]string{"COGOS_HERMES_GRANT": liveTok}, "/user.slice/y.service", 0)
	fp.add(12, 0, "rootproc", map[string]string{"COGOS_HERMES_GRANT": "foreign-token-cccc"}, "", 0) // other user: not inspected
	fp.add(13, 1000, "other", map[string]string{"COGOS_HERMES_GRANT": "foreign-token-dddd"}, "", 0)
	opts := DoctorOptions{RunHelpers: true, host: fp.host(home), hermes: &hermesProfileCache{helper: map[string]helperResult{}, getenv: noEnv}}

	g := &DoctorGroup{Name: "t"}
	doctorHermesGrantHygiene(g, root, opts)
	d := allDetail(g)
	for _, tok := range []string{liveTok, staleTok, "foreign-token-cccc", "foreign-token-dddd"} {
		if strings.Contains(d, tok) {
			t.Fatalf("output leaks %q:\n%s", tok, d)
		}
	}
	if c := groupCheck(g, "hermes inherited env: cog"); c == nil || c.Status != StatusWarn || !strings.Contains(c.Detail, "override_existing: true") {
		t.Errorf("want override_existing WARN, got:\n%s", d)
	}
	if c := groupCheck(g, "hermes grant provenance: cog"); c == nil || c.Status != StatusOK || !strings.Contains(c.Detail, "issued by this kernel (surface node-root)") {
		t.Errorf("want live provenance OK, got:\n%s", d)
	}
	c := groupCheck(g, "hermes inherited env: running processes")
	if c == nil || c.Status != StatusWarn {
		t.Fatalf("want stale-process WARN, got:\n%s", d)
	}
	for _, want := range []string{"pid 10", "sha256:" + grantFingerprint(staleTok), "no longer live", "pid 13", "NOT issued"} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("missing %q in %s", want, c.Detail)
		}
	}
	if strings.Contains(c.Detail, "pid 11") || strings.Contains(c.Detail, "pid 12") {
		t.Errorf("live holder or other-user process wrongly reported: %s", c.Detail)
	}
}

func TestHermesGrantHygiene_OverrideTrueIsQuietAndForeignProfileGrantFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := t.TempDir()
	writeGrantLedger(t, root, [3]string{"node-root", "some-live-one", "identity.grant.issued"})
	writeHermesProfile(t, home, "http://127.0.0.1:6931", "another-nodes-grant", "true")
	fp := newFakeProc(t)
	opts := DoctorOptions{RunHelpers: true, host: fp.host(home), hermes: &hermesProfileCache{helper: map[string]helperResult{}, getenv: noEnv}}
	g := &DoctorGroup{Name: "t"}
	doctorHermesGrantHygiene(g, root, opts)
	if c := groupCheck(g, "hermes inherited env: cog"); c != nil {
		t.Errorf("override_existing true should not warn: %s", c.Detail)
	}
	if c := groupCheck(g, "hermes grant provenance: cog"); c == nil || c.Status != StatusFail || !strings.Contains(c.Detail, "NOT issued by this kernel") {
		t.Errorf("want FAIL foreign:\n%s", allDetail(g))
	}
	if c := groupCheck(g, "hermes inherited env: running processes"); c == nil || c.Status != StatusOK {
		t.Errorf("want OK (no holders):\n%s", allDetail(g))
	}
}

// provenance for a shell-only value is WARN, not a profile FAIL.
func TestHermesGrantHygiene_ShellOnlyValueIsWarnNotFail(t *testing.T) {
	const liveTok, staleTok = "live-token-aaaa", "old-token-bbbb"
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := t.TempDir()
	writeGrantLedger(t, root, [3]string{"node-root", liveTok, "identity.grant.issued"})
	writeFileMode(t, filepath.Join(home, ".hermes", "profiles", "cog", "config.yaml"),
		"providers:\n  cogos:\n    base_url: http://127.0.0.1:6931/v1\n    api_key: ${env:COGOS_HERMES_GRANT}\n", 0o600)
	opts := DoctorOptions{RunHelpers: true, host: newFakeProc(t).host(home), hermes: &hermesProfileCache{helper: map[string]helperResult{}, getenv: envOnly("COGOS_HERMES_GRANT", staleTok)}}
	g := &DoctorGroup{Name: "t"}
	doctorHermesGrantHygiene(g, root, opts)
	c := groupCheck(g, "hermes grant provenance: cog")
	if c == nil || c.Status != StatusWarn || !strings.Contains(c.Detail, "THIS shell") {
		t.Fatalf("want WARN scoped to this shell:\n%s", allDetail(g))
	}
}

func TestHermesGrantHygiene_StaleProfileDotenvIsNotOK(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := t.TempDir()
	const liveTok, staleTok = "live-token-aaaa", "old-token-bbbb"
	writeGrantLedger(t, root,
		[3]string{"node-root", staleTok, "identity.grant.issued"},
		[3]string{"node-root", liveTok, "identity.grant.superseded"},
	)
	// the helper prints the live grant, but the profile .env holds the stale one
	cfg := writeHermesProfile(t, home, "http://127.0.0.1:6931", liveTok, "false")
	writeFileMode(t, filepath.Join(filepath.Dir(cfg), ".env"), "COGOS_HERMES_GRANT="+staleTok+"\n", 0o600)
	opts := DoctorOptions{RunHelpers: true, host: newFakeProc(t).host(home), hermes: &hermesProfileCache{helper: map[string]helperResult{}, getenv: noEnv}}
	g := &DoctorGroup{Name: "t"}
	doctorHermesGrantHygiene(g, root, opts)
	c := groupCheck(g, "hermes grant provenance: cog")
	if c == nil || c.Status != StatusFail || !strings.Contains(c.Detail, ".env") {
		t.Fatalf("want FAIL naming .env:\n%s", allDetail(g))
	}
	if strings.Contains(allDetail(g), staleTok) {
		t.Fatalf("leak")
	}
}

func TestHermesGrantHygiene_ShellEnvIsWarnNotProfileFail(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := t.TempDir()
	const liveTok, staleTok = "live-token-aaaa", "old-token-bbbb"
	writeGrantLedger(t, root,
		[3]string{"node-root", staleTok, "identity.grant.superseded"},
		[3]string{"node-root", liveTok, "identity.grant.issued"},
	)
	writeHermesProfile(t, home, "http://127.0.0.1:6931", liveTok, "false")
	opts := DoctorOptions{RunHelpers: true, host: newFakeProc(t).host(home), hermes: &hermesProfileCache{helper: map[string]helperResult{},
		getenv: func(k string) string {
			if k == "COGOS_HERMES_GRANT" {
				return staleTok
			}
			return ""
		}}}
	g := &DoctorGroup{Name: "t"}
	doctorHermesGrantHygiene(g, root, opts)
	if c := groupCheck(g, "hermes shell env: cog"); c == nil || c.Status != StatusWarn || !strings.Contains(c.Detail, grantFingerprint(staleTok)) {
		t.Fatalf("want shell-env WARN:\n%s", allDetail(g))
	}
	if c := groupCheck(g, "hermes grant provenance: cog"); c == nil || c.Status != StatusOK {
		t.Fatalf("profile verdict must follow the helper's value:\n%s", allDetail(g))
	}
}

func TestHermesGrantHygiene_OnlyCogosGrantVarIsClassified(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := t.TempDir()
	const liveTok = "live-token-aaaa"
	writeGrantLedger(t, root, [3]string{"node-root", liveTok, "identity.grant.issued"})
	cfg := writeHermesProfile(t, home, "http://127.0.0.1:6931", liveTok, "true")
	data, _ := os.ReadFile(cfg)
	writeFileMode(t, cfg, "providers:\n  anthropic:\n    base_url: https://api.example.test\n    api_key: ${env:ANTHROPIC_API_KEY}\n"+
		strings.TrimPrefix(string(data), "providers:\n"), 0o600)
	fp := newFakeProc(t)
	fp.add(20, 1000, "tool", map[string]string{"ANTHROPIC_API_KEY": "sk-foreign-never-in-ledger"}, "", 0)
	opts := DoctorOptions{RunHelpers: true, host: fp.host(home), hermes: &hermesProfileCache{helper: map[string]helperResult{}, getenv: noEnv}}
	g := &DoctorGroup{Name: "t"}
	doctorHermesGrantHygiene(g, root, opts)
	if c := groupCheck(g, "hermes inherited env: running processes"); c == nil || c.Status != StatusOK {
		t.Fatalf("another provider's key is not a stale grant:\n%s", allDetail(g))
	}
	p := loadHermesProfiles(home)[0]
	if v := firstVarOf(p); v != "COGOS_HERMES_GRANT" {
		t.Fatalf("firstVarOf = %q", v)
	}
}

func TestHermesGrantHygiene_PortMismatchIsUnknownNotFail(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := t.TempDir()
	writeGrantLedger(t, root, [3]string{"node-root", "this-kernels-grant", "identity.grant.issued"})
	writeHermesProfile(t, home, "http://127.0.0.1:6931", "other-kernels-grant", "true")
	opts := DoctorOptions{RunHelpers: true, host: newFakeProc(t).host(home), kernelEndpoint: "http://127.0.0.1:6932",
		hermes: &hermesProfileCache{helper: map[string]helperResult{}, getenv: noEnv}}
	g := &DoctorGroup{Name: "t"}
	doctorHermesGrantHygiene(g, root, opts)
	c := groupCheck(g, "hermes grant provenance: cog")
	if c == nil || c.Status != StatusUnknown || !strings.Contains(c.Detail, "6931") || !strings.Contains(c.Detail, "6932") {
		t.Fatalf("got:\n%s", allDetail(g))
	}
}

func TestHermesGrantHygiene_WriteRouteAuthDisabledIsNotFail(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := t.TempDir()
	writeFileMode(t, filepath.Join(root, ".cog", "config", "kernel.yaml"), "disable_write_route_grant_auth: true\n", 0o644)
	writeGrantLedger(t, root, [3]string{"node-root", "this-kernels-grant", "identity.grant.issued"})
	writeHermesProfile(t, home, "http://127.0.0.1:6931", "other-kernels-grant", "true")
	opts := DoctorOptions{RunHelpers: true, host: newFakeProc(t).host(home), hermes: &hermesProfileCache{helper: map[string]helperResult{}, getenv: noEnv}}
	g := &DoctorGroup{Name: "t"}
	doctorHermesGrantHygiene(g, root, opts)
	c := groupCheck(g, "hermes grant provenance: cog")
	if c == nil || c.Status != StatusUnknown || !strings.Contains(c.Detail, "disable_write_route_grant_auth") {
		t.Fatalf("got:\n%s", allDetail(g))
	}
}

// By default the helper is not run: the grant is UNKNOWN with the flag named,
// and the checks that need no key still report.
func TestHermesGrantHygiene_HelperNotRunByDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := t.TempDir()
	writeGrantLedger(t, root, [3]string{"node-root", "live-token-aaaa", "identity.grant.issued"})
	writeHermesProfile(t, home, "http://127.0.0.1:6931", "live-token-aaaa", "false")
	marker := filepath.Join(home, "ran")
	writeFileMode(t, filepath.Join(home, "helper.sh"), "#!/bin/sh\ntouch '"+marker+"'\n", 0o755)
	g := &DoctorGroup{Name: "t"}
	doctorHermesGrantHygiene(g, root, DoctorOptions{host: newFakeProc(t).host(home), hermes: &hermesProfileCache{helper: map[string]helperResult{}, getenv: envOnly("COGOS_HERMES_GRANT", secretCanary)}})
	if fileExists(marker) {
		t.Fatal("the helper ran without --run-helpers")
	}
	if c := groupCheck(g, "hermes grant provenance: cog"); c == nil || c.Status != StatusUnknown || !strings.Contains(c.Detail, "--run-helpers") {
		t.Errorf("want UNKNOWN naming --run-helpers:\n%s", allDetail(g))
	}
	if c := groupCheck(g, "hermes inherited env: cog"); c == nil || c.Status != StatusWarn {
		t.Errorf("want the override_existing WARN:\n%s", allDetail(g))
	}
}
