package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/myrgic/cogos/internal/kernelrestart"
)

const reviewArgs = `{"repo": "myrgic/cogos", "pr": 12, "head_sha": "cccccccccccccccccccccccccccccccccccccccc", "base": "main",
	"final": "approve", "reviewers": ["blind-r15", "attack-r14"],
	"review_sha256": ["abababababababababababababababababababababababababababababababab"], "runner": "local"}`

// reviewSeat is an owner's seat on the OAuth door whose grant carries scope.
func reviewSeat(clientID string, scope ...string) context.Context {
	p := stageOAuthPrincipal{Actor: oauthActor, ClientID: clientID, GrantID: "grant-" + clientID, Scope: scope}
	return withStageOAuthGrant(withStageAttribution(context.Background(), stageOAuthAttribution(p)), p)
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
	got := f.record(reviewSeat(stageOAuthDuetClient, OAuthScopeMCPConnector, OAuthScopeReviewRecord), reviewArgs)
	if got["error"] != nil || got["recorded_by"] != "cog-duet" || got["kind"] != "verdict" || got["pr"] != float64(12) {
		t.Fatalf("got %v", got)
	}
	recs := f.reviews()
	if len(recs) != 1 || recs[0].ID != got["id"] || recs[0].RecordedBy != "cog-duet" || !recs[0].RecordedAt.Equal(f.now) {
		t.Fatalf("ledger = %+v", recs)
	}
	list := f.decode(f.m.stageListReviewsText(reviewSeat(stageOAuthDuetClient, OAuthScopeReviewRecord), stageListReviewsIn{Limit: 20}))
	if list["count"] != float64(1) {
		t.Errorf("list = %v", list)
	}
	// A seat listed for the restart may read without the scope; others may not.
	if list := f.decode(f.m.stageListReviewsText(keyOwnerSeat(stageOAuthDuetClient), stageListReviewsIn{Limit: 20})); list["count"] != float64(1) {
		t.Errorf("restart seat's list = %v", list)
	}
	if list := f.decode(f.m.stageListReviewsText(keyOwnerSeat(stageOAuthDotClient), stageListReviewsIn{Limit: 20})); list["error"] == nil {
		t.Errorf("an unlisted seat read the ledger: %v", list)
	}
}

// Without the scope on the door's own record of the grant, nothing is written,
// whoever the caller is.
func TestRecordReview_NeedsTheScope(t *testing.T) {
	f := newRestartFixture(t)
	for name, ctx := range map[string]context.Context{
		"listed restart seat":     keyOwnerSeat(stageOAuthDuetClient),
		"connector scope only":    reviewSeat(stageOAuthDuetClient, OAuthScopeMCPConnector),
		"scope in another case":   reviewSeat(stageOAuthDuetClient, "Review:Record"),
		"no door":                 context.Background(),
		"stage page, with scope":  reviewSeat(stageOAuthStageWebClient, OAuthScopeReviewRecord),
		"attribution, no grant":   withStageAttribution(context.Background(), stageOAuthAttribution(stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthDuetClient})),
		"another principal scope": withStageOAuthGrant(context.Background(), stageOAuthPrincipal{Actor: "someone", ClientID: stageOAuthDuetClient, GrantID: "g", Scope: []string{OAuthScopeReviewRecord}}),
	} {
		got := f.record(ctx, reviewArgs)
		if got["error"] == nil {
			t.Errorf("%s: recorded %v", name, got)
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
		`[]`,
	} {
		if _, err := stageRecordReviewArgs(json.RawMessage(args)); err == nil {
			t.Errorf("%s was taken", args)
		}
	}
	f := newRestartFixture(t)
	ctx := reviewSeat(stageOAuthDuetClient, OAuthScopeReviewRecord)
	for _, change := range []func(string) string{
		func(s string) string { return strings.Replace(s, `"approve"`, `"request_changes"`, 1) },
		func(s string) string { return strings.Replace(s, `"main"`, `"dev"`, 1) },
		func(s string) string { return strings.Replace(s, `"blind-r15"`, `"A Person"`, 1) },
		func(s string) string {
			return strings.Replace(s, `"cccccccccccccccccccccccccccccccccccccccc"`, `"ccccccc"`, 1)
		},
		func(s string) string { return strings.Replace(s, `"abab`, `"zz`, 1) },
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
	if in, err := stageListReviewsArgs(json.RawMessage(`{"limit": 1000}`)); err != nil || in.Limit != maxReviewListing {
		t.Errorf("limit = %v, %v", in, err)
	}
}

// The scope the tool needs reaches it only from the grant the door resolved.
func TestStageOAuthPrincipal_CarriesTheGrantScope(t *testing.T) {
	g := &OAuthGrant{GrantID: "g1", ClientID: stageOAuthDuetClient, Actor: oauthActor, Scope: []string{OAuthScopeMCPConnector}}
	p, ok := stageOAuthPrincipalOf(g)
	if !ok || len(p.Scope) != 1 || p.Scope[0] != OAuthScopeMCPConnector {
		t.Fatalf("principal = %+v, %v", p, ok)
	}
	g.Scope[0] = OAuthScopeReviewRecord // a copy, not the store's slice
	if sess, _ := stageOAuthGrantFromContext(withStageOAuthGrant(context.Background(), p)); sess.Scope[0] != OAuthScopeMCPConnector {
		t.Errorf("session scope = %v", sess.Scope)
	}
}
