package engine

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// A whsec_ secret of 32 bytes.
var testEventsSecret = "whsec_" + base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

const testEventsCallback = "https://hooks.example.test/mcp/events/cb?token=abc"

// fakeEventsCallback is the client's webhook endpoint: it answers the signed
// challenge, records every event and checks every signature.
type fakeEventsCallback struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	events []map[string]any
	hdrs   []http.Header
	status int // answer for events (default 200)
	hits   int
	badSig int
	echo   func(challenge string) string // verification answer (default: echo)
}

func newFakeEventsCallback(t *testing.T) *fakeEventsCallback {
	f := &fakeEventsCallback{t: t, status: 200}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.hits++
		key, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(testEventsSecret, "whsec_"))
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(r.Header.Get("webhook-id") + "." + r.Header.Get("webhook-timestamp") + "."))
		mac.Write(body)
		if r.Header.Get("webhook-signature") != "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)) {
			f.badSig++
		}
		var obj map[string]any
		_ = json.Unmarshal(body, &obj)
		if obj["type"] == "verification" {
			c, _ := obj["challenge"].(string)
			if f.echo != nil {
				c = f.echo(c)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"challenge": c})
			return
		}
		f.events = append(f.events, obj)
		f.hdrs = append(f.hdrs, r.Header.Clone())
		w.WriteHeader(f.status)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// wire points the service's callback client at the fake: every host resolves
// to a public address and every dial goes to the test server.
func (f *fakeEventsCallback) wire(e *stageMCPEvents) {
	pool := x509.NewCertPool()
	pool.AddCert(f.srv.Certificate())
	addr := f.srv.Listener.Addr().String()
	e.cfg.lookup = func(context.Context, string) ([]net.IP, error) { return []net.IP{net.ParseIP("93.184.216.40")}, nil }
	e.cfg.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	e.cfg.tlsConfig = f.srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	e.cfg.tlsConfig.RootCAs = pool
	// httptest's certificate names example.com.
	e.cfg.tlsConfig.InsecureSkipVerify = false
	e.cfg.sleep = func(context.Context, time.Duration) {}
}

func (f *fakeEventsCallback) snapshot() (hits int, events []map[string]any, bad int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits, append([]map[string]any(nil), f.events...), f.badSig
}

var dotPrincipal = stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthDotClient, GrantID: "g-dot"}

func newTestEvents(t *testing.T, reach map[string]bool) (*stageMCPEvents, *fakeEventsCallback) {
	t.Helper()
	e := newStageMCPEvents(stageMCPEventsConfig{
		Path:         filepath.Join(t.TempDir(), "mcp_events.json"),
		Reach:        func(origin, room string) bool { return reach[origin+"|"+room] },
		PythonRoomOf: func(k string) (string, bool) { return strings.TrimPrefix(k, "k-"), strings.HasPrefix(k, "k-") },
	})
	f := newFakeEventsCallback(t)
	f.wire(e)
	return e, f
}

// callbackURL is the callback under the name the test certificate carries.
func (f *fakeEventsCallback) callbackURL() string {
	return "https://example.com/mcp/events/cb?token=abc"
}

func subParams(t *testing.T, args map[string]any, url string) json.RawMessage {
	t.Helper()
	b, _ := json.Marshal(map[string]any{
		"name": stageEventRoomCogMessage, "arguments": args,
		"delivery": map[string]any{"mode": "webhook", "url": url, "secret": testEventsSecret},
	})
	return b
}

func TestStageEventsSubscribeVerifyDeliver(t *testing.T) {
	e, f := newTestEvents(t, map[string]bool{stageOAuthDotClient + "|e354e6": true})
	res, err := e.subscribe(context.Background(), dotPrincipal, subParams(t, map[string]any{}, f.callbackURL()))
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	id, _ := res["id"].(string)
	if !strings.HasPrefix(id, "sub_") || len(id) != 36 || res["refreshBefore"] == nil {
		t.Fatalf("result %v", res)
	}
	if hits, _, bad := f.snapshot(); hits != 1 || bad != 0 {
		t.Fatalf("verification hits=%d badSig=%d", hits, bad)
	}

	// A machine turn wakes nobody; a person turn wakes once.
	e.OnReply("k-e354e6", "heartbeat says hi", "heartbeat")
	e.OnReply("k-e354e6", "   ", "connector")
	e.OnReply("k-other", "wrong room", "connector")
	e.OnReply("k-e354e6", "Hello Dot", "connector")
	e.wait()
	hits, evs, bad := f.snapshot()
	if hits != 2 || len(evs) != 1 || bad != 0 {
		t.Fatalf("hits=%d events=%d badSig=%d", hits, len(evs), bad)
	}
	ev := evs[0]
	data, _ := ev["data"].(map[string]any)
	if ev["name"] != stageEventRoomCogMessage || data["room"] != "e354e6" || data["recipient"] != stageOAuthDotClient || data["text"] != "Hello Dot" {
		t.Fatalf("event %v", ev)
	}
	if data["event_id"] != ev["eventId"] || f.hdrs[0].Get("webhook-id") != ev["eventId"] || f.hdrs[0].Get("X-MCP-Subscription-Id") != id {
		t.Fatalf("ids: %v / %v", ev, f.hdrs[0])
	}

	// A re-subscribe with the same secret inside 6 h is not verified again.
	if _, err := e.subscribe(context.Background(), dotPrincipal, subParams(t, nil, f.callbackURL())); err != nil {
		t.Fatal(err)
	}
	if hits, _, _ := f.snapshot(); hits != 2 {
		t.Fatalf("re-subscribe re-verified: hits=%d", hits)
	}

	// Persisted 0600 and reloaded by a fresh service.
	fi, serr := os.Stat(e.cfg.Path)
	if serr != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("store file: %v %v", fi, serr)
	}
	e2 := newStageMCPEvents(e.cfg)
	if len(e2.subs) != 1 || e2.subs[id] == nil {
		t.Fatalf("reload: %v", e2.subs)
	}

	// Unsubscribe removes it; the next reply wakes nobody.
	if _, err := e.unsubscribe(dotPrincipal, subParams(t, map[string]any{"room": "e354e6"}, f.callbackURL())); err != nil {
		t.Fatal(err)
	}
	e.OnReply("k-e354e6", "after", "pad")
	e.wait()
	if _, evs, _ := f.snapshot(); len(evs) != 1 {
		t.Fatalf("delivered after unsubscribe: %d", len(evs))
	}
}

func TestStageEventsRefusals(t *testing.T) {
	e, f := newTestEvents(t, map[string]bool{stageOAuthDotClient + "|e354e6": true})
	ctx := context.Background()
	cases := []struct {
		name   string
		p      stageOAuthPrincipal
		params json.RawMessage
		code   int
		reason string
	}{
		{"unregistered client", stageOAuthPrincipal{Actor: oauthActor, ClientID: "https://evil.example/c.json"}, subParams(t, nil, f.callbackURL()), stageEventsErrForbidden, "not_registered"},
		{"other actor", stageOAuthPrincipal{Actor: "mallory", ClientID: stageOAuthDotClient}, subParams(t, nil, f.callbackURL()), stageEventsErrForbidden, "not_registered"},
		{"unreachable room", dotPrincipal, subParams(t, map[string]any{"room": "9753c7"}, f.callbackURL()), stageEventsErrForbidden, "room_not_reachable"},
		{"other recipient", dotPrincipal, subParams(t, map[string]any{"recipient": stageOAuthDuetClient}, f.callbackURL()), stageEventsErrInvalidParams, "recipient_not_allowed"},
		{"extra argument", dotPrincipal, subParams(t, map[string]any{"x": 1}, f.callbackURL()), stageEventsErrInvalidParams, "invalid_arguments"},
		{"bad room id", dotPrincipal, subParams(t, map[string]any{"room": "../x"}, f.callbackURL()), stageEventsErrInvalidParams, "invalid_arguments"},
		{"http callback", dotPrincipal, subParams(t, nil, "http://example.com/cb"), stageEventsErrInvalidParams, "invalid_callback_url"},
		{"ip literal", dotPrincipal, subParams(t, nil, "https://93.184.216.40/cb"), stageEventsErrInvalidParams, "invalid_callback_url"},
		{"other port", dotPrincipal, subParams(t, nil, "https://example.com:8443/cb"), stageEventsErrInvalidParams, "invalid_callback_url"},
		{"credentials", dotPrincipal, subParams(t, nil, "https://u:p@example.com/cb"), stageEventsErrInvalidParams, "invalid_callback_url"},
		{"unknown event", dotPrincipal, json.RawMessage(`{"name":"home.cog_dot_message","arguments":{},"delivery":{"mode":"webhook","url":"https://example.com/cb","secret":"` + testEventsSecret + `"}}`), stageEventsErrInvalidParams, "unknown_event"},
		{"bad secret", dotPrincipal, json.RawMessage(`{"name":"room.cog_message","delivery":{"mode":"webhook","url":"https://example.com/cb","secret":"whsec_c2hvcnQ="}}`), stageEventsErrInvalidParams, "invalid_secret"},
		{"not webhook", dotPrincipal, json.RawMessage(`{"name":"room.cog_message","delivery":{"mode":"poll"}}`), stageEventsErrInvalidParams, "invalid_delivery"},
		{"bad ttl", dotPrincipal, json.RawMessage(`{"name":"room.cog_message","ttlMs":-5,"delivery":{"mode":"webhook","url":"https://example.com/cb","secret":"` + testEventsSecret + `"}}`), stageEventsErrInvalidParams, "invalid_ttl"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := e.subscribe(ctx, tc.p, tc.params)
			if err == nil || err.code != tc.code || err.reason != tc.reason {
				t.Fatalf("got %+v, want %d %s", err, tc.code, tc.reason)
			}
		})
	}
	if hits, _, _ := f.snapshot(); hits != 0 {
		t.Fatalf("a refused subscribe reached the callback %d times", hits)
	}

	// A callback that resolves to a private address is blocked before any dial.
	e.cfg.lookup = func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.40"), net.ParseIP("169.254.169.254")}, nil
	}
	if _, err := e.subscribe(ctx, dotPrincipal, subParams(t, nil, f.callbackURL())); err == nil || err.reason != "callback_url_blocked" {
		t.Fatalf("private resolve: %+v", err)
	}
	// A wrong challenge echo never activates.
	f.wire(e)
	f.echo = func(string) string { return "nope" }
	if _, err := e.subscribe(ctx, dotPrincipal, subParams(t, nil, f.callbackURL())); err == nil || err.code != stageEventsErrCallback || err.reason != "challenge_failed" {
		t.Fatalf("bad echo: %+v", err)
	}
	if len(e.subs) != 0 {
		t.Fatalf("a failed verification stored %d subscriptions", len(e.subs))
	}
}

func TestStageEventsPublicIP(t *testing.T) {
	for _, s := range []string{"10.0.0.1", "127.0.0.1", "169.254.169.254", "100.64.1.1", "192.168.1.1", "::1", "fe80::1",
		"fc00::1", "::ffff:10.0.0.1", "2002:0a00:0001::1", "64:ff9b::a00:1", "2001:db8::1", "0.0.0.0", "224.0.0.1"} {
		if stageEventsPublicIP(net.ParseIP(s)) {
			t.Errorf("%s counted public", s)
		}
	}
	for _, s := range []string{"93.184.216.34", "8.8.8.8", "2606:4700::1111"} {
		if !stageEventsPublicIP(net.ParseIP(s)) {
			t.Errorf("%s counted non-public", s)
		}
	}
}

func TestStageEventsCapAndReachAtFireTime(t *testing.T) {
	reach := map[string]bool{stageOAuthDotClient + "|e354e6": true}
	e, f := newTestEvents(t, reach)
	if _, err := e.subscribe(context.Background(), dotPrincipal, subParams(t, nil, f.callbackURL())); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < stageEventsSubCap+5; i++ {
		e.OnReply("k-e354e6", "reply "+strconv.Itoa(i), "pad")
	}
	e.wait()
	if _, evs, _ := f.snapshot(); len(evs) != stageEventsSubCap {
		t.Fatalf("delivered %d, want the cap %d", len(evs), stageEventsSubCap)
	}
	// The window moves on: an hour later it delivers again, unless the room
	// is no longer reachable.
	later := time.Now().Add(stageEventsSubWindow + time.Minute)
	e.cfg.now = func() time.Time { return later }
	reach[stageOAuthDotClient+"|e354e6"] = false
	e.OnReply("k-e354e6", "unreachable now", "pad")
	e.wait()
	if _, evs, _ := f.snapshot(); len(evs) != stageEventsSubCap {
		t.Fatalf("delivered to a room the client can no longer reach")
	}
	reach[stageOAuthDotClient+"|e354e6"] = true
	e.OnReply("k-e354e6", "reachable again", "pad")
	e.wait()
	if _, evs, _ := f.snapshot(); len(evs) != stageEventsSubCap+1 {
		t.Fatalf("window did not reopen")
	}
	// Past its TTL a subscription wakes nobody.
	e.cfg.now = func() time.Time { return time.Now().Add(stageEventsDefaultTTL + time.Hour) }
	e.OnReply("k-e354e6", "expired", "pad")
	e.wait()
	if _, evs, _ := f.snapshot(); len(evs) != stageEventsSubCap+1 {
		t.Fatalf("an expired subscription was delivered")
	}
}

func TestStageEventsDeliveryRetries(t *testing.T) {
	e, f := newTestEvents(t, map[string]bool{stageOAuthDotClient + "|e354e6": true})
	if _, err := e.subscribe(context.Background(), dotPrincipal, subParams(t, nil, f.callbackURL())); err != nil {
		t.Fatal(err)
	}
	sub := e.activeLocked(time.Now().UnixMilli())[0]
	for _, tc := range []struct {
		status, hits int
		accepted     bool
	}{
		{200, 1, true}, {410, 1, false}, {413, 1, false}, {400, 1, false}, {302, 1, false},
		{500, stageEventsAttempts, false}, {429, stageEventsAttempts, false},
	} {
		f.mu.Lock()
		f.status, f.hits, f.events = tc.status, 0, nil
		f.mu.Unlock()
		res := e.deliver(context.Background(), sub, "evt-x", []byte(`{"eventId":"evt-x"}`))
		hits, _, _ := f.snapshot()
		if res.Accepted != tc.accepted || hits != tc.hits {
			t.Errorf("status %d: accepted=%v hits=%d, want %v %d", tc.status, res.Accepted, hits, tc.accepted, tc.hits)
		}
	}
}

func TestStageEventsCorruptStoreMovedAside(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "mcp_events.json")
	if err := os.WriteFile(p, []byte(`{"subscriptions": [`), 0o600); err != nil {
		t.Fatal(err)
	}
	e := newStageMCPEvents(stageMCPEventsConfig{Path: p})
	if len(e.subs) != 0 {
		t.Fatal("corrupt store loaded")
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("corrupt file left in place: %v", err)
	}
	m, _ := filepath.Glob(p + ".corrupt-*")
	if len(m) != 1 {
		t.Fatalf("aside files: %v", m)
	}
}

func TestStageEventsAddCaps(t *testing.T) {
	js := []byte(`{"jsonrpc":"2.0","id":1,"result":{"capabilities":{"tools":{"listChanged":true}},"protocolVersion":"2025-06-18"}}`)
	out := stageEventsAddCaps(js, "application/json")
	if !strings.Contains(string(out), `"events":{}`) || !strings.Contains(string(out), `"listChanged":true`) {
		t.Fatalf("json: %s", out)
	}
	sse := []byte("event: message\nid: 1\ndata: " + string(js) + "\n\n")
	out = stageEventsAddCaps(sse, "text/event-stream")
	if !strings.HasPrefix(string(out), "event: message\nid: 1\ndata: {") || !strings.Contains(string(out), `"events":{}`) || !strings.HasSuffix(string(out), "\n\n") {
		t.Fatalf("sse: %q", out)
	}
	// An error response, or garbage, is left alone.
	errResp := []byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"x"}}`)
	if string(stageEventsAddCaps(errResp, "application/json")) != string(errResp) {
		t.Fatal("error response changed")
	}
}

// The OAuth door end to end: a fresh Cog Dot sign-in; initialize advertises
// capabilities.events and still binds the session; events/list and
// events/subscribe are answered on the door (the callback verified); tools
// still work on the same session; and a finished reply wakes the callback.
func TestOAuthDoor_MCPEvents(t *testing.T) {
	env := newOAuthDoorEnv(t, nil)
	tok := env.signIn(stageOAuthDotClient, doorChatGPTCB, "chatgptVerifier-0123456789-abcdefghijklmnopqrstu")

	ev := env.s.stageMCPEventsFor()
	f := newFakeEventsCallback(t)
	f.wire(ev)
	ev.cfg.Reach = func(origin, room string) bool { return origin == stageOAuthDotClient && room == stageEventsCogDotRoom }
	ev.cfg.PythonRoomOf = func(k string) (string, bool) { return stageEventsCogDotRoom, k == "kernel-cogdot" }

	cl := env.client(tok.AccessToken)
	post := func(sid, body string) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest("POST", "http://"+env.addr+"/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if sid != "" {
			req.Header.Set(stageMCPSessionHeader, sid)
			req.Header.Set("Mcp-Protocol-Version", "2025-06-18")
		}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var sb strings.Builder
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			sb.WriteString(sc.Text() + "\n")
		}
		return resp, sb.String()
	}
	resp, body := post("", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"chatgpt-test","version":"1"}}}`)
	sid := resp.Header.Get(stageMCPSessionHeader)
	if resp.StatusCode != 200 || sid == "" || !strings.Contains(body, `"events":{}`) || !strings.Contains(body, `"tools"`) {
		t.Fatalf("initialize = %d sid=%q %s", resp.StatusCode, sid, body)
	}
	if r, b := post(sid, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); r.StatusCode/100 != 2 {
		t.Fatalf("initialized = %d %s", r.StatusCode, b)
	}
	if r, b := post(sid, `{"jsonrpc":"2.0","id":2,"method":"events/list"}`); r.StatusCode != 200 || !strings.Contains(b, `"room.cog_message"`) {
		t.Fatalf("events/list = %d %s", r.StatusCode, b)
	}
	sub, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "events/subscribe", "params": map[string]any{
		"name": stageEventRoomCogMessage, "arguments": map[string]any{},
		"delivery": map[string]any{"mode": "webhook", "url": f.callbackURL(), "secret": testEventsSecret}}})
	r, b := post(sid, string(sub))
	if r.StatusCode != 200 || !strings.Contains(b, `"id":"sub_`) {
		t.Fatalf("events/subscribe = %d %s", r.StatusCode, b)
	}
	// The SDK still owns the session: tools/list works on it.
	if r, b := post(sid, `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`); r.StatusCode != 200 || !strings.Contains(b, `"attach_room"`) {
		t.Fatalf("tools/list after events = %d %.300s", r.StatusCode, b)
	}
	// An unknown events/ method answers -32601 on the door.
	if r, b := post(sid, `{"jsonrpc":"2.0","id":5,"method":"events/poll"}`); r.StatusCode != 200 || !strings.Contains(b, `-32601`) {
		t.Fatalf("events/poll = %d %s", r.StatusCode, b)
	}

	ev.OnReply("kernel-cogdot", "Cog says hello", "connector")
	ev.wait()
	_, evs, bad := f.snapshot()
	if len(evs) != 1 || bad != 0 {
		t.Fatalf("events=%d badSig=%d", len(evs), bad)
	}
}
