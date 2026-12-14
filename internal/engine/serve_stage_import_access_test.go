package engine

import (
	"net/http/httptest"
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
