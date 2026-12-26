package kernelrestart

import (
	"os"
	"strings"
	"testing"
	"time"
)

const scopeGrant = "oag-0123456789abcdef"

// Giving, lapsing and taking back are tested through `cogos review-scope`
// (internal/engine/cli_review_scope_test.go); this is the file and the bounds.
func TestReviewScopes_Refuses(t *testing.T) {
	good := NewReviewScopes(t.TempDir())
	for _, d := range []time.Duration{0, -time.Hour, MaxReviewScopeFor + time.Second} {
		if _, err := good.Give(scopeGrant, d, reviewAt); err == nil {
			t.Errorf("gave for %v", d)
		}
	}
	for _, id := range []string{"", "oag-1", "../" + scopeGrant, strings.ToUpper(scopeGrant)} {
		if _, err := good.Give(id, time.Hour, reviewAt); err == nil {
			t.Errorf("gave to %q", id)
		}
	}
	if _, err := good.Give(scopeGrant, time.Hour, reviewAt); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(good.path()); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v", st, err)
	}
	b, _ := os.ReadFile(good.path())
	file := func(s string) *ReviewScopes {
		sc := &ReviewScopes{dir: writeLedger(t, "").dir}
		if err := os.WriteFile(sc.path(), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		return sc
	}
	link := &ReviewScopes{dir: writeLedger(t, "").dir}
	if err := os.Symlink(good.path(), link.path()); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]*ReviewScopes{
		"link":          link,
		"unknown field": file(strings.Replace(string(b), `"scope"`, `"note": "x", "scope"`, 1)),
		"another scope": file(strings.Replace(string(b), ReviewScope, "mcp:connector", 1)),
		"over 30 days":  file(strings.Replace(string(b), "2026-12-25T13:00:00Z", "2027-02-25T13:00:00Z", 1)),
		"too large":     file(strings.Repeat(" ", maxReviewScopeBytes+1)),
	} {
		if _, err := s.Holds(scopeGrant, reviewAt); err == nil {
			t.Errorf("%s: read", name)
		}
		if _, err := s.Give(scopeGrant, time.Hour, reviewAt); err == nil {
			t.Errorf("%s: written", name)
		}
	}
}
