// serve_stage_ui_native_doors_wiring_test.go — review round 1, S1 and S4:
// when the shared MCP server gets its stage backend, and when it must not.
package engine

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// serveInProcess runs Server.Serve on a loopback listener until the test ends
// and returns once the server answers /health (so Serve has already run
// startStageUI). Nothing but this process is started.
func serveInProcess(t *testing.T, s *Server) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
		<-done
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get("http://" + ln.Addr().String() + "/health")
		if err == nil {
			resp.Body.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not come up: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// S1: the stage backend is wired only by a stage_ui listener with native_doors
// on and upstream: none. A Server served with no stage_ui block, and one served
// with a proxying listener (the flag on or off), leave the shared MCP server's
// stage backend unwired; the one with the native listener wires it (positive
// control, so "unwired" above is not an artefact of the harness).
func TestStageBackend_ServeWiresOnlyForNativeNoUpstreamListener(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("python")) }))
	t.Cleanup(stub.Close)

	for _, tc := range []struct {
		name      string
		cfg       StageUIConfig
		wantWired bool
	}{
		{"empty config", StageUIConfig{}, false},
		{"proxying listener", StageUIConfig{Addr: "127.0.0.1:0", Upstream: stub.URL}, false},
		{"proxying listener, native_doors on", StageUIConfig{Addr: "127.0.0.1:0", Upstream: stub.URL, NativeDoors: true}, false},
		{"upstream none, native_doors off", StageUIConfig{Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone}, false},
		{"upstream none, native_doors on", StageUIConfig{Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone, NativeDoors: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t)
			if s.mcpServer == nil {
				t.Fatal("the test server has no MCP server")
			}
			s.cfg.StageUI = tc.cfg
			serveInProcess(t, s)
			if got := s.mcpServer.stageWiring().Load() != nil; got != tc.wantWired {
				t.Fatalf("stage backend wired = %v, want %v", got, tc.wantWired)
			}
		})
	}
}

// S4: the backend is wired only after the listener's config validated and it
// bound its port. A bad owned_prefixes list, an occupied port and an invalid
// address each leave the shared MCP server unwired; the same config with a
// good value wires it.
func TestStageBackend_NotWiredUntilListenerBound(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = occupied.Close() })

	start := func(t *testing.T, c StageUIConfig) *Server {
		t.Helper()
		f := newNativeFixtureWith(t, StageUIUpstreamNone, true, nil) // only for its stores
		// A fresh MCP server, not the fixture's (its listener already wired it).
		nuc := makeNucleus("Cog", "tester")
		s := &Server{cfg: f.s.cfg, mcpServer: NewMCPServer(f.s.cfg, nuc, NewProcess(f.s.cfg, nuc)),
			roomBoard: f.rooms, shareLinks: f.links, stageOwnership: f.own}
		s.cfg.StageUI = c
		s.startStageUI()
		t.Cleanup(s.stopStageUI)
		return s
	}
	base := StageUIConfig{Addr: "127.0.0.1:0", Upstream: StageUIUpstreamNone, NativeDoors: true, PublicHost: k5PublicHost}

	good := start(t, base)
	if good.mcpServer.stageWiring().Load() == nil || good.stageUISrv == nil {
		t.Fatal("control: a valid native listener was not wired and started")
	}

	badPrefix := base
	badPrefix.OwnedPrefixes = []string{"no-leading-slash", "/r/{key}/x"}
	if s := start(t, badPrefix); s.stageUISrv != nil || s.mcpServer.stageWiring().Load() != nil {
		t.Errorf("bad owned_prefixes: listener %v, wired %v; want neither", s.stageUISrv != nil, s.mcpServer.stageWiring().Load() != nil)
	}

	busy := base
	busy.Addr = occupied.Addr().String()
	if s := start(t, busy); s.stageUISrv != nil || s.mcpServer.stageWiring().Load() != nil {
		t.Errorf("bind failure: listener %v, wired %v; want neither", s.stageUISrv != nil, s.mcpServer.stageWiring().Load() != nil)
	}

	wild := base
	wild.Addr = "0.0.0.0:0"
	if s := start(t, wild); s.stageUISrv != nil || s.mcpServer.stageWiring().Load() != nil {
		t.Errorf("non-loopback address: listener %v, wired %v; want neither", s.stageUISrv != nil, s.mcpServer.stageWiring().Load() != nil)
	}
}
