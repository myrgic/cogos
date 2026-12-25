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
	return ReviewRecord{ID: id, Kind: ReviewKind, Repo: repo, PR: pr, HeadSHA: head, Base: ReviewBase, Final: ReviewFinal,
		Reviewers: []string{"blind-r15", "attack-r14"}, ReviewSHA256: []string{strings.Repeat("ab", 32)},
		Runner: "local", RecordedBy: "cog-duet", RecordedAt: reviewAt}
}

func ledgerWith(t *testing.T, recs ...ReviewRecord) *ReviewLedger {
	t.Helper()
	l := NewReviewLedger(t.TempDir())
	for _, r := range recs {
		if err := l.Append(r); err != nil {
			t.Fatal(err)
		}
	}
	return l
}

func (r *record) verifyWith(t *testing.T, l *ReviewLedger, target string) ([]Merge, error) {
	t.Helper()
	srv := httptest.NewServer(r)
	defer srv.Close()
	return (&GitHub{BaseURL: srv.URL, Ledger: l}).Verify(context.Background(), shaLive[:7], target)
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
		"touches the restart code": {func(r *record) { r.files[shaM1] = []obj{{"filename": "internal/kernelrestart/ledger.go"}} }, 1, shaH1,
			"PR 1 changes the review gate, CI or the restart code itself"},
		"touches the tool": {func(r *record) { r.files[shaM1] = []obj{{"filename": "internal/engine/mcp_stage_review.go"}} }, 1, shaH1,
			"PR 1 changes the review gate, CI or the restart code itself"},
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
			_, err := r.verifyWith(t, ledgerWith(t, reviewRec(t, repoSlug, tc.pr, tc.head)), shaM2)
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
		"internal/engine/serve_stage_ui_oauth_door.go", "internal/engine/serve_oauth_store.go", "internal/engine/serve_oauth_authorize.go"} {
		if !ledgerGatePaths.MatchString(p) {
			t.Errorf("%s is not a gate path for the ledger", p)
		}
	}
	for _, p := range []string{"internal/engine/mcp_stage_tools.go", "docs/stage-connector-contract.md", "a.go"} {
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
	link := NewReviewLedger(t.TempDir())
	if err := os.MkdirAll(link.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(good.path(), link.path()); err != nil {
		t.Fatal(err)
	}
	dangling := NewReviewLedger(t.TempDir())
	if err := os.MkdirAll(dangling.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	elsewhere := filepath.Join(t.TempDir(), "made")
	if err := os.Symlink(elsewhere, dangling.path()); err != nil {
		t.Fatal(err)
	}
	dir := NewReviewLedger(t.TempDir())
	if err := os.MkdirAll(dir.path(), 0o700); err != nil {
		t.Fatal(err)
	}
	open := ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1))
	if err := os.Chmod(open.path(), 0o644); err != nil {
		t.Fatal(err)
	}
	for name, l := range map[string]*ReviewLedger{"link": link, "dangling link": dangling, "directory": dir, "readable by others": open} {
		t.Run(name, func(t *testing.T) {
			if _, err := l.Records(); err == nil {
				t.Error("read")
			}
			if err := l.Append(reviewRec(t, repoSlug, 2, shaH2)); err == nil {
				t.Error("appended")
			}
		})
	}
	if _, err := os.Lstat(elsewhere); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a dangling link made a file: %v", err)
	}
}

func TestReviewLedger_Full(t *testing.T) {
	l := ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1))
	var b strings.Builder
	for {
		line, err := json.Marshal(reviewRec(t, repoSlug, 1, shaH1))
		if err != nil {
			t.Fatal(err)
		}
		if b.Len()+2*(len(line)+1) > maxReviewsBytes-1000 {
			break
		}
		b.Write(append(line, '\n'))
	}
	f, err := os.OpenFile(l.path(), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(b.String()); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := l.Records(); err != nil {
		t.Fatalf("a ledger under its bound: %v", err)
	}
	for i := 0; ; i++ {
		err := l.Append(reviewRec(t, repoSlug, 2, shaH2))
		if errors.Is(err, ErrLedgerFull) {
			break
		}
		if err != nil || i > 10 {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	if _, err := l.Records(); err != nil {
		t.Errorf("a full ledger still reads: %v", err)
	}
}
