// serve_seat_grant_test.go — seat_grant_ids: the kernel's own front seat and
// its delegate_task workers run Hermes on an inference-only grant (surface
// "hermes", scope ["inference"]). Listing that grant's id gives it, on the
// model routes, exactly what an inference-only grant had before the
// inference-only rule: CLI and remote providers, tools kept. Every other
// route is still refused, and an id that does not name a live grant gives
// nothing.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func sendNoGrant(srv *Server, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

// mintHermesSeatGrant mints the real seat grant shape: surface "hermes",
// scope ["inference"], no actor. Returns the grant (id) and its token.
func mintHermesSeatGrant(t *testing.T, srv *Server) (*IdentityGrant, string) {
	t.Helper()
	g, err := srv.identityGrants.MintOrReuse("hermes", []string{ScopeInference}, time.Hour)
	if err != nil {
		t.Fatalf("mint hermes grant: %v", err)
	}
	if !inferenceOnlyGrant(g) {
		t.Fatal("hermes-shaped grant is not inference-only; the test no longer models the live grant")
	}
	return g, g.Token
}

// seatServer is a gated test server whose router resolves the front seat's
// model to a CLI agent (claude-code) and whose "claude-oauth" provider is
// remote, the two provider kinds tonight's 403 refused.
func seatServer(t *testing.T) (*Server, *StubProvider, *remoteSpy) {
	t.Helper()
	srv := newGrantAuthTestServer(t)
	cli := newCLIStub("claude-code", "cli answer")
	remote := newRemoteSpy("claude-oauth", "https://api.anthropic.com")
	router := NewSimpleRouter(RoutingConfig{Default: "claude-code"})
	router.RegisterProvider(cli)
	router.RegisterProvider(remote)
	srv.SetRouter(router)
	return srv, cli, remote
}

const seatChatBody = `{"model":"claude-code","messages":[{"role":"user","content":"hi"}],"stream":false,` +
	`"tools":[{"type":"function","function":{"name":"browser_click","parameters":{"type":"object"}}}]}`

// The front seat's turn: Hermes POSTs /v1/chat/completions with its grant as
// a Bearer token. Unlisted it is refused (tonight's outage); listed it
// reaches the CLI provider with its tools and is not marked PureInference.
func TestSeatGrant_FrontSeatTurn(t *testing.T) {
	t.Parallel()
	srv, cli, _ := seatServer(t)
	g, tok := mintHermesSeatGrant(t, srv)

	w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok, seatChatBody)
	if w.Code != http.StatusForbidden || cli.lastRequest != nil {
		t.Fatalf("unlisted seat grant: status = %d, CLI called = %v; want 403 and no call (the rule as it stands)", w.Code, cli.lastRequest != nil)
	}

	srv.cfg.SeatGrantIDs = []string{g.GrantID}
	w = sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok, seatChatBody)
	if w.Code != http.StatusOK {
		t.Fatalf("listed seat grant: status = %d; want 200; body=%s", w.Code, w.Body.String())
	}
	if cli.lastRequest == nil {
		t.Fatal("listed seat grant: CLI provider not called")
	}
	if cli.lastRequest.PureInference {
		t.Error("listed seat grant: request marked PureInference")
	}
	if len(cli.lastRequest.Tools) == 0 && len(cli.lastRequest.ExternalTools) == 0 {
		t.Error("listed seat grant: client tools were dropped")
	}
}

// A delegate_task worker is a hermes-fork run on the same grant. It names
// its model, here the remote provider, and may use the Anthropic route too.
func TestSeatGrant_DelegateWorkerTurn(t *testing.T) {
	t.Parallel()
	srv, cli, remote := seatServer(t)
	g, tok := mintHermesSeatGrant(t, srv)
	srv.cfg.SeatGrantIDs = []string{g.GrantID}

	body := `{"model":"claude-oauth","messages":[{"role":"user","content":"work"}],"stream":false}`
	w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok, body)
	if w.Code != http.StatusOK || remote.lastRequest == nil {
		t.Fatalf("worker on remote provider: status = %d, remote called = %v; want 200 via claude-oauth; body=%s",
			w.Code, remote.lastRequest != nil, w.Body.String())
	}

	msgBody := `{"model":"claude","max_tokens":64,"messages":[{"role":"user","content":"work"}]}`
	w = sendWithGrant(srv, http.MethodPost, "/v1/messages", tok, msgBody)
	if w.Code != http.StatusOK || cli.lastRequest == nil {
		t.Fatalf("worker on /v1/messages: status = %d, CLI called = %v; want 200 via claude-code; body=%s",
			w.Code, cli.lastRequest != nil, w.Body.String())
	}
}

// The model list and the Responses route treat a listed seat like any other
// caller: GET /v1/models offers the CLI and remote models (the exempt branch
// of the gate marks the seat too), and POST /v1/responses reaches the CLI.
func TestSeatGrant_ModelsListAndResponses(t *testing.T) {
	t.Parallel()
	srv, cli, _ := seatServer(t)
	g, tok := mintHermesSeatGrant(t, srv)

	models := func(tok string) map[string]bool {
		w := sendWithGrant(srv, http.MethodGet, "/v1/models", tok, ``)
		if w.Code != http.StatusOK {
			t.Fatalf("GET /v1/models: status = %d body=%s", w.Code, w.Body.String())
		}
		var body compatModelsResponse
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		out := map[string]bool{}
		for _, m := range body.Data {
			out[m.ID] = true
		}
		return out
	}
	full := models(mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScope))
	pure := models(tok)
	if len(pure) >= len(full) {
		t.Fatalf("unlisted seat list %v is not narrower than the full list %v; the test no longer separates the two", pure, full)
	}
	srv.cfg.SeatGrantIDs = []string{g.GrantID}
	got := models(tok)
	for id := range full {
		if !got[id] {
			t.Errorf("listed seat: model list missing %q (full list %v, got %v)", id, full, got)
		}
	}

	w := sendWithGrant(srv, http.MethodPost, "/v1/responses", tok, `{"model":"claude-code","input":"hi"}`)
	if w.Code != http.StatusOK || cli.lastRequest == nil || cli.lastRequest.PureInference {
		t.Errorf("listed seat POST /v1/responses: status = %d, CLI called = %v; want 200 via claude-code, not pure; body=%s",
			w.Code, cli.lastRequest != nil, w.Body.String())
	}
}

// A listed grant is held to the same route allowlist: every registered route
// outside the model routes is still refused with 403 inference_only_grant.
func TestSeatGrant_OtherRoutesStillRefused(t *testing.T) {
	t.Parallel()
	srv, _, _ := seatServer(t)
	g, tok := mintHermesSeatGrant(t, srv)
	srv.cfg.SeatGrantIDs = []string{g.GrantID}

	allowed := map[string]bool{
		"POST /v1/chat/completions": true, "POST /v1/messages": true,
		"POST /v1/responses": true, "GET /v1/models": true,
	}
	checked := 0
	for _, rt := range srv.httpRoutes {
		methods := []string{rt.Method}
		if rt.Method == "" {
			methods = []string{http.MethodGet, http.MethodPost, http.MethodDelete}
		}
		for _, m := range methods {
			if allowed[m+" "+rt.Path] {
				continue
			}
			path := concreteRoutePath(rt.Path)
			if w := sendWithGrant(srv, m, path, tok, `{}`); !isInferenceOnlyRefusal(w) {
				t.Errorf("listed seat grant %s %s: status = %d body=%s; want 403 inference_only_grant", m, path, w.Code, w.Body.String())
			}
			checked++
		}
	}
	if checked < 50 {
		t.Fatalf("checked only %d routes; route enumeration is broken", checked)
	}
	for _, p := range []string{"/health", "/mcp", "/v1/identity/grants"} {
		if w := sendWithGrant(srv, http.MethodGet, p, tok, ``); !isInferenceOnlyRefusal(w) {
			t.Errorf("listed seat grant GET %s: status = %d; want 403 inference_only_grant", p, w.Code)
		}
	}
}

// Ids that name no live grant give nothing: an unknown id, a revoked grant's
// id, an expired grant's id, and another grant's id presented with a
// different (unlisted) inference-only token.
func TestSeatGrant_DeadOrForeignIDsGiveNothing(t *testing.T) {
	t.Parallel()

	refused := func(t *testing.T, srv *Server, cli *StubProvider, tok, what string) {
		t.Helper()
		w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok, seatChatBody)
		if w.Code == http.StatusOK || cli.lastRequest != nil {
			t.Errorf("%s: status = %d, CLI called = %v; want refused and no call", what, w.Code, cli.lastRequest != nil)
		}
	}

	t.Run("unknown id", func(t *testing.T) {
		t.Parallel()
		srv, cli, _ := seatServer(t)
		_, tok := mintHermesSeatGrant(t, srv)
		srv.cfg.SeatGrantIDs = []string{"grant-000000000000", ""}
		refused(t, srv, cli, tok, "unknown id listed")
	})

	t.Run("revoked", func(t *testing.T) {
		t.Parallel()
		srv, cli, _ := seatServer(t)
		g, tok := mintHermesSeatGrant(t, srv)
		srv.cfg.SeatGrantIDs = []string{g.GrantID}
		if _, err := srv.identityGrants.Revoke(g.GrantID); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		refused(t, srv, cli, tok, "revoked listed grant")
	})

	t.Run("expired", func(t *testing.T) {
		t.Parallel()
		srv, cli, _ := seatServer(t)
		g, err := srv.identityGrants.MintOrReuse("hermes", []string{ScopeInference}, 5*time.Millisecond)
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		srv.cfg.SeatGrantIDs = []string{g.GrantID}
		time.Sleep(20 * time.Millisecond)
		refused(t, srv, cli, g.Token, "expired listed grant")
	})

	t.Run("re-minted under a new id", func(t *testing.T) {
		t.Parallel()
		srv, cli, _ := seatServer(t)
		old, _ := mintHermesSeatGrant(t, srv)
		srv.cfg.SeatGrantIDs = []string{old.GrantID}
		// A scope-changing re-mint supersedes the old grant and changes
		// its id, the rotation case. The new grant is not listed.
		next, err := srv.identityGrants.MintOrReuse("hermes", []string{ScopeInference, "x-rotate"}, time.Hour)
		if err != nil {
			t.Fatalf("re-mint: %v", err)
		}
		if next.GrantID == old.GrantID {
			t.Skip("re-mint kept the id; rotation case not reachable this way")
		}
		refused(t, srv, cli, next.Token, "re-minted grant with the old id listed")
		st, missing := srv.seatGrantStatus()
		if st.Listed != 1 || st.Live != 0 || len(missing) != 1 {
			t.Errorf("status after rotation = %+v missing=%d; want listed 1, live 0", st, len(missing))
		}
	})

	t.Run("other grant's id", func(t *testing.T) {
		t.Parallel()
		srv, cli, _ := seatServer(t)
		g, _ := mintHermesSeatGrant(t, srv)
		srv.cfg.SeatGrantIDs = []string{g.GrantID}
		other := mintScopedTestGrant(t, srv, "pure-review-bot", ScopeInference)
		refused(t, srv, cli, other, "unlisted inference-only grant beside a listed one")
	})
}

// Listing a broader grant widens nothing: a write grant is not inference-only,
// so it was never pure, and its scope checks are unchanged.
func TestSeatGrant_ListingBroadGrantChangesNothing(t *testing.T) {
	t.Parallel()
	srv, _, _ := seatServer(t)
	broad, err := srv.identityGrants.MintOrReuse("broad", []string{ScopeWrite}, time.Hour)
	if err != nil {
		t.Fatalf("mint broad: %v", err)
	}
	before := sendWithGrant(srv, http.MethodGet, "/v1/identity/grants", broad.Token, ``).Code
	srv.cfg.SeatGrantIDs = []string{broad.GrantID}
	after := sendWithGrant(srv, http.MethodGet, "/v1/identity/grants", broad.Token, ``).Code
	if before != after {
		t.Errorf("listing a write grant changed GET /v1/identity/grants from %d to %d", before, after)
	}
	st, _ := srv.seatGrantStatus()
	if st.Live != 1 || st.Seats != 0 || st.InferenceOnly != 0 {
		t.Errorf("status = %+v; want live 1, seats 0, inference_only 0", st)
	}
}

// With the list empty (the default) nothing changes: the hermes-shaped grant
// is refused off-device exactly as today, and /health has no seat_grants key.
func TestSeatGrant_EmptyListIsToday(t *testing.T) {
	t.Parallel()
	srv, cli, _ := seatServer(t)
	_, tok := mintHermesSeatGrant(t, srv)
	if len(srv.cfg.SeatGrantIDs) != 0 {
		t.Fatalf("default SeatGrantIDs = %v; want empty", srv.cfg.SeatGrantIDs)
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", tok, seatChatBody); w.Code != http.StatusForbidden || cli.lastRequest != nil {
		t.Errorf("empty list: status = %d; want 403 as today", w.Code)
	}
	w := sendNoGrant(srv, "/health")
	if strings.Contains(w.Body.String(), "seat_grants") {
		t.Errorf("/health reports seat_grants with an empty list: %s", w.Body.String())
	}
}

// /health shows counts only: never a grant id or token.
func TestSeatGrant_HealthCountsOnly(t *testing.T) {
	t.Parallel()
	srv, _, _ := seatServer(t)
	g, tok := mintHermesSeatGrant(t, srv)
	srv.cfg.SeatGrantIDs = []string{g.GrantID, "grant-000000000000"}

	w := sendNoGrant(srv, "/health")
	if w.Code != http.StatusOK {
		t.Fatalf("/health: %d", w.Code)
	}
	body := w.Body.String()
	if strings.Contains(body, g.GrantID) || strings.Contains(body, "grant-000000000000") || strings.Contains(body, tok) {
		t.Fatalf("/health leaks a seat grant id or token: %s", body)
	}
	var resp struct {
		SeatGrants SeatGrantStatus `json:"seat_grants"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.SeatGrants != (SeatGrantStatus{Listed: 2, Live: 1, Seats: 1, InferenceOnly: 1}) {
		t.Errorf("seat_grants = %+v; want listed 2, live 1, seats 1, inference_only 1", resp.SeatGrants)
	}
}

// The boot warning names each listed id that is not live, and is silent for
// an empty list.
func TestSeatGrant_BootWarning(t *testing.T) {
	t.Parallel()
	srv, _, _ := seatServer(t)
	g, _ := mintHermesSeatGrant(t, srv)

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	srv.warnSeatGrantsTo(log)
	if buf.Len() != 0 {
		t.Errorf("empty list logged: %s", buf.String())
	}
	srv.cfg.SeatGrantIDs = []string{g.GrantID, "grant-000000000000"}
	srv.warnSeatGrantsTo(log)
	out := buf.String()
	if !strings.Contains(out, "grant-000000000000") || !strings.Contains(out, "not live") {
		t.Errorf("missing id not warned: %s", out)
	}
	if strings.Contains(out, g.Token) {
		t.Fatal("boot log contains a token")
	}
}

func TestLoadConfig_SeatGrantIDs(t *testing.T) {
	t.Parallel()
	root := makeWorkspace(t)
	cfg, err := LoadConfig(root, 0)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.SeatGrantIDs) != 0 {
		t.Errorf("default SeatGrantIDs = %v; want empty", cfg.SeatGrantIDs)
	}
	root = makeWorkspace(t)
	writeTestFile(t, filepath.Join(root, ".cog", "config", "kernel.yaml"), "seat_grant_ids:\n  - grant-aaaaaaaaaaaa\n")
	cfg, err = LoadConfig(root, 0)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if len(cfg.SeatGrantIDs) != 1 || cfg.SeatGrantIDs[0] != "grant-aaaaaaaaaaaa" {
		t.Errorf("SeatGrantIDs = %v; want [grant-aaaaaaaaaaaa]", cfg.SeatGrantIDs)
	}
}

// F3: a listed seat grant that mixes inference with a non-write scope keeps
// today's seat behaviour: unlisted it is refused the CLI model (it is pure
// on the model routes), listed it reaches the CLI with its tools and is
// offered the full model list.
func TestSeatGrant_MixedListedSeat(t *testing.T) {
	t.Parallel()
	srv, cli, _ := seatServer(t)
	g, err := srv.identityGrants.MintOrReuse("seat-mixed", []string{ScopeInference, ScopeRelaySend}, time.Hour)
	if err != nil {
		t.Fatalf("mint mixed seat grant: %v", err)
	}
	if inferenceOnlyGrant(g) || kernelAuthorityGrant(g) {
		t.Fatal("mixed grant is inference-only or has kernel authority; the test no longer models a mixed seat")
	}

	if w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", g.Token, seatChatBody); w.Code != http.StatusForbidden || cli.lastRequest != nil {
		t.Fatalf("unlisted mixed seat: status = %d, CLI called = %v; want 403 and no call", w.Code, cli.lastRequest != nil)
	}

	srv.cfg.SeatGrantIDs = []string{g.GrantID}
	w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", g.Token, seatChatBody)
	if w.Code != http.StatusOK || cli.lastRequest == nil {
		t.Fatalf("listed mixed seat: status = %d, CLI called = %v; want 200 via the CLI; body=%s", w.Code, cli.lastRequest != nil, w.Body.String())
	}
	if cli.lastRequest.PureInference {
		t.Error("listed mixed seat: request marked PureInference")
	}
	if len(cli.lastRequest.Tools) == 0 && len(cli.lastRequest.ExternalTools) == 0 {
		t.Error("listed mixed seat: client tools were dropped")
	}
	root, err := srv.identityGrants.MintOrReuse(nodeRootSurface, []string{nodeRootScope}, time.Hour)
	if err != nil {
		t.Fatalf("mint node-root grant: %v", err)
	}
	if got, full := modelIDs(t, srv, g.Token), modelIDs(t, srv, root.Token); strings.Join(got, ",") != strings.Join(full, ",") {
		t.Errorf("listed mixed seat /v1/models = %v; want the full list %v", got, full)
	}

	st, _ := srv.seatGrantStatus()
	if st != (SeatGrantStatus{Listed: 1, Live: 1, Seats: 1, InferenceOnly: 0}) { // node-root is not listed
		t.Errorf("status = %+v; want listed 1, live 1, seats 1, inference_only 0", st)
	}
	var buf bytes.Buffer
	srv.warnSeatGrantsTo(slog.New(slog.NewTextHandler(&buf, nil)))
	if strings.Contains(buf.String(), "changes nothing") {
		t.Errorf("a listed mixed seat was warned as changing nothing: %s", buf.String())
	}
}

// A listed write or node-root grant is not marked as a seat: it was never
// pure, it still gets the kernel (CLI with tools), and the boot warning
// counts it as a listing that changes nothing.
func TestSeatGrant_ListedWriteAndRootNotMarked(t *testing.T) {
	t.Parallel()
	srv, cli, _ := seatServer(t)
	write, err := srv.identityGrants.MintOrReuse("seat-write", []string{ScopeInference, ScopeWrite}, time.Hour)
	if err != nil {
		t.Fatalf("mint write grant: %v", err)
	}
	root, err := srv.identityGrants.MintOrReuse(nodeRootSurface, []string{nodeRootScope}, time.Hour)
	if err != nil {
		t.Fatalf("mint node-root grant: %v", err)
	}
	srv.cfg.SeatGrantIDs = []string{write.GrantID, root.GrantID}

	for name, g := range map[string]*IdentityGrant{"write": write, "node-root": root} {
		if seatGrantFromContext(srv.withVerifiedGrant(context.Background(), g)) {
			t.Errorf("%s: listed grant marked as a seat", name)
		}
		cli.lastRequest = nil
		w := sendWithGrant(srv, http.MethodPost, "/v1/chat/completions", g.Token, seatChatBody)
		if w.Code != http.StatusOK || cli.lastRequest == nil || cli.lastRequest.PureInference {
			t.Errorf("%s: status = %d, CLI called = %v; want 200 via the CLI, not pure (unchanged); body=%s",
				name, w.Code, cli.lastRequest != nil, w.Body.String())
		}
	}

	st, _ := srv.seatGrantStatus()
	if st != (SeatGrantStatus{Listed: 2, Live: 2, Seats: 0, InferenceOnly: 0}) {
		t.Errorf("status = %+v; want listed 2, live 2, seats 0, inference_only 0", st)
	}
	var buf bytes.Buffer
	srv.warnSeatGrantsTo(slog.New(slog.NewTextHandler(&buf, nil)))
	if out := buf.String(); !strings.Contains(out, "hold write or node-root authority; listing them changes nothing") || !strings.Contains(out, "count=2") {
		t.Errorf("boot warning = %s; want the write/node-root warning with count=2", out)
	}
}
