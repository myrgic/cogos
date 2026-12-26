package engine

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/kernelrestart"
)

// scopeFixture is a restart fixture with one live OAuth grant of an agent seat
// in a temporary workspace's store.
type scopeFixture struct {
	*restartFixture
	grant  string
	ledger string // the OAuth store's ledger file
}

func newScopeFixture(t *testing.T) *scopeFixture {
	t.Helper()
	f := newRestartFixture(t)
	st := NewOAuthStoreWithLedger(f.root)
	g, err := st.CreateGrant(OAuthGrantInput{ClientID: stageOAuthDuetClient, Resource: doorResource, Scope: []string{OAuthScopeMCPConnector},
		Actor: oauthActor, Delegate: oauthDelegate, Consent: OAuthConsent{RequestID: "req-scope", ApprovedVia: OAuthApprovedViaPairedDevice}})
	if err != nil {
		t.Fatal(err)
	}
	return &scopeFixture{restartFixture: f, grant: g.GrantID,
		ledger: filepath.Join(f.root, ".cog", "ledger", oauthLedgerSession, "events.jsonl")}
}

func (f *scopeFixture) run(args ...string) (code int, out, errOut string) {
	var o, e bytes.Buffer
	code = reviewScopeCmd(args, f.root, f.install, f.now, &o, &e)
	return code, o.String(), e.String()
}

func TestReviewScopeCmd_GrantThenUse(t *testing.T) {
	f := newScopeFixture(t)
	before, err := os.ReadFile(f.ledger)
	if err != nil {
		t.Fatal(err)
	}
	ctx := reviewSeat(stageOAuthDuetClient, f.grant)
	if got := f.record(ctx, reviewArgs); got["error"] == nil {
		t.Fatalf("recorded before the scope was given: %v", got)
	}
	code, out, errOut := f.run("grant", "--grant", f.grant, "--for", "7d")
	want := "granted review:record to grant " + f.grant + " until " + f.now.Add(7*24*time.Hour).Format(time.RFC3339) + "\n"
	if code != 0 || out != want || errOut != "" {
		t.Fatalf("grant = %d %q %q, want %q", code, out, errOut, want)
	}
	if got := f.record(ctx, reviewArgs); got["error"] != nil {
		t.Fatalf("not recorded with the scope: %v", got)
	}
	// The grant itself, and the OAuth store, are untouched: the door still sees
	// mcp:connector alone.
	after, _ := os.ReadFile(f.ledger)
	st, err := RebuildOAuthStoreFromLedger(f.root)
	if err != nil {
		t.Fatal(err)
	}
	g, ok := st.Grant(f.grant)
	if !bytes.Equal(before, after) || !ok || len(g.Scope) != 1 || !g.HasScope(OAuthScopeMCPConnector) || g.HasScope(OAuthScopeReviewRecord) {
		t.Errorf("the OAuth store changed: %+v", g)
	}
}

// The scope lapses at its expiry, and a revoke ends it at once.
func TestReviewScopeCmd_LapsesAndRevokes(t *testing.T) {
	f := newScopeFixture(t)
	ctx := reviewSeat(stageOAuthDuetClient, f.grant)
	if code, _, errOut := f.run("grant", "--grant", f.grant, "--for", "72h"); code != 0 {
		t.Fatal(errOut)
	}
	start := f.now
	f.now = start.Add(72*time.Hour - time.Second)
	if got := f.record(ctx, reviewArgs); got["error"] != nil {
		t.Fatalf("refused before the expiry: %v", got)
	}
	f.now = start.Add(72 * time.Hour)
	if got := f.record(ctx, reviewArgs); got["error"] == nil {
		t.Errorf("recorded at the expiry: %v", got)
	}
	f.now = start
	if code, out, _ := f.run("revoke", "--grant", f.grant); code != 0 || out != "revoked review:record from grant "+f.grant+"\n" {
		t.Fatalf("revoke = %d %q", code, out)
	}
	if got := f.record(ctx, reviewArgs); got["error"] == nil {
		t.Errorf("recorded after the revoke: %v", got)
	}
	if code, out, _ := f.run("revoke", "--grant", f.grant); code != 0 || !strings.Contains(out, "held no review:record") {
		t.Errorf("second revoke = %d %q", code, out)
	}
}

func TestReviewScopeCmd_Refuses(t *testing.T) {
	f := newScopeFixture(t)
	for name, args := range map[string][]string{
		"over 30 days":       {"grant", "--grant", f.grant, "--for", "31d"},
		"over 30 days, in h": {"grant", "--grant", f.grant, "--for", "720h1s"},
		"no expiry":          {"grant", "--grant", f.grant},
		"no time":            {"grant", "--grant", f.grant, "--for", "0h"},
		"negative":           {"grant", "--grant", f.grant, "--for", "-1d"},
		"not a duration":     {"grant", "--grant", f.grant, "--for", "soon"},
		"unknown grant":      {"grant", "--grant", "oag-0000000000000000", "--for", "1d"},
		"malformed grant":    {"grant", "--grant", "../x", "--for", "1d"},
		"no grant":           {"grant", "--for", "1d"},
		"revoke with --for":  {"revoke", "--grant", f.grant, "--for", "1d"},
		"another verb":       {"list"},
		"extra argument":     {"grant", "--grant", f.grant, "--for", "1d", "more"},
	} {
		code, out, _ := f.run(args...)
		if code == 0 || out != "" {
			t.Errorf("%s: %d %q", name, code, out)
		}
	}
	if got := f.record(reviewSeat(stageOAuthDuetClient, f.grant), reviewArgs); got["error"] == nil {
		t.Errorf("a refused grant recorded: %v", got)
	}
	// Exactly 30 days is allowed.
	if code, _, errOut := f.run("grant", "--grant", f.grant, "--for", "30d"); code != 0 {
		t.Errorf("30d: %s", errOut)
	}
}

// A grant of the Stage page, or one revoked in the OAuth store, gets no scope.
func TestReviewScopeCmd_OnlyLiveSeatGrants(t *testing.T) {
	f := newScopeFixture(t)
	st, err := RebuildOAuthStoreFromLedger(f.root)
	if err != nil {
		t.Fatal(err)
	}
	web, err := st.CreateGrant(OAuthGrantInput{ClientID: stageOAuthStageWebClient, Resource: doorResource, Scope: []string{OAuthScopeMCPConnector},
		Actor: oauthActor, Delegate: oauthDelegate, Consent: OAuthConsent{RequestID: "req-web", ApprovedVia: OAuthApprovedViaPairedDevice}})
	if err != nil {
		t.Fatal(err)
	}
	// Another actor's grant of the same seat is not the owner's.
	other, err := st.CreateGrant(OAuthGrantInput{ClientID: stageOAuthDuetClient, Resource: doorResource, Scope: []string{OAuthScopeMCPConnector},
		Actor: "someone-else", Delegate: oauthDelegate, Consent: OAuthConsent{RequestID: "req-other", ApprovedVia: OAuthApprovedViaPairedDevice}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Revoke(f.grant, "test", "test"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{web.GrantID, other.GrantID, f.grant} {
		if code, out, _ := f.run("grant", "--grant", id, "--for", "1d"); code == 0 {
			t.Errorf("%s: %q", id, out)
		}
	}
}

func TestReviewLedgerCmd_Withdraw(t *testing.T) {
	f := newScopeFixture(t)
	f.giveScope(f.grant)
	rec := f.record(reviewSeat(stageOAuthDuetClient, f.grant), reviewArgs)
	id, _ := rec["id"].(string)
	run := func(args ...string) (int, string, string) {
		var o, e bytes.Buffer
		code := reviewLedgerCmd(args, f.install, f.now, &o, &e)
		return code, o.String(), e.String()
	}
	if code, out, errOut := run("withdraw", "--id", id); code != 0 || out != "withdrew review "+id+"\n" || errOut != "" {
		t.Fatalf("withdraw = %d %q %q", code, out, errOut)
	}
	if recs := f.reviews(); len(recs) != 2 || recs[1].Withdraws != id || recs[1].GrantID != "" || recs[1].RecordedBy != "owner-host" {
		t.Errorf("ledger = %+v", recs)
	}
	for _, args := range [][]string{{"withdraw", "--id", "evt_01MAPH4ZG0NBAC83VC4MFWV1FG"}, {"withdraw", "--id", "x"}, {"withdraw"}} {
		if code, _, _ := run(args...); code != 1 {
			t.Errorf("%v: %d", args, code)
		}
	}
	for _, args := range [][]string{{}, {"delete", "--id", id}, {"withdraw", "--id", id, "extra"}} {
		if code, _, _ := run(args...); code != 2 {
			t.Errorf("%v: %d", args, code)
		}
	}
}

func TestReviewProofCmd(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) (int, string, string) {
		var o, e bytes.Buffer
		code := reviewProofCmd(args, root, &o, &e)
		return code, o.String(), e.String()
	}
	if code, out, _ := run("show"); code != 0 || out != "both\n" {
		t.Errorf("show with none set = %d %q", code, out)
	}
	if code, out, errOut := run("set", "ledger"); code != 0 || out != "a restart now takes the proof: ledger\n" || errOut != "" {
		t.Fatalf("set = %d %q %q", code, out, errOut)
	}
	if p, err := kernelrestart.NewReviewLedger(root).Proof(); p != kernelrestart.ProofLedger || err != nil {
		t.Errorf("proof = %q, %v", p, err)
	}
	if code, out, _ := run("show"); code != 0 || out != "ledger\n" {
		t.Errorf("show = %d %q", code, out)
	}
	for _, args := range [][]string{{}, {"set"}, {"set", "all"}, {"set", "Ledger"}, {"set", "ledger", "github"}, {"show", "x"}, {"unset"}} {
		if code, _, _ := run(args...); code != 2 {
			t.Errorf("%v: %d", args, code)
		}
	}
	if p, _ := kernelrestart.NewReviewLedger(root).Proof(); p != kernelrestart.ProofLedger {
		t.Errorf("a refused set changed it: %q", p)
	}
	// A file that does not read is shown as an error, and set mends it.
	if err := os.WriteFile(filepath.Join(root, ".restarts", "review-proof"), []byte("ledger\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, ".restarts", "review-proof"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := run("show"); code != 1 || out != "" {
		t.Errorf("show of an open file = %d %q", code, out)
	}
	if code, _, _ := run("set", "github"); code != 0 {
		t.Errorf("set over an open file = %d", code)
	}
	if code, out, _ := run("show"); code != 0 || out != "github\n" {
		t.Errorf("show = %d %q", code, out)
	}
}

// A restart takes a record only while its grant is live in the OAuth store.
func TestKernelRestartReview_LiveGrant(t *testing.T) {
	f := newScopeFixture(t)
	live := kernelRestartReview(f.install, f.root).LiveGrant
	// The dry run asks the store of the kernel's own workspace.
	g, ok := (&MCPServer{cfg: &Config{WorkspaceRoot: f.root}}).kernelRestartHost().review.(*kernelrestart.GitHub)
	if !ok || g.LiveGrant == nil || !live(f.grant) || !g.LiveGrant(f.grant) {
		t.Fatal("a live grant is not live")
	}
	st, err := RebuildOAuthStoreFromLedger(f.root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Revoke(f.grant, "test", "test"); err != nil {
		t.Fatal(err)
	}
	if live(f.grant) || g.LiveGrant(f.grant) {
		t.Error("a revoked grant is live")
	}
}

// The updater checks with the same review as the dry run: the installation's
// ledger and the workspace's OAuth store.
func TestKernelRestartUpdater_Review(t *testing.T) {
	f := newScopeFixture(t)
	up := kernelRestartUpdater(f.install, f.root, kernelrestart.NewStore(f.install), kernelrestart.Target{})
	g, ok := up.Review.(*kernelrestart.GitHub)
	if !ok || g.Ledger == nil || g.LiveGrant == nil || !g.LiveGrant(f.grant) {
		t.Fatalf("%+v", up.Review)
	}
	if err := kernelrestart.NewReviewLedger(f.install).SetProof(kernelrestart.ProofGitHub); err != nil {
		t.Fatal(err)
	}
	if p, err := g.Ledger.Proof(); p != kernelrestart.ProofGitHub || err != nil {
		t.Errorf("the ledger is not the installation's: %q, %v", p, err)
	}
}
