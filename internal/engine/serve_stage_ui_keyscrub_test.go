// serve_stage_ui_keyscrub_test.go — review round 1, M1: the key under
// /mcp-connector/<key>/ reaches no log line and no counter key.
package engine

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A synthetic 43-character key (the shape a minted share link has).
const scrubKey = "Zq9XvK2mLw7RtB4nYc8HdP3sFg6JaE1uVo5TiN0xQzW"

// requireNoKeyPart fails if any 6-character window of key, or the key, is in s.
func requireNoKeyPart(t *testing.T, what, s, key string) {
	t.Helper()
	if len(key) != 43 {
		t.Fatalf("test key is %d characters, want 43", len(key))
	}
	for i := 0; i+6 <= len(key); i++ {
		if strings.Contains(s, key[i:i+6]) {
			t.Errorf("%s carries part of the key (%q): %s", what, key[i:i+6], s)
			return
		}
	}
}

func TestStageGuard_ConnectorKeyLogScrub(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		// Everything after the prefix goes, tail included.
		{"/mcp-connector/" + scrubKey + "/mcp", "/mcp-connector/…"},
		{"/mcp-connector/" + scrubKey, "/mcp-connector/…"},
		{"/mcp-connector//" + scrubKey + "/mcp", "/mcp-connector/…"},
		{"/MCP-Connector/" + scrubKey + "/mcp", "/MCP-Connector/…"},
		{"/x/../mcp-connector/" + scrubKey + "/mcp", "/x/../mcp-connector/…"},
		{"/mcp-connector/short/mcp", "/mcp-connector/…"}, // not a length rule: every segment
		// Shapes that used to leak.
		{"/mcp-connector/./" + scrubKey + "/mcp", "/mcp-connector/…"},
		{"/mcp-connector/../" + scrubKey, "/mcp-connector/…"},
		{"/mcp-connector/a?" + scrubKey, "/mcp-connector/…"},
		{"/mcp-connector/a#" + scrubKey, "/mcp-connector/…"},
		{"/mcp-connector/guest/" + scrubKey, "/mcp-connector/guest/…"},
		{"/mcp-connector/{key}/" + scrubKey, "/mcp-connector/…"},
		{"/mcp-connector//guest//" + scrubKey, "/mcp-connector/guest/…"},
		{"/mcp-connector/guest/../" + scrubKey, "/mcp-connector/guest/…"},
		{"/mcp-connector/guest?" + scrubKey, "/mcp-connector/…"},
		{"/mcp-connector/guest" + scrubKey, "/mcp-connector/…"},
		{"/mcp-connector?" + scrubKey, "/mcp-connector/…"},
		{"/mcp-connector/a/mcp-connector/" + scrubKey, "/mcp-connector/…"},
		// The two doors keep their name, and only it.
		{"/mcp-connector/guest/mcp", "/mcp-connector/guest/…"},
		{"/mcp-connector/enroll/tok123/mcp", "/mcp-connector/enroll/…"},
		{"/mcp-connector/guest", "/mcp-connector/guest"},
		{"/mcp-connector/guest/", "/mcp-connector/guest/"},
		{"/mcp-connector/GUEST/mcp", "/mcp-connector/…"}, // the door matches "guest" exactly, so GUEST is a key
		{"/mcp-connector/", "/mcp-connector/"},
		{"/mcp", "/mcp"},
		{"/r/abcdefghijklmnopqrstuvwx", "/r/…"}, // the old rules still apply
	} {
		if got := stageGuardLogPath(tc.in); got != tc.want {
			t.Errorf("stageGuardLogPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
		// Whatever the expected text, no 6-character window of the key survives.
		if strings.Contains(tc.in, scrubKey) {
			requireNoKeyPart(t, "scrubbed "+tc.in, stageGuardLogPath(tc.in), scrubKey)
		}
	}
	// A path the guard cut at 80 characters is scrubbed first, then cut.
	long := "/mcp-connector/" + scrubKey + "/" + strings.Repeat("a", 200)
	if got := stageGuardLogPath(long); strings.Contains(got, scrubKey[:6]) || len(got) > 80 {
		t.Errorf("long path logged as %q", got)
	}
}

// A guard refusal on the key door logs no part of the key: wrong Host, and
// the lockout path (the 429 refusal and the lockout line itself).
func TestStageGuard_ConnectorKeyNeverLogged(t *testing.T) {
	buf := captureSlog(t)
	rig := newGuardRig(t, guardTH)
	target := "/mcp-connector/" + scrubKey + "/mcp"

	// Wrong Host: the guard refuses before anything else looks at the path.
	rec := rig.do(gcase{id: "wrong host", peer: "tun:203.0.113.5", method: "POST", target: target, host: "evil.example.net"})
	if rec.Code != http.StatusMisdirectedRequest {
		t.Fatalf("wrong Host = %d, want 421", rec.Code)
	}
	log := buf.String()
	if !strings.Contains(log, "guard-refused") || !strings.Contains(log, "/mcp-connector/…") {
		t.Fatalf("the refusal was not logged with the scrubbed path: %s", log)
	}
	requireNoKeyPart(t, "guard-refused (wrong Host) log", log, scrubKey)

	// Lockout: enough misses from one IP lock it (the lockout line names the
	// last path), and its next request on the key door is refused 429.
	for i := 0; i <= stageGuardLimit; i++ {
		rig.g.noteMiss("203.0.113.9", target)
	}
	if !rig.g.isLocked("203.0.113.9") {
		t.Fatal("the IP is not locked after the misses")
	}
	rec = rig.do(gcase{id: "locked", peer: "tun:203.0.113.9", method: "POST", target: target, host: guardTH})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("locked IP = %d, want 429", rec.Code)
	}
	log = buf.String()
	if !strings.Contains(log, "guard-lockout") || !strings.Contains(log, "locked out") {
		t.Fatalf("lockout lines missing: %s", log)
	}
	requireNoKeyPart(t, "lockout log", log, scrubKey)
}

// The other call sites the review named build their path field with the same
// function: owned-fallthrough (serve_stage_ui.go) and role-refused
// (serve_stage_ui_roles.go).
func TestStageGuard_ConnectorKeyOtherLogSites(t *testing.T) {
	buf := captureSlog(t)

	// owned-fallthrough: the listener owns /mcp-connector but serves nothing
	// there (no kernel route), so it logs the path and answers 502.
	up, _ := ownedUpstream(t)
	h := ownedHandler(t, up.URL, StageUIConfig{OwnedPrefixes: []string{"/mcp-connector"}})
	rec := ownedRequest(t, h, http.MethodPost, "/mcp-connector/"+scrubKey+"/mcp", nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("owned fallthrough = %d, want 502", rec.Code)
	}
	if log := buf.String(); !strings.Contains(log, "owned-fallthrough") || !strings.Contains(log, "/mcp-connector/…") {
		t.Fatalf("owned-fallthrough not logged scrubbed: %s", log)
	}

	// role-refused.
	writeStageRoleRefusal(httptest.NewRecorder(), &stageRoleAnswer{status: http.StatusNotFound, text: true, why: "x"},
		"/mcp-connector/"+scrubKey+"/mcp")
	log := buf.String()
	if !strings.Contains(log, "role-refused") {
		t.Fatalf("role-refused not logged: %s", log)
	}
	requireNoKeyPart(t, "owned-fallthrough and role-refused logs", log, scrubKey)
}

// The counters behind /v1/stage-ui/stats never carry the key either, on a
// proxying listener and on an upstream: none listener without native doors
// (where the door prefix is just an unserved path).
func TestStageUIStats_ConnectorKeyNeverACounterKey(t *testing.T) {
	cases := map[string]string{
		"/mcp-connector/" + scrubKey + "/mcp": "/mcp-connector/…",
		"/MCP-CONNECTOR/" + scrubKey:          "/MCP-CONNECTOR/…",
		"/mcp-connector/guest/mcp":            "/mcp-connector/guest",
		"/mcp-connector/enroll/tok/mcp":       "/mcp-connector/enroll",
	}
	for in, want := range cases {
		if got := stageUIRouteGroup(in); got != want {
			t.Errorf("stageUIRouteGroup(%q) = %q, want %q", in, got, want)
		}
	}
	up, _ := ownedUpstream(t)
	for name, c := range map[string]StageUIConfig{
		"proxying":      {Upstream: up.URL},
		"upstream none": {Upstream: StageUIUpstreamNone},
	} {
		h := stageUIHandlerOf(t, c)
		for in := range cases {
			ownedRequest(t, h, http.MethodPost, in, nil)
		}
		rec := ownedRequest(t, h, http.MethodGet, stageUIStatsPath, nil)
		requireNoKeyPart(t, name+" stats body", rec.Body.String(), scrubKey)
		if !strings.Contains(rec.Body.String(), `"/mcp-connector/…"`) {
			t.Errorf("%s: stats do not show the scrubbed group: %s", name, rec.Body.String())
		}
	}
}
