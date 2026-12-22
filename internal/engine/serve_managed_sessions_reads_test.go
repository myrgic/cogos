package engine

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Reading a managed session needs the grant that driving one needs. The reads
// used to be exempt as plain GETs, so any local process with no credential
// could read a session's prompts, its agent's text and its pending permissions.

const sessionReadSecret = "SESSION-READ-SENTINEL"

// sessionReadServer holds one session of class chat, one of class collab and
// one of the default class, each with a turn parked on a permission request
// whose prompt carries sessionReadSecret. It returns their ids by class.
func sessionReadServer(t *testing.T) (*Server, *httptest.Server, map[string]string) {
	t.Helper()
	srv, ts := classServer(t)
	ids := map[string]string{}
	for _, class := range []string{"chat", "collab", ""} {
		s, err := srv.managedSessions.Create(context.Background(), HermesACPOpts{Class: class, Cwd: t.TempDir(), Owner: "owner-" + class})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.Prompt([]byte(`"permission ` + sessionReadSecret + ` ` + class + `"`)); err != nil {
			t.Fatal(err)
		}
		waitEvent(t, s, 0, func(ev ManagedSessionEvent) bool { return ev.Kind == MSEventPermissionRequest })
		ids[class] = s.ID()
	}
	if len(map[string]bool{ids["chat"]: true, ids["collab"]: true, ids[""]: true}) != 3 {
		t.Fatalf("session ids collide: %v", ids)
	}
	return srv, ts, ids
}

// sessionReadDo makes one request without following a redirect and returns the
// status, the Location and the body. transport is GET, HEAD or WS; a WS
// request that is upgraded answers 101 with every frame up to the permission
// request as its body.
func sessionReadDo(t *testing.T, ts *httptest.Server, token, transport, path string) (int, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h := http.Header{}
	if token != "" {
		h.Set(GrantHeaderName, token)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if transport == "WS" {
		c, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+path, &websocket.DialOptions{HTTPHeader: h, HTTPClient: client})
		if err != nil {
			if resp == nil {
				t.Fatalf("WS %s: %v", path, err)
			}
			b, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, resp.Header.Get("Location"), string(b)
		}
		defer c.CloseNow()
		var frames strings.Builder
		for !strings.Contains(frames.String(), `"`+MSEventPermissionRequest+`"`) {
			_, b, err := c.Read(ctx)
			if err != nil {
				t.Fatalf("WS %s: read: %v", path, err)
			}
			frames.Write(b)
		}
		return resp.StatusCode, "", frames.String()
	}
	req, err := http.NewRequestWithContext(ctx, transport, ts.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = h
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", transport, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Location"), string(b)
}

func TestManagedSessionReads_GrantTable(t *testing.T) {
	srv, ts, ids := sessionReadServer(t)
	class := func(names ...string) (out []string) {
		for _, n := range names {
			out = append(out, ScopeManagedSessionsClassPrefix+n)
		}
		return out
	}
	revoked := mintScopedTestGrant(t, srv, "reads-revoked", ScopeManagedSessions)
	g, ok := srv.identityGrants.VerifyAny(revoked)
	if !ok {
		t.Fatal("the grant to revoke is not live")
	}
	if _, err := srv.identityGrants.Revoke(g.GrantID); err != nil {
		t.Fatal(err)
	}
	expired, err := srv.identityGrants.MintOrReuse("reads-expired", []string{ScopeManagedSessions}, time.Nanosecond)
	if err != nil {
		t.Fatal(err)
	}

	// What each caller gets: the class list, the list, the summary, and one
	// session (its record and its events) of class chat, collab and default.
	const ok200, no401, no403 = http.StatusOK, http.StatusUnauthorized, http.StatusForbidden
	callers := []struct {
		name, token                                 string
		classes, list, summary, chat, collab, plain int
	}{
		{"no credential", "", no401, no401, no401, no401, no401, no401},
		{"unknown token", "nope", no401, no401, no401, no401, no401, no401},
		{"revoked", revoked, no401, no401, no401, no401, no401, no401},
		{"expired", expired.Token, no401, no401, no401, no401, no401, no401},
		{"other scopes", mintScopedTestGrant(t, srv, "reads-other", ScopeInference, ScopeRunsWrite, ScopeRoomsWrite, ScopeLedgerRead, ScopeAdmin), ok200, no403, no403, no403, no403, no403},
		{"no scope", mintScopedTestGrant(t, srv, "reads-none"), ok200, no403, no403, no403, no403, no403},
		{"actor with write", mintActorTestGrant(t, srv, "reads-actor-write", "someone", ScopeWrite), ok200, no403, no403, no403, no403, no403},
		{"empty class", mintScopedTestGrant(t, srv, "reads-class-empty", ScopeManagedSessionsClassPrefix), ok200, no403, no403, no403, no403, no403},
		{"class chat", mintScopedTestGrant(t, srv, "reads-class-chat", class("chat")...), ok200, ok200, no403, ok200, no403, no403},
		{"class other", mintScopedTestGrant(t, srv, "reads-class-other", class("other")...), ok200, ok200, no403, no403, no403, no403},
		{"class any", mintScopedTestGrant(t, srv, "reads-class-any", class("*")...), ok200, ok200, ok200, ok200, ok200, ok200},
		{"managed-sessions", mintScopedTestGrant(t, srv, "reads-scope", ScopeManagedSessions), ok200, ok200, ok200, ok200, ok200, ok200},
		{"surface with write (deprecated)", mintScopedTestGrant(t, srv, "reads-legacy", ScopeWrite), ok200, ok200, ok200, ok200, ok200, ok200},
		{"node-root", mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScope), ok200, ok200, ok200, ok200, ok200, ok200},
	}
	const base = "/v1/managed-sessions"
	for _, c := range callers {
		t.Run(c.name, func(t *testing.T) {
			routes := []struct {
				path  string
				want  int
				class string // of the one session the route returns
				ws    bool
			}{
				{base + "/classes", c.classes, "", false},
				{base, c.list, "", false},
				{base + "?room=x", c.list, "", false},
				{base + "/summary", c.summary, "", false},
				{base + "/" + ids["chat"], c.chat, "chat", false},
				{base + "/" + ids["collab"], c.collab, "collab", false},
				{base + "/" + ids[""], c.plain, "", false},
				{base + "/" + ids["chat"] + "/events?since=0", c.chat, "chat", true},
				{base + "/" + ids["collab"] + "/events?since=0", c.collab, "collab", true},
				{base + "/" + ids[""] + "/events?since=0", c.plain, "", true},
			}
			for _, rt := range routes {
				for _, transport := range []string{"GET", "HEAD", "WS"} {
					want := rt.want
					if transport == "WS" {
						if !rt.ws {
							continue
						}
						if want == http.StatusOK {
							want = http.StatusSwitchingProtocols
						}
					}
					code, _, body := sessionReadDo(t, ts, c.token, transport, rt.path)
					if code != want {
						t.Errorf("%s %s = %d %s, want %d", transport, rt.path, code, body, want)
						continue
					}
					if rt.want != http.StatusOK {
						for _, leak := range []string{sessionReadSecret, ids["chat"], ids["collab"], ids[""], "owner-"} {
							if strings.Contains(body, leak) {
								t.Errorf("%s %s: the refusal holds %q: %s", transport, rt.path, leak, body)
							}
						}
					} else if rt.ws && transport != "HEAD" && !strings.Contains(body, sessionReadSecret) {
						t.Errorf("%s %s = %s, want the session's prompt", transport, rt.path, body)
					}
				}
			}
			// The list holds the sessions the caller could read one by one, and
			// nothing of another class.
			if _, _, body := sessionReadDo(t, ts, c.token, "GET", base); true {
				for cl, want := range map[string]int{"chat": c.chat, "collab": c.collab, "": c.plain} {
					if got := strings.Contains(body, ids[cl]); got != (want == http.StatusOK) {
						t.Errorf("list names the %q session: %v; list = %s", cl, got, body)
					}
				}
			}
			// The class list names only the classes the caller may use.
			_, _, body := sessionReadDo(t, ts, c.token, "GET", base+"/classes")
			for cl, want := range map[string]int{"chat": c.chat, "collab": c.collab} {
				if got := strings.Contains(body, `"class":"`+cl+`"`); got != (want == http.StatusOK) {
					t.Errorf("class list names %q: %v; list = %s", cl, got, body)
				}
			}
		})
	}
}

// No spelling of a path reaches a session without a grant: the gate refuses
// it, the mux knows no such route, or it answers with a redirect to the clean
// path, which is refused in turn.
func TestManagedSessionReads_NoWayRoundByPath(t *testing.T) {
	srv, ts, ids := sessionReadServer(t)
	weak := mintScopedTestGrant(t, srv, "reads-weak", ScopeInference)
	id := ids["chat"]
	paths := []string{
		"/v1/managed-sessions/",
		"/v1/managed-sessions/" + id + "/",
		"/v1/managed-sessions/" + id + "/events/",
		"/v1/managed-sessions/classes/",
		"/v1/managed-sessions/classes/../" + id + "/events",
		"/v1/managed-sessions/classes/%2e%2e/" + id + "/events",
		"/v1/managed-sessions/classes%2f..%2f" + id + "/events",
		"//v1/managed-sessions",
		"/v1//managed-sessions/" + id,
		"/v1/managed-sessions//" + id + "/events",
		"/v1/./managed-sessions/" + id,
		"/v1/x/../managed-sessions/" + id + "/events",
		"/v1/x/%2e%2e/managed-sessions/" + id + "/events",
		"/v1/managed%2Dsessions",
		"/%76%31/managed-sessions/" + id,
		"/v1/%6danaged-sessions/" + id + "/events",
		"/v1%2fmanaged-sessions%2f" + id,
		"/v1/managed-sessions%2f" + id + "%2fevents",
		"/v1/managed-sessions/" + id + "/%65vents",
		"/v1/managed-sessions/" + id + ";x/events",
		"/V1/managed-sessions/" + id,
		"/v1/Managed-Sessions",
		"/v1/MANAGED-SESSIONS/" + id + "/events",
	}
	for name, token := range map[string]string{"no credential": "", "a grant without the scope": weak} {
		for _, p := range paths {
			for _, transport := range []string{"GET", "HEAD", "WS"} {
				path := p
				for hop := 0; ; hop++ {
					code, loc, body := sessionReadDo(t, ts, token, transport, path)
					if strings.Contains(body, sessionReadSecret) || strings.Contains(body, `"session_id"`) || strings.Contains(body, `"sessions"`) {
						t.Errorf("%s: %s %s (from %s) = %d, and it holds a session: %s", name, transport, path, p, code, body)
					}
					if code >= 300 && code < 400 && loc != "" && hop < 3 {
						path = loc
						continue
					}
					if code != http.StatusUnauthorized && code != http.StatusForbidden && code != http.StatusNotFound {
						t.Errorf("%s: %s %s (from %s) = %d %s, want 401, 403 or 404", name, transport, path, p, code, body)
					}
					break
				}
			}
		}
	}
	// The control: an encoded spelling the mux does route is served to a grant
	// that has the scope, so the refusals above are the gate's.
	tok := mintScopedTestGrant(t, srv, "reads-scope", ScopeManagedSessions)
	if code, _, body := sessionReadDo(t, ts, tok, "GET", "/v1/%6danaged-sessions/"+id+"/%65vents"); code != http.StatusOK || !strings.Contains(body, sessionReadSecret) {
		t.Errorf("an encoded spelling with the scope = %d %s, want the events", code, body)
	}
}

// With the gate off the reads answer without a credential, as they did.
func TestManagedSessionReads_GateDisabled(t *testing.T) {
	srv, ts, ids := sessionReadServer(t)
	srv.cfg.WriteRouteGrantAuthDisabled = true
	for path, want := range map[string]string{
		"": ids["collab"], "/classes": `"collab"`, "/summary": `"by_class"`, "/" + ids["chat"]: ids["chat"],
	} {
		if code, _, body := sessionReadDo(t, ts, "", "GET", "/v1/managed-sessions"+path); code != http.StatusOK || !strings.Contains(body, want) {
			t.Errorf("GET %q = %d %s, want 200 with %s", path, code, body, want)
		}
	}
	if code, _, body := sessionReadDo(t, ts, "", "WS", "/v1/managed-sessions/"+ids[""]+"/events"); code != http.StatusSwitchingProtocols || !strings.Contains(body, sessionReadSecret) {
		t.Errorf("WS = %d %s, want the events", code, body)
	}
}
