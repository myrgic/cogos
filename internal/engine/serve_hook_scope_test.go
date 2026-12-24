package engine

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Everything here is in-process and synthetic: fake grants minted on the test
// server's own registry, no listener, no network. The bodies are the hooks'
// own shapes (Python json.dumps output, default separators).

const hookTestSID = "0b1c2d3e-0000-4000-8000-00000000abcd"

// hookSend sends body to target with the grant in X-Cogos-Grant, as
// .cog/lib/kernel_grant.request does.
func hookSend(srv *Server, method, target, tok, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if tok != "" {
		req.Header.Set(GrantHeaderName, tok)
	}
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	return w
}

// hookJSONString is a Go string as a JSON string literal (the envelope's message).
func hookJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func hookPresenceBody(typ, stamp, from, sid string) string {
	msg := `{"iss": "cog.os/v1", "sub": "claude", "aud": "claude-code", "node_id": "node-fake", "harness_session_id": "` + sid + `", "` + stamp + `": "2026-12-24T00:00:00Z"}`
	return `{"bus_id": "presence", "from": "` + from + `", "type": "` + typ + `", "message": ` + hookJSONString(msg) + `}`
}

func hookDocMessage(path, root, op, tool, actor, sid, sha string) string {
	q := func(v string) string {
		if v == "" {
			return "null"
		}
		return hookJSONString(v)
	}
	return `{"path": ` + hookJSONString(path) + `, "root": "` + root + `", "repo": "/home/u/workspaces/cog", "op": "` + op + `", "tool": ` + q(tool) +
		`, "actor": ` + hookJSONString(actor) + `, "session_id": ` + q(sid) + `, "sha": ` + q(sha) + `, "ts": "2026-12-24T00:00:00.000000+00:00"}`
}

func hookDocBody(bus, from, msg string) string {
	return `{"bus_id": "` + bus + `", "from": ` + hookJSONString(from) + `, "type": "doc.modified.v1", "message": ` + hookJSONString(msg) + `}`
}

func hookAttentionBody(participant, target, signal, tool string) string {
	return `{"participant_id": ` + hookJSONString(participant) + `, "target_uri": ` + hookJSONString(target) + `, "signal_type": "` + signal +
		`", "context": {"tool": "` + tool + `"}, "occurred_at": "2026-12-24T00:00:00.000000+00:00"}`
}

type hookCall struct {
	name, path, body string
	bus              string // the bus the event should land on (bus sends)
}

// hookCalls are the hooks' real calls, one per producer and shape.
func hookCalls() []hookCall {
	cc := "claude-code:" + hookTestSID
	return []hookCall{
		{"presence.started", "/v1/bus/send", hookPresenceBody("presence.started", "started_at", "harness/claude-code:"+hookTestSID, hookTestSID), "presence"},
		{"presence.ended", "/v1/bus/send", hookPresenceBody("presence.ended", "ended_at", "harness/claude-code:"+hookTestSID, hookTestSID), "presence"},
		{"doc hook edit", "/v1/bus/send", hookDocBody("bus_doc_activity", cc, hookDocMessage("research/x.md", "cog", "edit", "Edit", cc, hookTestSID, "")), "bus_doc_activity"},
		{"doc hook write", "/v1/bus/send", hookDocBody("bus_doc_activity", cc, hookDocMessage("architecture/a b.cog.md", "cog", "write", "Write", cc, hookTestSID, "")), "bus_doc_activity"},
		{"doc hook notebook", "/v1/bus/send", hookDocBody("bus_doc_activity", cc, hookDocMessage("research/n.md", "cog", "edit", "NotebookEdit", cc, hookTestSID, "")), "bus_doc_activity"},
		{"doc hook no sid", "/v1/bus/send", hookDocBody("bus_doc_activity", "claude-code:unknown", hookDocMessage("research/x.md", "cog", "edit", "MultiEdit", "claude-code:unknown", "", "")), "bus_doc_activity"},
		{"doc commit", "/v1/bus/send", hookDocBody("bus_doc_activity", "git:0123abcde", hookDocMessage("research/x.md", "ttd", "commit", "", "git:0123abcde", "", "0123abcdef0123abcdef0123abcdef0123abcdef")), "bus_doc_activity"},
		{"doc commit no sha", "/v1/bus/send", strings.Replace(hookDocBody("bus_doc_activity", "git:", hookDocMessage("research/x.md", "ttd", "commit", "", "git:", "", "")), `\"sha\": null`, `\"sha\": \"\"`, 1), "bus_doc_activity"},
		{"doc fswatch", "/v1/bus/send", hookDocBody("bus_doc_activity", "fswatch:ttd", hookDocMessage("chapters/one.md", "ttd", "write", "", "fswatch:ttd", "", "")), "bus_doc_activity"},
		{"doc canary", "/v1/bus/send", hookDocBody("bus_doc_activity_canary", "doc-activity-canary", hookDocMessage("__canary__/COGOS-DOC-ACTIVITY-CANARY-1766534400.md", "_canary", "canary", "", "doc-activity-canary", "COGOS-DOC-ACTIVITY-CANARY-1766534400", "")), "bus_doc_activity_canary"},
		{"attention Read", "/v1/attention", hookAttentionBody(cc, "cog://workspace/research/x.md", "read", "Read"), ""},
		{"attention Edit", "/v1/attention", hookAttentionBody(cc, "cog://workspace/research/x.md", "write", "Edit"), ""},
		{"attention Write", "/v1/attention", hookAttentionBody(cc, "cog://workspace/.cog/mem/y.md", "write", "Write"), ""},
		{"attention Grep path", "/v1/attention", hookAttentionBody(cc, "cog://workspace/internal", "search", "Grep"), ""},
		{"attention Grep root", "/v1/attention", hookAttentionBody(cc, "cog://workspace/.", "search", "Grep"), ""},
		{"attention Grep pattern", "/v1/attention", hookAttentionBody(cc, `cog://search/func \w+\(`, "search", "Grep"), ""},
		{"attention Glob", "/v1/attention", hookAttentionBody("claude-code:unknown", "cog://glob/**/*.go", "traverse", "Glob"), ""},
	}
}

func hookTestGrant(t *testing.T, srv *Server) string {
	t.Helper()
	return mintScopedTestGrant(t, srv, hookGrantSurface, hookGrantScope)
}

// Each real hook call shape, with a grant scoped exactly ["hook"] on surface
// "hook", gets past the gate and reaches its handler, which receives the
// whole body.
func TestHookGrant_HookCallsAllowed(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	tok := hookTestGrant(t, srv)
	for _, c := range hookCalls() {
		w := hookSend(srv, http.MethodPost, c.path, tok, c.body)
		if w.Code != http.StatusOK {
			t.Errorf("%s: %d %s; want 200", c.name, w.Code, w.Body.String())
			continue
		}
		var resp struct {
			OK  bool `json:"ok"`
			Seq int  `json:"seq"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil || !resp.OK {
			t.Errorf("%s: body %s; want ok", c.name, w.Body.String())
			continue
		}
		if c.bus == "" {
			continue
		}
		var env busSendRequest
		_ = json.Unmarshal([]byte(c.body), &env)
		events, err := srv.busSessions.ReadEvents(c.bus)
		if err != nil {
			t.Fatalf("%s: read %s: %v", c.name, c.bus, err)
		}
		found := false
		for _, e := range events {
			if e.Seq == resp.Seq {
				found = e.From == env.From && e.Type == env.Type && e.Payload["content"] == env.Message
			}
		}
		if !found {
			t.Errorf("%s: event seq %d on %s does not carry the sent from/type/message", c.name, resp.Seq, c.bus)
		}
	}
}

// The same calls with every other grant shape keep the scope rule: a grant
// without write authority is refused, write and node-root go through.
func TestHookGrant_OtherGrantsUnchanged(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	shapes := []struct {
		name  string
		tok   string
		write bool
	}{
		{"scope hook on another surface", mintScopedTestGrant(t, srv, "stage-studio", hookGrantScope), false},
		{"scope hook on a hook-like surface", mintScopedTestGrant(t, srv, hookGrantSurface+"-fake", hookGrantScope), false},
		{"relay:send", mintScopedTestGrant(t, srv, "relay-fake", ScopeRelaySend), false},
		{"inference", mintScopedTestGrant(t, srv, "seat-fake", ScopeInference), false},
		{"write", mintScopedTestGrant(t, srv, "studio-fake", ScopeWrite), true},
		{"node-root", mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScopes()...), true},
	}
	for _, sh := range shapes {
		for _, c := range hookCalls() {
			w := hookSend(srv, http.MethodPost, c.path, sh.tok, c.body)
			got := gateRefusal(w)
			if sh.write && got != "" {
				t.Errorf("%s: %s refused (%s); want it through", sh.name, c.name, got)
			}
			if !sh.write && got == "" {
				t.Errorf("%s: %s got past the gate (%d); want refused", sh.name, c.name, w.Code)
			}
		}
	}
	// A hook-surface grant minted without the hook scope (only reachable
	// through node-root) gets nothing either.
	g, err := srv.identityGrants.MintOrReuse(hookGrantSurface, []string{ScopeRelaySend}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if w := hookSend(srv, http.MethodPost, "/v1/bus/send", g.Token, hookCalls()[0].body); gateRefusal(w) != "insufficient_scope" {
		t.Errorf("hook surface with relay:send only: %d %s; want insufficient_scope", w.Code, w.Body.String())
	}
}

// Everything else the hook grant sends is refused by the gate's scope rule,
// and the handler never runs.
func TestHookGrant_EverythingElseRefused(t *testing.T) {
	t.Parallel()
	srv := newScopeRoutesTestServer(t)
	tok := hookTestGrant(t, srv)
	sid := hookTestSID
	cc := "claude-code:" + sid
	harness := "harness/claude-code:" + sid
	started := hookPresenceBody("presence.started", "started_at", harness, sid)
	docMsg := hookDocMessage("research/x.md", "cog", "edit", "Edit", cc, sid, "")
	doc := hookDocBody("bus_doc_activity", cc, docMsg)
	attn := hookAttentionBody(cc, "cog://workspace/research/x.md", "read", "Read")

	cases := []struct{ name, method, target, body string }{
		// Another bus, with an otherwise allowed envelope.
		{"bus_dashboard_chat", "POST", "/v1/bus/send", strings.Replace(started, `"presence"`, `"bus_dashboard_chat"`, 1)},
		{"bus_broadcast", "POST", "/v1/bus/send", strings.Replace(doc, `"bus_doc_activity"`, `"bus_broadcast"`, 1)},
		{"bus_handoffs", "POST", "/v1/bus/send", strings.Replace(doc, `"bus_doc_activity"`, `"bus_handoffs"`, 1)},
		{"bus_sessions", "POST", "/v1/bus/send", strings.Replace(started, `"presence"`, `"bus_sessions"`, 1)},
		{"activity channel", "POST", "/v1/bus/send", strings.Replace(started, `"presence"`, `"channel.`+sid+`.activity"`, 1)},
		{"bus_peer_awareness", "POST", "/v1/bus/send", strings.Replace(doc, `"bus_doc_activity"`, `"bus_peer_awareness"`, 1)},
		// Another event type.
		{"presence type message", "POST", "/v1/bus/send", strings.Replace(started, `"presence.started"`, `"message"`, 1)},
		{"presence type user_message", "POST", "/v1/bus/send", strings.Replace(started, `"presence.started"`, `"user_message"`, 1)},
		{"presence type omitted", "POST", "/v1/bus/send", strings.Replace(started, `, "type": "presence.started"`, ``, 1)},
		{"started type, ended stamp", "POST", "/v1/bus/send", hookPresenceBody("presence.started", "ended_at", harness, sid)},
		{"doc type deleted", "POST", "/v1/bus/send", strings.Replace(doc, `"doc.modified.v1"`, `"doc.deleted.v1"`, 1)},
		{"presence type on doc bus", "POST", "/v1/bus/send", strings.Replace(doc, `"doc.modified.v1"`, `"presence.started"`, 1)},
		{"doc op delete", "POST", "/v1/bus/send", hookDocBody("bus_doc_activity", cc, hookDocMessage("research/x.md", "cog", "delete", "Edit", cc, sid, ""))},
		{"doc tool Bash", "POST", "/v1/bus/send", hookDocBody("bus_doc_activity", cc, hookDocMessage("research/x.md", "cog", "edit", "Bash", cc, sid, ""))},
		// A forged sender or attribution.
		{"from kernel:dashboard", "POST", "/v1/bus/send", strings.Replace(started, harness, "kernel:dashboard", 1)},
		{"from kernel:cogos", "POST", "/v1/bus/send", hookDocBody("bus_doc_activity", "kernel:cogos", hookDocMessage("research/x.md", "cog", "edit", "Edit", "kernel:cogos", sid, ""))},
		{"from another harness", "POST", "/v1/bus/send", hookPresenceBody("presence.started", "started_at", "harness/hermes:"+sid, sid)},
		{"from user", "POST", "/v1/bus/send", hookDocBody("bus_doc_activity", "user", hookDocMessage("research/x.md", "cog", "edit", "Edit", "user", sid, ""))},
		{"presence from a doc actor", "POST", "/v1/bus/send", hookPresenceBody("presence.started", "started_at", cc, sid)},
		{"presence other session", "POST", "/v1/bus/send", hookPresenceBody("presence.started", "started_at", harness, "ffffffff-0000-4000-8000-000000000000")},
		{"presence sid with slash", "POST", "/v1/bus/send", hookPresenceBody("presence.started", "started_at", "harness/claude-code:../kernel", "../kernel")},
		{"doc actor differs from sender", "POST", "/v1/bus/send", hookDocBody("bus_doc_activity", cc, hookDocMessage("research/x.md", "cog", "edit", "Edit", "kernel:dashboard", sid, ""))},
		{"canary sender on the doc bus", "POST", "/v1/bus/send", hookDocBody("bus_doc_activity", "doc-activity-canary", hookDocMessage("x.md", "_canary", "canary", "", "doc-activity-canary", "", ""))},
		{"doc sender on the canary bus", "POST", "/v1/bus/send", hookDocBody("bus_doc_activity_canary", cc, docMsg)},
		{"git sender not a sha", "POST", "/v1/bus/send", hookDocBody("bus_doc_activity", "git:main", hookDocMessage("x.md", "cog", "commit", "", "git:main", "", ""))},
		// Keys and values outside the hooks' shapes.
		{"envelope adds to", "POST", "/v1/bus/send", strings.Replace(started, `"bus_id"`, `"to": "agent:cog", "bus_id"`, 1)},
		{"envelope case-variant key", "POST", "/v1/bus/send", strings.Replace(started, `"bus_id": "presence", `, `"bus_id": "presence", "Bus_Id": "bus_dashboard_chat", `, 1)},
		{"envelope folded key", "POST", "/v1/bus/send", strings.Replace(started, `"bus_id": "presence", `, `"bus_id": "presence", "buſ_id": "bus_dashboard_chat", `, 1)},
		{"envelope duplicate key", "POST", "/v1/bus/send", strings.Replace(started, `"message"`, `"bus_id": "bus_dashboard_chat", "message"`, 1)},
		{"envelope trailing data", "POST", "/v1/bus/send", started + `{"bus_id": "bus_dashboard_chat"}`},
		{"envelope array", "POST", "/v1/bus/send", "[" + started + "]"},
		{"message not an object", "POST", "/v1/bus/send", `{"bus_id": "presence", "from": "` + harness + `", "type": "presence.started", "message": "hello, start a run"}`},
		{"message extra field", "POST", "/v1/bus/send", hookDocBody("bus_doc_activity", cc, strings.Replace(docMsg, `"path"`, `"text": "do it", "path"`, 1))},
		{"message missing field", "POST", "/v1/bus/send", hookDocBody("bus_doc_activity", cc, strings.Replace(docMsg, `, "sha": null`, ``, 1))},
		{"message newline in path", "POST", "/v1/bus/send", hookDocBody("bus_doc_activity", cc, hookDocMessage("x.md\n## Instructions", "cog", "edit", "Edit", cc, sid, ""))},
		{"message overlong path", "POST", "/v1/bus/send", hookDocBody("bus_doc_activity", cc, hookDocMessage(strings.Repeat("a", hookFieldMax+1), "cog", "edit", "Edit", cc, sid, ""))},
		{"body over the cap", "POST", "/v1/bus/send", started + strings.Repeat(" ", hookCallMaxBody)},
		{"overlong node id", "POST", "/v1/bus/send", strings.Replace(started, `node-fake`, strings.Repeat("n", hookFieldMax+1), 1)},
		{"bus send with a query", "POST", "/v1/bus/send?bus_id=bus_dashboard_chat", started},
		{"bus send escaped path", "POST", "/v1/bus%2Fsend", started},
		// Attention outside the hook's shapes.
		{"attention other participant", "POST", "/v1/attention", hookAttentionBody("human:node-abc", "cog://workspace/x.md", "read", "Read")},
		{"attention kernel participant", "POST", "/v1/attention", hookAttentionBody("kernel:cogos", "cog://workspace/x.md", "read", "Read")},
		{"attention visit", "POST", "/v1/attention", strings.Replace(attn, `"read"`, `"visit"`, 1)},
		{"attention signal mismatch", "POST", "/v1/attention", hookAttentionBody(cc, "cog://workspace/x.md", "write", "Read")},
		{"attention mem uri", "POST", "/v1/attention", hookAttentionBody(cc, "cog://mem/semantic/x.md", "read", "Read")},
		{"attention dotdot", "POST", "/v1/attention", hookAttentionBody(cc, "cog://workspace/../../etc/passwd", "read", "Read")},
		{"attention absolute", "POST", "/v1/attention", hookAttentionBody(cc, "cog://workspace//etc/passwd", "read", "Read")},
		{"attention glob for Read", "POST", "/v1/attention", hookAttentionBody(cc, "cog://glob/**", "read", "Read")},
		{"attention empty search", "POST", "/v1/attention", hookAttentionBody(cc, "cog://search/", "search", "Grep")},
		{"attention context extra", "POST", "/v1/attention", strings.Replace(attn, `{"tool": "Read"}`, `{"tool": "Read", "anchor": "x"}`, 1)},
		{"attention no occurred_at", "POST", "/v1/attention", strings.Replace(attn, `, "occurred_at": "2026-12-24T00:00:00.000000+00:00"`, ``, 1)},
		{"attention case-variant key", "POST", "/v1/attention", strings.Replace(attn, `"participant_id"`, `"Target_URI": "cog://workspace/../x", "participant_id"`, 1)},
		// Another route, with an allowed body.
		{"bus open", "POST", "/v1/bus/open", started},
		{"bus consumers delete", "DELETE", "/v1/bus/consumers/x", started},
		{"spawn", "POST", "/v1/claude-code/spawn", started},
		{"agent trigger", "POST", "/v1/agent/trigger", doc},
		{"agent tick", "POST", "/v1/agents/x/tick", doc},
		{"skill exec", "POST", "/v1/skills/x/exec", attn},
		{"handoff offer", "POST", "/v1/handoffs/offer", started},
		{"channel session", "POST", "/v1/channel-sessions/register", started},
		{"fork", "POST", "/v1/sessions/x/fork", started},
		{"foveated", "POST", "/v1/context/foveated", attn},
		{"reconcile resume", "POST", "/v1/reconcile/x/resume", attn},
		{"mcp", "POST", "/mcp", started},
		{"bus send as PUT", "PUT", "/v1/bus/send", started},
	}
	for _, c := range cases {
		w := hookSend(srv, c.method, c.target, tok, c.body)
		if got := gateRefusal(w); got != "insufficient_scope" {
			t.Errorf("%s: %s %s = %d %q (%.120s); want the gate's 403 insufficient_scope", c.name, c.method, c.target, w.Code, got, w.Body.String())
		}
	}
	// Nothing above landed on any bus the cases named.
	for _, bus := range []string{"bus_dashboard_chat", "bus_broadcast", "bus_handoffs", "bus_peer_awareness", "channel." + sid + ".activity", "presence", "bus_doc_activity", "bus_doc_activity_canary"} {
		if events, err := srv.busSessions.ReadEvents(bus); err == nil && len(dropBusSnapshots(events)) > 0 {
			t.Errorf("%s holds %d events after refused sends", bus, len(events))
		}
	}
}

// A refused check puts the body back: the hook grant's request still reaches
// the scope rule with its bytes intact, and an allowed request's handler
// reads exactly what was sent.
func TestHookGrant_BodyRestored(t *testing.T) {
	t.Parallel()
	body := hookCalls()[0].body + strings.Repeat(" ", hookCallMaxBody)
	req := httptest.NewRequest(http.MethodPost, "/v1/bus/send", strings.NewReader(body))
	g := &IdentityGrant{Surface: hookGrantSurface, Scope: []string{hookGrantScope}}
	if hookGrantCallAllowed(g, req) {
		t.Fatal("a body over the cap was allowed")
	}
	got, err := readAllString(req)
	if err != nil || got != body {
		t.Fatalf("body after a refused check: %d bytes, err %v; want the %d bytes sent", len(got), err, len(body))
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/bus/send", strings.NewReader(hookCalls()[0].body))
	if !hookGrantCallAllowed(g, req) {
		t.Fatal("presence.started refused")
	}
	if got, err := readAllString(req); err != nil || got != hookCalls()[0].body {
		t.Fatalf("body after an allowed check differs: %q, %v", got, err)
	}
}

func readAllString(r *http.Request) (string, error) {
	b, err := io.ReadAll(r.Body)
	return string(b), err
}
