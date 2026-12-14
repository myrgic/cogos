// serve_stage_ui_native_doors_paths_test.go — review round 1, S5: how the key
// door reads hostile paths and methods, and what /mcp answers a bad token.
package engine

import (
	"net/http"
	"strings"
	"testing"
)

const initBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`

var mcpPostHeaders = map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}

// Whatever path or method is sent, a request either reaches the key door with
// the key the edge check reads, or is refused; it never reaches another kernel
// route, the operator catalog or a different key's door. Run with the edge
// check off (the fixture's default) and enforcing: the door's own answer must
// be the same in both.
func TestNativeDoors_KeyDoorPathHandling(t *testing.T) {
	K, other, bad := nativeKeyWeb, nativeKeyOther, nativeKeyBad
	refused403 := string(stageConnectorKeyRefusal)
	type want struct {
		code     int
		reaches  bool   // the MCP handler answered initialize
		bodyIs   string // exact body when not reaching ("" = not checked)
		hdrKey   string
		hdrValue string
	}
	reach := want{code: 200, reaches: true}
	no403 := want{code: 403, bodyIs: refused403}
	no404 := want{code: 404, bodyIs: "not found"}

	cases := []struct {
		name, path string
		w          want
	}{
		{"plain", "/mcp-connector/" + K + "/mcp", reach},
		{"no tail", "/mcp-connector/" + K, reach},
		{"trailing slash", "/mcp-connector/" + K + "/mcp/", reach},
		{"trailing segments", "/mcp-connector/" + K + "/mcp/extra/segments", reach},
		{"doubled slash before the key", "/mcp-connector//" + K + "/mcp", reach},
		{"tripled slash before the key", "/mcp-connector///" + K, reach},
		{"doubled slash after the key", "/mcp-connector/" + K + "//mcp", reach},
		{"encoded slash after the door", "/mcp-connector%2F" + K + "/mcp", reach},
		{"encoded slash after the door, lower case", "/mcp-connector%2f" + K + "/mcp", reach},
		{"encoded slash after the key", "/mcp-connector/" + K + "%2Fmcp", reach},
		{"encoded slash after the key, lower case", "/mcp-connector/" + K + "%2fmcp", reach},
		{"encoded slash inside the key", "/mcp-connector/" + K[:8] + "%2F" + K[8:] + "/mcp", no403},
		{"key in upper case", "/mcp-connector/" + strings.ToUpper(K) + "x/mcp", no403},
		{"key in lower case", "/mcp-connector/" + strings.ToLower(K) + "/mcp", no403},
		{"unknown key", "/mcp-connector/" + bad + "/mcp", no403},
		{"another actor's key", "/mcp-connector/" + other + "/mcp", no403},
		// Dot-dot: the door reads the cleaned path, the edge the raw one; where
		// they disagree on the key the request is refused outright.
		{"dot-dot to the mcp tail", "/mcp-connector/" + K + "/../mcp", no403},
		{"dot-dot to another valid key", "/mcp-connector/" + K + "/../" + nativeKeyWebB + "/mcp", no403},
		{"dot-dot from an unknown key to a valid one", "/mcp-connector/" + bad + "/../" + K + "/mcp", no403},
		{"dot-dot from a valid key to an unknown one", "/mcp-connector/" + K + "/../" + bad + "/mcp", no403},
		{"dot-dot from guest to a valid key", "/mcp-connector/guest/../" + K + "/mcp", no403},
		{"dot-dot into the door from outside", "/x/../mcp-connector/" + K + "/mcp", no403},
		{"encoded dot-dot", "/mcp-connector/" + K + "/%2e%2e/" + nativeKeyWebB + "/mcp", no403},
		{"encoded dot-dot, upper case", "/mcp-connector/" + K + "/%2E%2E/" + nativeKeyWebB + "/mcp", no403},
		{"dot segment", "/mcp-connector/./" + K + "/mcp", no403},
		// A dot-dot that leaves the door lands on a path this listener does not
		// serve (upstream: none): the listener's 404, never a kernel route.
		{"dot-dot out of the door to a kernel route", "/mcp-connector/" + K + "/../../v1/rooms", no404},
		{"encoded dot-dot out of the door", "/mcp-connector/" + K + "/%2e%2e/%2e%2e/v1/rooms", no404},
		{"dot-dot to the door's own prefix", "/mcp-connector/" + K + "/..", no404},
		{"dot-dot to the operator catalog route", "/mcp-connector/" + K + "/../../v1/mcp/tools", no404},
		// The prefix match is case sensitive, as the Stage's is: a different
		// case is not the door, and the key in it is never looked at.
		{"upper-case door", "/MCP-CONNECTOR/" + K + "/mcp", no404},
		{"mixed-case door", "/Mcp-Connector/" + K + "/mcp", no404},
		{"guest door is not served", "/mcp-connector/guest/mcp", no404},
		{"guest door, upper case segment", "/mcp-connector/GUEST/mcp", no403},
		{"enroll door is not served", "/mcp-connector/enroll/tok/mcp", no404},
	}
	for _, mode := range []string{"off", StageUIConnectorAuthEnforce} {
		f := newNativeFixtureWith(t, StageUIUpstreamNone, true, func(c *StageUIConfig) {
			if mode != "off" {
				c.ConnectorAuth = mode
			}
		})
		for _, tc := range cases {
			code, body, _ := f.raw(http.MethodPost, tc.path, mcpPostHeaders, initBody)
			reached := code == 200 && strings.Contains(body, `"serverInfo"`)
			if code != tc.w.code || reached != tc.w.reaches || (tc.w.bodyIs != "" && body != tc.w.bodyIs) {
				t.Errorf("[%s] %s %q = %d %q (reached the door: %v), want %d (reach %v, body %q)",
					mode, tc.name, tc.path, code, truncate80(body), reached, tc.w.code, tc.w.reaches, tc.w.bodyIs)
			}
			if strings.Contains(body, "operator") || strings.Contains(body, "memory_ingest") {
				t.Errorf("[%s] %s: the body names an operator tool: %s", mode, tc.name, truncate80(body))
			}
		}
		// Methods other than GET, POST and DELETE: refused for a key the door
		// does not admit (the same 403, so the method says nothing about the
		// key), and 405 with the SDK's Allow header for one it does.
		for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodOptions, http.MethodHead, "PROPFIND"} {
			code, body, _ := f.raw(method, "/mcp-connector/"+bad+"/mcp", mcpPostHeaders, "")
			if code != 403 || (method != http.MethodHead && body != refused403) {
				t.Errorf("[%s] %s with an unknown key = %d %q, want the Stage's 403", mode, method, code, body)
			}
			code, body, hdr := f.raw(method, "/mcp-connector/"+K+"/mcp", mcpPostHeaders, "")
			if code != http.StatusMethodNotAllowed || !strings.Contains(hdr.Get("Allow"), "POST") || strings.Contains(body, "post_message") {
				t.Errorf("[%s] %s with a valid key = %d %q (Allow %q), want 405", mode, method, code, truncate80(body), hdr.Get("Allow"))
			}
		}
		// GET and DELETE without a session id are the SDK's own 400s, for a
		// valid key only.
		if code, _, _ := f.raw(http.MethodGet, "/mcp-connector/"+bad+"/mcp", map[string]string{"Accept": "text/event-stream"}, ""); code != 403 {
			t.Errorf("[%s] GET with an unknown key = %d, want 403", mode, code)
		}
		if code, _, _ := f.raw(http.MethodDelete, "/mcp-connector/"+K+"/mcp", nil, ""); code != 400 {
			t.Errorf("[%s] DELETE without a session id = %d, want 400", mode, code)
		}
	}
}

// /mcp on this listener: no token and a token the kernel does not hold answer
// the Stage's 401 challenge, byte for byte, whatever the token looks like. The
// fixture's live token was issued for another resource (stage.myrgic.com, not
// this listener's oauth.resource), so the OAuth door refuses it as Python's
// gate did: 401 "token not issued for this resource" (the served case is
// serve_stage_ui_oauth_door_test.go).
func TestNativeDoors_McpBearerAnswersPinned(t *testing.T) {
	f := newNativeFixture(t, StageUIUpstreamNone, true)
	meta := `Bearer resource_metadata="https://` + k5PublicHost + `/.well-known/oauth-protected-resource/mcp"`
	wantNone := stageOAuthRefusalBody("unauthorized: bearer token required")
	wantBad := stageOAuthRefusalBody("unauthorized: invalid token")

	for _, tc := range []struct {
		name string
		auth string // "" = no header
		code int
		body string
		www  string
	}{
		{"no header", "", 401, string(wantNone), meta},
		{"basic scheme", "Basic dXNlcjpwdw==", 401, string(wantNone), meta},
		{"bearer with no token", "Bearer", 401, string(wantNone), meta},
		{"bearer, not a cgat_ token", "Bearer notacgattoken", 401, string(wantBad), meta + `, error="invalid_token"`},
		{"syntactically valid, unknown", "Bearer cgat_nope", 401, string(wantBad), meta + `, error="invalid_token"`},
		{"well-formed 43-character token the store does not hold", "Bearer " + OAuthAccessTokenPrefix + "Zq9XvK2mLw7RtB4nYc8HdP3sFg6JaE1uVo5TiN0xQzW", 401, string(wantBad), meta + `, error="invalid_token"`},
		{"scheme in lower case", "bearer " + OAuthAccessTokenPrefix + "Zq9XvK2mLw7RtB4nYc8HdP3sFg6JaE1uVo5TiN0xQzW", 401, string(wantBad), meta + `, error="invalid_token"`},
		{"a live token for another resource", "Bearer " + f.live, 401, string(stageOAuthRefusalBody("unauthorized: token not issued for this resource")), meta + `, error="invalid_token"`},
	} {
		hdr := map[string]string{"Content-Type": "application/json"}
		if tc.auth != "" {
			hdr["Authorization"] = tc.auth
		}
		code, body, h := f.raw(http.MethodPost, "/mcp", hdr, initBody)
		if code != tc.code || body != tc.body || h.Get("WWW-Authenticate") != tc.www {
			t.Errorf("%s: %d %q WWW-Authenticate %q, want %d %q %q", tc.name, code, body, h.Get("WWW-Authenticate"), tc.code, tc.body, tc.www)
		}
	}
	// The key door ignores Authorization entirely: a live token does not open it.
	if code, body, _ := f.raw(http.MethodPost, "/mcp-connector/"+nativeKeyBad+"/mcp",
		map[string]string{"Content-Type": "application/json", "Authorization": "Bearer " + f.live}, initBody); code != 403 || body != string(stageConnectorKeyRefusal) {
		t.Errorf("key door with a live token and a bad key = %d %q, want the Stage's 403", code, body)
	}
}
