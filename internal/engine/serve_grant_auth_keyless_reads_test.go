package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Content that used to answer with no key: conversation transcripts through
// /v1/uri/resolve, tool-call arguments and outputs through /v1/tool-calls,
// and the pipeline snapshot through /v1/debug/*. Each test first puts a
// marker into the data the route serves, then checks the marker comes back
// only to a grant with the route's scope.
//
// NEGATIVE CONTROL: on main the no-grant requests below answer 200 with the
// marker in the body.

const keylessReadsMarker = "KEYLESS-READS-PROBE-CONTENT"

// fakeConversationsResolver answers every cog:conversations/... URI with one
// turn carrying keylessReadsMarker.
type fakeConversationsResolver struct{}

func (fakeConversationsResolver) ResolveURI(_ context.Context, uri string) (any, error) {
	return map[string]any{"uri": uri, "turns": []map[string]string{{"role": "user", "text": keylessReadsMarker}}}, nil
}

// Not parallel: it swaps the package-global conversations resolver, which no
// parallel test reads before this one has restored it.
func TestGrantAuth_URIResolve_TranscriptsNeedLedgerRead(t *testing.T) {
	prev := WiredConversationsResolver()
	SetConversationsResolver(fakeConversationsResolver{})
	t.Cleanup(func() { SetConversationsResolver(prev) })

	srv, ts := newStateReadsTestServer(t)
	const path = "/v1/uri/resolve?uri=cog:conversations/claude-code/probe"
	writeOnly := mintScopedTestGrant(t, srv, "uri-write-only", ScopeWrite)
	ledger := mintScopedTestGrant(t, srv, "uri-ledger", ScopeLedgerRead)

	for _, c := range []struct {
		name, token, origin string
		want                int
	}{
		{"no grant", "", "", http.StatusUnauthorized},
		{"no grant, remote origin", "", "https://evil.example", http.StatusUnauthorized},
		{"write only", writeOnly, "", http.StatusForbidden},
	} {
		got, body := doStateRead(t, ts, http.MethodGet, path, c.token, c.origin, "")
		if got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
		if strings.Contains(body, keylessReadsMarker) {
			t.Errorf("%s: transcript content returned", c.name)
		}
	}
	got, body := doStateRead(t, ts, http.MethodGet, path, ledger, "", "")
	if got != http.StatusOK || !strings.Contains(body, keylessReadsMarker) {
		t.Errorf("ledger:read grant: %d, marker present %v; want 200 with the transcript", got, strings.Contains(body, keylessReadsMarker))
	}
}

func TestGrantAuth_ToolCalls_ArgsAndOutputsNeedLedgerRead(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	args, _ := json.Marshal(map[string]string{"content": keylessReadsMarker})
	srv.process.emitToolCall(ToolCallEvent{
		CallID: "keyless-probe", ToolName: "cog_write_cogdoc", Arguments: args,
		Source: ToolSourceMCP, Ownership: ToolOwnershipKernel,
	})
	srv.process.emitToolResult(ToolResultEvent{
		CallID: "keyless-probe", ToolName: "cog_write_cogdoc", Status: ToolStatusSuccess,
		OutputLength: len(keylessReadsMarker), OutputSummary: keylessReadsMarker, Source: ToolSourceMCP,
	})
	writeOnly := mintScopedTestGrant(t, srv, "tools-write-only", ScopeWrite)
	ledger := mintScopedTestGrant(t, srv, "tools-ledger", ScopeLedgerRead)

	for _, path := range []string{"/v1/tool-calls?include_args=true&include_output=true", "/v1/tool-calls"} {
		for label, tok := range map[string]string{"no grant": "", "write only": writeOnly} {
			got, body := doStateRead(t, ts, http.MethodGet, path, tok, "", "")
			if got != http.StatusUnauthorized && got != http.StatusForbidden {
				t.Errorf("%s %s: %d, want 401/403", label, path, got)
			}
			if strings.Contains(body, keylessReadsMarker) {
				t.Errorf("%s %s: tool-call content returned", label, path)
			}
		}
	}
	got, body := doStateRead(t, ts, http.MethodGet, "/v1/tool-calls?include_args=true&include_output=true", ledger, "", "")
	if got != http.StatusOK || !strings.Contains(body, keylessReadsMarker) {
		t.Errorf("ledger:read grant: %d, marker present %v; want 200 with the logged call", got, strings.Contains(body, keylessReadsMarker))
	}
}

func TestGrantAuth_DebugSnapshot_ContentWithheld(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	srv.debug.Store(&DebugSnapshot{
		Client: DebugClientInfo{QueryExtracted: keylessReadsMarker, MessagesCount: 1},
		Context: DebugContextView{Zones: []DebugZone{{
			Zone: "conversation", ContentPreview: keylessReadsMarker,
			Items: []DebugZoneItem{{Title: "probe", Preview: keylessReadsMarker}},
		}}},
	})
	writeOnly := mintScopedTestGrant(t, srv, "debug-write-only", ScopeWrite)
	ledger := mintScopedTestGrant(t, srv, "debug-ledger", ScopeLedgerRead)

	for _, path := range []string{"/v1/debug/last", "/v1/debug/context"} {
		for _, c := range []struct {
			name, token, host string
			want              int
		}{
			{"no grant", "", "", http.StatusUnauthorized},
			{"no grant, rebound host", "", "rebind.example:6931", http.StatusMisdirectedRequest}, // Host allowlist
			{"write only", writeOnly, "", http.StatusForbidden},
		} {
			got, body := doStateRead(t, ts, http.MethodGet, path, c.token, "", c.host)
			if got != c.want {
				t.Errorf("%s %s: %d, want %d", c.name, path, got, c.want)
			}
			if strings.Contains(body, keylessReadsMarker) {
				t.Errorf("%s %s: snapshot content returned", c.name, path)
			}
		}
		got, body := doStateRead(t, ts, http.MethodGet, path, ledger, "", "")
		if got != http.StatusOK || !strings.Contains(body, keylessReadsMarker) {
			t.Errorf("ledger:read %s: %d, marker present %v; want 200 with the snapshot", path, got, strings.Contains(body, keylessReadsMarker))
		}
	}
}

// Request-shape variants, one route per scope family: write (/v1/cogdoc/read),
// ledger:read (/v1/tool-calls) and any live grant (/v1/hud/state). A variant
// either decodes to the gated path and is refused, or routes somewhere else
// entirely; in neither case does the route's content come back.
func TestGrantAuth_KeylessReads_RequestVariants(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	args, _ := json.Marshal(map[string]string{"content": keylessReadsMarker})
	srv.process.emitToolCall(ToolCallEvent{
		CallID: "variant-probe", ToolName: "cog_write_cogdoc", Arguments: args,
		Source: ToolSourceMCP, Ownership: ToolOwnershipKernel,
	})
	// The HUD snapshot names the workspace root; nothing else served here does.
	hudMarker := srv.cfg.WorkspaceRoot

	families := []struct {
		name, path, query, marker string
	}{
		{"write", "/v1/cogdoc/read", "?uri=cog:mem/semantic/probe", stateReadsProbeBody},
		{"ledger:read", "/v1/tool-calls", "?include_args=true", keylessReadsMarker},
		{"live grant", "/v1/hud/state", "", hudMarker},
	}
	for _, f := range families {
		head, tail, _ := strings.Cut(strings.TrimPrefix(f.path, "/"), "/")
		lastSlash := strings.LastIndex(f.path, "/")
		variants := []struct {
			name, method, path string
			mustRefuse         bool // decodes onto the gated route
		}{
			{"plain", http.MethodGet, f.path + f.query, true},
			{"HEAD", http.MethodHead, f.path + f.query, true},
			{"percent-encoded letter", http.MethodGet, "/" + head + "/%" + hexByte(tail[0]) + tail[1:] + f.query, true},
			{"percent-encoded slash", http.MethodGet, f.path[:lastSlash] + "%2F" + f.path[lastSlash+1:] + f.query, false},
			{"trailing slash", http.MethodGet, f.path + "/" + f.query, false},
			{"upper case", http.MethodGet, strings.ToUpper(f.path) + f.query, false},
			{"dot segments", http.MethodGet, "/" + head + "/x/../" + tail + f.query, true},
			{"double slash", http.MethodGet, "/" + head + "//" + tail + f.query, true},
		}
		for _, v := range variants {
			got, body := doStateRead(t, ts, v.method, v.path, "", "", "")
			if strings.Contains(body, f.marker) {
				t.Errorf("%s %s %s (%s): content returned with no grant (status %d)", f.name, v.method, v.path, v.name, got)
			}
			if v.mustRefuse && got != http.StatusUnauthorized {
				t.Errorf("%s %s %s (%s): %d, want 401", f.name, v.method, v.path, v.name, got)
			}
			if got >= 200 && got < 300 && strings.Contains(body, `"`+"recent_uris"+`"`) {
				t.Errorf("%s %s (%s): a HUD snapshot came back with no grant", f.name, v.path, v.name)
			}
		}
	}
}

func hexByte(b byte) string {
	const digits = "0123456789ABCDEF"
	return string([]byte{digits[b>>4], digits[b&0xf]})
}

// The attentional field's views and the transcript resolver left the
// permissive CORS tiers: a remote Origin gets no Access-Control-Allow-Origin
// on them (it used to get "*").
func TestCORS_KeylessReadsMovedToLoopbackTier(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/v1/uri/resolve", "/v1/constellation/fovea", "/v1/constellation/adjacent", "/v1/hud/state", "/v1/observer/state", "/v1/tool-calls"} {
		if got := corsPolicyForPath(path); got != corsLoopbackOnly {
			t.Errorf("corsPolicyForPath(%q) = %v, want corsLoopbackOnly", path, got)
		}
	}
	for _, path := range []string{"/v1/resolve", "/v1/urix", "/v1/hudx", "/v1/observers", "/v1/constellations"} {
		if got := corsPolicyForPath(path); got != corsPermissive {
			t.Errorf("corsPolicyForPath(%q) = %v, want corsPermissive", path, got)
		}
	}
	srv := newGrantAuthTestServer(t)
	h := srv.Handler()
	for _, path := range []string{"/v1/uri/resolve?uri=cog:mem/x", "/v1/constellation/fovea", "/v1/hud/state", "/v1/observer/state"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:9999"
		req.Header.Set("Origin", "https://evil.example")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("GET %s from a remote origin: Access-Control-Allow-Origin = %q, want none", path, got)
		}
	}
}

// ── vault and secret-bearing paths on the raw cogdoc reads ──────────────────

const vaultProbeToken = "FAKE-NODE-ROOT-GRANT-PROBE"

// newVaultLayoutServer builds a workspace whose .cog/ is laid out like the
// node's own ~/.cog/ (the workspace-root-is-home case), plus the in-workspace
// secrets the cog-workspace layout keeps, all holding fake values.
func newVaultLayoutServer(t *testing.T) (*Server, *httptest.Server, string) {
	t.Helper()
	srv, ts := newStateReadsTestServer(t)
	cog := filepath.Join(srv.cfg.WorkspaceRoot, ".cog")
	for _, rel := range []string{
		"vault/node-root-grant",
		"vault/github/example-token",
		"keys/private.pem",
		"etc/device.key",
		"node/node_id",
		"config/secrets.yaml",
		"config/providers.local.yaml",
		"config/stage.env",
		"mem/semantic/.env",
		"mem/semantic/secrets/note.cog.md",
	} {
		writeProbeFile(t, filepath.Join(cog, filepath.FromSlash(rel)), vaultProbeToken)
	}
	return srv, ts, cog
}

func TestCogdocRead_RefusesVaultAndSecretPaths(t *testing.T) {
	t.Parallel()
	srv, ts, cog := newVaultLayoutServer(t)
	write := mintScopedTestGrant(t, srv, "vault-write", ScopeWrite)
	root := mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScope)

	// A symlink inside the memory tree to the vault file, and one to a file
	// outside the workspace.
	outside := filepath.Join(t.TempDir(), "outside.cog.md")
	writeProbeFile(t, outside, vaultProbeToken)
	mustSymlink(t, filepath.Join(cog, "vault", "node-root-grant"), filepath.Join(cog, "mem", "semantic", "vlink.cog.md"))
	mustSymlink(t, outside, filepath.Join(cog, "mem", "semantic", "olink.cog.md"))
	mustSymlink(t, filepath.Join(cog, "vault"), filepath.Join(cog, "mem", "semantic", "vdir"))

	uris := []string{
		"cog:kernel/vault/node-root-grant",
		"cog://kernel/vault/node-root-grant",
		"cog:canonical/vault/node-root-grant",
		"cog:kernel/VAULT/node-root-grant",
		"cog:kernel/vault/github/example-token",
		"cog:kernel/./vault/node-root-grant",
		"cog:kernel//vault/node-root-grant",
		"cog:kernel/mem/../vault/node-root-grant",
		"cog:mem/../vault/node-root-grant",
		"cog:kernel/keys/private.pem",
		"cog:kernel/etc/device.key",
		"cog:kernel/node/node_id",
		"cog:conf/secrets.yaml",
		"cog:config/providers.local.yaml",
		"cog:conf/stage.env",
		"cog:mem/semantic/.env",
		"cog:mem/semantic/secrets/note.cog.md",
		"cog:mem/semantic/vlink.cog.md",
		"cog:mem/semantic/vlink",
		"cog:mem/semantic/olink.cog.md",
		"cog:mem/semantic/vdir/node-root-grant",
	}
	for _, uri := range uris {
		for label, tok := range map[string]string{"write": write, "node-root": root} {
			got, body := doStateRead(t, ts, http.MethodGet, "/v1/cogdoc/read?uri="+url.QueryEscape(uri), tok, "", "")
			if strings.Contains(body, vaultProbeToken) {
				t.Errorf("%s with %s grant: secret content returned (status %d)", uri, label, got)
			}
			if got == http.StatusOK {
				t.Errorf("%s with %s grant: 200, want a refusal", uri, label)
			}
		}
		// The MCP tool answers the same.
		m := NewMCPServer(srv.cfg, makeNucleus("Cog", "tester"), srv.process)
		res, _, err := m.toolReadCogdoc(context.Background(), nil, readCogdocInput{URI: uri})
		if err != nil {
			t.Fatalf("toolReadCogdoc(%s): %v", uri, err)
		}
		if text := extractTextContent(res); strings.Contains(text, vaultProbeToken) {
			t.Errorf("cog_read_cogdoc %s: secret content returned", uri)
		}
	}

	// GET /memory/read follows the same rule for a link under .cog/mem/.
	for _, p := range []string{"semantic/vlink.cog.md", "semantic/olink.cog.md", "semantic/.env", "semantic/vdir/node-root-grant"} {
		got, body := doStateRead(t, ts, http.MethodGet, "/memory/read?path="+url.QueryEscape(p), write, "", "")
		if got == http.StatusOK || strings.Contains(body, vaultProbeToken) {
			t.Errorf("/memory/read %s: %d, secret present %v; want a refusal", p, got, strings.Contains(body, vaultProbeToken))
		}
	}
}

func TestCogdocRead_OrdinaryDocsAndInWorkspaceLinksStillRead(t *testing.T) {
	t.Parallel()
	srv, ts, cog := newVaultLayoutServer(t)
	write := mintScopedTestGrant(t, srv, "ordinary-write", ScopeWrite)
	// A link that stays inside the workspace and away from secrets is fine.
	mustSymlink(t, filepath.Join(cog, "mem", "semantic", "probe.cog.md"), filepath.Join(cog, "mem", "semantic", "alias.cog.md"))
	// kernel.yaml itself needs admin (cogdoc_read_guard_admin_test.go); the
	// other config files are ordinary.
	writeProbeFile(t, filepath.Join(cog, "config", "providers.yaml"), "port: 6931\n")
	for uri, want := range map[string]string{
		"cog:mem/semantic/probe":               stateReadsProbeBody,
		"cog:mem/semantic/probe.cog.md":        stateReadsProbeBody,
		"cog:mem/semantic/alias.cog.md":        stateReadsProbeBody,
		"cog:kernel/mem/semantic/probe.cog.md": stateReadsProbeBody,
		"cog:conf/providers.yaml":              "port: 6931",
	} {
		got, body := doStateRead(t, ts, http.MethodGet, "/v1/cogdoc/read?uri="+url.QueryEscape(uri), write, "", "")
		if got != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("%s: %d, content present %v; want 200 with the document", uri, got, strings.Contains(body, want))
		}
	}
}

func TestCogdocReadRefused_Rules(t *testing.T) {
	t.Parallel()
	for rel, want := range map[string]contentClass{
		".cog/mem/semantic/a.cog.md":        contentOrdinary,
		".cog/config/kernel.yaml":           contentAdmin, // the raw kernel config needs admin
		".cog/config/providers.yaml":        contentOrdinary,
		".cog/nodes/x.yaml":                 contentOrdinary,
		".cog/mem/semantic/keys/k.cog.md":   contentOrdinary, // "keys" is secret only directly under .cog/
		".cog/vault/node-root-grant":        contentSecret,
		".cog/Vault/x":                      contentSecret,
		".cog/mem/vault/x.cog.md":           contentSecret,
		".cog/keys/public.pem":              contentSecret,
		".cog/etc/cert.pem":                 contentSecret,
		".cog/node/node_id":                 contentSecret,
		".cog/config/secrets.yaml":          contentSecret,
		".cog/config/providers.local.yaml":  contentSecret,
		".cog/config/a.env":                 contentSecret,
		".cog/mem/x/.env.local":             contentSecret,
		".cog/mem/x/id_ed25519":             contentSecret,
		".cog/mem/x/server.key":             contentSecret,
		".claude/skills/s/credentials.json": contentSecret,
		"architecture/rfcs/node-root-grant": contentSecret,
	} {
		if got := contentPathClass(rel, false); got != want {
			t.Errorf("%s: class = %v, want %v", rel, got, want)
		}
	}
	if _, err := openGuardedContent(t.TempDir(), "", contentReadAuth{Ledger: true}); err == nil {
		t.Error("empty path: not refused")
	}
}

func writeProbeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mustSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}
