package kernelrestart

import (
	"cmp"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func (r *record) verifyWith(t *testing.T, l *ReviewLedger, target string) ([]Merge, error) {
	t.Helper()
	return r.verifyAt(t, l, "", reviewAt.Add(time.Hour), target)
}

// verifyAt verifies with l's review-proof file set to proof first, unless proof
// is "". Every grant is live in the OAuth store.
func (r *record) verifyAt(t *testing.T, l *ReviewLedger, proof string, now time.Time, target string) ([]Merge, error) {
	t.Helper()
	if proof != "" {
		setProofFile(t, l, proof)
	}
	return r.verifyLive(l, func(string) bool { return true }, now, target)
}

func (r *record) verifyLive(l *ReviewLedger, live func(string) bool, now time.Time, target string) ([]Merge, error) {
	srv := httptest.NewServer(r)
	defer srv.Close()
	return (&GitHub{BaseURL: srv.URL, Ledger: l, LiveGrant: live, Now: func() time.Time { return now }}).Verify(context.Background(), shaLive, target)
}

// setProofFile writes s to l's review-proof file as SetProof would, also when
// s is not a value SetProof takes.
func setProofFile(t *testing.T, l *ReviewLedger, s string) {
	t.Helper()
	if err := os.MkdirAll(l.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.dir, reviewProofName), []byte(s+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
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
	if len(got) != 2 || got[0] != (Merge{PR: 1, Commit: shaM1, Ledger: true}) || got[1] != (Merge{PR: 2, Commit: shaM2}) {
		t.Errorf("merges = %v", got)
	}
	// Merge 1: checks, the gate's reviews, files; merge 2: the gate's three.
	if want := 5 + 3 + 3; len(r.calls) != want {
		t.Errorf("%d reads, want %d", len(r.calls), want)
	}
	// The repository is matched without regard to case.
	if _, err := ledgerRecord().verifyWith(t, ledgerWith(t, reviewRec(t, "Myrgic/CogOS", 1, shaH1)), shaM2); err != nil {
		t.Errorf("owner/name in other case: %v", err)
	}
}

// Where the gate's proof counts too, a record does not overrule changes that
// the gate asked for on the head; an approval or a verdict on another commit
// after them leaves the record to count.
func TestVerify_LedgerUnderTheGatesRefusal(t *testing.T) {
	asked := review(reviewBotLogin, "Bot", "CHANGES_REQUESTED", shaH1)
	for name, tc := range map[string]struct {
		reviews []obj
		proof   string
		want    string // "" passes
	}{
		"asked":                     {[]obj{asked}, ProofBoth, "PR 1 has changes asked for by the review gate on its last commit"},
		"asked, then a comment":     {[]obj{asked, review(reviewBotLogin, "Bot", "COMMENTED", shaH1)}, ProofBoth, "has changes asked for"},
		"asked, then dismissed":     {[]obj{asked, review(reviewBotLogin, "Bot", "DISMISSED", shaH1)}, ProofBoth, ""},
		"asked of an older commit":  {[]obj{review(reviewBotLogin, "Bot", "CHANGES_REQUESTED", shaH2)}, ProofBoth, ""},
		"asked by someone else":     {[]obj{review(reviewBotLogin, "User", "CHANGES_REQUESTED", shaH1)}, ProofBoth, ""},
		"asked, the ledger's alone": {[]obj{asked}, ProofLedger, ""},
		"approved, then asked":      {[]obj{approval(shaH1), asked}, ProofBoth, "has changes asked for"},
	} {
		t.Run(name, func(t *testing.T) {
			r := ledgerRecord()
			r.reviews[1] = tc.reviews
			l := ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1))
			if tc.proof == ProofLedger {
				// Merge 2 too has to be the ledger's to carry.
				r.commits[shaM2] = commit(shaM2, shaM1, shaH2)
				r.reviews[2] = nil
				r.checks[shaH2] = r.checks[shaH2][:4]
				rec2 := reviewRec(t, repoSlug, 2, shaH2)
				rec2.BaseSHA = shaM1
				l = ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1), rec2)
			}
			_, err := r.verifyAt(t, l, tc.proof, reviewAt.Add(time.Hour), shaM2)
			if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// The gate's reviews are read once for both proofs, also where its checks
// pass and its approval does not.
func TestVerify_GateReviewsReadOnce(t *testing.T) {
	r := ledgerRecord()
	r.checks[shaH1] = goodRecord().checks[shaH1]
	if _, err := r.verifyWith(t, ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1)), shaM2); err != nil {
		t.Fatal(err)
	}
	if want := 5 + 3 + 3; len(r.calls) != want {
		t.Errorf("%d reads, want %d: %v", len(r.calls), want, r.calls)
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
		"base not on main": {func(r *record) {}, 1, shaH1, "PR 1 was reviewed against 9999999, which is not on main before its merge"},
		"touches vendor": {func(r *record) { r.files[shaM1] = []obj{{"filename": "vendor/modules.txt"}} }, 1, shaH1,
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
	l := NewReviewLedger(t.TempDir())
	if err := os.Mkdir(l.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := goodRecord().verifyWith(t, l, shaM2); err != nil {
		t.Errorf("no ledger file: %v", err)
	}
	// A host with no directory beside the builds takes the review gate's
	// proof alone, as before the ledger.
	if _, err := goodRecord().verifyWith(t, NewReviewLedger(t.TempDir()), shaM2); err != nil {
		t.Errorf("no directory: %v", err)
	}
	if _, err := ledgerRecord().verifyWith(t, NewReviewLedger(t.TempDir()), shaM2); err == nil ||
		!strings.Contains(err.Error(), "PR 1 never ran the cog-review check") {
		t.Errorf("no directory, a merge only a record could carry: %v", err)
	}
	// A directory that is there but refused still refuses.
	bad := NewReviewLedger(t.TempDir())
	if err := errors.Join(os.Mkdir(bad.dir, 0o700), os.Chmod(bad.dir, 0o777)); err != nil {
		t.Fatal(err)
	}
	if _, err := goodRecord().verifyWith(t, bad, shaM2); err == nil || !strings.Contains(err.Error(), "which proofs of review count cannot be told") {
		t.Errorf("a directory open to others: %v", err)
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
	// With both proofs on, the gate's proof is taken where it holds, also when
	// a record counts: the merge is not the ledger's, so no content check runs.
	r = goodRecord()
	got, err := r.verifyWith(t, ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1)), shaM2)
	if err != nil || len(got) != 2 || got[0] != (Merge{PR: 1, Commit: shaM1}) {
		t.Errorf("gate proof and a record: %v, %v", got, err)
	}
	if want := 5 + 3 + 3; len(r.calls) != want {
		t.Errorf("%d reads, want %d", len(r.calls), want)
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
		"internal/engine/mcp_stage_post.go", "internal/engine/mcp_stage_log_test.go", "cmd/cogos/main.go", "internal/providers/all/all.go",
		"go.mod", "go.sum", "go.work", "go.work.sum", "Makefile", "makefile", "GNUmakefile",
		"envspec/go.mod", "tools/go.sum", "docs/Makefile", "a/b/go.work", ".gitattributes", "a/b/.gitattributes",
		"internal/engine/serve_oauth.go", "internal/engine/serve_oauth_token.go", "internal/engine/serve_oauth_grant.go",
		"internal/engine/serve_oauth_clients.go", "internal/engine/serve_oauth_consent_native.go",
		"internal/engine/serve_grant_auth.go", "internal/engine/serve_identity_grants.go",
		"internal/engine/mcp_stage_tools.go", "internal/engine/cli_maintenance.go", "internal/engine/boot_node_root_grant.go",
		"internal/engine/serve_stage_irc_keys.go", "internal/engine/serve_stage_ui_keys.go", "internal/engine/serve_stage_ui_keyscrub.go",
		"internal/engine/serve_stage_ui_native_doors.go", "internal/engine/serve_stage_ui_native_doors_sessions.go",
		"internal/engine/serve_stage_ui_connector.go", "internal/engine/serve_stage_ui_guard.go"} {
		if !ledgerGatePaths.MatchString(p) {
			t.Errorf("%s is not a gate path for the ledger", p)
		}
	}
	for _, p := range []string{"internal/engine/mcp_server.go", "docs/stage-connector-contract.md", "a.go",
		"internal/engine/serve_stage_ui.go", "internal/engine/config_extra.go", "ago.mod", "docs/go.mod.md", "Makefile.md",
		"cmd/other/main.go", "internal/providers/room/room.go", "gitattributes", ".gitattributes.md", "internal/engine/oauth.go"} {
		if ledgerGatePaths.MatchString(p) {
			t.Errorf("%s is a gate path for the ledger", p)
		}
	}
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
		// Given again within the second the record was written in.
		"scope given again soon": {func(l *ReviewLedger) {
			_, _ = (&ReviewScopes{dir: l.dir}).Give(scopeGrant, 2*time.Hour, reviewAt.Add(500*time.Millisecond))
		}, now},
		"scope lapsed": {func(*ReviewLedger) {}, reviewAt.Add(7 * 24 * time.Hour)},
		"made later":   {func(*ReviewLedger) {}, reviewAt.Add(-time.Minute)},
		"another grant": {func(l *ReviewLedger) {
			// Another grant holds the scope over the whole time; the record's
			// own grant no longer does.
			if _, err := (&ReviewScopes{dir: l.dir}).Give(otherGrant, 24*time.Hour, reviewAt.Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
			if held, err := (&ReviewScopes{dir: l.dir}).Take(scopeGrant); !held || err != nil {
				t.Fatal("take", held, err)
			}
		}, now},
		"withdrawn": {func(l *ReviewLedger) {
			id, _ := NewReviewID(reviewAt)
			if err := l.Append(ReviewRecord{ID: id, Kind: WithdrawKind, Withdraws: rec.ID, RecordedBy: "owner", RecordedAt: reviewAt}); err != nil {
				t.Fatal(err)
			}
		}, now},
	} {
		t.Run(name, func(t *testing.T) {
			l := ledgerWith(t, rec)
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
}

// A record counts only while its OAuth grant is live in the OAuth store.
func TestVerify_LedgerNeedsALiveGrant(t *testing.T) {
	l := ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1))
	now := reviewAt.Add(time.Hour)
	var asked []string
	for name, live := range map[string]func(string) bool{
		"revoked":  func(id string) bool { asked = append(asked, id); return false },
		"no store": nil,
	} {
		_, err := ledgerRecord().verifyLive(l, live, now, shaM2)
		if err == nil || !strings.Contains(err.Error(), "PR 1 never ran the cog-review check") {
			t.Errorf("%s: got %v", name, err)
		}
	}
	if len(asked) == 0 || asked[0] != scopeGrant {
		t.Errorf("asked about %v", asked)
	}
	if _, err := ledgerRecord().verifyLive(l, func(id string) bool { return id == scopeGrant }, now, shaM2); err != nil {
		t.Errorf("live: %v", err)
	}
}

// A base other than the merge's first parent counts only when the head parts
// from it where it parts from that first parent, so that the change the review
// saw is the change the merge lands.
func TestVerify_LedgerBaseBinding(t *testing.T) {
	old, fork, gone := sha('8'), sha('7'), sha('6')
	for name, tc := range map[string]struct {
		mb   map[string]string // "status" -> of compare old...main, ahead if ""
		want string            // "" passes
	}{
		// The review saw shaH1 against an older main; shaH1 still parts from
		// main at the same commit, so the change is the same.
		"same fork": {map[string]string{old + "..." + shaH1: fork, shaLive + "..." + shaH1: fork}, ""},
		// An old base: the head parts from main at another commit than from
		// it, so what lies between the two, a removal say, is shown to the
		// review differently from how the merge lands it.
		"old base hides a removal": {map[string]string{old + "..." + shaH1: fork, shaLive + "..." + shaH1: gone},
			"was reviewed against " + old[:7] + ", which does not show what its merge lands"},
		// A stacked base: the head parts from main further down than from it.
		"stacked base": {map[string]string{old + "..." + shaH1: old, shaLive + "..." + shaH1: fork},
			"which does not show what its merge lands"},
		"GitHub says nothing": {map[string]string{shaLive + "..." + shaH1: fork}, "GitHub did not tell where PR 1 parts from " + old[:7]},
		"GitHub answers for another base": {map[string]string{old + "..." + shaH1: fork, shaLive + "..." + shaH1: fork, "echo": shaLive},
			"GitHub did not tell where PR 1 parts from " + old[:7]},
		"GitHub names no fork": {map[string]string{old + "..." + shaH1: "x", shaLive + "..." + shaH1: "x"},
			"GitHub did not tell where PR 1 parts from " + old[:7]},
		// A base that main did not hold, with the same fork as main: a review
		// that diffs two-dot from it would not show what the merge lands.
		"not on main": {map[string]string{old + "..." + shaH1: fork, shaLive + "..." + shaH1: fork, "off main": "y"},
			"PR 1 was reviewed against " + old[:7] + ", which is not on main before its merge"},
		// A base off main whose fork is the same: GitHub says it diverged.
		"diverged from main": {map[string]string{old + "..." + shaH1: fork, shaLive + "..." + shaH1: fork, "status": "diverged"},
			"PR 1 was reviewed against " + old[:7] + ", which is not on main before its merge"},
		// main before the merge is an ancestor of the base: the base is later.
		"behind main": {map[string]string{old + "..." + shaH1: fork, shaLive + "..." + shaH1: fork, "status": "behind"},
			"PR 1 was reviewed against " + old[:7] + ", which is not on main before its merge"},
	} {
		t.Run(name, func(t *testing.T) {
			r := ledgerRecord()
			r.mergeBase = tc.mb
			if tc.mb["off main"] == "" {
				r.compared = map[string]string{old + "..." + shaLive: cmp.Or(tc.mb["status"], "ahead")}
			}
			rec := reviewRec(t, repoSlug, 1, shaH1)
			rec.BaseSHA = old
			_, err := r.verifyWith(t, ledgerWith(t, rec), shaM2)
			if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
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
		"github, ledger":       {ledgerRecord(), withRec(), ProofGitHub, "PR 1 never ran the cog-review check"},
		"github, gate":         {goodRecord(), writeLedger(t, "{\n"), ProofGitHub, ""},
		"something else":       {goodRecord(), ledgerWith(t), "ledger,github", "which proofs of review count cannot be told"},
		"no file is both":      {ledgerRecord(), withRec(), "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := tc.r.verifyAt(t, tc.l, tc.proof, now, shaM2)
			if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
	}
}

// A review-proof file that does not read refuses the check.
func TestVerify_ProofFileThatDoesNotRead(t *testing.T) {
	for _, s := range []string{"all", "GitHub", "github\nledger"} {
		l := ledgerWith(t)
		setProofFile(t, l, s)
		if _, err := goodRecord().verifyWith(t, l, shaM2); err == nil || !strings.Contains(err.Error(), "which proofs of review count cannot be told") {
			t.Errorf("%q: %v", s, err)
		}
	}
}

// Verify fails closed on a ledger that does not read back whole, the review
// gate's proof too.
func TestVerify_LedgerThatDoesNotRead(t *testing.T) {
	line := strings.TrimSuffix(withdrawLine(t, sha256ID()), "\n")
	for name, l := range map[string]*ReviewLedger{
		"two objects":   writeLedger(t, line+line+"\n"),
		"lone withdraw": writeLedger(t, line+"\n"),
		"blank line":    writeLedger(t, "\n\n"),
	} {
		if _, err := goodRecord().verifyWith(t, l, shaM2); err == nil || !strings.Contains(err.Error(), "no review can be checked") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// What a merge changed is read once for both proofs, and a check reads no more
// than maxReads.
func TestVerify_Reads(t *testing.T) {
	r := goodRecord()
	r.files[shaM1] = []obj{{"filename": ".github/workflows/ci.yml"}}
	if _, err := r.verifyWith(t, ledgerWith(t, reviewRec(t, repoSlug, 1, shaH1)), shaM2); err == nil ||
		!strings.Contains(err.Error(), "changes the review gate, CI or the restart code itself") {
		t.Fatalf("got %v", err)
	}
	if n := slices.Index(r.calls, "/commits/"+shaM1); n < 0 || slices.Index(r.calls[n+1:], "/commits/"+shaM1) >= 0 {
		t.Errorf("the files of the merge were read other than once: %v", r.calls)
	}
	// Under the review gate's proof, five and three for each merge.
	r = goodRecord()
	got, err := r.verifyWith(t, ledgerWith(t), shaM2)
	if err != nil || len(r.calls) != 5+3*len(got) {
		t.Errorf("%d reads for %d merges, %v", len(r.calls), len(got), err)
	}
	n := maxReads
	ctx := context.WithValue(context.Background(), readsKey{}, &n)
	if err := (&GitHub{BaseURL: "http://127.0.0.1:1"}).get(ctx, "/x", new(obj)); err == nil || !strings.Contains(err.Error(), "pick an earlier commit first") {
		t.Errorf("past maxReads: %v", err)
	}
	if 5+maxMerges*3 > maxReads || 2*maxReads > 60 {
		t.Errorf("maxReads %d does not hold the gate's %d merges, or two checks pass the hourly 60", maxReads, maxMerges)
	}
}
