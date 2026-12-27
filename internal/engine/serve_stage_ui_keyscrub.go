// serve_stage_ui_keyscrub.go — the key segment of /mcp-connector/<key>/... is
// a bearer secret, so it never reaches a log line or a counter key.
//
// stageGuardLogPath (serve_stage_ui_guard.go) is the one function every
// stage_ui log site builds its path field with (guard-refused, guard-lockout,
// role-refused, owned-fallthrough), and stageUIRouteGroup is the one function
// every tally counter key goes through (serve_stage_ui.go). Both call into
// this file, so the connector door's key is scrubbed at those two places and
// nowhere else needs to remember it.
//
// Everything after the /mcp-connector/ prefix is scrubbed, not just the first
// segment: a key can hide behind "." or ".." segments, a query or fragment
// that reached the path through %3F or %23, a doubled slash, or a second
// segment. The one exception is a first non-empty segment that is exactly
// "guest" or "enroll" (lower case, as the door matches them): those are doors,
// not secrets, so an operator reading the log can tell a refused guest call
// from a refused key call, and that one segment is kept. What follows it is
// still scrubbed (the enroll token is a secret).
package engine

import (
	"regexp"
	"strings"
)

// stageGuardConnectorPrefixRe finds the door prefix. The match is
// case-insensitive and not anchored, so a path the guard saw before cleaning
// (/x/../mcp-connector//KEY/mcp) is scrubbed too. r.URL.Path is already
// percent-decoded, so %2F reaches this function as "/".
var stageGuardConnectorPrefixRe = regexp.MustCompile(`(?i)/mcp-connector[/?#]`)

// stageConnectorSegmentIsFixed reports whether seg names a door rather than
// carrying a key. Exact, lower case: the door treats "GUEST" as a key.
func stageConnectorSegmentIsFixed(seg string) bool {
	return seg == "guest" || seg == "enroll"
}

// stageScrubConnectorPath replaces everything after the /mcp-connector/ prefix
// with "…" in a path destined for a log line, keeping only a leading "guest"
// or "enroll" segment. A path with nothing after the prefix is unchanged.
func stageScrubConnectorPath(p string) string {
	loc := stageGuardConnectorPrefixRe.FindStringIndex(p)
	if loc == nil {
		return p
	}
	head := p[:loc[1]-1] // through "/mcp-connector"
	rest := p[loc[1]-1:]
	if strings.Trim(rest, "/") == "" {
		return p
	}
	if rest[0] == '/' {
		trimmed := strings.TrimLeft(rest, "/")
		seg, after, _ := strings.Cut(trimmed, "/")
		if stageConnectorSegmentIsFixed(seg) {
			if strings.Trim(after, "/") == "" {
				return p
			}
			return head + "/" + seg + "/…"
		}
	}
	return head + "/…"
}

// stageConnectorRouteGroup is stageUIRouteGroup's rule for the connector
// door: the second segment is a key unless it is a fixed door name. ok is
// false for any other first segment.
func stageConnectorRouteGroup(first, second string) (group string, ok bool) {
	if !strings.EqualFold(first, "mcp-connector") {
		return "", false
	}
	if stageConnectorSegmentIsFixed(second) {
		return "/" + first + "/" + second, true
	}
	return "/" + first + "/…", true
}
