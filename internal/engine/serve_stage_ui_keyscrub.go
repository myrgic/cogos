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
// The fixed segments "guest" and "enroll" are doors, not secrets, and stay
// readable: an operator reading the log can tell a refused guest call from a
// refused key call. Anything else under /mcp-connector/ is treated as a key.
package engine

import (
	"regexp"
	"strings"
)

// stageGuardConnectorLogRe matches the door prefix and its first segment. The
// match is case-insensitive and tolerates doubled slashes (stageConnectorKeySegment
// strips them) and is not anchored, so a path the guard saw before cleaning
// (/x/../mcp-connector//KEY/mcp) is scrubbed too. r.URL.Path is already
// percent-decoded, so %2F reaches this function as "/".
var stageGuardConnectorLogRe = regexp.MustCompile(`(?i)(/mcp-connector/+)([^/?#]+)`)

// stageConnectorSegmentIsFixed reports whether seg names a door rather than
// carrying a key. "{key}" is the label the native doors count a resolved key
// under (serve_stage_ui_native_doors.go).
func stageConnectorSegmentIsFixed(seg string) bool {
	switch strings.ToLower(seg) {
	case "guest", "enroll", "{key}":
		return true
	}
	return false
}

// stageScrubConnectorPath replaces the key segment under /mcp-connector/ with
// "…" in a path destined for a log line.
func stageScrubConnectorPath(p string) string {
	return stageGuardConnectorLogRe.ReplaceAllStringFunc(p, func(m string) string {
		sm := stageGuardConnectorLogRe.FindStringSubmatch(m)
		if stageConnectorSegmentIsFixed(sm[2]) {
			return m
		}
		return sm[1] + "…"
	})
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
