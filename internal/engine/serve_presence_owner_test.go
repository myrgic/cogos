package engine

import (
	"net/http"
	"testing"
)

// Neither MCP extras nor a fork onto a live id can change who owns a row
// once the bus is replayed.
func TestSessionPresence_OwnerSurvivesMCPExtrasAndFork(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	a := mintScopedTestGrant(t, srv, "hook-a-fake", ScopeHook)
	write := mintScopedTestGrant(t, srv, "write-fake", ScopeWrite)
	ownerA := presenceOwner{Surface: "hook-a-fake"}
	replayOwner := func(id string) presenceOwner {
		t.Helper()
		reg := NewSessionRegistry()
		if err := ReplaySessionRegistry(srv.busSessions, reg); err != nil {
			t.Fatal(err)
		}
		row, _ := reg.Get(id)
		if row == nil {
			t.Fatalf("%s missing after replay", id)
		}
		return row.RegisteredBy
	}

	const viaMCP = "mcp-owned-sess-fake"
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", a, presenceBody(viaMCP)); w.Code != http.StatusOK {
		t.Fatalf("A register = %d %s", w.Code, w.Body.String())
	}
	mcpSrv := NewMCPServer(srv.cfg, &Nucleus{Name: "test"}, NewProcess(srv.cfg, &Nucleus{Name: "test"}))
	mcpSrv.SetSessionsBackend(srv.busSessions, srv.sessionRegistry, NewHandoffRegistry())
	if _, _, err := mcpSrv.toolRegisterSession(mcpTestCtx(t), nil, registerSessionInput{
		SessionID: viaMCP, Workspace: "/tmp/ws-fake", Role: "claude-code",
		Extras: map[string]interface{}{presencePayloadSurface: "hook-b-fake", presencePayloadActor: "actor-fake"},
	}); err != nil {
		t.Fatal(err)
	}
	// A kernel re-register over a live owned row keeps its owner.
	if row, _ := srv.sessionRegistry.Get(viaMCP); row == nil || row.RegisteredBy != ownerA {
		t.Errorf("MCP extras: live owner %+v, want %+v", row, ownerA)
	}
	if got := replayOwner(viaMCP); got != ownerA {
		t.Errorf("MCP extras: replayed owner %+v, want %+v", got, ownerA)
	}
	if row, _ := srv.sessionRegistry.Get(viaMCP); row != nil && (row.Extras[presencePayloadSurface] != nil || row.Extras[presencePayloadActor] != nil) {
		t.Error("MCP extras: the owner keys stayed in the row's extras")
	}

	const parent, child = "fork-parent-sess-fake", "fork-child-sess-fake"
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", write, presenceBody(parent)); w.Code != http.StatusOK {
		t.Fatalf("parent register = %d %s", w.Code, w.Body.String())
	}
	if w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/register", a, presenceBody(child)); w.Code != http.StatusOK {
		t.Fatalf("A register child = %d %s", w.Code, w.Body.String())
	}
	w := sendWithGrant(srv, http.MethodPost, "/v1/sessions/"+parent+"/fork", write, `{"child_session_id":"`+child+`"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("fork = %d %s", w.Code, w.Body.String())
	}
	if row, _ := srv.sessionRegistry.Get(child); row == nil || row.RegisteredBy != ownerA {
		t.Fatalf("fork: live owner %+v, want %+v", row, ownerA)
	}
	if got := replayOwner(child); got != ownerA {
		t.Errorf("fork: replayed owner %+v, want %+v", got, ownerA)
	}
}
