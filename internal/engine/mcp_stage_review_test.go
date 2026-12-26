package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/kernelrestart"
)

const reviewArgs = `{"repo": "myrgic/cogos", "pr": 12, "head_sha": "cccccccccccccccccccccccccccccccccccccccc",
	"base_sha": "dddddddddddddddddddddddddddddddddddddddd", "base": "main",
	"final": "approve", "reviewers": ["blind-r15", "attack-r14"],
	"review_sha256": ["abababababababababababababababababababababababababababababababab"], "runner": "local"}`

const (
	reviewGrant = "oag-0123456789abcdef"
	otherGrant  = "oag-fedcba9876543210"
)

// reviewSeat is an owner's seat on the OAuth door, on the grant grantID.
func reviewSeat(clientID, grantID string) context.Context {
	p := stageOAuthPrincipal{Actor: oauthActor, ClientID: clientID, GrantID: grantID}
	return withStageOAuthGrant(withStageAttribution(context.Background(), stageOAuthAttribution(p)), p)
}

// giveScope gives grantID the review scope for a day from the fixture's now.
func (f *restartFixture) giveScope(grantID string) {
	f.t.Helper()
	if _, err := kernelrestart.NewReviewScopes(f.install).Give(grantID, 24*time.Hour, f.now); err != nil {
		f.t.Fatal(err)
	}
}

func (f *restartFixture) record(ctx context.Context, args string) map[string]any {
	f.t.Helper()
	in, err := stageRecordReviewArgs(json.RawMessage(args))
	if err != nil {
		f.t.Fatal(err)
	}
	return f.decode(f.m.stageRecordReviewText(ctx, in))
}

func (f *restartFixture) reviews() []kernelrestart.ReviewRecord {
	f.t.Helper()
	recs, err := kernelrestart.NewReviewLedger(f.install).Records()
	if err != nil {
		f.t.Fatal(err)
	}
	return recs
}

func TestRecordReview_Records(t *testing.T) {
	f := newRestartFixture(t)
	f.giveScope(reviewGrant)
	got := f.record(reviewSeat(stageOAuthDuetClient, reviewGrant), reviewArgs)
	if got["error"] != nil || got["recorded_by"] != "cog-duet" || got["kind"] != "verdict" || got["pr"] != float64(12) {
		t.Fatalf("got %v", got)
	}
	recs := f.reviews()
	if len(recs) != 1 || recs[0].ID != got["id"] || recs[0].RecordedBy != "cog-duet" || recs[0].GrantID != reviewGrant ||
		recs[0].BaseSHA != strings.Repeat("d", 40) || !recs[0].RecordedAt.Equal(f.now) {
		t.Fatalf("ledger = %+v", recs)
	}
	// The kernel names the seat that wrote it, whichever seat that is.
	f.giveScope(otherGrant)
	if got := f.record(reviewSeat(stageOAuthDotClient, otherGrant), reviewArgs); got["recorded_by"] != stageOAuthSeats[stageOAuthDotClient] ||
		got["grant_id"] != otherGrant {
		t.Errorf("Dot's record = %v", got)
	}
	list := f.decode(f.m.stageListReviewsText(reviewSeat(stageOAuthDotClient, reviewGrant), stageListReviewsIn{}))
	if list["count"] != float64(2) {
		t.Errorf("list = %v", list)
	}
	// A seat listed for the restart may read without the scope; others may not.
	if list := f.decode(f.m.stageListReviewsText(keyOwnerSeat(stageOAuthDuetClient), stageListReviewsIn{})); list["count"] != float64(2) {
		t.Errorf("restart seat's list = %v", list)
	}
	if list := f.decode(f.m.stageListReviewsText(keyOwnerSeat(stageOAuthDotClient), stageListReviewsIn{})); list["error"] == nil {
		t.Errorf("an unlisted seat read the ledger: %v", list)
	}
}

// Without the scope on the grant the door resolved, held now, nothing is
// written, whoever the caller is.
func TestRecordReview_NeedsTheScope(t *testing.T) {
	f := newRestartFixture(t)
	f.giveScope(reviewGrant)
	for name, ctx := range map[string]context.Context{
		"listed restart seat":    keyOwnerSeat(stageOAuthDuetClient),
		"scope on another grant": reviewSeat(stageOAuthDuetClient, otherGrant),
		"no door":                context.Background(),
		"stage page, with scope": reviewSeat(stageOAuthStageWebClient, reviewGrant),
		"android, with scope":    reviewSeat(stageOAuthAndroidClient, reviewGrant),
		"attribution, no grant":  withStageAttribution(context.Background(), stageOAuthAttribution(stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthDuetClient})),
		"another principal":      withStageOAuthGrant(context.Background(), stageOAuthPrincipal{Actor: "someone", ClientID: stageOAuthDuetClient, GrantID: reviewGrant}),
	} {
		got := f.record(ctx, reviewArgs)
		if got["error"] == nil {
			t.Errorf("%s: recorded %v", name, got)
		}
		if got := f.decode(f.m.stageWithdrawReviewText(ctx, stageWithdrawReviewIn{ID: "evt_01MAPH4ZG0NBAC83VC4MFWV1FG"})); got["error"] == nil {
			t.Errorf("%s: withdrew %v", name, got)
		}
	}
	if recs := f.reviews(); len(recs) != 0 {
		t.Errorf("ledger = %v", recs)
	}
}

func TestRecordReview_Arguments(t *testing.T) {
	for _, args := range []string{
		`{"repo": "myrgic/cogos", "pr": 12, "recorded_by": "someone"}`,
		`{"id": "evt_x"}`,
		`{"pr": "12"}`,
		`{"pr": 1.5}`,
		`{"reviewers": "blind-r15"}`,
		`{"Repo": "myrgic/cogos"}`,
		`{"pr": 12, "pr": 13}`,
		`[]`,
	} {
		if _, err := stageRecordReviewArgs(json.RawMessage(args)); err == nil {
			t.Errorf("%s was taken", args)
		}
	}
	f := newRestartFixture(t)
	f.giveScope(reviewGrant)
	ctx := reviewSeat(stageOAuthDuetClient, reviewGrant)
	for _, change := range []func(string) string{
		func(s string) string { return strings.Replace(s, `"approve"`, `"request_changes"`, 1) },
		func(s string) string { return strings.Replace(s, `"main"`, `"dev"`, 1) },
		func(s string) string { return strings.Replace(s, `"blind-r15"`, `"A Person"`, 1) },
		func(s string) string {
			return strings.Replace(s, `"cccccccccccccccccccccccccccccccccccccccc"`, `"ccccccc"`, 1)
		},
		func(s string) string { return strings.Replace(s, `"abab`, `"zz`, 1) },
		func(s string) string { return strings.Replace(s, `"dddd`, `"dd`, 1) },
	} {
		if got := f.record(ctx, change(reviewArgs)); got["error"] == nil {
			t.Errorf("recorded %v", got)
		}
	}
	if recs := f.reviews(); len(recs) != 0 {
		t.Errorf("ledger = %v", recs)
	}
	if _, err := stageListReviewsArgs(json.RawMessage(`{"pr": "1"}`)); err == nil {
		t.Error("a string pr was taken")
	}
	if _, err := stageListReviewsArgs(json.RawMessage(`{"limit": 10}`)); err == nil {
		t.Error("an unknown argument was taken")
	}
}

// The scope the owner gives is the one record_review asks for.
func TestReviewScopeIsTheToolsScope(t *testing.T) {
	if OAuthScopeReviewRecord != kernelrestart.ReviewScope {
		t.Errorf("%q != %q", OAuthScopeReviewRecord, kernelrestart.ReviewScope)
	}
}

func TestWithdrawReview(t *testing.T) {
	f := newRestartFixture(t)
	f.giveScope(reviewGrant)
	ctx := reviewSeat(stageOAuthDuetClient, reviewGrant)
	rec := f.record(ctx, reviewArgs)
	if got := f.decode(f.m.stageWithdrawReviewText(ctx, stageWithdrawReviewIn{ID: "evt_01MAPH4ZG0NBAC83VC4MFWV1FG"})); got["error"] == nil {
		t.Errorf("withdrew a record that is not there: %v", got)
	}
	got := f.decode(f.m.stageWithdrawReviewText(ctx, stageWithdrawReviewIn{ID: rec["id"].(string)}))
	if got["kind"] != "withdraw" || got["withdraws"] != rec["id"] || got["grant_id"] != reviewGrant {
		t.Fatalf("got %v", got)
	}
	if recs := f.reviews(); len(recs) != 2 || recs[1].Withdraws != rec["id"] {
		t.Errorf("ledger = %+v", recs)
	}
	if _, err := stageWithdrawReviewArgs(json.RawMessage(`{"id": "x", "pr": 1}`)); err == nil {
		t.Error("an unknown argument was taken")
	}
}

// review_proof is read for a restart strictly: a kernel.yaml that does not
// parse refuses it, where LoadConfig would fall back to both.
func TestKernelRestartReviewProofConfig(t *testing.T) {
	for name, tc := range map[string]struct {
		file  string // "" writes none
		proof string
		bad   bool
	}{
		"no file":     {"", "", false},
		"no key":      {"port: 6931\nkernel_restart:\n  clients: []\n", "", false},
		"ledger":      {"kernel_restart:\n  review_proof: ledger\n", "ledger", false},
		"v3 wins":     {"kernel_restart:\n  review_proof: ledger\nv3:\n  kernel_restart:\n    review_proof: github\n", "github", false},
		"broken file": {"kernel_restart:\n  review_proof: [ledger\n", "", true},
		"wrong type":  {"kernel_restart:\n  review_proof: {a: b}\n", "", true},
	} {
		t.Run(name, func(t *testing.T) {
			ws := t.TempDir()
			if tc.file != "" {
				dir := filepath.Join(ws, ".cog", "config")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "kernel.yaml"), []byte(tc.file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			m := &MCPServer{cfg: &Config{WorkspaceRoot: ws}}
			g, ok := m.kernelRestartHost().review.(*kernelrestart.GitHub)
			if !ok || g.Proof != tc.proof || (g.ProofErr != nil) != tc.bad {
				t.Fatalf("%+v", g)
			}
			if !tc.bad {
				return
			}
			// The check refuses before it reads anything.
			_, err := g.Verify(context.Background(), "abcdef1", strings.Repeat("a", 40))
			if err == nil || !strings.Contains(err.Error(), "kernel.yaml does not parse") {
				t.Errorf("verify: %v", err)
			}
		})
	}
}
