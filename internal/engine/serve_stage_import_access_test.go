package engine

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// The Stage import operator routes need ScopeAdmin on every method, GET
// included, and never ride the blanket GET exemption.
func TestStageImportRoutesNeedAdmin(t *testing.T) {
	for _, c := range []struct{ method, path string }{
		{"POST", "/v1/stage/import"},
		{"GET", "/v1/stage/import"},
		{"GET", "/v1/stage/import/0123456789ab"},
		{"HEAD", "/v1/stage/import/0123456789ab"},
		{"POST", "/v1/stage/import/0123456789ab/publish-room-map"},
	} {
		r := httptest.NewRequest(c.method, c.path, nil)
		if isGrantExemptRequest(r) {
			t.Errorf("%s %s is grant-exempt", c.method, c.path)
		}
		if got := requiredScopeForRequest(r); got != ScopeAdmin {
			t.Errorf("%s %s needs scope %q, want %q", c.method, c.path, got, ScopeAdmin)
		}
		if !isLoopbackOnlyPath(c.path) {
			t.Errorf("%s is not in the loopback-only CORS tier", c.path)
		}
	}
	if isStageImportRoutePath("/v1/stage/importx") {
		t.Error("a path only string-prefixed by the family matched it")
	}
}

// A link's attempt tag is set only in-process: a request body cannot carry
// it. RetireAttempt revokes exactly that attempt's links, and the revoke is
// remembered across a rebuild (WasRevoked).
func TestShareLinkAttemptTagAndRetire(t *testing.T) {
	var in ShareLinkImport
	if err := json.Unmarshal([]byte(`{"attempt":"0123456789ab"}`), &in); err != nil || in.Attempt != "" {
		t.Fatalf("a JSON body set the attempt tag: %q %v", in.Attempt, err)
	}
	root := t.TempDir()
	st := NewShareLinkStoreWithLedger(root)
	mk := func(surface, hash, attempt string) *ShareLink {
		l, err := st.Import(ShareLinkImport{Kind: ShareLinkKindConnector, Surface: surface, Actor: "vroku", Role: "guest",
			Scope: []string{"stage:connector"}, IntegrityHash: hash, Attempt: attempt}, "")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	mk("stage/guest/a", strings.Repeat("a", 64), "0123456789ab")
	mk("stage/guest/b", strings.Repeat("b", 64), "")
	if _, err := st.Import(ShareLinkImport{Kind: ShareLinkKindConnector, Surface: "stage/guest/c", Actor: "vroku", Role: "guest",
		Scope: []string{"stage:connector"}, IntegrityHash: strings.Repeat("c", 64), Attempt: "NOT-HEX"}, ""); err == nil {
		t.Fatal("a malformed attempt tag was accepted")
	}
	if _, err := st.RetireAttempt(""); err == nil {
		t.Fatal("RetireAttempt of the empty attempt was accepted")
	}
	if n, err := st.RetireAttempt("0123456789ab"); err != nil || n != 1 {
		t.Fatalf("RetireAttempt = %d %v, want 1", n, err)
	}
	if st.HasLiveSurface("stage/guest/a") || !st.HasLiveSurface("stage/guest/b") {
		t.Fatal("RetireAttempt touched the wrong links")
	}
	re, err := RebuildShareLinkStoreFromLedger(root)
	if err != nil {
		t.Fatal(err)
	}
	if !re.WasRevoked(strings.Repeat("a", 64)) || re.WasRevoked(strings.Repeat("b", 64)) {
		t.Fatal("WasRevoked does not replay")
	}
	if l, ok := re.LiveOnSurface("stage/guest/b"); !ok || l.Attempt != "" {
		t.Fatal("the untagged link did not replay untagged")
	}
}
