package kernelrestart

import (
	"os"
	"strings"
	"testing"
	"time"
)

const (
	scopeGrant = "oag-0123456789abcdef"
	otherGrant = "oag-fedcba9876543210"
)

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
		// Read as strictly as the ledger.
		"trailing data":   file(string(b) + "}"),
		"a second value":  file(string(b) + `{"grants":[]}`),
		"another case":    file(strings.Replace(string(b), `"grant_id"`, `"Grant_ID"`, 1)),
		"a key twice":     file(strings.Replace(string(b), `"scope"`, `"scope": "x", "scope"`, 1)),
		"a key missing":   file(strings.Replace(string(b), `"expires_at"`, `"expires"`, 1)),
		"a top-level key": file(strings.Replace(string(b), `"grants"`, `"note": 1, "grants"`, 1)),
		"no grants":       file(`{"grants":null}`),
		"not an object":   file(`[]`),
	} {
		if _, err := s.Holds(scopeGrant, reviewAt); err == nil {
			t.Errorf("%s: read", name)
		}
		if _, err := s.Give(scopeGrant, time.Hour, reviewAt); err == nil {
			t.Errorf("%s: written", name)
		}
	}
}

// An entry given in the future holds nothing yet, so it cannot reach past 30
// days from now.
func TestReviewScopes_FutureEntryHoldsNothing(t *testing.T) {
	s := NewReviewScopes(t.TempDir())
	if _, err := s.Give(scopeGrant, MaxReviewScopeFor, reviewAt.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if held, err := s.Holds(scopeGrant, reviewAt); held || err != nil {
		t.Errorf("held %v, %v", held, err)
	}
	if held, _ := s.Holds(scopeGrant, reviewAt.Add(25*time.Hour)); !held {
		t.Error("not held once given")
	}
}
