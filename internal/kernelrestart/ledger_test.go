package kernelrestart

import (
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var reviewAt = time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

func reviewRec(t *testing.T, repo string, pr int, head string) ReviewRecord {
	t.Helper()
	id, err := NewReviewID(reviewAt)
	if err != nil {
		t.Fatal(err)
	}
	return ReviewRecord{ID: id, Kind: ReviewKind, Repo: repo, PR: pr, HeadSHA: head, BaseSHA: shaLive, Base: ReviewBase,
		Final: ReviewFinal, Reviewers: []string{"blind-r15", "attack-r14"}, ReviewSHA256: []string{strings.Repeat("ab", 32)},
		Runner: "local", GrantID: scopeGrant, RecordedBy: "cog-duet", RecordedAt: reviewAt}
}

// ledgerWith is a ledger of recs, whose grant holds the scope from an hour
// before reviewAt for a week.
func ledgerWith(t *testing.T, recs ...ReviewRecord) *ReviewLedger {
	t.Helper()
	l := NewReviewLedger(t.TempDir())
	if _, err := (&ReviewScopes{dir: l.dir}).Give(scopeGrant, 7*24*time.Hour, reviewAt.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if err := l.Append(r); err != nil {
			t.Fatal(err)
		}
	}
	return l
}

func TestReviewLedger_RoundTrip(t *testing.T) {
	a, b := reviewRec(t, repoSlug, 1, shaH1), reviewRec(t, repoSlug, 2, shaH2)
	l := ledgerWith(t, a, b)
	got, err := l.Records()
	if err != nil || len(got) != 2 || got[0].ID != a.ID || got[1].HeadSHA != shaH2 {
		t.Fatalf("records = %v, %v", got, err)
	}
	if !reviewIDRe.MatchString(a.ID) || a.ID == b.ID {
		t.Errorf("ids %s, %s", a.ID, b.ID)
	}
	st, err := os.Stat(l.path())
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v", st, err)
	}
	if err := l.Append(a); err == nil {
		t.Error("the same id was taken twice")
	}
}

func TestReviewRecord_Validate(t *testing.T) {
	for name, change := range map[string]func(r *ReviewRecord){
		"id":                 func(r *ReviewRecord) { r.ID = "evt_1" },
		"kind outcome":       func(r *ReviewRecord) { r.Kind = "outcome" },
		"repo without owner": func(r *ReviewRecord) { r.Repo = "cogos" },
		"repo dot":           func(r *ReviewRecord) { r.Repo = "myrgic/.." },
		"pr 0":               func(r *ReviewRecord) { r.PR = 0 },
		"short sha":          func(r *ReviewRecord) { r.HeadSHA = shaH1[:7] },
		"upper sha":          func(r *ReviewRecord) { r.HeadSHA = strings.ToUpper(sha('a')) },
		"base dev":           func(r *ReviewRecord) { r.Base = "dev" },
		"request_changes":    func(r *ReviewRecord) { r.Final = "request_changes" },
		"escalate":           func(r *ReviewRecord) { r.Final = "escalate" },
		"no reviewers":       func(r *ReviewRecord) { r.Reviewers = nil },
		"nine reviewers":     func(r *ReviewRecord) { r.Reviewers = strings.Split("a b c d e f g h i", " ") },
		"reviewer free text": func(r *ReviewRecord) { r.Reviewers = []string{"a reviewer"} },
		"reviewer too long":  func(r *ReviewRecord) { r.Reviewers = []string{strings.Repeat("r", 65)} },
		"reviewer twice":     func(r *ReviewRecord) { r.Reviewers = []string{"blind-r15", "blind-r15"} },
		"no hashes":          func(r *ReviewRecord) { r.ReviewSHA256 = nil },
		"short hash":         func(r *ReviewRecord) { r.ReviewSHA256 = []string{"abc"} },
		"upper hash":         func(r *ReviewRecord) { r.ReviewSHA256 = []string{strings.Repeat("AB", 32)} },
		"runner free text":   func(r *ReviewRecord) { r.Runner = "my laptop" },
		"no recorded_by":     func(r *ReviewRecord) { r.RecordedBy = "" },
		"no recorded_at":     func(r *ReviewRecord) { r.RecordedAt = time.Time{} },
		"no grant_id":        func(r *ReviewRecord) { r.GrantID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			r := reviewRec(t, repoSlug, 1, shaH1)
			change(&r)
			if err := r.Validate(); err == nil {
				t.Error("accepted")
			}
			if err := NewReviewLedger(t.TempDir()).Append(r); err == nil {
				t.Error("appended")
			}
		})
	}
}

func writeLedger(t *testing.T, s string) *ReviewLedger {
	t.Helper()
	l := NewReviewLedger(t.TempDir())
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.path(), []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	// As the first write there would have set it.
	if err := os.WriteFile(filepath.Join(l.dir, reviewProofName), []byte(ProofBoth+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return l
}

func TestReviewLedger_RefusesBadFiles(t *testing.T) {
	good := ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1))
	b, err := os.ReadFile(good.path())
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSuffix(string(b), "\n")
	for name, l := range map[string]*ReviewLedger{
		"unknown field":    writeLedger(t, strings.Replace(line, `"kind"`, `"note":"x","kind"`, 1)+"\n"),
		"field in caps":    writeLedger(t, strings.Replace(line, `"head_sha"`, `"HEAD_SHA"`, 1)+"\n"),
		"wrong type":       writeLedger(t, strings.Replace(line, `"pr":1`, `"pr":"1"`, 1)+"\n"),
		"not JSON":         writeLedger(t, "{\n"),
		"partial line":     writeLedger(t, line),
		"blank line":       writeLedger(t, line+"\n\n"),
		"two objects":      writeLedger(t, line+line+"\n"),
		"trailing bracket": writeLedger(t, line+"]\n"),
		"invalid verdict":  writeLedger(t, strings.Replace(line, `"approve"`, `"escalate"`, 1)+"\n"),
		"id twice":         writeLedger(t, line+"\n"+line+"\n"),
		"a field twice":    writeLedger(t, strings.Replace(line, `"kind"`, `"pr":1,"kind"`, 1)+"\n"),
		"long line":        writeLedger(t, strings.Replace(line, `"kind"`, strings.Repeat(" ", maxReviewLine)+`"kind"`, 1)+"\n"),
		"lone withdraw":    writeLedger(t, withdrawLine(t, "evt_01MAPH4ZG0NBAC83VC4MFWV1FG")),
		"larger than size": writeLedger(t, strings.Repeat(line+"\n", maxReviewsBytes/len(line)+1)),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := l.Records(); err == nil {
				t.Error("read")
			}
			if err := l.Append(reviewRec(t, repoSlug, 2, shaH2)); err == nil {
				t.Error("appended to it")
			}
		})
	}
}

func TestReviewLedger_RefusesLinksAndOpenFiles(t *testing.T) {
	good := ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1))
	elsewhere := filepath.Join(t.TempDir(), "made")
	at := func(make func(path string) error) *ReviewLedger {
		l := writeLedger(t, "")
		if err := os.Remove(l.path()); err != nil || make(l.path()) != nil {
			t.Fatal("setup")
		}
		return l
	}
	open := ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1))
	if err := os.Chmod(open.path(), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, l := range map[string]*ReviewLedger{
		"link":               at(func(p string) error { return os.Symlink(good.path(), p) }),
		"dangling link":      at(func(p string) error { return os.Symlink(elsewhere, p) }),
		"directory":          at(func(p string) error { return os.Mkdir(p, 0o700) }),
		"readable by others": open,
	} {
		if _, err := l.Records(); err == nil {
			t.Errorf("%s: read", name)
		}
		if err := l.Append(reviewRec(t, repoSlug, 2, shaH2)); err == nil {
			t.Errorf("%s: appended", name)
		}
	}
	if _, err := os.Lstat(elsewhere); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a dangling link made a file: %v", err)
	}
}

// Records fill the ledger up to its bound, and then one more is refused.
func TestReviewLedger_Full(t *testing.T) {
	l := writeLedger(t, "")
	var b []byte
	for len(b) < maxReviewsBytes-8<<10 {
		line, _ := json.Marshal(reviewRec(t, repoSlug, 1, shaH1))
		b = append(append(b, line...), '\n')
	}
	if err := os.WriteFile(l.path(), b, 0o600); err != nil {
		t.Fatal(err)
	}
	var err error
	for i := 0; i < 30 && err == nil; i++ {
		err = l.Append(reviewRec(t, repoSlug, 2, shaH2))
	}
	if !errors.Is(err, ErrLedgerFull) {
		t.Errorf("got %v, want ErrLedgerFull", err)
	}
	if _, err := l.Records(); err != nil {
		t.Errorf("a full ledger still reads: %v", err)
	}
}

func withdrawLine(t *testing.T, of string) string {
	t.Helper()
	id, _ := NewReviewID(reviewAt)
	b, err := json.Marshal(ReviewRecord{ID: id, Kind: WithdrawKind, Withdraws: of, RecordedBy: "owner", RecordedAt: reviewAt})
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

// A withdraw names a verdict that the ledger holds: not an unknown id, and not
// a withdraw record.
func TestReviewLedger_WithdrawNeedsAVerdict(t *testing.T) {
	rec := reviewRec(t, repoSlug, 1, shaH1)
	if err := ledgerWith(t).Append(ReviewRecord{ID: rec.ID, Kind: WithdrawKind, Withdraws: sha256ID(), RecordedBy: "owner", RecordedAt: reviewAt}); err == nil {
		t.Error("withdrew a review that is not there")
	}
	// On a ledger that holds records, the target must still be one of its
	// verdicts: not an unknown id, and not a withdraw record.
	full := ledgerWith(t, rec)
	w := ReviewRecord{ID: sha256ID(), Kind: WithdrawKind, Withdraws: rec.ID, RecordedBy: "owner", RecordedAt: reviewAt}
	if err := full.Append(w); err != nil {
		t.Fatal(err)
	}
	for name, of := range map[string]string{"unknown": sha256ID(), "a withdraw": w.ID} {
		err := full.Append(ReviewRecord{ID: sha256ID(), Kind: WithdrawKind, Withdraws: of, RecordedBy: "owner", RecordedAt: reviewAt})
		if !errors.Is(err, ErrNoSuchReview) {
			t.Errorf("withdrew %s: %v", name, err)
		}
	}
}

func sha256ID() string { id, _ := NewReviewID(reviewAt); return id }

// The ledger's directory must be the kernel user's own and closed to writers.
func TestReviewLedger_RefusesAnOpenDirectory(t *testing.T) {
	open := ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1))
	if err := os.Chmod(open.dir, 0o777); err != nil {
		t.Fatal(err)
	}
	real := ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1))
	linked := &ReviewLedger{dir: filepath.Join(t.TempDir(), ".restarts")}
	if err := os.Symlink(real.dir, linked.dir); err != nil {
		t.Fatal(err)
	}
	for name, l := range map[string]*ReviewLedger{"writable by others": open, "a link": linked} {
		if _, err := l.Records(); err == nil {
			t.Errorf("%s: read", name)
		}
		if err := l.Append(reviewRec(t, repoSlug, 2, shaH2)); err == nil {
			t.Errorf("%s: appended", name)
		}
		if _, err := (&ReviewScopes{dir: l.dir}).Holds(scopeGrant, reviewAt); err == nil {
			t.Errorf("%s: scope read", name)
		}
	}
}

// What openDir and openIn look at may change before they open it, or after:
// each change is seen, at the step where it can happen.
func TestReviewLedger_OpenWhileChanged(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("modes")
	}
	t.Cleanup(func() { openRace = nil })
	at := func(step string, do func()) {
		openRace = func(s string) {
			if s == step {
				do()
			}
		}
	}
	setup := func(t *testing.T) (dir, name, other string) {
		dir = filepath.Join(t.TempDir(), "d")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		name, other = filepath.Join(dir, "f"), filepath.Join(dir, "g")
		for _, p := range []string{name, other} {
			if err := os.WriteFile(p, []byte(p), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return dir, name, other
	}
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func(dir string) error {
		d, err := openDir(dir)
		if err != nil {
			return err
		}
		defer d.Close()
		f, err := openIn(d, "f")
		if f != nil {
			_ = f.Close()
		}
		return err
	}
	for name, tc := range map[string]struct {
		step string
		do   func(t *testing.T, dir, name, other string)
	}{
		"the directory opened to others":       {"dir", func(t *testing.T, dir, _, _ string) { must(t, os.Chmod(dir, 0o777)) }},
		"the file swapped before it is opened": {"open", func(t *testing.T, _, name, other string) { must(t, os.Rename(other, name)) }},
		"the file swapped after":               {"opened", func(t *testing.T, _, name, other string) { must(t, os.Rename(other, name)) }},
		"the file opened to others":            {"open", func(t *testing.T, _, name, _ string) { must(t, os.Chmod(name, 0o644)) }},
	} {
		t.Run(name, func(t *testing.T) {
			dir, n, other := setup(t)
			openRace = nil
			if err := read(dir); err != nil {
				t.Fatalf("unchanged: %v", err)
			}
			at(tc.step, func() { tc.do(t, dir, n, other) })
			err := read(dir)
			openRace = nil
			if err == nil {
				t.Fatal("a change while it was opened was not seen")
			}
		})
	}
}

// openRace is the tests' alone: no file of the build names it but its own
// declaration and openStep, so there openStep checks nil and calls nothing.
func TestOpenRace_SetOnlyByTests(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), e.Name(), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "openStep" {
				continue
			}
			ast.Inspect(d, func(n ast.Node) bool {
				if vs, ok := n.(*ast.ValueSpec); ok && len(vs.Names) == 1 && vs.Names[0].Name == "openRace" && len(vs.Values) == 0 {
					return false
				}
				if id, ok := n.(*ast.Ident); ok && id.Name == "openRace" {
					t.Errorf("%s names openRace", e.Name())
				}
				return true
			})
		}
	}
}

// A setting of ledger never reads as both, while its directory is renamed
// away and back as it is read: each name is looked up in the directory that
// was taken, or the read fails.
func TestReviewLedger_ProofWhileRenamed(t *testing.T) {
	l := NewReviewLedger(t.TempDir())
	if err := l.SetProof(ProofLedger); err != nil {
		t.Fatal(err)
	}
	aside := l.dir + "-aside"
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.Rename(l.dir, aside)
			_ = os.Rename(aside, l.dir)
		}
	}()
	read := func() map[string]int {
		got := map[string]int{}
		for end := time.Now().Add(time.Second); time.Now().Before(end) || got[ProofLedger] == 0; {
			p, err := l.Proof()
			if err != nil {
				p = "error"
			}
			if got[p]++; p == ProofBoth {
				break
			}
		}
		close(stop)
		<-done
		return got
	}
	if got := read(); got[ProofBoth] != 0 || got[ProofGitHub] != 0 {
		t.Errorf("renamed: read %v", got)
	}
	// Nor while a link to a directory that holds nothing takes its place,
	// which on its own the ledger refuses.
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	link := l.dir + "-link"
	if err := os.Symlink(empty, link); err != nil {
		t.Fatal(err)
	}
	stop, done = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.Rename(l.dir, aside)
			_ = os.Rename(link, l.dir)
			_ = os.Rename(l.dir, link)
			_ = os.Rename(aside, l.dir)
		}
	}()
	if got := read(); got[ProofBoth] != 0 || got[ProofGitHub] != 0 {
		t.Errorf("swapped for a link: read %v", got)
	}
	// Nor a setting removed beside the ledger, which is an error.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(l.dir, reviewProofName)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.dir, reviewsName), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stop, done = make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.Rename(l.dir, aside)
			_ = os.Rename(aside, l.dir)
		}
	}()
	got := map[string]int{}
	for end := time.Now().Add(time.Second); time.Now().Before(end); {
		p, err := l.Proof()
		if err != nil {
			p = "error"
		}
		if got[p]++; p == ProofBoth {
			break
		}
	}
	close(stop)
	<-done
	if got["error"] == 0 || len(got) != 1 {
		t.Errorf("removed beside the ledger: read %v", got)
	}
}

// The review-proof file: none is both; one that cannot be read refuses every
// restart, the gate's proof too; set replaces whatever was there.
func TestReviewLedger_ProofFile(t *testing.T) {
	l := NewReviewLedger(t.TempDir())
	if p, err := l.Proof(); err == nil {
		t.Errorf("no directory: %q", p)
	}
	if err := os.Mkdir(l.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if p, err := l.Proof(); p != ProofBoth || err != nil {
		t.Errorf("no file: %q, %v", p, err)
	}
	// Only a directory that the ledger takes holds the default: a missing file
	// in one it refuses is no setting at all.
	for name, make := range map[string]func(dir string) error{
		"open to others": func(dir string) error {
			if err := os.Mkdir(dir, 0o700); err != nil {
				return err
			}
			return os.Chmod(dir, 0o777)
		},
		"a link": func(dir string) error {
			real := filepath.Join(t.TempDir(), "real")
			if err := os.Mkdir(real, 0o700); err != nil {
				return err
			}
			return os.Symlink(real, dir)
		},
		"a file": func(dir string) error { return os.WriteFile(dir, nil, 0o600) },
	} {
		bad := NewReviewLedger(t.TempDir())
		if err := make(bad.dir); err != nil {
			t.Fatal(name, err)
		}
		if p, err := bad.Proof(); err == nil {
			t.Errorf("%s: read %q", name, p)
		}
	}
	for _, p := range []string{ProofLedger, ProofGitHub, ProofBoth} {
		if err := l.SetProof(p); err != nil {
			t.Fatal(err)
		}
		if got, err := l.Proof(); got != p || err != nil {
			t.Errorf("set %s: got %q, %v", p, got, err)
		}
	}
	if fi, err := os.Stat(filepath.Join(l.dir, reviewProofName)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v", fi, err)
	}
	if err := l.SetProof("none"); err == nil {
		t.Error("set none")
	}
	elsewhere := filepath.Join(t.TempDir(), "proof")
	if err := os.WriteFile(elsewhere, []byte("github\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, make := range map[string]func(path string) error{
		"garbage":     func(p string) error { return os.WriteFile(p, []byte("github\nledger\n"), 0o600) },
		"no newline":  func(p string) error { return os.WriteFile(p, []byte("github"), 0o600) },
		"in caps":     func(p string) error { return os.WriteFile(p, []byte("GitHub\n"), 0o600) },
		"open":        func(p string) error { return os.WriteFile(p, []byte("github\n"), 0o644) },
		"a link":      func(p string) error { return os.Symlink(elsewhere, p) },
		"a directory": func(p string) error { return os.Mkdir(p, 0o700) },
	} {
		t.Run(name, func(t *testing.T) {
			l := NewReviewLedger(t.TempDir())
			if err := os.MkdirAll(l.dir, 0o700); err != nil || make(filepath.Join(l.dir, reviewProofName)) != nil {
				t.Fatal("setup")
			}
			if name == "open" {
				_ = os.Chmod(filepath.Join(l.dir, reviewProofName), 0o644) // past the umask
			}
			if p, err := l.Proof(); err == nil {
				t.Errorf("read %q", p)
			}
			if name == "a directory" {
				return
			}
			if err := l.SetProof(ProofGitHub); err != nil {
				t.Fatal(err)
			}
			if p, err := l.Proof(); p != ProofGitHub || err != nil {
				t.Errorf("after set: %q, %v", p, err)
			}
		})
	}
	if b, err := os.ReadFile(elsewhere); err != nil || string(b) != "github\n" {
		t.Errorf("set wrote through the link: %q, %v", b, err)
	}
}

// A withdraw takes back every verdict for that pull request and head made
// before it, so that an older record does not count by accident; a verdict
// made after it counts again.
func TestApprovalFor_WithdrawTakesBackOlder(t *testing.T) {
	grants := []ScopeGrant{{GrantID: scopeGrant, Scope: ReviewScope, GrantedAt: reviewAt.Add(-time.Hour), ExpiresAt: reviewAt.Add(24 * time.Hour)}}
	live := func(string) bool { return true }
	now := reviewAt.Add(time.Minute)
	older, newer, again := reviewRec(t, repoSlug, 1, shaH1), reviewRec(t, repoSlug, 1, shaH1), reviewRec(t, repoSlug, 1, shaH1)
	other := reviewRec(t, repoSlug, 1, shaH2)
	withdraw := func(of string) ReviewRecord {
		return ReviewRecord{ID: sha256ID(), Kind: WithdrawKind, Withdraws: of, RecordedBy: "owner", RecordedAt: reviewAt}
	}
	for name, tc := range map[string]struct {
		recs []ReviewRecord
		want *ReviewRecord
	}{
		"newest withdrawn":        {[]ReviewRecord{older, newer, withdraw(newer.ID)}, nil},
		"older withdrawn":         {[]ReviewRecord{older, newer, withdraw(older.ID)}, nil},
		"given again after":       {[]ReviewRecord{older, newer, withdraw(newer.ID), again}, &again},
		"another head withdrawn":  {[]ReviewRecord{older, other, withdraw(other.ID)}, &older},
		"an unknown id withdrawn": {[]ReviewRecord{older, withdraw(sha256ID())}, &older},
	} {
		t.Run(name, func(t *testing.T) {
			got := approvalFor(tc.recs, grants, live, strings.ToUpper(repoSlug), 1, shaH1, now)
			switch {
			case tc.want == nil && got != nil:
				t.Errorf("counted %s", got.ID)
			case tc.want != nil && (got == nil || got.ID != tc.want.ID):
				t.Errorf("got %v, want %s", got, tc.want.ID)
			}
		})
	}
}

// Each rule of approvalFor on its own: everything else in a case holds.
func TestApprovalFor_Rules(t *testing.T) {
	now := reviewAt.Add(time.Hour)
	week := []ScopeGrant{{GrantID: scopeGrant, Scope: ReviewScope, GrantedAt: reviewAt.Add(-time.Hour), ExpiresAt: reviewAt.Add(7 * 24 * time.Hour)}}
	// Held past 30 days from the record, so that the scope still holds when
	// the record's age is what ends it.
	long := []ScopeGrant{{GrantID: scopeGrant, Scope: ReviewScope, GrantedAt: reviewAt.Add(-time.Hour), ExpiresAt: reviewAt.Add(MaxReviewAge + time.Hour)}}
	yes := func(string) bool { return true }
	rec := func(change func(*ReviewRecord)) []ReviewRecord {
		r := reviewRec(t, repoSlug, 1, shaH1)
		if change != nil {
			change(&r)
		}
		return []ReviewRecord{r}
	}
	for name, tc := range map[string]struct {
		recs   []ReviewRecord
		grants []ScopeGrant
		live   func(string) bool
		now    time.Time
		want   bool
	}{
		"counts":             {rec(nil), week, yes, now, true},
		"repo in other case": {rec(func(r *ReviewRecord) { r.Repo = "Myrgic/CogOS" }), week, yes, now, true},
		"another repo":       {rec(func(r *ReviewRecord) { r.Repo = "someone/cogos" }), week, yes, now, false},
		"another pr":         {rec(func(r *ReviewRecord) { r.PR = 2 }), week, yes, now, false},
		"another head":       {rec(func(r *ReviewRecord) { r.HeadSHA = shaH2 }), week, yes, now, false},
		"another final":      {rec(func(r *ReviewRecord) { r.Final = "escalate" }), week, yes, now, false},
		"another base":       {rec(func(r *ReviewRecord) { r.Base = "dev" }), week, yes, now, false},
		"a withdraw record":  {rec(func(r *ReviewRecord) { r.Kind = WithdrawKind }), week, yes, now, false},
		"just under 30 days": {rec(nil), long, yes, reviewAt.Add(MaxReviewAge - time.Second), true},
		"30 days old":        {rec(nil), long, yes, reviewAt.Add(MaxReviewAge), false},
		"recorded after now": {rec(func(r *ReviewRecord) { r.RecordedAt = now.Add(time.Second) }), week, yes, now, false},
		"scope given after": {rec(nil), []ScopeGrant{{GrantID: scopeGrant, Scope: ReviewScope,
			GrantedAt: reviewAt.Add(time.Second), ExpiresAt: reviewAt.Add(24 * time.Hour)}}, yes, now, false},
		"scope on another grant": {rec(nil), []ScopeGrant{{GrantID: otherGrant, Scope: ReviewScope,
			GrantedAt: reviewAt.Add(-time.Hour), ExpiresAt: reviewAt.Add(24 * time.Hour)}}, yes, now, false},
		"no scope":           {rec(nil), nil, yes, now, false},
		"grant not live":     {rec(nil), week, func(string) bool { return false }, now, false},
		"another grant live": {rec(nil), week, func(id string) bool { return id == otherGrant }, now, false},
		"no live check":      {rec(nil), week, nil, now, false},
	} {
		got := approvalFor(tc.recs, tc.grants, tc.live, repoSlug, 1, shaH1, tc.now)
		if (got != nil) != tc.want {
			t.Errorf("%s: counted %v, want %v", name, got != nil, tc.want)
		}
	}
}

// Each clause of heldAt on its own: everything else in a case holds.
func TestHeldAt_Clauses(t *testing.T) {
	at, now := reviewAt, reviewAt.Add(time.Hour)
	entry := func(granted, expires time.Time) []ScopeGrant {
		return []ScopeGrant{{GrantID: scopeGrant, Scope: ReviewScope, GrantedAt: granted, ExpiresAt: expires}}
	}
	week := entry(at.Add(-time.Hour), at.Add(7*24*time.Hour))
	for name, tc := range map[string]struct {
		gs      []ScopeGrant
		grant   string
		at, now time.Time
		want    bool
	}{
		"held":                    {week, scopeGrant, at, now, true},
		"held from the very time": {entry(at, at.Add(time.Hour+time.Second)), scopeGrant, at, now, true},
		"another grant":           {week, otherGrant, at, now, false},
		"given after at":          {entry(at.Add(time.Nanosecond), at.Add(7*24*time.Hour)), scopeGrant, at, now, false},
		"at after now":            {week, scopeGrant, now.Add(time.Second), now, false},
		"lapsed at now":           {entry(at.Add(-time.Hour), now), scopeGrant, at, now, false},
		"reaching past 30 days":   {entry(at.Add(-time.Hour), now.Add(MaxReviewScopeFor+time.Second)), scopeGrant, at, now, false},
		"reaching just 30 days":   {entry(at.Add(-time.Hour), now.Add(MaxReviewScopeFor)), scopeGrant, at, now, true},
	} {
		if got := heldAt(tc.gs, tc.grant, tc.at, tc.now); got != tc.want {
			t.Errorf("%s: held %v, want %v", name, got, tc.want)
		}
	}
}

// A withdraw holds nothing but what names it and the verdict it takes back.
func TestReviewRecord_WithdrawHoldsNoMore(t *testing.T) {
	v := reviewRec(t, repoSlug, 1, shaH1)
	l := ledgerWith(t, v)
	withdraw := func(change func(*ReviewRecord)) ReviewRecord {
		id, err := NewReviewID(reviewAt)
		if err != nil {
			t.Fatal(err)
		}
		w := ReviewRecord{ID: id, Kind: WithdrawKind, Withdraws: v.ID, GrantID: scopeGrant, RecordedBy: "cog-duet", RecordedAt: reviewAt}
		if change != nil {
			change(&w)
		}
		return w
	}
	if w := withdraw(nil); w.Validate() != nil {
		t.Fatalf("a good withdraw: %v", w.Validate())
	}
	for name, change := range map[string]func(*ReviewRecord){
		"repo":          func(w *ReviewRecord) { w.Repo = repoSlug },
		"pr":            func(w *ReviewRecord) { w.PR = 1 },
		"head_sha":      func(w *ReviewRecord) { w.HeadSHA = shaH1 },
		"base_sha":      func(w *ReviewRecord) { w.BaseSHA = shaLive },
		"base":          func(w *ReviewRecord) { w.Base = ReviewBase },
		"final":         func(w *ReviewRecord) { w.Final = ReviewFinal },
		"reviewers":     func(w *ReviewRecord) { w.Reviewers = []string{"blind-r1"} },
		"review_sha256": func(w *ReviewRecord) { w.ReviewSHA256 = []string{strings.Repeat("ab", 32)} },
		"runner":        func(w *ReviewRecord) { w.Runner = "local" },
		"itself":        func(w *ReviewRecord) { w.Withdraws = w.ID },
	} {
		w := withdraw(change)
		if err := w.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
		if err := l.Append(w); err == nil {
			t.Errorf("%s: appended", name)
		}
	}
}

// Once the ledger or the scope is there, a review-proof file that is gone is
// no setting: only a removal leaves it so.
func TestReviewLedger_ProofGoneBesideTheLedger(t *testing.T) {
	gone := func(l *ReviewLedger) {
		t.Helper()
		// The first write beside the builds sets both, so that a fresh
		// host reads as before.
		if p, err := l.Proof(); p != ProofBoth || err != nil {
			t.Fatalf("as made: %q, %v", p, err)
		}
		if err := os.Remove(filepath.Join(l.dir, reviewProofName)); err != nil {
			t.Fatal(err)
		}
		if p, err := l.Proof(); err == nil || !strings.Contains(err.Error(), "missing beside the review ledger") {
			t.Errorf("removed: %q, %v", p, err)
		}
		if err := l.SetProof(ProofLedger); err != nil {
			t.Fatal(err)
		}
		if p, err := l.Proof(); p != ProofLedger || err != nil {
			t.Errorf("set again: %q, %v", p, err)
		}
	}
	gone(ledgerWith(t)) // a scope, no records
	l := NewReviewLedger(t.TempDir())
	if err := l.Append(reviewRec(t, repoSlug, 1, shaH1)); err != nil {
		t.Fatal(err)
	}
	gone(l)
	// A setting already there is kept, and none is written beside a ledger
	// that has lost it.
	l = NewReviewLedger(t.TempDir())
	if err := l.SetProof(ProofGitHub); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(reviewRec(t, repoSlug, 1, shaH1)); err != nil {
		t.Fatal(err)
	}
	if p, err := l.Proof(); p != ProofGitHub || err != nil {
		t.Errorf("kept: %q, %v", p, err)
	}
	if err := os.Remove(filepath.Join(l.dir, reviewProofName)); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(reviewRec(t, repoSlug, 2, shaH2)); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Proof(); err == nil {
		t.Error("written again beside a ledger")
	}
}
