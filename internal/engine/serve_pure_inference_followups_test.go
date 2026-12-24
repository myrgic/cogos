// serve_pure_inference_followups_test.go — the #910 follow-ups.
//
//   - A grant that mixes inference with other non-write scopes (relay:send,
//     pairing:approve, oauth:introspect, blocks:read, ledger:read, admin) gets
//     plain inference on the model routes, the same as a grant scoped exactly
//     ["inference"]: no kernel tool execution, no context assembly, the local
//     provider only. Write and node-root keep the full kernel.
//   - A model the local provider lists only in ModelsAvailable is served on
//     chat, responses and messages alike, and no route shows the
//     unknown-model menu to a pure request.
//   - A local provider registered as "ollama" is listed by /v1/models and
//     served on every model route, without kernel tools.
//
// Every grant is minted in the test's own temporary registry; stub
// providers, no network.
package engine

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// mixedNonWriteScopes are recognised scopes that confer no write authority.
var mixedNonWriteScopes = []string{
	ScopeRelaySend, ScopePairingApprove, ScopeOAuthIntrospect, ScopeBlocksRead,
	ScopeLedgerRead, ScopeAdmin,
}

func TestGrantMixedScopes_PureOnModelRoutes(t *testing.T) {
	t.Parallel()
	for _, extra := range mixedNonWriteScopes {
		t.Run(extra, func(t *testing.T) {
			t.Parallel()
			srv := newGrantAuthTestServer(t)
			tok := mintScopedTestGrant(t, srv, "mixed-"+strings.ReplaceAll(extra, ":", "-"), ScopeInference, extra)

			// The gate still treats it as a mixed grant, not as
			// inference-only: /mcp answers insufficient_scope, not the
			// inference-only allowlist refusal (unchanged).
			if m := sendWithGrant(srv, http.MethodPost, "/mcp", tok, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); m.Code != http.StatusForbidden || !strings.Contains(m.Body.String(), "insufficient_scope") {
				t.Fatalf("/mcp: status = %d body=%s; want 403 insufficient_scope", m.Code, m.Body.String())
			}

			// 1. No kernel tool execution (chat, complete path).
			prov := internalCallScript()
			router := NewSimpleRouter(RoutingConfig{Default: "api"})
			router.RegisterProvider(prov)
			srv.SetRouter(router)
			w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok, localToolsBody)
			if w.Code != http.StatusOK {
				t.Fatalf("chat: status = %d; body=%s", w.Code, w.Body.String())
			}
			if n := len(prov.requests); n != 1 {
				t.Fatalf("chat: provider calls = %d; want 1 (cog_read_cogdoc must not run)", n)
			}
			if first := prov.requests[0]; !first.PureInference || len(first.Tools) != 0 || len(first.ExternalTools) != 0 || first.ToolChoice != "" {
				t.Errorf("chat: pure=%v tools=%d external=%d choice=%q; want pure and no tools",
					first.PureInference, len(first.Tools), len(first.ExternalTools), first.ToolChoice)
			}
			if strings.Contains(w.Body.String(), "cog_read_cogdoc") {
				t.Errorf("chat: kernel tool call reached the client: %s", w.Body.String())
			}

			// Same on /v1/responses (served through handleChat).
			resp := internalCallScript()
			rr := NewSimpleRouter(RoutingConfig{Default: "api"})
			rr.RegisterProvider(resp)
			srv.SetRouter(rr)
			w = sendWithGrant(srv, http.MethodPost, "/v1/responses", tok, `{"model":"local","input":"untrusted diff"}`)
			if w.Code != http.StatusOK || len(resp.requests) != 1 || !resp.requests[0].PureInference {
				t.Fatalf("responses: status = %d calls = %d; want 200, one pure call; body=%s", w.Code, len(resp.requests), w.Body.String())
			}

			// 2. No context assembly on chat or messages.
			stub := NewStubProvider("api", "ok")
			sr := NewSimpleRouter(RoutingConfig{Default: "api"})
			sr.RegisterProvider(stub)
			srv.SetRouter(sr)
			w = sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok,
				`{"model":"local","messages":[{"role":"system","content":"CLIENT-SYS-FAKE"},{"role":"user","content":"review this diff"}],"stream":false}`)
			if w.Code != http.StatusOK || stub.lastRequest == nil {
				t.Fatalf("chat context: status = %d; body=%s", w.Code, w.Body.String())
			}
			if got := stub.lastRequest.SystemPrompt; got != "CLIENT-SYS-FAKE" {
				t.Errorf("chat context: SystemPrompt = %q; want only the client's", got)
			}
			stub.lastRequest = nil
			w = sendWithGrant(srv, http.MethodPost, "/v1/messages", tok,
				`{"model":"local","max_tokens":16,"system":"CLIENT-SYS-FAKE","messages":[{"role":"user","content":"review this diff"}]}`)
			if w.Code != http.StatusOK || stub.lastRequest == nil {
				t.Fatalf("messages context: status = %d; body=%s", w.Code, w.Body.String())
			}
			if got := stub.lastRequest.SystemPrompt; got != "CLIENT-SYS-FAKE" || !stub.lastRequest.PureInference {
				t.Errorf("messages context: SystemPrompt = %q pure = %v; want only the client's, pure", got, stub.lastRequest.PureInference)
			}

			// 3. Local provider only: a CLI name is refused before resolution.
			cli := newCLIStub("claude-code", "cli")
			lr := NewSimpleRouter(RoutingConfig{Default: "claude-code", DefaultLocal: "api"})
			lr.RegisterProvider(NewStubProvider("api", "ok"))
			lr.RegisterProvider(cli)
			srv.SetRouter(lr)
			for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
				body := `{"model":"claude-code","messages":[{"role":"user","content":"hi"}],"stream":false}`
				if path == "/v1/messages" {
					body = `{"model":"claude-code","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
				}
				if w := sendWithGrant(srv, http.MethodPost, path, tok, body); !isInferenceOnlyRefusal(w) || cli.lastRequest != nil {
					t.Errorf("%s claude-code: status = %d cli called = %v; want 403 inference_only_grant", path, w.Code, cli.lastRequest != nil)
				}
			}
		})
	}
}

// Write and node-root keep the kernel on chat, mixed with the same extra
// scopes (unchanged behaviour).
func TestGrantMixedScopes_WriteAndRootKeepKernel(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	toks := map[string]string{
		"inference+write+relay": mintScopedTestGrant(t, srv, "wide-relay", ScopeInference, ScopeWrite, ScopeRelaySend),
		"inference+write+admin": mintScopedTestGrant(t, srv, "wide-admin", ScopeInference, ScopeWrite, ScopeAdmin),
		"node-root":             mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScope),
	}
	for name, tok := range toks {
		prov := internalCallScript()
		router := NewSimpleRouter(RoutingConfig{Default: "api"})
		router.RegisterProvider(prov)
		srv.SetRouter(router)
		w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok, localToolsBody)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d; body=%s", name, w.Code, w.Body.String())
		}
		if n := len(prov.requests); n != 2 || prov.requests[0].PureInference {
			t.Errorf("%s: provider calls = %d pure = %v; want 2 calls (kernel tool executed), not pure",
				name, n, len(prov.requests) > 0 && prov.requests[0].PureInference)
		}
	}
}

// A model listed only in the local provider's ModelsAvailable is served on
// all three model routes for a pure request, by that provider, with no
// unknown-model 400 and no menu. A wider grant still gets the 400 menu for
// an unknown model.
func TestPureInference_ModelsAvailableOnlyServedOnAllRoutes(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	local := NewStubProvider("lmstudio", "local answer")
	local.model = "primary-fake"
	local.capabilities.ModelsAvailable = []string{"primary-fake", "secondary-fake"}
	cli := newCLIStub("claude-code", "cli")
	oauth := newCloudStub("claude-oauth", "oauth")
	router := NewSimpleRouter(RoutingConfig{Default: "claude-code", DefaultLocal: "lmstudio"})
	for _, p := range []Provider{local, cli, oauth} {
		router.RegisterProvider(p)
	}
	srv.SetRouter(router)
	pureTok := mintScopedTestGrant(t, srv, "review-bot", ScopeInference)
	wideTok := mintScopedTestGrant(t, srv, "studio", ScopeInference, ScopeWrite)

	routes := map[string]string{
		"/v1/chat/completions": `{"model":"secondary-fake","messages":[{"role":"user","content":"hi"}],"stream":false}`,
		"/v1/responses":        `{"model":"secondary-fake","input":"hi"}`,
		"/v1/messages":         `{"model":"secondary-fake","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`,
	}
	for path, body := range routes {
		local.lastRequest, cli.lastRequest, oauth.lastRequest = nil, nil, nil
		w := sendWithGrant(srv, http.MethodPost, path, pureTok, body)
		if w.Code != http.StatusOK {
			t.Errorf("%s: status = %d; want 200; body=%s", path, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "available_models") || strings.Contains(w.Body.String(), "claude-code") {
			t.Errorf("%s: response discloses the model menu: %s", path, w.Body.String())
		}
		if local.lastRequest == nil || local.lastRequest.ModelOverride != "secondary-fake" || !local.lastRequest.PureInference {
			t.Errorf("%s: local provider not called with override secondary-fake (req=%+v)", path, local.lastRequest)
		}
		if cli.lastRequest != nil || oauth.lastRequest != nil {
			t.Errorf("%s: another provider was called", path)
		}
	}

	// A pure request naming an unlisted model is still refused up front,
	// with no menu.
	w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", pureTok,
		`{"model":"gpt-unknown-fake","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	if !isInferenceOnlyRefusal(w) || strings.Contains(w.Body.String(), "available_models") {
		t.Errorf("pure unknown model: status = %d body=%s; want 403 inference_only_grant, no menu", w.Code, w.Body.String())
	}

	// The unknown-model guard is unchanged for a wider grant.
	w = sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", wideTok,
		`{"model":"gpt-unknown-fake","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "available_models") {
		t.Errorf("wide unknown model: status = %d body=%s; want 400 with the menu (unchanged)", w.Code, w.Body.String())
	}
}

// A local provider registered as "ollama": every id /v1/models lists to a
// pure grant ("ollama" included) is served on chat, responses and messages
// by that provider, with no kernel tools. A wider grant naming "ollama" still
// gets the kernel tools injected.
func TestPureInference_LocalProviderNamedOllama(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	local := NewStubProvider("ollama", "local answer")
	local.model = "llama-fake"
	router := NewSimpleRouter(RoutingConfig{Default: "ollama"})
	router.RegisterProvider(local)
	srv.SetRouter(router)
	pureTok := mintScopedTestGrant(t, srv, "review-bot", ScopeInference)
	wideTok := mintScopedTestGrant(t, srv, "studio", ScopeInference, ScopeWrite)

	m := sendWithGrant(srv, http.MethodGet, "/v1/models", pureTok, "")
	var list compatModelsResponse
	if m.Code != http.StatusOK || json.Unmarshal(m.Body.Bytes(), &list) != nil {
		t.Fatalf("/v1/models: status = %d body=%s", m.Code, m.Body.String())
	}
	ids := []string{}
	for _, d := range list.Data {
		ids = append(ids, d.ID)
	}
	if !strings.Contains(","+strings.Join(ids, ",")+",", ",ollama,") {
		t.Fatalf("/v1/models = %v; want it to list the local provider %q", ids, "ollama")
	}
	for _, id := range ids {
		bodies := map[string]string{
			"/v1/chat/completions": `{"model":"` + id + `","messages":[{"role":"user","content":"hi"}],"stream":false}`,
			"/v1/responses":        `{"model":"` + id + `","input":"hi"}`,
			"/v1/messages":         `{"model":"` + id + `","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`,
		}
		for path, body := range bodies {
			local.lastRequest = nil
			w := sendWithGrant(srv, http.MethodPost, path, pureTok, body)
			if w.Code != http.StatusOK || local.lastRequest == nil {
				t.Errorf("%s model %q: status = %d; want 200 from the listed provider; body=%s", path, id, w.Code, w.Body.String())
				continue
			}
			if len(local.lastRequest.Tools) != 0 || !local.lastRequest.PureInference {
				t.Errorf("%s model %q: provider offered %d tools, pure = %v; want none, pure", path, id, len(local.lastRequest.Tools), local.lastRequest.PureInference)
			}
		}
	}

	local.lastRequest = nil
	w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", wideTok,
		`{"model":"ollama","messages":[{"role":"user","content":"hi"}],"stream":false}`)
	if w.Code != http.StatusOK || local.lastRequest == nil || findToolDef(local.lastRequest.Tools, "cog_read_cogdoc") == nil {
		t.Errorf("wide ollama: status = %d; want 200 with kernel tools injected (unchanged); body=%s", w.Code, w.Body.String())
	}
}
