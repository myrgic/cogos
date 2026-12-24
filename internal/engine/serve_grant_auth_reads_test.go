package engine

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Content reads: the ledger query and the content-addressed block store used
// to be exempt as plain GETs, so anyone who could reach the kernel could read
// stored chats and stored Responses API items back. They now need a grant
// carrying ledger:read or blocks:read (or the node-root scope).
//
// NEGATIVE CONTROL: on the pre-change code every "bare" case below reached its
// handler (not 401), and every "wrong scope" case reached it too (not 403).

var contentReadCases = []struct {
	name, method, path, scope string
}{
	{"ledger query", http.MethodGet, "/v1/ledger", ScopeLedgerRead},
	{"ledger query with params", http.MethodGet, "/v1/ledger?session_id=x&limit=5", ScopeLedgerRead},
	{"conversation", http.MethodGet, "/v1/conversation?session_id=x", ScopeLedgerRead},
	{"events query", http.MethodGet, "/v1/events?event_type=turn.completed", ScopeLedgerRead},
	{"events stream", http.MethodGet, "/v1/events/stream?max_duration=1ms&max_events=1", ScopeLedgerRead},
	{"blob by digest", http.MethodGet, "/v1/blobs/" + "sha256-0000", ScopeBlocksRead},
	{"block by hash", http.MethodGet, "/v1/blocks/0000000000000000000000000000000000000000000000000000000000000000", ScopeBlocksRead},
	{"block manifest", http.MethodGet, "/v1/blocks/manifest", ScopeBlocksRead},
	{"block manifest head", http.MethodHead, "/v1/blocks/manifest", ScopeBlocksRead},
	{"blob head", http.MethodHead, "/v1/blobs/sha256-0000", ScopeBlocksRead},
	{"block head", http.MethodHead, "/v1/blocks/0000000000000000000000000000000000000000000000000000000000000000", ScopeBlocksRead},
	{"block verify", http.MethodPost, "/v1/blocks/verify", ScopeBlocksRead},
	{"asset list", http.MethodGet, "/v1/assets", ScopeBlocksRead},
	{"asset by hash", http.MethodGet, "/v1/assets/0000000000000000000000000000000000000000000000000000000000000000", ScopeBlocksRead},
}

func doContentRead(t *testing.T, ts *httptest.Server, method, path, token string) int {
	t.Helper()
	var body *bytes.Buffer
	if method == http.MethodPost {
		body = bytes.NewBufferString(`{"hashes":[]}`)
	} else {
		body = &bytes.Buffer{}
	}
	req, err := http.NewRequest(method, ts.URL+path, body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set(GrantHeaderName, token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestGrantAuth_ContentReads_NoGrant_401(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	for _, c := range contentReadCases {
		if got := doContentRead(t, ts, c.method, c.path, ""); got != http.StatusUnauthorized {
			t.Errorf("%s: %s %s with no grant = %d, want 401", c.name, c.method, c.path, got)
		}
	}
}

func TestGrantAuth_ContentReads_WrongScope_403(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	// inference, write and ledger:append grant nothing here; the two read
	// scopes do not cross over either.
	infer := mintScopedTestGrant(t, srv, "reads-infer", ScopeInference, ScopeWrite, ScopeLedgerAppend)
	ledgerOnly := mintScopedTestGrant(t, srv, "reads-ledger-only", ScopeLedgerRead)
	blocksOnly := mintScopedTestGrant(t, srv, "reads-blocks-only", ScopeBlocksRead)
	for _, c := range contentReadCases {
		if got := doContentRead(t, ts, c.method, c.path, infer); got != http.StatusForbidden {
			t.Errorf("%s: unrelated scopes = %d, want 403", c.name, got)
		}
		other := ledgerOnly
		if c.scope == ScopeLedgerRead {
			other = blocksOnly
		}
		if got := doContentRead(t, ts, c.method, c.path, other); got != http.StatusForbidden {
			t.Errorf("%s: the other read scope = %d, want 403", c.name, got)
		}
	}
}

func TestGrantAuth_ContentReads_RightScopeOrNodeRoot_Pass(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	ledger := mintScopedTestGrant(t, srv, "reads-ledger", ScopeLedgerRead)
	blocks := mintScopedTestGrant(t, srv, "reads-blocks", ScopeBlocksRead)
	root := mintScopedTestGrant(t, srv, nodeRootSurface, nodeRootScope)
	for _, c := range contentReadCases {
		tok := ledger
		if c.scope == ScopeBlocksRead {
			tok = blocks
		}
		for label, token := range map[string]string{"scoped": tok, "node-root": root} {
			got := doContentRead(t, ts, c.method, c.path, token)
			if got == http.StatusUnauthorized || got == http.StatusForbidden {
				t.Errorf("%s with %s grant = %d; the gate must let it through", c.name, label, got)
			}
		}
	}
}

// PUT /v1/blocks/{hash} is unchanged by this work: any live grant may write
// (content addressing makes a write self-verifying). Only reads gained scopes.
func TestGrantAuth_BlockPut_StillAnyLiveGrant(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	// A live grant with no relevant scope. Not an inference-only grant: that
	// one is refused outside the model routes (inferenceOnlyGrantRoute).
	tok := mintScopedTestGrant(t, srv, "reads-put", "test")
	req, _ := http.NewRequest(http.MethodPut, ts.URL+"/v1/blocks/0000000000000000000000000000000000000000000000000000000000000000", bytes.NewBufferString("x"))
	req.Header.Set(GrantHeaderName, tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		t.Errorf("PUT /v1/blocks with a live non-read grant = %d; writes kept their old rule", resp.StatusCode)
	}
}

// Other plain GETs stay open: this change names two content reads, it does
// not flip the default.
func TestGrantAuth_ContentReads_DoNotWidenToOtherGets(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	for _, p := range []string{"/v1/ledgerx", "/v1/blobsy", "/v1/blockchain", "/v1/manifest", "/health"} {
		if got := doContentRead(t, ts, http.MethodGet, p, ""); got == http.StatusUnauthorized {
			t.Errorf("GET %s = 401; only the named content reads are gated", p)
		}
	}
}
