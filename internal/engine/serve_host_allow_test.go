package engine

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newHostAllowTestServer builds a Server whose only allowed names are the
// given ones (no example.com, unlike makeConfig's default).
func newHostAllowTestServer(t *testing.T, allowed ...string) *Server {
	t.Helper()
	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	cfg.AllowedHosts = allowed
	cfg.Mod3URL = "http://localhost:7860"
	nucleus := makeNucleus("Test", "unit-tester")
	return NewServer(cfg, nucleus, NewProcess(cfg, nucleus))
}

func hostAllowDo(t *testing.T, srv *Server, method, path, host string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Host = host
	req.RemoteAddr = "127.0.0.1:9999"
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

// TestHostAllow_RebindingHostRefused is the DNS-rebinding regression test. A
// page on a rebound name reaches the kernel as a same-origin request, so it
// sends Host: <that name> and possibly no Origin at all. Before the allowlist
// the kernel answered it like any loopback call; now it gets 421 before CORS,
// grant auth or the handler run, on every route family, preflight included.
func TestHostAllow_RebindingHostRefused(t *testing.T) {
	t.Parallel()
	srv := newHostAllowTestServer(t, "kernel.example.internal")

	for _, tc := range []struct {
		method, path string
		hdr          map[string]string
	}{
		{http.MethodGet, "/health", nil},
		{http.MethodGet, "/v1/ledger", nil},
		{http.MethodGet, "/v1/conversation", map[string]string{"Origin": "http://rebind.example.com:6931"}},
		{http.MethodPost, "/v1/identity/grants/current", map[string]string{"X-Cogos-Grant": "fake-grant-token"}},
		{http.MethodOptions, "/v1/ledger", map[string]string{"Origin": "http://rebind.example.com:6931", "Access-Control-Request-Method": "GET"}},
		{http.MethodGet, "/debug/vars", nil},
		{http.MethodGet, "/", nil},
	} {
		for _, host := range []string{
			"rebind.example.com:6931",
			"rebind.example.com",
			"localhost.rebind.example.com",
			"127.0.0.1.rebind.example.com:6931",
			"sub.localhost",                        // .localhost names are not allowed by default
			"kernel.example.internal.evil.example", // listed name as a prefix only
		} {
			w := hostAllowDo(t, srv, tc.method, tc.path, host, tc.hdr)
			if w.Code != http.StatusMisdirectedRequest {
				t.Errorf("%s %s Host=%q: status %d; want 421", tc.method, tc.path, host, w.Code)
			}
			for _, h := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials", "Access-Control-Allow-Methods"} {
				if got := w.Header().Get(h); got != "" {
					t.Errorf("%s %s Host=%q: %s = %q; want none (refused before CORS)", tc.method, tc.path, host, h, got)
				}
			}
			if strings.Contains(w.Body.String(), host) {
				t.Errorf("%s %s Host=%q: refusal body reflects the Host", tc.method, tc.path, host)
			}
		}
	}
}

// TestHostAllow_LoopbackAndLiteralsPass pins what is always answered: IP
// literals (v4 and v6, any port) and localhost, in the spellings clients send.
func TestHostAllow_LoopbackAndLiteralsPass(t *testing.T) {
	t.Parallel()
	srv := newHostAllowTestServer(t)

	for _, host := range []string{
		"127.0.0.1",
		"127.0.0.1:6931",
		"127.0.0.1:65535",
		"127.1.2.3:6931",
		"localhost",
		"localhost:6931",
		"LOCALHOST:6931",
		"localhost.:6931",
		"localhost.",
		"[::1]",
		"[::1]:6931",
		"[0:0:0:0:0:0:0:1]:6931",
		"[::ffff:127.0.0.1]:6931",
		"192.0.2.10:6931",  // LAN/pod literal: not rebindable
		"[2001:db8::1]:80", // v6 literal
		"",                 // HTTP/1.0 with no Host
	} {
		w := hostAllowDo(t, srv, http.MethodGet, "/health", host, nil)
		if w.Code == http.StatusMisdirectedRequest {
			t.Errorf("Host=%q: got 421; want it answered", host)
		}
	}
}

// TestHostAllow_ConfiguredHostPasses covers allowed_hosts: listed names pass
// in any case, with or without a port or trailing dot, and only those names.
func TestHostAllow_ConfiguredHostPasses(t *testing.T) {
	t.Parallel()
	srv := newHostAllowTestServer(t, "Kernel.Example.Internal.", "svc-kernel:6931", " ", "bad host/x")

	pass := []string{
		"kernel.example.internal",
		"kernel.example.internal:6931",
		"KERNEL.EXAMPLE.INTERNAL:6931",
		"kernel.example.internal.",
		"kernel.example.internal.:443",
		"svc-kernel",
		"svc-kernel:7000",
	}
	for _, host := range pass {
		w := hostAllowDo(t, srv, http.MethodGet, "/health", host, nil)
		if w.Code == http.StatusMisdirectedRequest {
			t.Errorf("Host=%q: got 421; want it answered (listed)", host)
		}
	}
	refuse := []string{
		"example.internal",
		"other.example.internal",
		"kernel.example.internal..",
		"svc-kernel2",
		"bad host",
	}
	for _, host := range refuse {
		w := hostAllowDo(t, srv, http.MethodGet, "/health", host, nil)
		if w.Code != http.StatusMisdirectedRequest {
			t.Errorf("Host=%q: status %d; want 421 (not listed)", host, w.Code)
		}
	}
}

// TestHostAllow_MalformedHostRefused: anything that is not host[:port] with a
// numeric port is refused, never guessed at.
func TestHostAllow_MalformedHostRefused(t *testing.T) {
	t.Parallel()
	srv := newHostAllowTestServer(t)

	for _, host := range []string{
		"::1",              // unbracketed v6
		"::1:6931",         // unbracketed v6 with port
		"[::1",             // unclosed bracket
		"[::1]x",           // junk after bracket
		"[::1]:",           // empty port
		"[::1]:abc",        // non-numeric port
		"[127.0.0.1]:6931", // bracketed v4
		"[localhost]:6931", // bracketed name
		"localhost:",       // empty port
		"localhost:69310",  // out of range
		"localhost:6931:1", // two ports
		"user@localhost",   // userinfo
		"localhost/path",   // path
		".localhost",       // leading dot
		"local host",       // space
		"[fe80::1%25eth0]", // zone
		":6931",            // port only
	} {
		w := hostAllowDo(t, srv, http.MethodGet, "/health", host, nil)
		if w.Code != http.StatusMisdirectedRequest {
			t.Errorf("Host=%q: status %d; want 421 (malformed)", host, w.Code)
		}
	}
}

// TestHostAllow_RealListener drives a real TCP listener with a forged Host,
// the shape a rebinding browser produces, to pin that the gate is on the
// chain the listener serves and not only on what tests call.
func TestHostAllow_RealListener(t *testing.T) {
	t.Parallel()
	srv := newHostAllowTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	req, err := http.NewRequest(http.MethodGet, ts.URL+"/health", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "rebind.example.com:6931"
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("forged Host: status %d; want 421", resp.StatusCode)
	}

	resp, err = ts.Client().Get(ts.URL + "/health") // Host 127.0.0.1:<port>
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("loopback Host: status %d; want 200", resp.StatusCode)
	}
}

// TestHostAllow_ServerChainMatchesHandler pins that the http.Server the
// kernel listens with serves the same gated chain Handler() returns.
func TestHostAllow_ServerChainMatchesHandler(t *testing.T) {
	t.Parallel()
	srv := newHostAllowTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	req.Host = "rebind.example.com"
	w := httptest.NewRecorder()
	srv.srv.Handler.ServeHTTP(w, req)
	if w.Code != http.StatusMisdirectedRequest {
		t.Fatalf("listener handler: status %d; want 421", w.Code)
	}
}

// TestCORS_StarNeverCarriesCredentials sweeps origins and route tiers: any
// response whose Allow-Origin is "*" must not also say credentials.
func TestCORS_StarNeverCarriesCredentials(t *testing.T) {
	t.Parallel()
	srv := newHostAllowTestServer(t)

	for _, path := range []string{"/v1/manifest", "/health", "/v1/vitals", "/v1/ledger", "/v1/rooms"} {
		for _, origin := range []string{"http://evil.example.com", "http://localhost:5173", "null", "http://127.0.0.1:1"} {
			for _, method := range []string{http.MethodGet, http.MethodOptions} {
				w := hostAllowDo(t, srv, method, path, "127.0.0.1:6931", map[string]string{
					"Origin": origin, "Access-Control-Request-Method": "GET",
				})
				ao := w.Header().Get("Access-Control-Allow-Origin")
				ac := w.Header().Get("Access-Control-Allow-Credentials")
				if ao == "*" && ac != "" {
					t.Errorf("%s %s from %s: Allow-Origin * with Allow-Credentials %q", method, path, origin, ac)
				}
				if ao != "" && ao != "*" {
					t.Errorf("%s %s from %s: Allow-Origin = %q; an untrusted origin must never be echoed", method, path, origin, ao)
				}
			}
		}
	}
}

// TestHostAllow_SplitHostHeader unit-tests the normalizer.
func TestHostAllow_SplitHostHeader(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in, host, port string
		ok             bool
	}{
		{"Example.COM:80", "example.com", "80", true},
		{"example.com.", "example.com", "", true},
		{"[::1]:6931", "::1", "6931", true},
		{"[::1]", "::1", "", true},
		{"127.0.0.1", "127.0.0.1", "", true},
		{"svc_kernel:1", "svc_kernel", "1", true},
		{"", "", "", true},
		{"::1", "", "", false},
		{"a..b", "", "", false},
		{"a b", "", "", false},
	} {
		h, p, ok := splitHostHeader(tc.in)
		if h != tc.host || p != tc.port || ok != tc.ok {
			t.Errorf("splitHostHeader(%q) = %q, %q, %v; want %q, %q, %v", tc.in, h, p, ok, tc.host, tc.port, tc.ok)
		}
	}
}
