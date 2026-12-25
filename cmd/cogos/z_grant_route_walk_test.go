// z_grant_route_walk_test.go — route audit of the grant gate over the fully
// wired daemon: the production init() chain of this package (providers, the
// HTTP extensions such as the relay, Stage import and observatory routes),
// booted through internal/testkernel on loopback with a throwaway HOME and
// workspace. No external service is reached; every grant is minted by the
// test kernel itself.
//
// Every registered route is probed with no credential, and every mutating
// route that the gate does not exempt is then probed with a grant that
// carries only the "hook" scope. The test fails when
//
//   - a mutating route is covered only by the gate's fail-closed default
//     (no rule names it), or takes any live grant without being listed in
//     anyLiveGrantMutatingRoutes;
//   - a route is exempt from the gate without being listed (mutating:
//     selfAuthenticatingMutatingRoutes; GET: reviewedExemptGETs, or
//     preexistingExemptGETs for pprof and expvar);
//   - the gate's answer to the hook grant disagrees with its rule.
//
// The exempt GETs are reviewed here rather than in internal/engine because
// only this package registers the extensions; the public OAuth and pairing
// paths are listed although their handlers authenticate the caller.
package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/engine"
	"github.com/myrgic/cogos/internal/testkernel"
)

// selfAuthenticatingMutatingRoutes are the mutating routes the gate exempts
// because their handlers authenticate the caller themselves.
var selfAuthenticatingMutatingRoutes = map[string]bool{
	"POST /v1/identity/verify":                 true,
	"POST /v1/pairing/requests":                true,
	"POST /v1/pairing/requests/{code}/approve": true,
	"POST /v1/pairing/requests/{code}/deny":    true,
	"POST /oauth/token":                        true,
	"POST /v1/oauth/consent/{id}/answer":       true,
	"POST /v1/approvals/{id}/answer":           true,
	"POST /v1/approvals/autonomy":              true,
}

// anyLiveGrantMutatingRoutes are the mutating routes that take any live
// grant with no scope (engine: anyLiveGrantWriteRoutes).
var anyLiveGrantMutatingRoutes = map[string]bool{
	"PUT /v1/blocks/{hash}": true,
}

// reviewedExemptGETs is every GET route of the wired daemon that the gate
// lets through with no credential (OAuth and the typed approvals switched
// on), other than preexistingExemptGETs. A new exempt GET fails the walk
// until it is added here.
var reviewedExemptGETs = map[string]bool{}

// preexistingExemptGETs are exempt GETs that are not reviewed as safe: the
// Go runtime's pprof and expvar handlers, exempt before this audit and left
// as they are. Exempt, pre-existing, follow-up: they are listed so the walk
// still fails on a new exempt GET, not as a judgement that they may stay
// open.
var preexistingExemptGETs = map[string]bool{}

func init() {
	for _, p := range strings.Fields(`
		/ /canvas /ui/ /v1/ui/artifacts /health /metrics /v1/card /v1/manifest /v1/models
		/v1/proprioceptive /v1/lightcone /v1/kernel/rates /v1/vitals /v1/inference /v1/providers
		/v1/taa /v1/traces /coherence/check /v1/reconcile/coherence /v1/reconcile/convergence
		/v1/agent/status /v1/agent/traces /v1/agents /v1/agents/{id} /v1/skills /v1/dispatch-jobs/{id}
		/v1/sessions /v1/sessions/ /v1/sessions/presence /v1/handoffs
		/v1/channel-sessions /v1/channel-sessions/{id} /v1/channels/{channel_id}/peers
		/v1/claude-code/projects /v1/claude-code/projects/{project}/sessions
		/v1/bus/list /v1/bus/consumers /v1/bus/ /v1/config /v1/settings/context /v1/resolve
		/v1/services /v1/services/{name} /v1/cluster/status
		/v1/approvals/pending /v1/approvals/{id} /v1/oauth/consent/pending
		/v1/observatory/coverage
		/.well-known/oauth-authorization-server /.well-known/oauth-protected-resource/mcp
		/oauth/authorize /oauth/authorize/status/{id} /oauth/clients/cog-codex /oauth/clients/cog-duet
		/oauth/clients/dsh /oauth/clients/stage-android /oauth/clients/stage-web /v1/pairing/requests /v1/pairing/requests/{id}
	`) {
		reviewedExemptGETs[p] = true
	}
	for _, p := range strings.Fields(`
		/debug/vars /debug/pprof/ /debug/pprof/allocs /debug/pprof/block /debug/pprof/cmdline
		/debug/pprof/goroutine /debug/pprof/heap /debug/pprof/mutex /debug/pprof/profile
		/debug/pprof/symbol /debug/pprof/threadcreate /debug/pprof/trace
	`) {
		preexistingExemptGETs[p] = true
	}
}

// routeWalkWorkspace is testkernel's minimal workspace plus a kernel.yaml
// that switches on OAuth (native consent) and the typed approvals, so their
// routes are registered and walked too.
func routeWalkWorkspace(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{".cog/config", ".cog/mem/semantic", ".cog/ledger", "projects/cog_lab_package/identities"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		"projects/cog_lab_package/identities/identity_test.md": "# Test\nRole: test-kernel\n",
		".cog/config/identity.yaml":                            "default_identity: test\nidentity_directory: projects/cog_lab_package/identities\n",
		".cog/config/kernel.yaml": "oauth:\n  enabled: true\n  issuer: https://stage.example.test\n" +
			"  resource: https://stage.example.test/mcp\n  native_consent: true\napproval:\n  native: true\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

type walkRoute struct{ Method, Path string }

// concretePath turns a mux pattern path into a request path.
func concretePath(pattern string) string {
	segs := strings.Split(pattern, "/")
	for i, seg := range segs {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			segs[i] = "x"
			if strings.HasPrefix(pattern, "/v1/approvals/") {
				segs[i] = "ap-000000" // the answer route is exempt only for a well-formed hold id
			}
		}
	}
	return strings.Join(segs, "/")
}

// gateError returns the grant gate's error type when the response is one of
// its refusals, else "".
func gateError(status int, body []byte) string {
	if status != http.StatusUnauthorized && status != http.StatusForbidden {
		return ""
	}
	var env struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &env)
	switch env.Error.Type {
	case "missing_grant", "invalid_grant", "insufficient_scope", "member_grant_required", "inference_only_grant":
		return env.Error.Type
	}
	return ""
}

func TestGrantGateRouteWalk(t *testing.T) {
	if testing.Short() {
		t.Skip("boots a kernel")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	k, err := testkernel.Boot(ctx, t, testkernel.WithWorkspace(routeWalkWorkspace(t)), testkernel.WithoutLocalHarness())
	if err != nil {
		t.Fatalf("testkernel.Boot: %v", err)
	}
	t.Cleanup(func() { _ = k.Stop() })
	base := k.Endpoint()
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	do := func(method, path, token, body string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("X-Cogos-Grant", token)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		return resp.StatusCode, b
	}

	node := k.NodeRootGrantToken(ctx, t)
	if node == "" {
		t.Fatal("no node-root grant in the test kernel's vault")
	}
	status, body := do(http.MethodPost, "/v1/identity/grants", node, `{"surface":"route-walk-hook-fake","scope":["hook"]}`)
	var minted struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &minted); status != http.StatusOK || err != nil || minted.Token == "" {
		t.Fatalf("mint hook grant = %d %s", status, body)
	}
	hook := minted.Token

	status, body = do(http.MethodGet, "/v1/manifest", "", "")
	var manifest struct {
		Routes []walkRoute `json:"http_routes"`
	}
	if err := json.Unmarshal(body, &manifest); status != http.StatusOK || err != nil {
		t.Fatalf("manifest = %d: %v", status, err)
	}
	if len(manifest.Routes) < 150 {
		t.Fatalf("only %d routes in the manifest; enumeration is broken", len(manifest.Routes))
	}
	registered := map[string]bool{}
	for _, rt := range manifest.Routes {
		registered[rt.Method+" "+rt.Path] = true
	}
	// The extensions are part of the walk.
	for _, ext := range []string{"GET /v1/observatory/coverage", "POST " + engine.StageImportRoutePrefix} {
		if !registered[ext] {
			t.Errorf("extension route %s is not registered; the wiring under test is incomplete", ext)
		}
	}

	exemptGETs := map[string]bool{}
	mutating := 0
	for _, rt := range manifest.Routes {
		methods := []string{rt.Method}
		if rt.Method == "" {
			methods = []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
		}
		path := concretePath(rt.Path)
		for _, m := range methods {
			pattern := m + " " + rt.Path
			read := m == http.MethodGet || m == http.MethodHead
			reqBody := "{"
			if read {
				reqBody = ""
			}
			scope, explicit, exempt := engine.GrantGateRule(m, path)
			st, b := do(m, path, "", reqBody)
			if g := gateError(st, b); exempt || (g != "missing_grant" && g != "member_grant_required") {
				if read {
					exemptGETs[rt.Path] = true
					if !reviewedExemptGETs[rt.Path] && !preexistingExemptGETs[rt.Path] {
						t.Errorf("GET %s answers with no credential (%d) but is not in reviewedExemptGETs", rt.Path, st)
					}
				} else if !selfAuthenticatingMutatingRoutes[pattern] {
					t.Errorf("%s is not gated (%d %q) and not listed as self-authenticating", pattern, st, g)
				}
				continue
			}
			if read {
				continue
			}
			mutating++
			if !explicit {
				t.Errorf("%s has no explicit scope rule (only the fail-closed default covers it)", pattern)
			}
			if scope == "" && !anyLiveGrantMutatingRoutes[pattern] {
				t.Errorf("%s takes any live grant but is not in anyLiveGrantMutatingRoutes", pattern)
			}
			st, b = do(m, path, hook, "{")
			g := gateError(st, b)
			through := scope == "" || scope == engine.ScopeHook
			switch {
			case through && g != "":
				t.Errorf("%s: the hook grant was refused (%d %q); the rule is scope %q", pattern, st, g, scope)
			case !through && g != "insufficient_scope":
				t.Errorf("%s: the hook grant got %d %q; the rule is scope %q, so want 403 insufficient_scope", pattern, st, g, scope)
			}
		}
	}
	if mutating < 60 {
		t.Fatalf("only %d gated mutating routes walked; enumeration is broken", mutating)
	}
	var stale []string
	for _, listed := range []map[string]bool{reviewedExemptGETs, preexistingExemptGETs} {
		for p := range listed {
			if !exemptGETs[p] {
				stale = append(stale, p)
			}
		}
	}
	sort.Strings(stale)
	for _, p := range stale {
		t.Errorf("reviewedExemptGETs lists %s, which is not an exempt GET of the wired daemon", p)
	}
	for p := range selfAuthenticatingMutatingRoutes {
		if !registered[p] {
			t.Errorf("selfAuthenticatingMutatingRoutes lists %s, which is not registered", p)
		}
	}

	// The bus reads sit under the /v1/bus/ subtree, which the walk probes
	// only as "/v1/bus/"; probe them with a real bus id so the bus:read
	// rule is exercised on the wired daemon.
	walkBusReads(t, ctx, base, client, do, node, hook)
}

// walkBusReads opens a bus, then checks that each bus read (and the
// peer-awareness packet) refuses no credential (401) and a hook grant (403
// insufficient_scope), and lets a bus:read grant through.
func walkBusReads(t *testing.T, ctx context.Context, base string, client *http.Client,
	do func(method, path, token, body string) (int, []byte), node, hook string) {
	t.Helper()
	const busID = "bus_route_walk_fake"
	if st, b := do(http.MethodPost, "/v1/bus/open", node, `{"bus_id":"`+busID+`"}`); st != http.StatusOK {
		t.Fatalf("open bus = %d %s", st, b)
	}
	if st, b := do(http.MethodPost, "/v1/bus/send", node, `{"bus_id":"`+busID+`","from":"route-walk","type":"walk.fake","message":"m"}`); st >= 300 {
		t.Logf("bus send = %d %s (the reads are probed either way)", st, b)
	}
	st, b := do(http.MethodPost, "/v1/identity/grants", node, `{"surface":"route-walk-bus-read-fake","scope":["bus:read"]}`)
	var minted struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(b, &minted); st != http.StatusOK || err != nil || minted.Token == "" {
		t.Fatalf("mint bus:read grant = %d %s", st, b)
	}
	busRead := minted.Token

	// stream answers with headers once it is open; a short-lived request
	// reads only the status.
	stream := func(path, token string) (int, []byte) {
		t.Helper()
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(sctx, http.MethodGet, base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("X-Cogos-Grant", token)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return resp.StatusCode, nil
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		return resp.StatusCode, body
	}
	for _, path := range []string{
		"/v1/bus/" + busID + "/events",
		"/v1/bus/" + busID + "/events/1",
		"/v1/bus/" + busID + "/stats",
		"/v1/bus/" + busID + "/stream?no_replay=1",
		"/v1/bus/events?bus_id=" + busID,
		"/v1/peer-awareness?sid=route-walk-fake",
	} {
		get := func(token string) (int, []byte) { return do(http.MethodGet, path, token, "") }
		if strings.Contains(path, "/stream") {
			get = func(token string) (int, []byte) { return stream(path, token) }
		}
		if st, b := get(""); gateError(st, b) != "missing_grant" {
			t.Errorf("GET %s with no credential = %d %q; want 401 missing_grant", path, st, gateError(st, b))
		}
		if st, b := get(hook); gateError(st, b) != "insufficient_scope" {
			t.Errorf("GET %s with a hook grant = %d %q; want 403 insufficient_scope", path, st, gateError(st, b))
		}
		if st, b := get(busRead); gateError(st, b) != "" {
			t.Errorf("GET %s with a bus:read grant was refused (%d %q)", path, st, gateError(st, b))
		}
	}
}
