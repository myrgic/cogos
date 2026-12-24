package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestStageIRCPairingReceiptUsesOnlyCurrentOAuthGrant(t *testing.T) {
	bg := context.Background()
	mk := func(client, grant string) context.Context {
		return withStageOAuthGrant(bg, stageOAuthPrincipal{Actor: oauthActor, ClientID: client, GrantID: grant})
	}
	f := newListRoomsFixture(t)
	dot := mk(stageOAuthDotClient, "oag-1234567890abcdef")
	web := mk(stageOAuthStageWebClient, "oag-2234567890abcdef")
	get := func(ctx context.Context) (string, map[string]any) {
		t.Helper()
		raw := f.listRooms(ctx, map[string]any{"limit": 1})
		var result map[string]any
		if err := json.Unmarshal([]byte(raw), &result); err != nil {
			t.Fatal(err)
		}
		obj, _ := result["irc_pairing_receipt"].(map[string]any)
		return raw, obj
	}
	t.Setenv(stageIRCPairingReceiptEnv, "")
	if _, out := get(dot); out != nil {
		t.Fatal("receipt should be off by default")
	}
	t.Setenv(stageIRCPairingReceiptEnv, "1")
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{"no door", bg},
		{"legacy key", withStageKeyLink(bg, "not-an-oauth-grant")},
		{"cosmetic Dot origin", withStageAttribution(bg, StageAttribution{ClientID: stageOAuthDotClient})},
		{"different OAuth seat", mk(stageOAuthDuetClient, "oag-1234567890abcdef")},
		{"malformed grant", mk(stageOAuthDotClient, "configured-but-invalid")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, r := get(tc.ctx); r != nil {
				t.Fatal("receipt escaped its audience")
			}
		})
	}
	dotRaw, dr := get(dot)
	webRaw, wr := get(web)
	if dr["seat"] != "CogDot" || wr["seat"] != "Chaz" {
		t.Fatalf("wrong seat: Dot=%v Web=%v", dr, wr)
	}
	if strings.Contains(dotRaw, "oag-1234567890abcdef") || strings.Contains(webRaw, "oag-2234567890abcdef") {
		t.Fatal("raw grant ID escaped in tool response")
	}
	d1, _ := dr["grant_fingerprint"].(string)
	w1, _ := wr["grant_fingerprint"].(string)
	_, d2 := get(mk(stageOAuthDotClient, "oag-3234567890abcdef"))
	_, again := get(dot)
	if len(d1) != 64 || len(w1) != 64 || d1 == w1 || d1 == d2["grant_fingerprint"] || d1 != again["grant_fingerprint"] {
		t.Fatalf("wrong receipt binding across calls or grants: %v %v", dr, wr)
	}
	s := &stageIRC{seats: map[string]stageIRCSeat{stageOAuthDotClient: {grantID: "oag-3234567890abcdef"}}}
	if _, allowed := s.authorize(dot, stageIRCChannel); allowed {
		t.Fatal("the receipt must not authorize a different grant")
	}
}
