package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// doOwnershipRequest sends one request through the full handler (grant
// middleware included). grant "" sends no credential.
func doOwnershipRequest(t *testing.T, srv *Server, method, path, grant, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr *bytes.Reader
	if body != "" {
		rdr = bytes.NewReader([]byte(body))
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rdr)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if grant != "" {
		req.Header.Set(GrantHeaderName, grant)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func decodeOwnership(t *testing.T, rec *httptest.ResponseRecorder) StageOwnership {
	t.Helper()
	var out StageOwnership
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode %q: %v", rec.Body.String(), err)
	}
	return out
}

func ownershipErrorType(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	errObj, _ := body["error"].(map[string]any)
	s, _ := errObj["type"].(string)
	return s
}

// The family is carved out of the blanket GET exemption, reads need any live
// grant, and writes need ScopeAdmin.
func TestStageOwnershipRoutes_GateMapping(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		method, path string
		exempt       bool
		scope        string
	}{
		{"GET", "/v1/stage/ownership", false, ""},
		{"GET", "/v1/stage/ownership/room:abc", false, ""},
		{"HEAD", "/v1/stage/ownership/room:abc", false, ""},
		{"POST", "/v1/stage/ownership/room:abc", false, ScopeAdmin},
		{"PUT", "/v1/stage/ownership/room:abc", false, ScopeAdmin},
		{"DELETE", "/v1/stage/ownership", false, ScopeAdmin},
		// A neighbouring path is not swept in.
		{"GET", "/v1/stage/ownershipx", true, ""},
	} {
		r := httptest.NewRequest(c.method, c.path, nil)
		if got := isGrantExemptRequest(r); got != c.exempt {
			t.Errorf("isGrantExemptRequest(%s %s) = %v; want %v", c.method, c.path, got, c.exempt)
		}
		if got := requiredScopeForRequest(r); got != c.scope {
			t.Errorf("requiredScopeForRequest(%s %s) = %q; want %q", c.method, c.path, got, c.scope)
		}
	}
}

func TestStageOwnershipRoutes_ReadNeedsGrant(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	for _, path := range []string{"/v1/stage/ownership", "/v1/stage/ownership/room:abc"} {
		if rec := doOwnershipRequest(t, srv, "GET", path, "", ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s with no grant = %d; want 401", path, rec.Code)
		}
		if rec := doOwnershipRequest(t, srv, "GET", path, "not-a-grant", ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s with a bad grant = %d; want 401", path, rec.Code)
		}
	}
	// Any live grant reads, whatever its scope.
	reader := mintScopedTestGrant(t, srv, "test-ownership-reader", "test")
	rec := doOwnershipRequest(t, srv, "GET", "/v1/stage/ownership/room:abc", reader, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET one with a grant = %d %s; want 200", rec.Code, rec.Body.String())
	}
	if got := decodeOwnership(t, rec); got.Owner != StageOwnerPython || got.Fence != 0 || !got.Default || got.Subject != "room:abc" {
		t.Errorf("unknown subject = %+v; want the python default", got)
	}
	rec = doOwnershipRequest(t, srv, "GET", "/v1/stage/ownership", reader, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET list with a grant = %d; want 200", rec.Code)
	}
	var list struct {
		Subjects     []StageOwnership `json:"subjects"`
		DefaultOwner string           `json:"default_owner"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Subjects) != 0 || list.DefaultOwner != StageOwnerPython {
		t.Errorf("list = %+v", list)
	}
	if rec := doOwnershipRequest(t, srv, "GET", "/v1/stage/ownership/user:abc", reader, ""); rec.Code != http.StatusBadRequest {
		t.Errorf("GET a bad subject = %d; want 400", rec.Code)
	}
}

func TestStageOwnershipRoutes_WriteNeedsAdmin(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	body := `{"owner":"kernel","expected_fence":0,"reason":"test flip"}`
	if rec := doOwnershipRequest(t, srv, "POST", "/v1/stage/ownership/room:abc", "", body); rec.Code != http.StatusUnauthorized {
		t.Errorf("POST with no grant = %d; want 401", rec.Code)
	}
	for i, scope := range []string{ScopeWrite, ScopeRoomsWrite, ScopeStageKeys, ScopeInference} {
		g := mintScopedTestGrant(t, srv, "test-ownership-scope-"+strconv.Itoa(i), scope)
		rec := doOwnershipRequest(t, srv, "POST", "/v1/stage/ownership/room:abc", g, body)
		want := "insufficient_scope"
		if scope == ScopeInference {
			want = "inference_only_grant" // refused by the gate's allowlist first
		}
		if rec.Code != http.StatusForbidden || ownershipErrorType(t, rec) != want {
			t.Errorf("POST with a %q grant = %d %s; want 403 %s", scope, rec.Code, rec.Body.String(), want)
		}
	}
	if srv.StageKernelMayWrite("room:abc") {
		t.Fatal("a refused flip reached the record")
	}

	admin := mintScopedTestGrant(t, srv, "test-ownership-admin", ScopeAdmin)
	rec := doOwnershipRequest(t, srv, "POST", "/v1/stage/ownership/room:abc", admin, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST with an admin grant = %d %s; want 200", rec.Code, rec.Body.String())
	}
	got := decodeOwnership(t, rec)
	if got.Owner != StageOwnerKernel || got.Fence != 1 || got.ChangedBy != "test-ownership-admin" || got.Reason != "test flip" {
		t.Errorf("flip = %+v", got)
	}
	if !srv.StageKernelMayWrite("room:abc") {
		t.Error("StageKernelMayWrite = false after the flip")
	}
	if srv.StageKernelMayWrite("group:approvals") {
		t.Error("StageKernelMayWrite = true for a subject never flipped")
	}
}

func TestStageOwnershipRoutes_ConflictAndBadInput(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	admin := mintScopedTestGrant(t, srv, "test-ownership-admin", ScopeAdmin)
	post := func(path, body string) *httptest.ResponseRecorder {
		return doOwnershipRequest(t, srv, "POST", path, admin, body)
	}
	if rec := post("/v1/stage/ownership/group:approvals", `{"owner":"kernel","expected_fence":0,"reason":"flip"}`); rec.Code != http.StatusOK {
		t.Fatalf("first flip = %d %s", rec.Code, rec.Body.String())
	}
	rec := post("/v1/stage/ownership/group:approvals", `{"owner":"python","expected_fence":0,"reason":"stale"}`)
	if rec.Code != http.StatusConflict || ownershipErrorType(t, rec) != "fence_conflict" {
		t.Errorf("stale fence = %d %s; want 409 fence_conflict", rec.Code, rec.Body.String())
	}
	for name, c := range map[string]struct{ path, body string }{
		"bad subject":            {"/v1/stage/ownership/user:abc", `{"owner":"kernel","expected_fence":0,"reason":"x"}`},
		"bad group name":         {"/v1/stage/ownership/group:Push", `{"owner":"kernel","expected_fence":0,"reason":"x"}`},
		"bad owner":              {"/v1/stage/ownership/room:abc", `{"owner":"both","expected_fence":0,"reason":"x"}`},
		"missing owner":          {"/v1/stage/ownership/room:abc", `{"expected_fence":0,"reason":"x"}`},
		"missing expected_fence": {"/v1/stage/ownership/room:abc", `{"owner":"kernel","reason":"x"}`},
		"negative fence":         {"/v1/stage/ownership/room:abc", `{"owner":"kernel","expected_fence":-1,"reason":"x"}`},
		"missing reason":         {"/v1/stage/ownership/room:abc", `{"owner":"kernel","expected_fence":0}`},
		"unknown field":          {"/v1/stage/ownership/room:abc", `{"owner":"kernel","expected_fence":0,"reason":"x","force":true}`},
		"not json":               {"/v1/stage/ownership/room:abc", `owner=kernel`},
	} {
		if rec := post(c.path, c.body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s; want 400", name, rec.Code, rec.Body.String())
		}
	}
	if srv.StageKernelMayWrite("room:abc") {
		t.Error("a refused request reached the record")
	}
	// The record survived all of that at fence 1.
	reader := mintScopedTestGrant(t, srv, "test-ownership-reader", "test")
	got := decodeOwnership(t, doOwnershipRequest(t, srv, "GET", "/v1/stage/ownership/group:approvals", reader, ""))
	if got.Owner != StageOwnerKernel || got.Fence != 1 {
		t.Errorf("record = %+v; want kernel at fence 1", got)
	}
}

// After a failed fsync every ownership route answers 503 and the kernel may
// write nothing, rather than serving the pre-failure owner.
func TestStageOwnershipRoutes_503AfterFailedFsync(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	admin := mintScopedTestGrant(t, srv, "test-ownership-admin", ScopeAdmin)
	reader := mintScopedTestGrant(t, srv, "test-ownership-reader", "test")
	if rec := doOwnershipRequest(t, srv, "POST", "/v1/stage/ownership/room:abc", admin,
		`{"owner":"kernel","expected_fence":0,"reason":"flip"}`); rec.Code != http.StatusOK {
		t.Fatalf("first flip = %d %s", rec.Code, rec.Body.String())
	}
	srv.stageOwnership.syncFile = func(string) error { return errors.New("disk gone") }
	rec := doOwnershipRequest(t, srv, "POST", "/v1/stage/ownership/room:abc", admin,
		`{"owner":"python","expected_fence":1,"reason":"flip back"}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "may have been recorded") {
		t.Fatalf("flip with a failing fsync = %d %s; want 503 saying it may be recorded", rec.Code, rec.Body.String())
	}
	for _, c := range []struct{ method, path, grant, body string }{
		{"GET", "/v1/stage/ownership", reader, ""},
		{"GET", "/v1/stage/ownership/room:abc", reader, ""},
		{"GET", "/v1/stage/ownership/group:push", reader, ""},
		{"POST", "/v1/stage/ownership/group:push", admin, `{"owner":"kernel","expected_fence":0,"reason":"x"}`},
	} {
		rec := doOwnershipRequest(t, srv, c.method, c.path, c.grant, c.body)
		if rec.Code != http.StatusServiceUnavailable || ownershipErrorType(t, rec) != "unavailable" {
			t.Errorf("%s %s on a broken record = %d %s; want 503 unavailable", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
	if srv.StageKernelMayWrite("room:abc") {
		t.Error("StageKernelMayWrite = true on a broken record")
	}
}
