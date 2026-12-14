package engine

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
)

// stageKeysFenceFixture is a gated test server whose key store holds one
// seeded link, and whose key-store appends are counted, so a test can prove a
// refused route wrote nothing.
type stageKeysFenceFixture struct {
	srv     *Server
	ts      *httptest.Server
	grant   string
	seeded  *ShareLink
	appends *atomic.Int64
}

const stageKeysFenceSeedToken = "fence-seed-token"

func newStageKeysFenceFixture(t *testing.T) *stageKeysFenceFixture {
	t.Helper()
	resetLedgerCacheForTest()
	t.Cleanup(resetLedgerCacheForTest)
	srv := newGrantAuthTestServer(t)
	if srv.stageOwnership == nil {
		t.Fatal("test server has no stage ownership record")
	}
	var n atomic.Int64
	inner := srv.shareLinks.appendEvent
	srv.shareLinks.appendEvent = func(root, bucket string, env *EventEnvelope) error {
		n.Add(1)
		return inner(root, bucket, env)
	}
	seeded, err := srv.shareLinks.Import(shareImport(stageKeysFenceSeedToken, "stage/room/r1/owner"), "")
	if err != nil {
		t.Fatalf("seed import: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &stageKeysFenceFixture{
		srv:     srv,
		ts:      ts,
		grant:   mintScopedTestGrant(t, srv, "stage-keys-fence", ScopeStageKeys),
		seeded:  seeded,
		appends: &n,
	}
}

// setStageKeysOwner flips group:stage-keys through the store, as the
// POST /v1/stage/ownership/group:stage-keys route does.
func (f *stageKeysFenceFixture) setStageKeysOwner(t *testing.T, owner string) {
	t.Helper()
	cur, err := f.srv.stageOwnership.Get(StageKeysSubject)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.srv.stageOwnership.Set(StageKeysSubject, owner, cur.Fence, "test", "fence test"); err != nil {
		t.Fatalf("set %s=%s: %v", StageKeysSubject, owner, err)
	}
}

// storeIDs is the sorted set of live link ids, for before/after comparison.
func (f *stageKeysFenceFixture) storeIDs() string {
	snap := f.srv.shareLinks.Snapshot()
	ids := make([]string, 0, len(snap))
	for _, l := range snap {
		ids = append(ids, l.LinkID+"|"+l.Surface)
	}
	sort.Strings(ids)
	return strings.Join(ids, ",")
}

type stageKeysFenceRoute struct {
	name     string
	path     func(f *stageKeysFenceFixture) string
	body     any
	openCode int
}

func stageKeysMutatingRoutes() []stageKeysFenceRoute {
	return []stageKeysFenceRoute{
		{
			name:     "import",
			path:     func(*stageKeysFenceFixture) string { return "/v1/stage/keys/import" },
			body:     shareLinkImportRequest{Links: []ShareLinkImport{shareImport("fence-new-token", "stage/room/r2/owner")}},
			openCode: http.StatusOK,
		},
		{
			name:     "mint",
			path:     func(*stageKeysFenceFixture) string { return "/v1/stage/keys/mint" },
			body:     shareMintBody("stage/room/r3/owner", "r3"),
			openCode: http.StatusCreated,
		},
		{
			name:     "revoke",
			path:     func(f *stageKeysFenceFixture) string { return "/v1/stage/keys/" + f.seeded.LinkID + "/revoke" },
			openCode: http.StatusOK,
		},
	}
}

func stageKeysErrorType(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	var body struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	return body.Error.Type
}

// With group:stage-keys never written (python by default) or set back to
// python, the three mutating routes are open.
func TestStageKeysFence_OpenUnlessKernel(t *testing.T) {
	for _, state := range []string{"unset", "python"} {
		for _, rt := range stageKeysMutatingRoutes() {
			t.Run(state+"/"+rt.name, func(t *testing.T) {
				f := newStageKeysFenceFixture(t)
				if state == "python" {
					f.setStageKeysOwner(t, StageOwnerKernel)
					f.setStageKeysOwner(t, StageOwnerPython)
				}
				resp := shareDo(t, f.ts, "POST", rt.path(f), GrantHeaderName, f.grant, rt.body)
				resp.Body.Close()
				if resp.StatusCode != rt.openCode {
					t.Fatalf("%s with %s=%s: status %d; want %d", rt.name, StageKeysSubject, state, resp.StatusCode, rt.openCode)
				}
			})
		}
	}
}

// With group:stage-keys = kernel, every caller gets 409 kernel_owns_keys on
// import, mint and revoke, and the key store is unchanged: same links, and
// no append reached the ledger.
func TestStageKeysFence_KernelRefusesMutations(t *testing.T) {
	for _, rt := range stageKeysMutatingRoutes() {
		t.Run(rt.name, func(t *testing.T) {
			f := newStageKeysFenceFixture(t)
			f.setStageKeysOwner(t, StageOwnerKernel)
			before, appendsBefore := f.storeIDs(), f.appends.Load()

			resp := shareDo(t, f.ts, "POST", rt.path(f), GrantHeaderName, f.grant, rt.body)
			if resp.StatusCode != http.StatusConflict {
				resp.Body.Close()
				t.Fatalf("%s under kernel: status %d; want 409", rt.name, resp.StatusCode)
			}
			if kind := stageKeysErrorType(t, resp); kind != "kernel_owns_keys" {
				t.Fatalf("%s under kernel: error type %q; want kernel_owns_keys", rt.name, kind)
			}
			if after := f.storeIDs(); after != before {
				t.Errorf("store changed under the fence: %q -> %q", before, after)
			}
			if got := f.appends.Load(); got != appendsBefore {
				t.Errorf("%d key-store appends under the fence; want 0", got-appendsBefore)
			}
			if _, ok := f.srv.shareLinks.Resolve(stageKeysFenceSeedToken); !ok {
				t.Error("seeded link no longer resolves")
			}
		})
	}
}

// When the ownership record cannot be read (not loaded at boot, or broken by
// a failed write), the three routes answer 503 ownership_unavailable, write
// nothing, and log the fixed marker at error level.
func TestStageKeysFence_UnreadableRecordRefuses(t *testing.T) {
	for _, how := range []string{"not-loaded", "broken"} {
		for _, rt := range stageKeysMutatingRoutes() {
			t.Run(how+"/"+rt.name, func(t *testing.T) {
				f := newStageKeysFenceFixture(t)
				switch how {
				case "not-loaded":
					f.srv.stageOwnership = nil
				case "broken":
					f.srv.stageOwnership.mu.Lock()
					f.srv.stageOwnership.broken = true
					f.srv.stageOwnership.mu.Unlock()
				}
				var logs bytes.Buffer
				prev := slog.Default()
				slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
				t.Cleanup(func() { slog.SetDefault(prev) })
				before, appendsBefore := f.storeIDs(), f.appends.Load()

				resp := shareDo(t, f.ts, "POST", rt.path(f), GrantHeaderName, f.grant, rt.body)
				if resp.StatusCode != http.StatusServiceUnavailable {
					resp.Body.Close()
					t.Fatalf("%s with an unreadable record: status %d; want 503", rt.name, resp.StatusCode)
				}
				if kind := stageKeysErrorType(t, resp); kind != "ownership_unavailable" {
					t.Fatalf("%s with an unreadable record: error type %q; want ownership_unavailable", rt.name, kind)
				}
				if after := f.storeIDs(); after != before {
					t.Errorf("store changed with an unreadable record: %q -> %q", before, after)
				}
				if got := f.appends.Load(); got != appendsBefore {
					t.Errorf("%d key-store appends with an unreadable record; want 0", got-appendsBefore)
				}
				out := logs.String()
				if !strings.Contains(out, `"level":"ERROR"`) ||
					!strings.Contains(out, "STAGE KEY FENCE UNREADABLE") ||
					!strings.Contains(out, `"alert":"stage_key_fence_unreadable"`) {
					t.Errorf("no error-level fence marker logged; got %s", out)
				}
			})
		}
	}
}

// Under the fence, list and resolve stay open, and the kernel's own
// in-process callers still write the store directly.
func TestStageKeysFence_ReadsAndInProcessWritesStayOpen(t *testing.T) {
	f := newStageKeysFenceFixture(t)
	f.setStageKeysOwner(t, StageOwnerKernel)

	var res struct {
		Valid bool          `json:"valid"`
		Link  shareLinkView `json:"link"`
	}
	resp := shareDo(t, f.ts, "POST", "/v1/stage/keys/resolve", GrantHeaderName, f.grant, map[string]string{"token": stageKeysFenceSeedToken})
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("resolve under kernel: status %d; want 200", resp.StatusCode)
	}
	identityDecodeBody(t, resp, &res)
	if !res.Valid || res.Link.LinkID != f.seeded.LinkID {
		t.Fatalf("resolve under kernel = %+v", res)
	}

	var list struct {
		Links []shareLinkView `json:"links"`
	}
	resp = shareDo(t, f.ts, "POST", "/v1/stage/keys/list", GrantHeaderName, f.grant, map[string]any{})
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		t.Fatalf("list under kernel: status %d; want 200", resp.StatusCode)
	}
	identityDecodeBody(t, resp, &list)
	if len(list.Links) != 1 || list.Links[0].LinkID != f.seeded.LinkID {
		t.Fatalf("list under kernel = %+v", list.Links)
	}

	l, err := f.srv.shareLinks.Import(shareImport("fence-inproc-token", "stage/room/r4/owner"), "")
	if err != nil {
		t.Fatalf("in-process import under kernel: %v", err)
	}
	if _, err := f.srv.shareLinks.Revoke(l.LinkID); err != nil {
		t.Fatalf("in-process revoke under kernel: %v", err)
	}
}
