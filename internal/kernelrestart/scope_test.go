package kernelrestart

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

// Giving the scope again voids what the grant recorded under the entry before,
// to the nanosecond.
func TestReviewScopes_GivingAgainVoidsOlderRecords(t *testing.T) {
	l := ledgerWith(t)
	r := reviewRec(t, repoSlug, 1, shaH1)
	r.RecordedAt = reviewAt.Add(1500 * time.Millisecond)
	if err := l.Append(r); err != nil {
		t.Fatal(err)
	}
	s := &ReviewScopes{dir: l.dir}
	counts := func(now time.Time) bool {
		t.Helper()
		gs, err := s.read()
		if err != nil {
			t.Fatal(err)
		}
		recs, err := l.Records()
		if err != nil {
			t.Fatal(err)
		}
		return approvalFor(recs, gs, func(string) bool { return true }, repoSlug, 1, shaH1, now) != nil
	}
	if !counts(reviewAt.Add(time.Hour)) {
		t.Fatal("the record does not count")
	}
	if _, err := s.Give(scopeGrant, 24*time.Hour, r.RecordedAt.Add(time.Nanosecond)); err != nil {
		t.Fatal(err)
	}
	if counts(reviewAt.Add(time.Hour)) {
		t.Error("a record from before the scope was given again counts")
	}
	if gs, _ := s.read(); len(gs) != 1 || !gs[0].GrantedAt.Equal(r.RecordedAt.Add(time.Nanosecond)) {
		t.Errorf("entries %v", gs)
	}
}

// A clock that stepped back gives no scope that an older record, or an older
// entry, falls under: the records of a grant revoked and given again stay void.
func TestReviewScopes_ClockSteppedBack(t *testing.T) {
	l := ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1)) // given at reviewAt-1h, recorded at reviewAt
	s := &ReviewScopes{dir: l.dir}
	if held, err := s.Take(scopeGrant); !held || err != nil {
		t.Fatalf("take: %v, %v", held, err)
	}
	for _, at := range []time.Time{reviewAt.Add(-2 * time.Hour), reviewAt.Add(-time.Minute), reviewAt} {
		if _, err := s.Give(scopeGrant, 24*time.Hour, at); err == nil || !strings.Contains(err.Error(), "the clock reads") {
			t.Errorf("given at %v: %v", at, err)
		}
	}
	if _, err := s.Give(scopeGrant, 24*time.Hour, reviewAt.Add(time.Nanosecond)); err != nil {
		t.Errorf("given after the record: %v", err)
	}
	// Nor at or before the grant's own entry; another grant's is no matter.
	if _, err := s.Give(scopeGrant, time.Hour, reviewAt.Add(time.Nanosecond)); err == nil {
		t.Error("given at the time of its entry")
	}
	if _, err := s.Give(otherGrant, time.Hour, reviewAt); err != nil {
		t.Errorf("another grant: %v", err)
	}
}

// What the scope file must hold, beyond its shape.
func TestReviewScopes_ReadChecks(t *testing.T) {
	entry := func(id string) string {
		return `{"grant_id": "` + id + `", "scope": "review:record", "granted_at": "2026-12-25T11:00:00Z", "expires_at": "2026-12-25T13:00:00Z"}`
	}
	file := func(entries ...string) *ReviewScopes {
		sc := &ReviewScopes{dir: writeLedger(t, "").dir}
		if err := os.WriteFile(sc.path(), []byte(`{"grants": [`+strings.Join(entries, ", ")+"]}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return sc
	}
	if held, err := file(entry(scopeGrant)).Holds(scopeGrant, reviewAt); !held || err != nil {
		t.Fatalf("a good file: %v, %v", held, err)
	}
	many := make([]string, maxReviewScopeGrants+1)
	for i := range many {
		many[i] = entry(fmt.Sprintf("oag-%016x", i))
	}
	for name, s := range map[string]*ReviewScopes{
		"a short grant id":   file(entry("oag-1")),
		"a grant id in caps": file(entry(strings.ToUpper(scopeGrant))),
		"too many grants":    file(many...),
	} {
		if _, err := s.Holds(scopeGrant, reviewAt); err == nil {
			t.Errorf("%s: read", name)
		}
	}
	if _, err := file(many[:maxReviewScopeGrants]...).Holds(scopeGrant, reviewAt); err != nil {
		t.Errorf("as many grants as may be: %v", err)
	}
}

// A directory the ledger refuses holds no scope, a file there or not.
func TestReviewScopes_RefusedDirectoryWithNoFile(t *testing.T) {
	s := NewReviewScopes(t.TempDir())
	if err := os.Mkdir(s.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(s.dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Holds(scopeGrant, reviewAt); err == nil {
		t.Error("read")
	}
	if _, _, err := (&ReviewLedger{dir: s.dir}).read(); err == nil {
		t.Error("the ledger read")
	}
}

// A host that keeps no directory beside the builds yet has nothing in it to
// read: no records and no scope, without an error. Its review proof setting is
// still refused, as before.
func TestReviewLedger_NoDirectoryYet(t *testing.T) {
	root := t.TempDir()
	l, s := NewReviewLedger(root), NewReviewScopes(root)
	if recs, err := l.Records(); err != nil || len(recs) != 0 {
		t.Errorf("records: %v, %v", recs, err)
	}
	if recs, _, err := l.read(); err != nil || len(recs) != 0 {
		t.Errorf("the ledger read: %v, %v", recs, err)
	}
	if gs, err := s.read(); err != nil || len(gs) != 0 {
		t.Errorf("the scope read: %v, %v", gs, err)
	}
	if held, err := s.Holds(scopeGrant, reviewAt); err != nil || held {
		t.Errorf("holds: %v, %v", held, err)
	}
	if _, err := l.Proof(); err == nil {
		t.Error("a proof setting read from no directory")
	}
	if _, err := os.Lstat(l.dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a read made the directory: %v", err)
	}
	// Under an installation that is not there either, the same.
	gone := NewReviewScopes(filepath.Join(root, "gone"))
	if held, err := gone.Holds(scopeGrant, reviewAt); err != nil || held {
		t.Errorf("holds, no installation: %v, %v", held, err)
	}
	// Under an installation that is a file, the directory cannot be looked
	// for at all, and that is an error.
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewReviewScopes(file).Holds(scopeGrant, reviewAt); err == nil {
		t.Error("holds, an installation that is a file")
	}
	// To append, a missing directory is never taken for an empty one.
	if f, _, err := openLedger(l.path(), l.openToAppend); err == nil {
		_ = f.Close()
		t.Error("appended without the directory")
	}
	// What stands there in its place, a file or a link, is refused.
	for name, place := range map[string]func(string) error{
		"a file":          func(p string) error { return os.WriteFile(p, nil, 0o600) },
		"a link":          func(p string) error { return os.Symlink(t.TempDir(), p) },
		"a dangling link": func(p string) error { return os.Symlink(filepath.Join(root, "nowhere"), p) },
	} {
		r := t.TempDir()
		if err := place(filepath.Join(r, ".restarts")); err != nil {
			t.Fatal(err)
		}
		if _, err := NewReviewScopes(r).Holds(scopeGrant, reviewAt); err == nil {
			t.Errorf("%s: holds", name)
		}
		if _, _, err := NewReviewLedger(r).read(); err == nil {
			t.Errorf("%s: the ledger read", name)
		}
		if recs, err := NewReviewLedger(r).Records(); err == nil {
			t.Errorf("%s: records %v", name, recs)
		}
	}
	// A directory that is there, with no ledger in it, refused or not.
	open := t.TempDir()
	if err := os.Mkdir(filepath.Join(open, ".restarts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if recs, err := NewReviewLedger(open).Records(); err != nil || len(recs) != 0 {
		t.Errorf("an empty directory: %v, %v", recs, err)
	}
	if err := os.Chmod(filepath.Join(open, ".restarts"), 0o777); err != nil {
		t.Fatal(err)
	}
	if recs, err := NewReviewLedger(open).Records(); err == nil {
		t.Errorf("an empty directory open to others: %v", recs)
	}
}

// Only the kernel's user makes the directory beside the builds: run as anyone
// else, root say, a command leaves nothing there.
func TestLockDir_RootOfAnotherUser(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root, to give the directory away")
	}
	root := t.TempDir()
	if err := os.Chown(root, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	l := NewReviewLedger(root)
	if err := l.SetProof(ProofLedger); err == nil || !strings.Contains(err.Error(), "not this user's own") {
		t.Errorf("set: %v", err)
	}
	if _, err := NewReviewScopes(root).Give(scopeGrant, time.Hour, reviewAt); err == nil {
		t.Error("given")
	}
	if err := l.Append(reviewRec(t, repoSlug, 1, shaH1)); err == nil {
		t.Error("appended")
	}
	if _, err := os.Lstat(l.dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("made %v", err)
	}
}
