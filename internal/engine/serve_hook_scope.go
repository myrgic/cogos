// serve_hook_scope.go — the hook grant's own calls through the grant gate.
//
// The Claude Code hooks present a grant on surface "hook" with scope
// ["hook"]. Two of their kernel calls land on routes that take ScopeWrite
// (requiredScopeForRequest): POST /v1/bus/send and POST /v1/attention. This
// file lets that grant make exactly those calls, in exactly the shapes the
// hooks send, and nothing else. It does not give the grant ScopeWrite, and it
// does not open either route to the grant in general: any other bus, event
// type, sender, field or value falls through to the scope rule and is refused
// with 403 insufficient_scope.
//
// Allowed, all as POST with no query and an unescaped path:
//
//	/v1/bus/send   bus "presence", type presence.started | presence.ended,
//	               from "harness/claude-code:<sid>"
//	               (.cog/hooks/session-start.d/51-presence-started.py,
//	               .cog/hooks/session-end.d/51-presence-ended.py)
//	/v1/bus/send   bus "bus_doc_activity", type doc.modified.v1,
//	               from "claude-code:<sid>" | "git:<short sha>" | "fswatch:<root>"
//	               (.cog/lib/doc_activity.py: the PostToolUse hook, the git
//	               post-commit producer and the fswatch tier)
//	/v1/bus/send   bus "bus_doc_activity_canary", type doc.modified.v1,
//	               from "doc-activity-canary" (.cog/lib/doc_activity_canary.py)
//	/v1/attention  participant "claude-code:<sid>", a Read/Grep/Glob/Edit/Write
//	               signal on a cog://workspace/, cog://search/ or cog://glob/ URI
//	               (.cog/hooks/post-tool-use.d/16-attention-signal.py)
//
// The paths above are in the workspace repository that installs the hooks.
//
// The body is read here (bounded) and put back for the handler. The envelope
// must carry exactly the hooks' keys, spelled exactly: the handlers decode
// with encoding/json, which matches keys case-insensitively, so an extra
// "Bus_Id" key could otherwise change what the handler sees. Every string is
// one line (no control characters) and bounded. The bus message must be the
// hooks' own JSON object, with the same fields, and its actor must be the
// envelope's sender.
//
// What these lines reach. No kernel consumer acts on the three buses: the
// dashboard inlet starts an agent cycle only for bus_dashboard_chat
// (dashboard_inlet.go), the vitals recorder reads only bus_kernel_proprio,
// the peer-awareness packet reads channel.<sid>.activity, bus_handoffs,
// bus_broadcast and bus_peer_awareness, and the session registry reads
// bus_sessions and bus_handoffs. A line sent under this allowance is stored,
// published to that bus's own stream subscribers and returned by the bus read
// routes; it wakes and starts nothing. Outside the kernel, the workspace's
// UserPromptSubmit hook reads the bus_doc_activity file and shows each row's
// path, root, op and actor in the session's context, which is why those
// fields are held to one bounded line. An attention signal is not a bus line:
// it is appended to the attention log, which the peer-awareness packet reads
// for co-focus lines (participant and target URI) that reach a prompt through
// the session-awareness hook and the foveated peers block, and it boosts the
// target file in the attentional field. It starts no run either.

package engine

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// hookGrantSurface and hookGrantScope identify the hook grant. Both must
// match: a grant on another surface that carries "hook", or a hook-surface
// grant without it, gets no allowance.
const (
	hookGrantSurface = "hook"
	hookGrantScope   = "hook"
)

// hookCallMaxBody bounds the body read here. The hooks' bodies are a few
// hundred bytes; a larger one is not theirs.
const hookCallMaxBody = 16 << 10

// hookFieldMax bounds one string field (a path or repo is the longest).
const hookFieldMax = 1024

var (
	hookSIDRe      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,127}$`)
	hookRootIDRe   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,63}$`)
	hookShortSHARe = regexp.MustCompile(`^[0-9a-f]{0,9}$`)
	hookSHARe      = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
)

// hookDocCanaryActor is doc_activity_canary.py's sender and actor.
const hookDocCanaryActor = "doc-activity-canary"

// isHookGrant reports whether g is the hook grant (surface and scope).
func isHookGrant(g *IdentityGrant) bool {
	if g == nil || g.Surface != hookGrantSurface {
		return false
	}
	for _, sc := range g.Scope {
		if sc == hookGrantScope {
			return true
		}
	}
	return false
}

// hookGrantCallAllowed reports whether r is one of the hook calls above made
// with the hook grant g. When it reads r.Body it always puts an equivalent
// body back, allowed or not, so the request can continue either way.
func hookGrantCallAllowed(g *IdentityGrant, r *http.Request) bool {
	if !isHookGrant(g) || r.Method != http.MethodPost || r.URL.RawPath != "" || r.URL.RawQuery != "" {
		return false
	}
	var check func([]byte) bool
	switch r.URL.Path {
	case "/v1/bus/send":
		check = hookBusSendAllowed
	case "/v1/attention":
		check = hookAttentionAllowed
	default:
		return false
	}
	if r.Body == nil {
		return false
	}
	orig := r.Body
	buf, err := io.ReadAll(io.LimitReader(orig, hookCallMaxBody+1))
	r.Body = hookRestoredBody{Reader: io.MultiReader(bytes.NewReader(buf), orig), Closer: orig}
	if err != nil || len(buf) > hookCallMaxBody {
		return false
	}
	return check(buf)
}

// hookRestoredBody is the body put back after the check: the bytes read,
// then whatever was left, closed through the original body.
type hookRestoredBody struct {
	io.Reader
	io.Closer
}

// hookObject decodes body as one JSON object whose keys are exactly want
// (spelled exactly, each once). json.Unmarshal refuses trailing data.
func hookObject(body []byte, want ...string) (map[string]json.RawMessage, bool) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil || m == nil || len(m) != len(want) {
		return nil, false
	}
	for _, k := range want {
		if _, ok := m[k]; !ok {
			return nil, false
		}
	}
	return m, true
}

// hookLine is a bounded one-line string: no control characters, valid text.
func hookLine(s string) bool {
	if s == "" || len(s) > hookFieldMax {
		return false
	}
	for _, c := range s {
		if c < 0x20 || c == 0x7f || c == '\uFFFD' || c == '\u2028' || c == '\u2029' {
			return false
		}
	}
	return true
}

// hookString reads m[k] as a JSON string held to hookLine.
func hookString(m map[string]json.RawMessage, k string) (string, bool) {
	var s string
	if err := json.Unmarshal(m[k], &s); err != nil || !hookLine(s) {
		return "", false
	}
	return s, true
}

// hookOptString reads m[k] as null or a hookString; isNull reports null.
func hookOptString(m map[string]json.RawMessage, k string) (s string, isNull, ok bool) {
	if bytes.Equal(bytes.TrimSpace(m[k]), []byte("null")) {
		return "", true, true
	}
	s, ok = hookString(m, k)
	return s, false, ok
}

// hookBusSendAllowed checks a POST /v1/bus/send body against the hooks' sends.
func hookBusSendAllowed(body []byte) bool {
	env, ok := hookObject(body, "bus_id", "from", "type", "message")
	if !ok {
		return false
	}
	busID, ok1 := hookString(env, "bus_id")
	from, ok2 := hookString(env, "from")
	typ, ok3 := hookString(env, "type")
	var message string
	ok4 := json.Unmarshal(env["message"], &message) == nil && message != "" && len(message) <= hookCallMaxBody
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return false
	}
	switch busID {
	case "presence":
		return hookPresenceAllowed(typ, from, message)
	case "bus_doc_activity":
		return typ == "doc.modified.v1" && from != hookDocCanaryActor && hookDocAllowed(from, message, false)
	case "bus_doc_activity_canary":
		return typ == "doc.modified.v1" && from == hookDocCanaryActor && hookDocAllowed(from, message, true)
	}
	return false
}

// hookPresenceAllowed checks a presence.started / presence.ended send: the
// sender is the session's harness id and the payload names the same session.
func hookPresenceAllowed(typ, from, message string) bool {
	var stamp string
	switch typ {
	case "presence.started":
		stamp = "started_at"
	case "presence.ended":
		stamp = "ended_at"
	default:
		return false
	}
	sid, ok := strings.CutPrefix(from, "harness/claude-code:")
	if !ok || !hookSIDRe.MatchString(sid) {
		return false
	}
	m, ok := hookObject([]byte(message), "iss", "sub", "aud", "node_id", "harness_session_id", stamp)
	if !ok {
		return false
	}
	for _, k := range []string{"iss", "sub", "aud", "node_id", stamp} {
		if _, ok := hookString(m, k); !ok {
			return false
		}
	}
	got, ok := hookString(m, "harness_session_id")
	return ok && got == sid
}

// hookDocActor reports whether from is one of doc_activity.py's senders.
func hookDocActor(from string) bool {
	switch {
	case strings.HasPrefix(from, "claude-code:"):
		sid := strings.TrimPrefix(from, "claude-code:")
		return hookSIDRe.MatchString(sid)
	case strings.HasPrefix(from, "git:"):
		return hookShortSHARe.MatchString(strings.TrimPrefix(from, "git:"))
	case strings.HasPrefix(from, "fswatch:"):
		return hookRootIDRe.MatchString(strings.TrimPrefix(from, "fswatch:"))
	}
	return false
}

// hookDocAllowed checks a doc.modified.v1 message: doc_activity.emit's
// fields, its actor equal to the sender. canary is the probe bus, whose
// sender and op are the canary's own.
func hookDocAllowed(from, message string, canary bool) bool {
	if !canary && !hookDocActor(from) {
		return false
	}
	m, ok := hookObject([]byte(message), "path", "root", "repo", "op", "tool", "actor", "session_id", "sha", "ts")
	if !ok {
		return false
	}
	if actor, ok := hookString(m, "actor"); !ok || actor != from {
		return false
	}
	op, ok := hookString(m, "op")
	if !ok {
		return false
	}
	switch {
	case canary && op != "canary":
		return false
	case !canary && op != "edit" && op != "write" && op != "commit":
		return false
	}
	root, ok := hookString(m, "root")
	if !ok || !hookRootIDRe.MatchString(root) {
		return false
	}
	for _, k := range []string{"path", "repo", "ts"} {
		if _, ok := hookString(m, k); !ok {
			return false
		}
	}
	tool, toolNull, ok := hookOptString(m, "tool")
	if !ok || (!toolNull && tool != "Edit" && tool != "Write" && tool != "MultiEdit" && tool != "NotebookEdit") {
		return false
	}
	sid, sidNull, ok := hookOptString(m, "session_id")
	if !ok || (!sidNull && !hookSIDRe.MatchString(sid)) {
		return false
	}
	// sha: null, or the commit's hex sha ("" when the post-commit producer
	// was given none).
	if bytes.Equal(bytes.TrimSpace(m["sha"]), []byte(`""`)) {
		return true
	}
	sha, shaNull, ok := hookOptString(m, "sha")
	return ok && (shaNull || hookSHARe.MatchString(sha))
}

// hookAttentionSignals maps each tool the attention hook reports to its
// signal type and the target URI prefixes it builds (extract_target).
var hookAttentionSignals = map[string]struct {
	signal   string
	prefixes []string
}{
	"Read":  {"read", []string{"cog://workspace/"}},
	"Edit":  {"write", []string{"cog://workspace/"}},
	"Write": {"write", []string{"cog://workspace/"}},
	"Grep":  {"search", []string{"cog://workspace/", "cog://search/"}},
	"Glob":  {"traverse", []string{"cog://glob/"}},
}

// hookAttentionAllowed checks a POST /v1/attention body against
// 16-attention-signal.py's emit_signal.
func hookAttentionAllowed(body []byte) bool {
	m, ok := hookObject(body, "participant_id", "target_uri", "signal_type", "context", "occurred_at")
	if !ok {
		return false
	}
	participant, ok := hookString(m, "participant_id")
	if !ok {
		return false
	}
	if sid, ok := strings.CutPrefix(participant, "claude-code:"); !ok || !hookSIDRe.MatchString(sid) {
		return false
	}
	ctx, ok := hookObject(m["context"], "tool")
	if !ok {
		return false
	}
	tool, ok := hookString(ctx, "tool")
	if !ok {
		return false
	}
	want, known := hookAttentionSignals[tool]
	if !known {
		return false
	}
	if signal, ok := hookString(m, "signal_type"); !ok || signal != want.signal {
		return false
	}
	if _, ok := hookString(m, "occurred_at"); !ok {
		return false
	}
	target, ok := hookString(m, "target_uri")
	if !ok {
		return false
	}
	for _, p := range want.prefixes {
		rest, ok := strings.CutPrefix(target, p)
		if !ok || rest == "" {
			continue
		}
		if p == "cog://workspace/" && !hookWorkspaceRel(rest) {
			return false
		}
		return true
	}
	return false
}

// hookWorkspaceRel reports whether rel is a plain relative path inside the
// workspace (the attention handler boosts filepath.Join(root, rel)): "." (a
// Grep of the workspace root), or no leading slash, no backslash, no empty,
// "." or ".." segment.
func hookWorkspaceRel(rel string) bool {
	if rel == "." {
		return true
	}
	if strings.HasPrefix(rel, "/") || strings.ContainsRune(rel, '\\') {
		return false
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}
