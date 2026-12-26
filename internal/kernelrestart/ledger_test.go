package kernelrestart

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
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

func (r *record) verifyWith(t *testing.T, l *ReviewLedger, target string) ([]Merge, error) {
	t.Helper()
	return r.verifyAt(t, l, "", reviewAt.Add(time.Hour), target)
}

func (r *record) verifyAt(t *testing.T, l *ReviewLedger, proof string, now time.Time, target string) ([]Merge, error) {
	t.Helper()
	srv := httptest.NewServer(r)
	defer srv.Close()
	return (&GitHub{BaseURL: srv.URL, Ledger: l, Proof: proof, Now: func() time.Time { return now }}).Verify(context.Background(), shaLive[:7], target)
}

// ledgerRecord is goodRecord where PR 1 has no word from the review gate: no
// approval and no cog-review check. Only the ledger can vouch for it.
func ledgerRecord() *record {
	r := goodRecord()
	r.reviews[1] = nil
	r.checks[shaH1] = r.checks[shaH1][:4]
	return r
}

func TestVerify_LedgerProof(t *testing.T) {
	r := ledgerRecord()
	got, err := r.verifyWith(t, ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1)), shaM2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != (Merge{1, shaM1}) || got[1] != (Merge{2, shaM2}) {
		t.Errorf("merges = %v", got)
	}
	if want := 5 + 2 + 3; len(r.calls) != want {
		t.Errorf("%d reads, want %d", len(r.calls), want)
	}
	// The repository is matched without regard to case.
	if _, err := ledgerRecord().verifyWith(t, ledgerWith(t, reviewRec(t, "Myrgic/CogOS", 1, shaH1)), shaM2); err != nil {
		t.Errorf("owner/name in other case: %v", err)
	}
}

// A record binds to one repository, one pull request and one commit.
func TestVerify_LedgerRecordBindsExactly(t *testing.T) {
	for name, rec := range map[string]ReviewRecord{
		"another sha":  reviewRec(t, repoSlug, 1, shaH2),
		"another PR":   reviewRec(t, repoSlug, 2, shaH1),
		"another repo": reviewRec(t, "someone/cogos", 1, shaH1),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ledgerRecord().verifyWith(t, ledgerWith(t, rec), shaM2)
			if err == nil || !strings.Contains(err.Error(), "PR 1 never ran the cog-review check") {
				t.Errorf("got %v", err)
			}
		})
	}
	_, err := ledgerRecord().verifyWith(t, ledgerWith(t), shaM2)
	if err == nil || !strings.Contains(err.Error(), "PR 1 never ran the cog-review check") {
		t.Errorf("no record: %v", err)
	}
}

func TestVerify_LedgerRefuses(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(r *record)
		pr     int
		head   string
		want   string
	}{
		"squashed": {func(r *record) {
			r.reviews = map[int][]obj{1: {approval(shaH1)}}
			r.checks[shaH1] = allChecks(shaH1)
		}, 2, shaH2,
			"PR 2 was not merged with a merge commit, so its reviewed head cannot be tied to main; merge with merge_method=merge"},
		"touches the restart code": {func(r *record) { r.files[shaM1] = []obj{changed("internal/kernelrestart/ledger.go")} }, 1, shaH1,
			"PR 1 changes the review gate, CI or the restart code itself"},
		"touches the tool": {func(r *record) { r.files[shaM1] = []obj{changed("internal/engine/mcp_stage_review.go")} }, 1, shaH1,
			"PR 1 changes the review gate, CI or the restart code itself"},
		"adds a linkname": {func(r *record) { r.files[shaM1] = []obj{changed("internal/other/x.go", "+", "+\t//go:linkname x y")} }, 1, shaH1,
			"PR 1 adds a //go:linkname line to internal/other/x.go"},
		"adds an init": {func(r *record) { r.files[shaM1] = []obj{changed("internal/engine/zz.go", "+func init() {}")} }, 1, shaH1,
			"PR 1 adds a func init to internal/engine/zz.go"},
		"moves a file in": {func(r *record) {
			r.files[shaM1] = []obj{{"filename": "internal/engine/zz.go", "previous_filename": "internal/other/zz.go", "status": "renamed"}}
		}, 1, shaH1, "PR 1 moves internal/engine/zz.go into package engine or kernelrestart"},
		"no patch": {func(r *record) { r.files[shaM1] = []obj{{"filename": "a.go", "status": "added", "additions": 3}} }, 1, shaH1,
			"PR 1 changes a.go in a way that GitHub does not show"},
		"cut patch":        {func(r *record) { r.files[shaM1][0]["additions"] = 9 }, 1, shaH1, "PR 1 changes a.go more than GitHub shows"},
		"base not on main": {func(r *record) {}, 1, shaH1, "PR 1 was reviewed against 9999999, which is not on main before its merge"},
		"moves the ledger away": {func(r *record) {
			r.files[shaM1] = []obj{{"filename": "x.go", "previous_filename": "internal/kernelrestart/ledger.go"}}
		}, 1, shaH1, "PR 1 changes the review gate, CI or the restart code itself"},
		"touches a workflow": {func(r *record) { r.files[shaM1] = []obj{{"filename": ".github/workflows/ci.yml"}} }, 1, shaH1,
			"PR 1 changes the review gate, CI or the restart code itself"},
		"a CI check missing": {func(r *record) { r.checks[shaH1] = r.checks[shaH1][1:] }, 1, shaH1, "PR 1 never ran the lint check"},
		"a CI check failed":  {func(r *record) { r.checks[shaH1][2]["conclusion"] = "failure" }, 1, shaH1, "PR 1 did not pass the test check"},
	} {
		t.Run(name, func(t *testing.T) {
			r := ledgerRecord()
			tc.change(r)
			rec := reviewRec(t, repoSlug, tc.pr, tc.head)
			if name == "base not on main" {
				rec.BaseSHA = sha('9')
			}
			_, err := r.verifyWith(t, ledgerWith(t, rec), shaM2)
			var ref *Refusal
			if !errors.As(err, &ref) || !strings.Contains(ref.Msg, tc.want) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// The review gate's proof works as before, with or without a ledger, and a
// record that the ledger cannot vouch for does not take it away.
func TestVerify_GateProofStands(t *testing.T) {
	if _, err := goodRecord().verifyWith(t, ledgerWith(t), shaM2); err != nil {
		t.Errorf("empty ledger: %v", err)
	}
	if _, err := goodRecord().verifyWith(t, NewReviewLedger(t.TempDir()), shaM2); err != nil {
		t.Errorf("no ledger file: %v", err)
	}
	r := goodRecord()
	r.files[shaM1] = []obj{{"filename": "internal/kernelrestart/review.go"}}
	if _, err := r.verifyWith(t, ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1)), shaM2); err != nil {
		t.Errorf("gate-approved restart code with a record: %v", err)
	}
	r = goodRecord()
	r.files[shaM1] = []obj{{"filename": ".github/workflows/x.yml"}}
	if _, err := r.verifyWith(t, ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1)), shaM2); err == nil {
		t.Error("a workflow change passed")
	}
	// A squash with the gate's approval still passes, a record or not.
	if _, err := goodRecord().verifyWith(t, ledgerWith(t, reviewRec(t, repoSlug, 2, shaH2)), shaM2); err != nil {
		t.Errorf("squash with the gate's approval: %v", err)
	}
}

func TestLedgerGatePathsHoldTheGatePaths(t *testing.T) {
	for _, p := range []string{".github/workflows/ci.yml", "scripts/ci/x", ".cog/workflows/y", "CODEOWNERS", "docs/CODEOWNERS",
		"internal/kernelrestart/review.go", "internal/engine/mcp_stage_restart.go", "internal/engine/mcp_stage_review_test.go",
		"internal/engine/serve_stage_ui_oauth_door.go", "internal/engine/serve_oauth_store.go", "internal/engine/serve_oauth_authorize.go",
		"internal/engine/cli_review_scope.go", "internal/kernelrestart/scope.go", "internal/engine/mcp_stage_keys.go",
		"internal/engine/stage_key_scope_test.go", "internal/engine/stage_empty_backend.go", "internal/engine/mcp_tool_sets.go",
		"internal/engine/cli.go", "internal/engine/cli_test.go", "internal/engine/config.go", "pkg/filelock/lock.go",
		"go.mod", "go.sum", "go.work", "go.work.sum", "Makefile"} {
		if !ledgerGatePaths.MatchString(p) {
			t.Errorf("%s is not a gate path for the ledger", p)
		}
	}
	for _, p := range []string{"internal/engine/mcp_stage_tools.go", "docs/stage-connector-contract.md", "a.go",
		"internal/engine/cli_maintenance.go", "internal/engine/config_extra.go", "tools/go.mod", "docs/Makefile"} {
		if ledgerGatePaths.MatchString(p) {
			t.Errorf("%s is a gate path for the ledger", p)
		}
	}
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
			// Verify fails closed on it, the gate's proof too.
			if _, err := goodRecord().verifyWith(t, l, shaM2); err == nil || !strings.Contains(err.Error(), "no review can be checked") {
				t.Errorf("verify: %v", err)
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

// A record counts only while its grant holds the scope it was written under,
// while it is not withdrawn, and not before it was made.
func TestVerify_LedgerRecordEndsWithItsScope(t *testing.T) {
	rec := reviewRec(t, repoSlug, 1, shaH1)
	now := reviewAt.Add(time.Hour)
	for name, tc := range map[string]struct {
		change func(l *ReviewLedger)
		at     time.Time
	}{
		"scope taken back": {func(l *ReviewLedger) { _, _ = (&ReviewScopes{dir: l.dir}).Take(scopeGrant) }, now},
		"scope given again": {func(l *ReviewLedger) {
			_, _ = (&ReviewScopes{dir: l.dir}).Give(scopeGrant, time.Hour, now.Add(-time.Minute))
		}, now},
		"scope lapsed":  {func(*ReviewLedger) {}, reviewAt.Add(7 * 24 * time.Hour)},
		"made later":    {func(*ReviewLedger) {}, reviewAt.Add(-time.Minute)},
		"another grant": {func(l *ReviewLedger) { _, _ = (&ReviewScopes{dir: l.dir}).Take(scopeGrant) }, now},
		"withdrawn": {func(l *ReviewLedger) {
			id, _ := NewReviewID(reviewAt)
			if err := l.Append(ReviewRecord{ID: id, Kind: WithdrawKind, Withdraws: rec.ID, RecordedBy: "owner", RecordedAt: reviewAt}); err != nil {
				t.Fatal(err)
			}
		}, now},
	} {
		t.Run(name, func(t *testing.T) {
			l := ledgerWith(t, rec)
			if name == "another grant" {
				if _, err := (&ReviewScopes{dir: l.dir}).Give("oag-fedcba9876543210", time.Hour, reviewAt); err != nil {
					t.Fatal(err)
				}
			}
			tc.change(l)
			_, err := ledgerRecord().verifyAt(t, l, "", tc.at, shaM2)
			if err == nil || !strings.Contains(err.Error(), "PR 1 never ran the cog-review check") {
				t.Errorf("got %v", err)
			}
		})
	}
	if _, err := ledgerRecord().verifyAt(t, ledgerWith(t, rec), "", reviewAt.Add(6*24*time.Hour), shaM2); err != nil {
		t.Errorf("within the scope: %v", err)
	}
	if err := ledgerWith(t).Append(ReviewRecord{ID: rec.ID, Kind: WithdrawKind, Withdraws: sha256ID(), RecordedBy: "owner", RecordedAt: reviewAt}); err == nil {
		t.Error("withdrew a review that is not there")
	}
}

func sha256ID() string { id, _ := NewReviewID(reviewAt); return id }

// A base that main held before the merge counts, as one that is the merge's own
// first parent does.
func TestVerify_LedgerBaseOnMain(t *testing.T) {
	r := ledgerRecord()
	r.older = map[string]bool{sha('8'): true}
	rec := reviewRec(t, repoSlug, 1, shaH1)
	rec.BaseSHA = sha('8')
	if _, err := r.verifyWith(t, ledgerWith(t, rec), shaM2); err != nil {
		t.Error(err)
	}
}

func TestVerify_ReviewProof(t *testing.T) {
	now := reviewAt.Add(time.Hour)
	withRec := func() *ReviewLedger { return ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1)) }
	// Both merges are merge commits with records, so the ledger alone can carry
	// them.
	both := ledgerRecord()
	both.commits[shaM2] = commit(shaM2, shaM1, shaH2)
	both.reviews[2] = nil
	both.checks[shaH2] = both.checks[shaH2][:4]
	rec2 := reviewRec(t, repoSlug, 2, shaH2)
	rec2.BaseSHA = shaM1
	for name, tc := range map[string]struct {
		r     *record
		l     *ReviewLedger
		proof string
		want  string // "" passes
	}{
		"both, ledger":         {ledgerRecord(), withRec(), ProofBoth, ""},
		"both, gate":           {goodRecord(), ledgerWith(t), ProofBoth, ""},
		"ledger, ledger":       {both, ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1), rec2), ProofLedger, ""},
		"ledger, gate":         {goodRecord(), ledgerWith(t), ProofLedger, "PR 1 has no review in the kernel's review ledger that counts now"},
		"ledger, ledger fails": {func() *record { r := goodRecord(); r.checks[shaH1][1]["conclusion"] = "failure"; return r }(), withRec(), ProofLedger, "PR 1 did not pass the build check"},
		"ledger, none":         {ledgerRecord(), nil, ProofLedger, "review_proof is \"ledger\""},
		"github, ledger":       {ledgerRecord(), withRec(), ProofGitHub, "PR 1 never ran the cog-review check"},
		"github, gate":         {goodRecord(), writeLedger(t, "{\n"), ProofGitHub, ""},
		"something else":       {goodRecord(), ledgerWith(t), "ledger,github", "review_proof is \"ledger,github\""},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := tc.r.verifyAt(t, tc.l, tc.proof, now, shaM2)
			if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
	}
}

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
