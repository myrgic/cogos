package engine

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stageRelayFixture is an https upstream and a relay in front of it.
func stageRelayFixture(t *testing.T, upstream http.HandlerFunc) (*httptest.Server, *stageRelay, *url.URL) {
	t.Helper()
	up := httptest.NewTLSServer(upstream)
	t.Cleanup(up.Close)
	target, err := StageRelayConfig{Addr: "127.0.0.1:0", Upstream: up.URL}.target()
	if err != nil {
		t.Fatal(err)
	}
	r := &stageRelay{}
	front := httptest.NewServer(newStageRelayHandler(target, r, up.Client().Transport))
	t.Cleanup(front.Close)
	return front, r, target
}

func TestStageRelay_ForwardsMCPAsTheCaller(t *testing.T) {
	var got *http.Request
	var body string
	front, r, target := stageRelayFixture(t, func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		got, body = req, string(b)
		w.Header().Set("Mcp-Session-Id", "s-2")
		w.Header().Set("Set-Cookie", "a=b")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	req, _ := http.NewRequest(http.MethodPost, front.URL+"/mcp?x=1", strings.NewReader(`{"id":1}`))
	for k, v := range map[string]string{
		"Authorization": "Bearer theirs", "Content-Type": "application/json", "Mcp-Session-Id": "s-1",
		"Mcp-Protocol-Version": "2025-06-18", "Cookie": "c=d", "X-Forwarded-For": "1.2.3.4",
		"X-Cogos-Grant": "local-grant", "Cf-Connecting-Ip": "1.2.3.4",
	} {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	answer, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || string(answer) != `{"ok":true}` || res.Header.Get("Mcp-Session-Id") != "s-2" {
		t.Fatalf("answer: %d %q %v", res.StatusCode, answer, res.Header)
	}
	if res.Header.Get("Set-Cookie") != "" {
		t.Error("the upstream's cookie reached the caller")
	}
	if got.Host != target.Host || got.URL.Path != "/mcp" || got.URL.RawQuery != "x=1" || body != `{"id":1}` {
		t.Errorf("sent on: host %q url %q body %q", got.Host, got.URL, body)
	}
	for k, want := range map[string]string{
		"Authorization": "Bearer theirs", "Mcp-Session-Id": "s-1", "Mcp-Protocol-Version": "2025-06-18",
		"Cookie": "", "X-Forwarded-For": "", "X-Cogos-Grant": "", "Cf-Connecting-Ip": "",
	} {
		if v := got.Header.Get(k); v != want {
			t.Errorf("%s sent on as %q, want %q", k, v, want)
		}
	}
	if s := r.snapshot(); s.Forwarded != 1 || s.Failed != 0 || s.LastStatus != 200 || s.LastAt == "" {
		t.Errorf("status: %+v", s)
	}
}

func TestStageRelay_PassesTheSignInChallengeBack(t *testing.T) {
	const challenge = `Bearer resource_metadata="https://stage.example.com/.well-known/oauth-protected-resource"`
	front, _, _ := stageRelayFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", challenge)
		w.WriteHeader(http.StatusUnauthorized)
	})
	res, err := http.Post(front.URL+"/mcp", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 401 || res.Header.Get("WWW-Authenticate") != challenge {
		t.Fatalf("got %d %q", res.StatusCode, res.Header.Get("WWW-Authenticate"))
	}
}

func TestStageRelay_StreamsAsItArrives(t *testing.T) {
	release := make(chan struct{})
	front, _, _ := stageRelayFixture(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: 1\n\n")
		w.(http.Flusher).Flush()
		<-release
	})
	defer close(release)
	res, err := http.Get(front.URL + "/mcp")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	first := make([]byte, 9)
	if _, err := io.ReadFull(res.Body, first); err != nil || string(first) != "data: 1\n\n" {
		t.Fatalf("first event %q, %v", first, err)
	}
}

func TestStageRelay_Refusals(t *testing.T) {
	calls := 0
	front, _, _ := stageRelayFixture(t, func(http.ResponseWriter, *http.Request) { calls++ })
	for name, c := range map[string]struct {
		method, path, host string
		header             [2]string
		want               int
	}{
		"another path":      {"GET", "/v1/rooms", "", [2]string{}, 404},
		"below the path":    {"POST", "/mcp/x", "", [2]string{}, 404},
		"oauth path":        {"POST", "/oauth/token", "", [2]string{}, 404},
		"another method":    {"PUT", "/mcp", "", [2]string{}, 405},
		"rebound host":      {"POST", "/mcp", "evil.example", [2]string{}, 403},
		"a page's origin":   {"POST", "/mcp", "", [2]string{"Origin", "https://evil.example"}, 403},
		"a cross-site read": {"GET", "/mcp", "", [2]string{"Sec-Fetch-Site", "cross-site"}, 403},
	} {
		req, _ := http.NewRequest(c.method, front.URL+c.path, nil)
		if c.host != "" {
			req.Host = c.host
		}
		if c.header[0] != "" {
			req.Header.Set(c.header[0], c.header[1])
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != c.want {
			t.Errorf("%s: got %d, want %d", name, res.StatusCode, c.want)
		}
	}
	if calls != 0 {
		t.Errorf("%d refused requests reached the upstream", calls)
	}
}

func TestStageRelay_LargeBodyIsRefused(t *testing.T) {
	front, r, _ := stageRelayFixture(t, func(_ http.ResponseWriter, req *http.Request) { _, _ = io.Copy(io.Discard, req.Body) })
	res, err := http.Post(front.URL+"/mcp", "application/json", strings.NewReader(strings.Repeat("a", stageRelayMaxBody+1)))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusRequestEntityTooLarge || r.snapshot().Failed != 0 {
		t.Fatalf("got %d, status %+v", res.StatusCode, r.snapshot())
	}
}

func TestStageRelay_RedirectAndDeadUpstreamAnswer502(t *testing.T) {
	front, r, _ := stageRelayFixture(t, func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, "https://elsewhere.example/mcp", http.StatusTemporaryRedirect)
	})
	res, err := http.Post(front.URL+"/mcp", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != 502 || res.Header.Get("Location") != "" {
		t.Fatalf("redirect: got %d, Location %q", res.StatusCode, res.Header.Get("Location"))
	}
	dead := &url.URL{Scheme: "https", Host: "127.0.0.1:1"}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", strings.NewReader("{}"))
	newStageRelayHandler(dead, r, nil).ServeHTTP(w, req)
	if w.Code != 502 {
		t.Fatalf("dead upstream: got %d", w.Code)
	}
	if s := r.snapshot(); s.Failed != 2 || s.LastStatus != 502 {
		t.Errorf("status: %+v", s)
	}
}

func TestStageRelay_ConfigTarget(t *testing.T) {
	for _, c := range []struct {
		addr, upstream string
		ok             bool
	}{
		{"127.0.0.1:7875", "https://stage.example.com", true},
		{"[::1]:7875", "https://stage.example.com/", true},
		{"localhost:7875", "https://stage.example.com:8443", true},
		{"0.0.0.0:7875", "https://stage.example.com", false},
		{":7875", "https://stage.example.com", false},
		{"127.0.0.1", "https://stage.example.com", false},
		{"127.0.0.1:7875", "http://stage.example.com", false},
		{"127.0.0.1:7875", "https://stage.example.com/mcp", false},
		{"127.0.0.1:7875", "https://u:p@stage.example.com", false},
		{"127.0.0.1:7875", "", false},
	} {
		if _, err := (StageRelayConfig{Addr: c.addr, Upstream: c.upstream}).target(); (err == nil) != c.ok {
			t.Errorf("%q %q: err %v, want ok %v", c.addr, c.upstream, err, c.ok)
		} else if err != nil && strings.Contains(err.Error(), "u:p") {
			t.Errorf("the error repeats the credentials: %v", err)
		}
	}
}

func TestStageRelay_LoadsFromKernelYAMLAndIsOffByDefault(t *testing.T) {
	root := t.TempDir()
	conf := filepath.Join(root, ".cog", "config")
	if err := os.MkdirAll(conf, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(root, 0)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StageRelay != (StageRelayConfig{}) {
		t.Fatalf("on by default: %+v", cfg.StageRelay)
	}
	if err := os.WriteFile(filepath.Join(conf, "kernel.yaml"), []byte("stage_relay:\n  addr: 127.0.0.1:7875\n  upstream: https://stage.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err = LoadConfig(root, 0); err != nil {
		t.Fatal(err)
	}
	if want := (StageRelayConfig{Addr: "127.0.0.1:7875", Upstream: "https://stage.example.com"}); cfg.StageRelay != want {
		t.Fatalf("got %+v", cfg.StageRelay)
	}
}

func TestStageRelay_StartStopAndStatus(t *testing.T) {
	status := func(s *Server) stageRelayStatus {
		t.Helper()
		mux := http.NewServeMux()
		s.registerStageRelayRoutes(mux)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, stageRelayStatusPath, nil))
		var out stageRelayStatus
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
			t.Fatalf("status: %d %s %v", w.Code, w.Body, err)
		}
		return out
	}
	off := &Server{cfg: &Config{}}
	off.startStageRelay()
	if s := status(off); s != (stageRelayStatus{}) {
		t.Errorf("off: %+v", s)
	}
	bad := &Server{cfg: &Config{StageRelay: StageRelayConfig{Addr: "0.0.0.0:0", Upstream: "https://stage.example.com"}}}
	bad.startStageRelay()
	if s := status(bad); s.Enabled || !strings.Contains(s.Error, "loopback") {
		t.Errorf("bad: %+v", s)
	}
	on := &Server{cfg: &Config{StageRelay: StageRelayConfig{Addr: "127.0.0.1:0", Upstream: "https://stage.example.com"}}}
	on.startStageRelay()
	s := status(on)
	if !s.Enabled || s.Upstream != "https://stage.example.com" {
		t.Fatalf("on: %+v", s)
	}
	res, err := http.Get("http://" + s.Addr + "/other")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	on.stopStageRelay()
	if _, err := http.Get("http://" + s.Addr + "/other"); err == nil || status(on).Enabled {
		t.Error("the relay still answers after it was stopped")
	}
}
