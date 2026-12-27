package engine

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"
)

type ircKeyFixture struct {
	*stageKeysFenceFixture
	admin string
}

func newIRCKeyFixture(t *testing.T) *ircKeyFixture {
	t.Helper()
	f := &ircKeyFixture{stageKeysFenceFixture: newStageKeysFenceFixture(t)}
	f.srv.mcpServer.stageIRC = &stageIRC{links: map[string]stageIRCSeat{"Vroku": {name: "Vroku"}, "Rook": {name: "Rook"}}}
	f.admin = mintScopedTestGrant(t, f.srv, "irc-keys-admin", ScopeAdmin)
	f.setStageKeysOwner(t, StageOwnerKernel)
	return f
}

func (f *ircKeyFixture) post(t *testing.T, path, grant, body string) (int, map[string]any, http.Header) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, f.ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if grant != "" {
		req.Header.Set("X-Cogos-Grant", grant)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out, resp.Header
}

func TestIRCKeys_IssueReplaceRevoke(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	f := newIRCKeyFixture(t)

	code, first, h := f.post(t, stageIRCKeysRoute, f.admin, `{"account":"Vroku","ttl_hours":1}`)
	key, _ := first["value"].(string)
	if code != http.StatusCreated || key == "" || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("issue: %d %v", code, h)
	}
	l, ok := f.srv.shareLinks.ResolveConnector(key)
	if !ok || !isStageIRCLink(l) || l.Surface != "stage/irc/Vroku" || l.Actor != "vroku" || l.Role != "guest" || l.Room != "" ||
		len(l.Scope) != 1 || l.Scope[0] != "stage:irc" || l.ExpiresAt.IsZero() || l.Parent == "" {
		t.Fatalf("wrong link: %+v", l)
	}
	if set, ok := stageNativeToolSetFor(l, ""); !ok || set != MCPToolSetIRC {
		t.Fatalf("the key opens %q", set)
	}

	code, second, _ := f.post(t, stageIRCKeysRoute, f.admin, `{"account":"Vroku","ttl_hours":0}`)
	key2, _ := second["value"].(string)
	if _, old := f.srv.shareLinks.ResolveConnector(key); code != http.StatusCreated || key2 == key || old {
		t.Fatalf("a second issue must replace the first key: %d", code)
	}
	if l, ok := f.srv.shareLinks.ResolveConnector(key2); !ok || !l.ExpiresAt.IsZero() {
		t.Fatal("ttl_hours 0 must not expire")
	}

	if code, _, _ := f.post(t, stageIRCKeysRevokeRoute, f.admin, `{"account":"Vroku"}`); code != http.StatusOK {
		t.Fatalf("revoke: %d", code)
	}
	if _, live := f.srv.shareLinks.ResolveConnector(key2); live {
		t.Fatal("revoked key still resolves")
	}
	if code, _, _ := f.post(t, stageIRCKeysRevokeRoute, f.admin, `{"account":"Vroku"}`); code != http.StatusNotFound {
		t.Fatalf("second revoke: %d", code)
	}
	for _, secret := range []string{key, key2, sha256Hex(key), sha256Hex(key2)} {
		if strings.Contains(logs.String(), secret) {
			t.Fatal("a key or its hash was logged")
		}
	}
}

func TestIRCKeys_RefusalsWriteNothing(t *testing.T) {
	f := newIRCKeyFixture(t)
	writer := mintScopedTestGrant(t, f.srv, "irc-keys-writer", ScopeWrite)
	good := `{"account":"Vroku","ttl_hours":1}`
	before, appends := f.storeIDs(), f.appends.Load()
	for _, tc := range []struct {
		name, path, grant, body string
		want                    int
	}{
		{"no grant", stageIRCKeysRoute, "", good, 401},
		{"stage:keys grant", stageIRCKeysRoute, f.grant, good, 403},
		{"write grant", stageIRCKeysRoute, writer, good, 403},
		{"share link as grant", stageIRCKeysRoute, stageKeysFenceSeedToken, good, 403},
		{"stage:keys revoke", stageIRCKeysRevokeRoute, f.grant, `{"account":"Vroku"}`, 403},
		{"unknown account", stageIRCKeysRoute, f.admin, `{"account":"Mallory","ttl_hours":1}`, 404},
		{"wrong case", stageIRCKeysRoute, f.admin, `{"account":"vroku","ttl_hours":1}`, 404},
		{"owner", stageIRCKeysRoute, f.admin, `{"account":"Chaz","ttl_hours":1}`, 404},
		{"no ttl", stageIRCKeysRoute, f.admin, `{"account":"Vroku"}`, 400},
		{"negative ttl", stageIRCKeysRoute, f.admin, `{"account":"Vroku","ttl_hours":-1}`, 400},
		{"chosen role", stageIRCKeysRoute, f.admin, `{"account":"Vroku","ttl_hours":1,"role":"owner"}`, 400},
		{"chosen surface", stageIRCKeysRoute, f.admin, `{"account":"Vroku","ttl_hours":1,"surface":"stage/room/r1/owner"}`, 400},
		{"trailing data", stageIRCKeysRoute, f.admin, good + good, 400},
		{"revoke by path", stageIRCKeysRevokeRoute, f.admin, `{"account":"../room/r1/owner"}`, 404},
		{"the fenced mint route", "/v1/stage/keys/mint", f.grant, `{}`, 409},
	} {
		if code, body, _ := f.post(t, tc.path, tc.grant, tc.body); code != tc.want || body["value"] != nil {
			t.Errorf("%s: %d, want %d", tc.name, code, tc.want)
		}
	}
	f.srv.mcpServer.stageIRC = nil
	if code, _, _ := f.post(t, stageIRCKeysRoute, f.admin, good); code != 503 {
		t.Errorf("no IRC config: %d", code)
	}
	f.setStageKeysOwner(t, StageOwnerPython)
	if code, _, _ := f.post(t, stageIRCKeysRoute, f.admin, good); code != 409 {
		t.Errorf("python owns the store: %d", code)
	}
	if f.storeIDs() != before || f.appends.Load() != appends {
		t.Fatal("a refused call wrote to the key store")
	}
}

// With the write-route grant gate disabled no grant is checked, so these
// routes would have no authentication at all: both refuse outright, with or
// without a grant, and write nothing. A key issued before stays live.
func TestIRCKeys_RefusedWithGrantGateDisabled(t *testing.T) {
	f := newIRCKeyFixture(t)
	code, issued, _ := f.post(t, stageIRCKeysRoute, f.admin, `{"account":"Rook","ttl_hours":1}`)
	key, _ := issued["value"].(string)
	if code != http.StatusCreated || key == "" {
		t.Fatalf("issue with the gate on: %d", code)
	}
	f.srv.cfg.WriteRouteGrantAuthDisabled = true
	t.Cleanup(func() { f.srv.cfg.WriteRouteGrantAuthDisabled = false })
	before, appends := f.storeIDs(), f.appends.Load()
	for _, tc := range []struct{ name, path, grant, body string }{
		{"issue, no grant", stageIRCKeysRoute, "", `{"account":"Vroku","ttl_hours":1}`},
		{"issue, admin grant", stageIRCKeysRoute, f.admin, `{"account":"Vroku","ttl_hours":1}`},
		{"revoke, no grant", stageIRCKeysRevokeRoute, "", `{"account":"Rook"}`},
		{"revoke, admin grant", stageIRCKeysRevokeRoute, f.admin, `{"account":"Rook"}`},
	} {
		code, body, _ := f.post(t, tc.path, tc.grant, tc.body)
		if code != http.StatusForbidden || body["value"] != nil || body["revoked"] != nil {
			t.Errorf("%s: %d, want 403 and no key or revocation", tc.name, code)
		}
	}
	if f.storeIDs() != before || f.appends.Load() != appends {
		t.Fatal("a refused call wrote to the key store")
	}
	if _, live := f.srv.shareLinks.ResolveConnector(key); !live {
		t.Fatal("a refused revoke ended the key")
	}
}

// Once Python owns the key store again, revoke is fenced like issue: 409,
// and the key stays live.
func TestIRCKeys_RevokeFencedWhenPythonOwnsTheStore(t *testing.T) {
	f := newIRCKeyFixture(t)
	code, issued, _ := f.post(t, stageIRCKeysRoute, f.admin, `{"account":"Vroku","ttl_hours":1}`)
	key, _ := issued["value"].(string)
	if code != http.StatusCreated || key == "" {
		t.Fatalf("issue: %d", code)
	}
	f.setStageKeysOwner(t, StageOwnerPython)
	before, appends := f.storeIDs(), f.appends.Load()
	if code, body, _ := f.post(t, stageIRCKeysRevokeRoute, f.admin, `{"account":"Vroku"}`); code != http.StatusConflict || body["revoked"] != nil {
		t.Fatalf("revoke while python owns the store: %d, want 409", code)
	}
	if f.storeIDs() != before || f.appends.Load() != appends {
		t.Fatal("a fenced revoke wrote to the key store")
	}
	if _, live := f.srv.shareLinks.ResolveConnector(key); !live {
		t.Fatal("a fenced revoke ended the key")
	}
}
