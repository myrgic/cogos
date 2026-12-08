package unifi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const testKey = "test-key-not-a-secret"

func writeConfig(t *testing.T, root, body string) {
	t.Helper()
	p := ConfigPath(root)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fakeConsole serves the Integration API paths the tools use and records
// every method and path it sees.
func fakeConsole(t *testing.T) (*httptest.Server, *[]string, *atomic.Int32) {
	t.Helper()
	var seen []string
	var bad atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		if r.Method != http.MethodGet {
			bad.Add(1)
		}
		if r.Header.Get("X-API-KEY") != testKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, basePath)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case p == "/v1/info":
			_, _ = w.Write([]byte(`{"applicationVersion":"10.1.68"}`))
		case p == "/v1/sites":
			_, _ = w.Write([]byte(`{"offset":0,"limit":200,"count":1,"totalCount":1,"data":[{"id":"site-uuid-1","internalReference":"default","name":"Default"}]}`))
		case p == "/v1/sites/site-uuid-1/wifi/broadcasts":
			_, _ = w.Write([]byte(`{"data":[{"name":"Holonet","securityConfiguration":{"type":"WPA2","passphrase":"hunter2hunter2"}}]}`))
		case p == "/v1/sites/site-uuid-1/devices":
			_, _ = w.Write([]byte(`{"data":[{"id":"dev-1","model":"UCG-Max"},{"id":"dev-2","model":"U7-Pro"}],"echo":"` + r.URL.RawQuery + `"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return srv, &seen, &bad
}

func pinFor(srv *httptest.Server) string {
	sum := sha256.Sum256(srv.Certificate().Raw)
	return hex.EncodeToString(sum[:])
}

func setup(t *testing.T, srv *httptest.Server, pin string) *Provider {
	t.Helper()
	root := t.TempDir()
	u, _ := url.Parse(srv.URL)
	writeConfig(t, root, "host: "+u.Host+"\ntls_fingerprint_sha256: "+pin+"\n")
	t.Setenv("UNIFI_API_KEY", testKey)
	p := NewProvider()
	p.SetWorkspace(root)
	return p
}

func callTool(t *testing.T, p *Provider, name string, args map[string]any) (string, bool) {
	t.Helper()
	ctx := context.Background()
	server := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, nil)
	RegisterTools(server, nil, p, 0)
	ct, st := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "0"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	return res.Content[0].(*mcp.TextContent).Text, res.IsError
}

func TestAllowlistRejectsWritesAndUnknownPaths(t *testing.T) {
	for _, p := range []string{
		"/v1/sites/s/devices/d/actions",
		"/v1/sites/s/clients/c/actions",
		"/v1/sites/s/hotspot/vouchers",
		"/v1/sites/s/../sites",
		"/v1/sites/s//devices",
		"/v1/sites/s/devices/d/interfaces/ports/1/actions",
		"/api/s/default/cmd/devmgr",
	} {
		if PathAllowed(p) {
			t.Errorf("PathAllowed(%q) = true, want false", p)
		}
	}
	for _, p := range []string{"/v1/info", "/v1/sites", "/v1/sites/s/devices/d/statistics/latest", "/v1/sites/s/firewall/policies"} {
		if !PathAllowed(p) {
			t.Errorf("PathAllowed(%q) = false, want true", p)
		}
	}
}

func TestClientRefusesBeforeSending(t *testing.T) {
	srv, seen, _ := fakeConsole(t)
	p := setup(t, srv, pinFor(srv))
	c, _, err := p.get()
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Get(context.Background(), "/v1/sites/x/devices/y/actions", nil)
	if !errors.Is(err, ErrNotAllowed) {
		t.Fatalf("want ErrNotAllowed, got %v", err)
	}
	if _, err := c.Get(context.Background(), "/v1/sites", url.Values{"method": {"POST"}}); err == nil {
		t.Fatal("unknown query parameter was forwarded")
	}
	if len(*seen) != 0 {
		t.Fatalf("console was contacted: %v", *seen)
	}
}

func TestWifiPassphraseRedactedAndGETOnly(t *testing.T) {
	srv, seen, bad := fakeConsole(t)
	p := setup(t, srv, pinFor(srv))
	text, isErr := callTool(t, p, "cog_unifi_wifi", nil)
	if isErr {
		t.Fatalf("tool error: %s", text)
	}
	if strings.Contains(text, "hunter2") {
		t.Fatal("passphrase leaked in tool output")
	}
	if !strings.Contains(text, Redacted) || !strings.Contains(text, "Holonet") {
		t.Fatalf("unexpected output: %s", text)
	}
	if bad.Load() != 0 {
		t.Fatalf("non-GET request sent: %v", *seen)
	}
}

func TestDevicesPaginationForwarded(t *testing.T) {
	srv, _, _ := fakeConsole(t)
	p := setup(t, srv, pinFor(srv))
	text, isErr := callTool(t, p, "cog_unifi_devices", map[string]any{"limit": 500, "offset": 2})
	if isErr {
		t.Fatalf("tool error: %s", text)
	}
	if !strings.Contains(text, "U7-Pro") || !strings.Contains(text, "limit=200") || !strings.Contains(text, "offset=2") {
		t.Fatalf("unexpected output: %s", text)
	}
}

func TestPinMismatchRefusesConnection(t *testing.T) {
	srv, seen, _ := fakeConsole(t)
	p := setup(t, srv, strings.Repeat("ab", 32))
	text, isErr := callTool(t, p, "cog_unifi_devices", nil)
	if !isErr || !strings.Contains(text, "does not match pinned") {
		t.Fatalf("want pin mismatch error, got %q", text)
	}
	if len(*seen) != 0 {
		t.Fatalf("request reached console despite pin mismatch: %v", *seen)
	}
}

func TestStatusReportsFingerprintNotKey(t *testing.T) {
	srv, _, _ := fakeConsole(t)
	p := setup(t, srv, pinFor(srv))
	text, isErr := callTool(t, p, "cog_unifi_status", nil)
	if isErr {
		t.Fatalf("tool error: %s", text)
	}
	if strings.Contains(text, testKey) {
		t.Fatal("API key leaked in status output")
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	if out["api_ok"] != true || out["tls_pin_matches"] != true {
		t.Fatalf("unexpected status: %s", text)
	}
	if !strings.Contains(text, Fingerprint(testKey)) {
		t.Fatalf("fingerprint missing: %s", text)
	}
}

func TestLiteralKeyInConfigRefused(t *testing.T) {
	root := t.TempDir()
	writeConfig(t, root, "host: 10.0.0.1\napi_key: abc\n")
	if _, err := LoadConfig(root); err == nil || !strings.Contains(err.Error(), "literal api_key") {
		t.Fatalf("want literal key refusal, got %v", err)
	}
}

func TestHostMustBeBare(t *testing.T) {
	root := t.TempDir()
	writeConfig(t, root, "host: https://10.0.0.1/evil\n")
	if _, err := LoadConfig(root); err == nil {
		t.Fatal("URL host accepted")
	}
}

func TestKeyCommandErrorDoesNotEchoStdout(t *testing.T) {
	root := t.TempDir()
	t.Setenv("UNIFI_API_KEY", "")
	cfg := &Config{Host: "h", APIKeyCommand: []string{"sh", "-c", "echo leaked-value; exit 3"}, root: root}
	_, err := cfg.resolveAPIKey(context.Background())
	if err == nil || strings.Contains(err.Error(), "leaked-value") {
		t.Fatalf("want error without stdout, got %v", err)
	}
}

func TestRedactNested(t *testing.T) {
	in := map[string]any{"a": []any{map[string]any{"x_passphrase": "p", "radiusSecret": "s", "keyCount": 3, "name": "n"}}}
	out := Redact(in).(map[string]any)["a"].([]any)[0].(map[string]any)
	if out["x_passphrase"] != Redacted || out["radiusSecret"] != Redacted || out["keyCount"] != 3 || out["name"] != "n" {
		t.Fatalf("redaction wrong: %v", out)
	}
}

func TestUnconfiguredStatus(t *testing.T) {
	p := NewProvider()
	p.SetWorkspace(t.TempDir())
	text, isErr := callTool(t, p, "cog_unifi_status", nil)
	if isErr || !strings.Contains(text, `"configured": false`) {
		t.Fatalf("unexpected: %s", text)
	}
}

func serveHTTP(t *testing.T, p *Provider, auth Authorizer, target string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/unifi/{kind}", HTTPHandler(p, auth))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

func TestHTTPRefusesWithoutAuthBeforeContactingConsole(t *testing.T) {
	srv, seen, _ := fakeConsole(t)
	p := setup(t, srv, pinFor(srv))
	for _, auth := range []Authorizer{nil, func(*http.Request) bool { return false }} {
		rec := serveHTTP(t, p, auth, "/v1/unifi/devices")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	}
	if len(*seen) != 0 {
		t.Fatalf("console contacted without auth: %v", *seen)
	}
}

func TestHTTPDevicesAndUnknownKind(t *testing.T) {
	srv, _, bad := fakeConsole(t)
	p := setup(t, srv, pinFor(srv))
	allow := func(*http.Request) bool { return true }
	rec := serveHTTP(t, p, allow, "/v1/unifi/devices?limit=999&offset=1")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "U7-Pro") || !strings.Contains(rec.Body.String(), "limit=200") {
		t.Fatalf("devices: %d %s", rec.Code, rec.Body.String())
	}
	if rec := serveHTTP(t, p, allow, "/v1/unifi/wifi"); rec.Code != http.StatusNotFound {
		t.Fatalf("wifi via HTTP: status %d, want 404", rec.Code)
	}
	if rec := serveHTTP(t, p, allow, "/v1/unifi/clients?limit=-1"); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad limit: status %d, want 400", rec.Code)
	}
	if bad.Load() != 0 {
		t.Fatal("non-GET request reached console")
	}
}

func TestHTTPUnconfigured503(t *testing.T) {
	p := NewProvider()
	p.SetWorkspace(t.TempDir())
	rec := serveHTTP(t, p, func(*http.Request) bool { return true }, "/v1/unifi/clients")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"configured":false`) {
		t.Fatalf("unconfigured: %d %s", rec.Code, rec.Body.String())
	}
}
