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
//	               post-commit producer, and the fswatch tier in
//	               .cog/lib/doc_activity_watch.sh)
//	/v1/bus/send   bus "bus_doc_activity_canary", type doc.modified.v1,
//	               from "doc-activity-canary" (.cog/lib/doc_activity_canary.py)
//	/v1/attention  participant "claude-code:<sid>", a Read/Grep/Glob/Edit/Write
//	               signal on a cog://workspace/, cog://search/ or cog://glob/ URI
//	               (.cog/hooks/post-tool-use.d/16-attention-signal.py)
//
// The paths above are in the workspace repository that installs the hooks;
// testdata/hook_producers holds bodies captured from those producers.
//
// The checks. The body is read here (bounded). Every JSON object in it, the
// envelope and the bus message alike, must carry exactly the hooks' keys,
// spelled exactly and each once: the handlers decode with encoding/json, which
// matches keys case-insensitively, and a decode into a map keeps only the last
// copy of a key while a decode into a struct field keeps the first, so a
// repeated or case-variant key could carry a value nothing here looked at.
// Every string is one bounded line: no control or format character (C0, C1
// and DEL, bidi and zero-width marks, the BOM), no U+2028, U+2029 or U+FFFD,
// so nothing Python's str.splitlines() breaks on, and no character that
// renders as nothing (variation selectors, default-ignorable code points,
// Hangul fillers). Each value is held to its producer's shape: senders, ops
// and tools from fixed sets, repo-relative doc paths and identity fields in
// conservative charsets, timestamps in UTC, in the producer's own layout, at
// most ten minutes old and at most a minute ahead of the kernel's clock. An
// attention target under cog://workspace/ must name a file or directory that
// exists under the workspace root, reached without a symlink that leaves it:
// the handler boosts that path in the attentional field, and a boost on a
// path the field does not hold adds an entry that stays until the next scan.
// Attention signals and bus sends are each limited per grant (token buckets of
// hookAttentionBurst and hookBusSendBurst, each refilled at that many per
// minute); over a limit the gate answers 429, unless the grant also carries
// write, under which the call would pass the scope rule anyway.
//
// What reaches the handler. An allowed call's body is replaced by one built
// from the checked values only, in the producer's key order, so the stored
// bus message and the attention record hold exactly the fields checked.
// Timestamps are written back from the parsed instant in UTC, in the
// producer's layout, so a row's ts string sorts in time order (the
// doc_activity consumer sorts the raw strings). A refused call's body is put
// back as sent, for the scope rule.
//
// What these lines reach. No bus handler acts on the three buses, and nothing
// here starts a run: a line sent under this allowance is stored, published to
// that bus's stream subscribers and returned by the bus read routes. Outside
// the kernel, the workspace's UserPromptSubmit hook
// (.cog/hooks/context-pipeline.py) reads the bus_doc_activity file and shows
// each row's path, root, op and actor, ordered by ts, in Claude Code session
// context. An attention signal is not a bus line: it is appended to the
// attention log, which the peer-awareness packet reads for co-focus lines
// (participant and target URI), and it boosts the target in the attentional
// field, whose fovea (Fovea()) reaches the local agent harness's field_top
// observation and the observer's consolidation doc. The hook grant is one
// node-wide grant, so the actor and session named in a call cannot be bound
// to the caller that sent it; the shapes above bound what any holder of the
// grant can put there.

package engine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// hookGrantSurface and hookGrantScope identify the hook grant. Both must
// match: a grant on another surface that carries "hook", or a hook-surface
// grant without it, gets no allowance.
const (
	hookGrantSurface = "hook"
	hookGrantScope   = "hook"
)

const (
	// hookCallMaxBody bounds the body read here. The hooks' bodies are a few
	// hundred bytes; a larger one is not theirs.
	hookCallMaxBody = 16 << 10

	// hookMessageMax bounds the bus message (the decoded inner JSON). The
	// producers' messages are under 600 bytes; with every field at its cap
	// below (path 320, repo 256, session 128, actor 140, sha 64, ts, keys) a
	// doc message stays near 1.1 KiB, so 2 KiB leaves headroom without room
	// for a block of text.
	hookMessageMax = 2 << 10

	// hookFieldMax bounds any other string field.
	hookFieldMax = 1024

	// hookPathMax bounds a repo-relative path. The workspace's longest tracked
	// doc path is 301 bytes (a 50-byte directory and a filename near the
	// 255-byte NAME_MAX), so 256 would refuse real rows.
	hookPathMax = 320

	// hookRepoMax bounds the absolute repo path a doc event carries.
	hookRepoMax = 256

	// hookPatternMax is the hook's own cap on a search pattern (pattern[:80],
	// in characters), applied to glob patterns too.
	hookPatternMax = 80

	// hookClockSkew bounds how old a timestamp may be, and hookClockAhead how
	// far it may sit ahead of the kernel's clock. The producers stamp
	// datetime.now(timezone.utc) at send time on the same node, so a stamp
	// is never meant to be in the future; a minute covers clock steps.
	hookClockSkew  = 10 * time.Minute
	hookClockAhead = time.Minute

	// hookAttentionBurst is the per-grant attention budget: a bucket of this
	// many signals, refilled at the same number per minute. The hook grant is
	// one node-wide grant, so every Claude Code session on the node draws on
	// it; at one signal per tool call, several busy sessions stay under it.
	hookAttentionBurst = 300

	// hookBusSendBurst is the per-grant bus send budget, a bucket separate
	// from attention's: this many sends, refilled at the same number per
	// minute. A tool call sends at most one doc line, and a session two
	// presence lines.
	hookBusSendBurst = 600
)

var (
	hookSIDRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,127}$`)
	hookRootIDRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_-]{0,63}$`)
	hookShortSHARe  = regexp.MustCompile(`^[0-9a-f]{0,9}$`)
	hookSHARe       = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	hookCanarySIDRe = regexp.MustCompile(`^COGOS-DOC-ACTIVITY-CANARY-[0-9]{1,12}$`)

	// hookIdentRe holds the presence payload's iss, sub, aud and node_id.
	// The producers default them to cog.os/v1, claude, claude-code and the
	// short hostname (or "unknown-node"); COGOS_IDENTITY_ISS/SUB/AUD and
	// COGOS_NODE_ID override them. Hostnames are letters, digits and hyphens
	// (an underscore turns up on some hosts).
	hookIdentRe = regexp.MustCompile(`^[A-Za-z0-9._:/@-]{1,128}$`)
)

// hookDocCanaryActor is doc_activity_canary.py's sender and actor, and
// hookDocCanaryRoot/Repo the root and repo its probe names.
const (
	hookDocCanaryActor = "doc-activity-canary"
	hookDocCanaryRoot  = "_canary"
	hookDocCanaryRepo  = "__canary__"
)

// hookDocSuffixes is doc_activity.DOC_SUFFIXES: classify drops anything else.
var hookDocSuffixes = []string{".md", ".cog.md", ".tex", ".txt", ".rst", ".org"}

// hookCallVerdict is what the gate does with a request under the hook grant.
type hookCallVerdict int

const (
	hookCallNotAllowed  hookCallVerdict = iota // fall through to the scope rule
	hookCallAllowed                            // pass to the handler
	hookCallRateLimited                        // 429: an allowed call over its budget
)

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

// hookGrantCall decides r under the hook grant g. An allowed (or rate-limited)
// request's body is replaced with the checked body; any other request read
// here gets its body back as sent, so it can continue to the scope rule.
func (s *Server) hookGrantCall(g *IdentityGrant, r *http.Request) hookCallVerdict {
	if !isHookGrant(g) || r.Method != http.MethodPost || r.URL.RawPath != "" || r.URL.RawQuery != "" {
		return hookCallNotAllowed
	}
	var check func([]byte, time.Time) ([]byte, bool)
	var limiter *hookRateLimiter
	var burst float64
	switch r.URL.Path {
	case "/v1/bus/send":
		check, limiter, burst = hookBusSendAllowed, &s.hookBusSends, hookBusSendBurst
	case "/v1/attention":
		root := s.hookWorkspaceRoot()
		check = func(b []byte, now time.Time) ([]byte, bool) { return hookAttentionAllowed(b, now, root) }
		limiter, burst = &s.hookAttention, hookAttentionBurst
	default:
		return hookCallNotAllowed
	}
	if r.Body == nil {
		return hookCallNotAllowed
	}
	orig := r.Body
	buf, err := io.ReadAll(io.LimitReader(orig, hookCallMaxBody+1))
	if err != nil || len(buf) > hookCallMaxBody {
		r.Body = hookRestoredBody{Reader: io.MultiReader(bytes.NewReader(buf), orig), Closer: orig}
		return hookCallNotAllowed
	}
	canon, ok := check(buf, time.Now())
	if !ok {
		r.Body = hookRestoredBody{Reader: bytes.NewReader(buf), Closer: orig}
		return hookCallNotAllowed
	}
	r.Body = hookRestoredBody{Reader: bytes.NewReader(canon), Closer: orig}
	r.ContentLength = int64(len(canon))
	r.Header.Del("Content-Length")
	// A grant that also carries write would pass the scope rule with this
	// call, so it is not held to the budget.
	if !grantHasScope(g, ScopeWrite) && !limiter.allow(hookGrantKey(g), burst, time.Now()) {
		return hookCallRateLimited
	}
	return hookCallAllowed
}

// hookWorkspaceRoot is the root attention targets resolve under, or "" (every
// workspace target refused) when the server has no config.
func (s *Server) hookWorkspaceRoot() string {
	if s.cfg == nil {
		return ""
	}
	return s.cfg.WorkspaceRoot
}

// hookRestoredBody is the body put back after the check, closed through the
// original body.
type hookRestoredBody struct {
	io.Reader
	io.Closer
}

// hookGrantKey names g for the rate limiter.
func hookGrantKey(g *IdentityGrant) string {
	if g.GrantID != "" {
		return g.GrantID
	}
	return g.IntegrityHash
}

// hookRateLimiter is a token bucket for the hook grant. The zero value is
// ready. It holds one bucket: the registry keeps one live grant per surface
// (VerifyAny looks only at bySurface) and the allowance takes only the
// "hook" surface, so one grant at a time reaches allow. A different key
// means the hook grant was re-minted and the old one no longer verifies, so
// the bucket starts over, full, for the new grant.
type hookRateLimiter struct {
	mu     sync.Mutex
	key    string
	tokens float64
	last   time.Time
}

// allow takes one token for key at now, reporting whether there was one.
// The bucket holds up to burst tokens and refills at burst per minute.
func (l *hookRateLimiter) allow(key string, burst float64, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.key != key || l.last.IsZero() {
		l.key, l.tokens, l.last = key, burst, now
	}
	if el := now.Sub(l.last); el > 0 {
		l.tokens += el.Minutes() * burst
		if l.tokens > burst {
			l.tokens = burst
		}
	}
	l.last = now
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	return true
}

// ─── JSON shape ──────────────────────────────────────────────────────────────

// hookNoDupKeys reports whether b is exactly one JSON value in which no
// object, at any depth, names a key twice (keys compared after unescaping).
func hookNoDupKeys(b []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	type frame struct {
		obj     bool
		wantKey bool
		keys    map[string]struct{}
	}
	var st []*frame
	done := false
	valueEnded := func() {
		if n := len(st); n > 0 && st[n-1].obj {
			st[n-1].wantKey = true
		} else if n == 0 {
			done = true
		}
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return done && len(st) == 0
		}
		if err != nil || done {
			return false
		}
		if n := len(st); n > 0 && st[n-1].obj && st[n-1].wantKey {
			top := st[n-1]
			if d, ok := tok.(json.Delim); ok && d == '}' {
				st = st[:n-1]
				valueEnded()
				continue
			}
			k, ok := tok.(string)
			if !ok {
				return false
			}
			if _, dup := top.keys[k]; dup {
				return false
			}
			top.keys[k] = struct{}{}
			top.wantKey = false
			continue
		}
		switch tok {
		case json.Delim('{'):
			st = append(st, &frame{obj: true, wantKey: true, keys: map[string]struct{}{}})
		case json.Delim('['):
			st = append(st, &frame{})
		case json.Delim(']'):
			if len(st) == 0 {
				return false
			}
			st = st[:len(st)-1]
			valueEnded()
		default:
			valueEnded()
		}
	}
}

// hookObject decodes body as one JSON object whose keys are exactly want
// (spelled exactly, each once, at every depth). json.Unmarshal refuses
// trailing data.
func hookObject(body []byte, want ...string) (map[string]json.RawMessage, bool) {
	if !hookNoDupKeys(body) {
		return nil, false
	}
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

// hookRuneRefused reports a rune no hook field may hold: a control character
// (C0, DEL, C1 including U+0085), a format character (bidi controls such as
// U+202E and U+2066, U+200B, U+2060, U+FEFF), the line and paragraph
// separators, U+FFFD (what invalid UTF-8 decodes to), or a character that
// renders as nothing (hookInvisibleRune). Every character Python's
// str.splitlines() breaks on is among them.
func hookRuneRefused(c rune) bool {
	return unicode.IsControl(c) || unicode.Is(unicode.Cf, c) || c == '\u2028' || c == '\u2029' || c == utf8.RuneError || hookInvisibleRune(c)
}

// hookInvisibleRune reports a character that is not a control or format
// character but renders as nothing, so a string can differ from what a reader
// sees: variation selectors (U+FE00-FE0F, U+E0100-E01EF and the Mongolian
// free variation selectors U+180B-180D, U+180F), the other default-ignorable
// code points (U+034F, U+17B4, U+17B5, the Hangul fillers U+115F, U+1160,
// U+3164 and U+FFA0, and more), and U+180E.
func hookInvisibleRune(c rune) bool {
	switch {
	case c == '\u034f', c == '\u115f', c == '\u1160', c == '\u17b4', c == '\u17b5',
		'\u180b' <= c && c <= '\u180f', c == '\u3164', c == '\uffa0':
		return true
	}
	return unicode.In(c, unicode.Variation_Selector, unicode.Other_Default_Ignorable_Code_Point)
}

// hookLine is a bounded one-line string.
func hookLine(s string, max int) bool {
	if s == "" || len(s) > max || !utf8.ValidString(s) {
		return false
	}
	for _, c := range s {
		if hookRuneRefused(c) {
			return false
		}
	}
	return true
}

// hookPathRune is the path charset: letters (any script), digits, combining
// marks (decomposed names, as macOS can hand back), space and ._-/@+(),&[] .
// No backslash, backtick, pipe, braces, angle brackets or quotes. Square
// brackets are in for names such as "[1909.10863] Introduction.md" and
// "app/[id]/page.tsx"; hookRelPath refuses "](", so a path cannot hold a
// markdown inline link or image ("[x](y)", "![x](y)") where the doc table
// or the Active Attention table shows it. A pipe would split a table cell.
func hookPathRune(c rune) bool {
	if c < utf8.RuneSelf {
		return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.ContainsRune(" ._-/@+(),&[]", c)
	}
	return unicode.IsLetter(c) || unicode.IsDigit(c) || unicode.In(c, unicode.Mn, unicode.Mc)
}

// hookRelPath reports whether p is a relative path of at most max bytes in
// the path charset: no leading slash, no empty, "." or ".." segment, and no
// "](" (a markdown link's join; see hookPathRune).
func hookRelPath(p string, max int) bool {
	if !hookLine(p, max) || strings.HasPrefix(p, "/") || strings.Contains(p, "](") {
		return false
	}
	for _, c := range p {
		if !hookPathRune(c) {
			return false
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// hookDocPath is a doc_activity path: repo-relative, with a doc suffix.
func hookDocPath(p string) bool {
	if !hookRelPath(p, hookPathMax) {
		return false
	}
	for _, suf := range hookDocSuffixes {
		if strings.HasSuffix(p, suf) {
			return true
		}
	}
	return false
}

// hookRepoPath is doc_activity's repo: a root's resolved absolute path.
func hookRepoPath(p string) bool {
	rest, ok := strings.CutPrefix(p, "/")
	return ok && hookRelPath(rest, hookRepoMax-1)
}

// hookPatternRune is the path charset plus the glob and regex metacharacters
// a Grep or Glob pattern needs, alternation's pipe among them. Backtick and
// angle brackets stay out. A pattern target is not a path: it is never shown
// in a table (the peer-awareness packet lists targets on a plain line), and
// uriToFSPath maps no cog://search/ or cog://glob/ URI to a field path.
func hookPatternRune(c rune) bool {
	return hookPathRune(c) || strings.ContainsRune(`*?[]{}\^$!=:#%;~'"|`, c)
}

// hookPattern is a search or glob pattern as the attention hook sends it.
func hookPattern(p string) bool {
	if !hookLine(p, hookFieldMax) || utf8.RuneCountInString(p) > hookPatternMax {
		return false
	}
	for _, c := range p {
		if !hookPatternRune(c) {
			return false
		}
	}
	return true
}

// hookFresh reports whether t is at most hookClockSkew before now and at most
// hookClockAhead after it.
func hookFresh(t, now time.Time) bool {
	d := now.Sub(t)
	return -hookClockAhead <= d && d <= hookClockSkew
}

// hookISOTime checks an RFC 3339 timestamp in UTC ("+00:00" or "Z"), fresh
// by hookFresh, and returns it as Python's
// datetime.now(timezone.utc).isoformat() writes it, which is what the doc and
// attention producers send: "2006-01-02T15:04:05.000000+00:00", or with no
// fraction when the microseconds are zero. Another offset is refused: the
// doc_activity consumer sorts the raw ts strings, and "now" written at
// +14:00 (or +23:59) sorts above every UTC row for up to 14 (or 24) hours.
func hookISOTime(s string, now time.Time) (string, bool) {
	if !hookLine(s, 64) || !(strings.HasSuffix(s, "+00:00") || strings.HasSuffix(s, "Z")) {
		return "", false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return "", false
	}
	if _, off := t.Zone(); off != 0 || !hookFresh(t, now) {
		return "", false
	}
	return hookISOFormat(t), true
}

// hookISOFormat writes t in UTC as Python's isoformat() writes an aware UTC
// datetime (microseconds, dropped when zero; finer digits truncated).
func hookISOFormat(t time.Time) string {
	t = t.UTC()
	out := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		out += fmt.Sprintf(".%06d", us)
	}
	return out + "+00:00"
}

// hookPresenceLayout is the presence hooks' stamp,
// strftime("%Y-%m-%dT%H:%M:%SZ") of datetime.now(timezone.utc).
const hookPresenceLayout = "2006-01-02T15:04:05Z"

// hookPresenceTime checks a presence stamp: exactly hookPresenceLayout (no
// fraction, no other offset) and fresh by hookFresh.
func hookPresenceTime(s string, now time.Time) bool {
	t, err := time.Parse(hookPresenceLayout, s)
	return err == nil && t.Format(hookPresenceLayout) == s && hookFresh(t, now)
}

// hookString reads m[k] as a JSON string held to hookLine.
func hookString(m map[string]json.RawMessage, k string) (string, bool) {
	var s string
	if err := json.Unmarshal(m[k], &s); err != nil || !hookLine(s, hookFieldMax) {
		return "", false
	}
	return s, true
}

// hookNullable reads m[k] as null (nil) or a JSON string, which may be "".
// A non-empty string is held to hookLine.
func hookNullable(m map[string]json.RawMessage, k string) (*string, bool) {
	if bytes.Equal(bytes.TrimSpace(m[k]), []byte("null")) {
		return nil, true
	}
	var s string
	if err := json.Unmarshal(m[k], &s); err != nil || (s != "" && !hookLine(s, hookFieldMax)) {
		return nil, false
	}
	return &s, true
}

// hookKV is one key and value of a rebuilt object: a string, a *string (nil
// is null), or a json.RawMessage built here.
type hookKV struct {
	k string
	v any
}

// hookEncode writes kvs as one compact JSON object, in order, without HTML
// escaping (the producers send & and non-ASCII text as is).
func hookEncode(kvs ...hookKV) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	b.WriteByte('{')
	for i, kv := range kvs {
		if i > 0 {
			b.WriteByte(',')
		}
		_ = enc.Encode(kv.k)
		b.Truncate(b.Len() - 1) // Encode's newline
		b.WriteByte(':')
		_ = enc.Encode(kv.v)
		b.Truncate(b.Len() - 1)
	}
	b.WriteByte('}')
	return b.Bytes()
}

// ─── Bus sends ───────────────────────────────────────────────────────────────

// hookBusSendAllowed checks a POST /v1/bus/send body against the hooks' sends
// and returns the body to hand on: the same envelope keys, with the message
// rebuilt from its checked fields.
func hookBusSendAllowed(body []byte, now time.Time) ([]byte, bool) {
	env, ok := hookObject(body, "bus_id", "from", "type", "message")
	if !ok {
		return nil, false
	}
	busID, ok1 := hookString(env, "bus_id")
	from, ok2 := hookString(env, "from")
	typ, ok3 := hookString(env, "type")
	var message string
	ok4 := json.Unmarshal(env["message"], &message) == nil && message != "" && len(message) <= hookMessageMax
	if !ok1 || !ok2 || !ok3 || !ok4 {
		return nil, false
	}
	var inner []byte
	switch busID {
	case "presence":
		inner, ok = hookPresenceAllowed(typ, from, message, now)
	case "bus_doc_activity":
		ok = typ == "doc.modified.v1" && from != hookDocCanaryActor
		if ok {
			inner, ok = hookDocAllowed(from, message, false, now)
		}
	case "bus_doc_activity_canary":
		ok = typ == "doc.modified.v1" && from == hookDocCanaryActor
		if ok {
			inner, ok = hookDocAllowed(from, message, true, now)
		}
	default:
		return nil, false
	}
	if !ok {
		return nil, false
	}
	return hookEncode(hookKV{"bus_id", busID}, hookKV{"from", from}, hookKV{"type", typ}, hookKV{"message", string(inner)}), true
}

// hookPresenceAllowed checks a presence.started / presence.ended send: the
// sender is the session's harness id, the payload names the same session,
// iss, sub, aud and node_id are held to hookIdentRe, and the stamp is the
// hooks' own UTC layout, fresh.
func hookPresenceAllowed(typ, from, message string, now time.Time) ([]byte, bool) {
	var stamp string
	switch typ {
	case "presence.started":
		stamp = "started_at"
	case "presence.ended":
		stamp = "ended_at"
	default:
		return nil, false
	}
	sid, ok := strings.CutPrefix(from, "harness/claude-code:")
	if !ok || !hookSIDRe.MatchString(sid) {
		return nil, false
	}
	keys := []string{"iss", "sub", "aud", "node_id", "harness_session_id", stamp}
	m, ok := hookObject([]byte(message), keys...)
	if !ok {
		return nil, false
	}
	kvs := make([]hookKV, 0, len(keys))
	for i, k := range keys {
		v, ok := hookString(m, k)
		if !ok {
			return nil, false
		}
		switch {
		case i < 4: // iss, sub, aud, node_id
			ok = hookIdentRe.MatchString(v)
		case k == "harness_session_id":
			ok = v == sid
		default: // started_at / ended_at
			ok = hookPresenceTime(v, now)
		}
		if !ok {
			return nil, false
		}
		kvs = append(kvs, hookKV{k, v})
	}
	return hookEncode(kvs...), true
}

// hookDocTools maps each tool run_hook reports to its op.
var hookDocTools = map[string]string{"Edit": "edit", "MultiEdit": "edit", "NotebookEdit": "edit", "Write": "write"}

// hookDocAllowed checks a doc.modified.v1 message against doc_activity.emit's
// callers and returns it rebuilt from the checked fields. canary is the probe
// bus, whose sender, root, repo, path and op are the canary's own.
func hookDocAllowed(from, message string, canary bool, now time.Time) ([]byte, bool) {
	m, ok := hookObject([]byte(message), "path", "root", "repo", "op", "tool", "actor", "session_id", "sha", "ts")
	if !ok {
		return nil, false
	}
	path, ok1 := hookString(m, "path")
	root, ok2 := hookString(m, "root")
	repo, ok3 := hookString(m, "repo")
	op, ok4 := hookString(m, "op")
	actor, ok5 := hookString(m, "actor")
	ts, ok6 := hookString(m, "ts")
	tool, ok7 := hookNullable(m, "tool")
	sid, ok8 := hookNullable(m, "session_id")
	sha, ok9 := hookNullable(m, "sha")
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || !ok7 || !ok8 || !ok9 {
		return nil, false
	}
	if actor != from {
		return nil, false
	}
	if ts, ok = hookISOTime(ts, now); !ok {
		return nil, false
	}
	if canary {
		// doc_activity_canary.probe: emit(path="__canary__/<marker>.md",
		// root_id="_canary", repo_root="__canary__", op="canary",
		// actor="doc-activity-canary", session_id=<marker>).
		ok = op == "canary" && root == hookDocCanaryRoot && repo == hookDocCanaryRepo &&
			tool == nil && sha == nil && sid != nil && hookCanarySIDRe.MatchString(*sid) &&
			path == "__canary__/"+*sid+".md"
	} else {
		ok = hookRootIDRe.MatchString(root) && hookDocPath(path) && hookRepoPath(repo) && hookDocSender(from, root, op, tool, sid, sha)
	}
	if !ok {
		return nil, false
	}
	return hookEncode(hookKV{"path", path}, hookKV{"root", root}, hookKV{"repo", repo}, hookKV{"op", op},
		hookKV{"tool", tool}, hookKV{"actor", actor}, hookKV{"session_id", sid}, hookKV{"sha", sha}, hookKV{"ts", ts}), true
}

// hookDocSender checks the sender against the fields its producer sets:
//
//	run_hook      claude-code:<sid|unknown>, op edit|write by tool, sha null
//	run_commit    git:<sha[:9]>, op commit, tool and session null, sha the
//	              commit's ("" when given none)
//	fswatch tier  fswatch:<root>, op write, tool, session and sha null
func hookDocSender(from, root, op string, tool, sid, sha *string) bool {
	switch {
	case strings.HasPrefix(from, "claude-code:"):
		who := strings.TrimPrefix(from, "claude-code:")
		if sid == nil {
			if who != "unknown" {
				return false
			}
		} else if *sid != who || !hookSIDRe.MatchString(who) {
			return false
		}
		return tool != nil && op != "" && hookDocTools[*tool] == op && sha == nil
	case strings.HasPrefix(from, "git:"):
		short := strings.TrimPrefix(from, "git:")
		if op != "commit" || tool != nil || sid != nil || !hookShortSHARe.MatchString(short) {
			return false
		}
		if sha == nil || *sha == "" {
			return short == ""
		}
		return hookSHARe.MatchString(*sha) && short == (*sha)[:min(9, len(*sha))]
	case strings.HasPrefix(from, "fswatch:"):
		return strings.TrimPrefix(from, "fswatch:") == root && op == "write" && tool == nil && sid == nil && sha == nil
	}
	return false
}

// ─── Attention ───────────────────────────────────────────────────────────────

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
// 16-attention-signal.py's emit_signal and returns it rebuilt from the
// checked fields. root is the workspace root a cog://workspace/ target must
// exist under.
func hookAttentionAllowed(body []byte, now time.Time, root string) ([]byte, bool) {
	m, ok := hookObject(body, "participant_id", "target_uri", "signal_type", "context", "occurred_at")
	if !ok {
		return nil, false
	}
	participant, ok := hookString(m, "participant_id")
	if !ok {
		return nil, false
	}
	if sid, ok := strings.CutPrefix(participant, "claude-code:"); !ok || !hookSIDRe.MatchString(sid) {
		return nil, false
	}
	ctx, ok := hookObject(m["context"], "tool")
	if !ok {
		return nil, false
	}
	tool, ok := hookString(ctx, "tool")
	if !ok {
		return nil, false
	}
	want, known := hookAttentionSignals[tool]
	if !known {
		return nil, false
	}
	signal, ok := hookString(m, "signal_type")
	if !ok || signal != want.signal {
		return nil, false
	}
	at, ok := hookString(m, "occurred_at")
	if ok {
		at, ok = hookISOTime(at, now)
	}
	if !ok {
		return nil, false
	}
	target, ok := hookString(m, "target_uri")
	if !ok || !hookAttentionTarget(target, want.prefixes, root) {
		return nil, false
	}
	return hookEncode(hookKV{"participant_id", participant}, hookKV{"target_uri", target}, hookKV{"signal_type", signal},
		hookKV{"context", json.RawMessage(hookEncode(hookKV{"tool", tool}))}, hookKV{"occurred_at", at}), true
}

// hookAttentionTarget reports whether target is one of prefixes followed by
// what extract_target puts there: a workspace-relative path ("." for a Grep
// of the workspace root) naming an entry that exists under root, or a pattern
// of at most 80 characters.
func hookAttentionTarget(target string, prefixes []string, root string) bool {
	for _, p := range prefixes {
		rest, ok := strings.CutPrefix(target, p)
		if !ok || rest == "" {
			continue
		}
		if p == "cog://workspace/" {
			return (rest == "." || hookRelPath(rest, hookPathMax)) && hookWorkspaceEntry(root, rest)
		}
		return hookPattern(rest)
	}
	return false
}

// hookWorkspaceEntry reports whether rel (already a checked relative path, or
// ".") names a regular file or a directory that exists under root, with every
// symlink on the way resolving inside root. The PostToolUse hook names what
// Read, Edit and Write just touched and the directory or file a Grep searched,
// so each exists when the signal is sent; a name that does not is not theirs.
func hookWorkspaceEntry(root, rel string) bool {
	if root == "" || !filepath.IsAbs(root) {
		return false
	}
	full := filepath.Join(root, filepath.FromSlash(rel))
	if _, err := os.Lstat(full); err != nil {
		return false
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	resolved, err := filepath.EvalSymlinks(full)
	if err != nil {
		return false
	}
	if resolved != realRoot && !strings.HasPrefix(resolved, realRoot+string(filepath.Separator)) {
		return false
	}
	fi, err := os.Lstat(resolved)
	if err != nil {
		return false
	}
	return fi.Mode().IsRegular() || fi.Mode().Type() == fs.ModeDir
}
