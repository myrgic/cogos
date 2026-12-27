package engine

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Amendment 1 §6: a "connector" link (the guest connector key) resolves on its own door and nowhere else, and no share or
// device key resolves on that door.

const (
	ckConnGuest  = "gk_GUESTCONNECTORKEY00000001" // Rook's guest connector key (synthetic)
	ckConnGuest2 = "GUESTCONNKEYTWO00000000001"   // a second guest connector key, the worst-case record (synthetic)
	ckConnRoom   = "ROOMOWNERKEY000000000000001"  // a room owner key
	ckConnHome   = "GUESTHOMECONNKEY0000000001"   // a home key (stageStub treats GUESTHOME* as home keys)
	ckConnDevice = "DEVICECOOKIE00000000000001"   // a trusted-device cookie
)

func connectorKindStore(t *testing.T) *ShareLinkStore {
	t.Helper()
	st := NewShareLinkStoreWithLedger("")
	st.appendEvent = func(string, string, *EventEnvelope) error { return nil }
	for _, in := range []ShareLinkImport{
		{Kind: ShareLinkKindConnector, Surface: "stage/guest/vroku", Actor: "vroku", Role: "guest",
			Scope: []string{"stage:connector"}, IntegrityHash: sha256Hex(ckConnGuest)},
		// The worst case for isolation: a connector link that also names a
		// room and carries the pairing scope. It must still open no web page
		// and approve nothing.
		{Kind: ShareLinkKindConnector, Surface: "stage/guest/claude-web", Actor: "claude-web", Role: "owner",
			Room: "a1b2c3", Scope: []string{"stage:connector", ScopePairingApprove}, IntegrityHash: sha256Hex(ckConnGuest2)},
		{Kind: ShareLinkKindShare, Surface: "stage/room/a1b2c3/owner", Actor: "chaz", Role: "owner",
			Room: "a1b2c3", Scope: []string{"stage:room:a1b2c3"}, IntegrityHash: sha256Hex(ckConnRoom)},
		{Kind: ShareLinkKindShare, Surface: "stage/home/claude-web", Actor: "claude-web", Role: "owner",
			Scope: []string{"stage:home"}, IntegrityHash: sha256Hex(ckConnHome)},
		{Kind: ShareLinkKindDevice, Surface: "stage/device/d1", Actor: "chaz", Role: "owner",
			Scope: []string{"stage:device"}, IntegrityHash: sha256Hex(ckConnDevice)},
	} {
		if _, err := st.Import(in, ""); err != nil {
			t.Fatalf("import %s: %v", in.Surface, err)
		}
	}
	return st
}

// The kind is accepted, but only on its own surfaces, and no other kind may
// take those surfaces.
func TestShareLinkConnectorKind_Validation(t *testing.T) {
	base := ShareLinkImport{Actor: "vroku", Role: "guest", Scope: []string{"stage:connector"}, IntegrityHash: sha256Hex("x")}
	for _, c := range []struct {
		kind, surface string
		ok            bool
	}{
		{ShareLinkKindConnector, "stage/guest/vroku", true},
		{ShareLinkKindConnector, "stage/enroll/e1", false}, // §6 draft 6: enroll tokens are not imported as links
		{ShareLinkKindConnector, "stage/room/a1b2c3/owner", false},
		{ShareLinkKindConnector, "stage/home/vroku", false},
		{ShareLinkKindConnector, "stage/device/d1", false},
		{ShareLinkKindConnector, "stage/guestbook", false}, // prefix is the segment, not a substring
		{ShareLinkKindShare, "stage/guest/vroku", false},
		{ShareLinkKindDevice, "stage/guest/e1", false},
		{ShareLinkKindShare, "stage/room/a1b2c3/owner", true},
		{ShareLinkKindDevice, "stage/device/d1", true},
		{"guest", "stage/guest/vroku", false},
		{"", "stage/guest/vroku", false},
	} {
		in := base
		in.Kind, in.Surface = c.kind, c.surface
		err := in.validate()
		if (err == nil) != c.ok {
			t.Errorf("kind %q surface %q: err=%v, want ok=%v", c.kind, c.surface, err, c.ok)
		}
	}
}

// ResolveConnector answers only connector links; Resolve still answers every
// kind (it is the raw lookup every door filters by kind).
func TestShareLinkConnectorKind_ResolveConnectorOnlyConnector(t *testing.T) {
	st := connectorKindStore(t)
	for _, tok := range []string{ckConnGuest, ckConnGuest2} {
		l, ok := st.ResolveConnector(tok)
		if !ok || l.Kind != ShareLinkKindConnector {
			t.Fatalf("connector key %s: ResolveConnector = %v %v, want the connector link", tok[:6], l, ok)
		}
	}
	if l, _ := st.ResolveConnector(ckConnGuest); l.Surface != "stage/guest/vroku" || l.Actor != "vroku" {
		t.Fatalf("guest key resolved to %+v", l)
	}
	for _, tok := range []string{ckConnRoom, ckConnHome, ckConnDevice, "no-such-key", ""} {
		if l, ok := st.ResolveConnector(tok); ok {
			t.Fatalf("%q resolved on the connector door: %+v", tok, l)
		}
	}
	// Revoked: gone from the connector door too.
	l, _ := st.ResolveConnector(ckConnGuest)
	if _, err := st.Revoke(l.LinkID); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.ResolveConnector(ckConnGuest); ok {
		t.Fatal("a revoked connector key still resolves")
	}
}

// A connector key on /r/, /k/ and /h/ gets the Stage's unknown-key 404 from
// the kernel and never reaches the Stage; the share keys in the same store
// still work there (the control).
func TestShareLinkConnectorKind_WebDoorsRefuseConnectorKey(t *testing.T) {
	st := connectorKindStore(t)
	up := newRecordingStage(ckConnRoom, ckConnHome, ckConnGuest, ckConnGuest2)
	t.Cleanup(up.Close)
	h, _ := shadowHandler(t, StageUIKeysEnforce, up.URL, st)

	for _, tok := range []string{ckConnGuest, ckConnGuest2} {
		for _, pre := range []string{"/r/", "/k/", "/h/"} {
			for _, ws := range []bool{false, true} {
				up.reset()
				rec := shadowDo(h, "GET", pre+tok+"/dashboard/orb.html", "203.0.113.80", ws)
				if ws {
					if rec.Code != http.StatusForbidden {
						t.Errorf("connector key %s%s… ws: %d, want the bare 403", pre, tok[:6], rec.Code)
					}
				} else if rec.Code != http.StatusNotFound || rec.Body.String() != "not found" {
					t.Errorf("connector key %s%s…: %d %q, want the Stage's 404", pre, tok[:6], rec.Code, rec.Body.String())
				}
				if got := up.hits(); len(got) != 0 {
					t.Errorf("connector key on %s reached the Stage: %v", pre, got)
				}
			}
		}
	}
	// Control: the room key opens /r/ and the home key opens /h/.
	for _, c := range []struct{ path string }{{"/r/" + ckConnRoom + "/dashboard/orb.html"}, {"/h/" + ckConnHome + "/dashboard/orb.html"}} {
		up.reset()
		if rec := shadowDo(h, "GET", c.path, "203.0.113.81", false); rec.Code != 200 || len(up.hits()) != 1 {
			t.Errorf("control %s: %d hits %v, want 200 and one Stage hit", c.path, rec.Code, up.hits())
		}
	}
}

// The key door /mcp-connector/<key> admits only a share key of the connector
// actor; a connector link with that actor is refused there with the Stage's
// exact 403, and claude-web's home key still passes (the control).
func TestShareLinkConnectorKind_KeyDoorRefusesConnectorKey(t *testing.T) {
	st := connectorKindStore(t)
	stub := newConnStub([]string{ckConnHome, ckConnGuest2}, nil)
	t.Cleanup(stub.srv.Close)
	cfg := StageUIConfig{Upstream: stub.srv.URL, PublicHost: guardTH, ConnectorAuth: StageUIConnectorAuthEnforce}
	cfg.shareLinks = func() *ShareLinkStore { return st }
	h, _, err := newStageUIHandlerG(cfg)
	if err != nil {
		t.Fatal(err)
	}
	before := stub.hits.Load()
	rec := shadowDo(h, "POST", "/mcp-connector/"+ckConnGuest2+"/mcp", "", false)
	if rec.Code != http.StatusForbidden || rec.Body.String() != string(stageConnectorKeyRefusal) {
		t.Fatalf("connector key on the key door: %d %q, want the Stage's 403", rec.Code, rec.Body.String())
	}
	if stub.hits.Load() != before {
		t.Fatal("a connector key on the key door reached the Stage")
	}
	if rec := shadowDo(h, "POST", "/mcp-connector/"+ckConnHome+"/mcp", "", false); rec.Code != 200 {
		t.Fatalf("control: claude-web's home key on the key door = %d, want 200", rec.Code)
	}
}

// board.json, the kernel-served room read, admits only a room share key.
func TestShareLinkConnectorKind_BoardJSONRefusesConnectorKey(t *testing.T) {
	s := &Server{shareLinks: connectorKindStore(t)}
	for _, tok := range []string{ckConnGuest, ckConnGuest2} {
		if _, home, ok := s.stageRoomKeyLink(tok); ok || home {
			t.Fatalf("connector key %s… opened a room (home=%v ok=%v)", tok[:6], home, ok)
		}
	}
	if _, _, ok := s.stageRoomKeyLink(ckConnRoom); !ok {
		t.Fatal("control: the room key must open its room")
	}
}

// A connector key is never an OAuth approver device and never a pairing
// approver, even when it carries pairing:approve.
func TestShareLinkConnectorKind_NotADeviceNotAnApprover(t *testing.T) {
	st := connectorKindStore(t)
	g := &OAuthGrant{Actor: "claude-web"}
	g.Consent.ApproverDevice = sha256Hex(ckConnGuest2)
	if g.ApproverDeviceLive(st) {
		t.Fatal("a connector key counted as a live approver device")
	}

	h := newPairingHarness(t)
	in := ShareLinkImport{Kind: ShareLinkKindConnector, Surface: "stage/guest/e9", Actor: "chaz", Role: "owner",
		Scope: []string{ScopePairingApprove, "stage:device"}, IntegrityHash: sha256Hex(ckConnGuest2)}
	if _, err := h.srv.shareLinks.Import(in, ""); err != nil {
		t.Fatal(err)
	}
	h.tokens["conn"] = ckConnGuest2
	_, code, _ := h.newRequest(map[string]any{"kind": "device"})
	if s, _, raw := h.do("POST", "/v1/pairing/requests/"+code+"/approve", "conn", map[string]any{}); s != http.StatusForbidden {
		t.Fatalf("connector key approving a pairing = %d %s, want 403", s, raw)
	}
}

// The kind survives the ledger: a rebuilt store still answers the connector
// key only on the connector door.
func TestShareLinkConnectorKind_LedgerRebuild(t *testing.T) {
	root := t.TempDir()
	st := NewShareLinkStoreWithLedger(root)
	if _, err := st.Import(ShareLinkImport{Kind: ShareLinkKindConnector, Surface: "stage/guest/vroku", Actor: "vroku",
		Role: "guest", Scope: []string{"stage:connector"}, IntegrityHash: sha256Hex(ckConnGuest)}, ""); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, ".cog", "ledger", shareLinksLedgerSession, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), ckConnGuest) {
		t.Fatal("the raw connector key reached the ledger")
	}
	re, err := RebuildShareLinkStoreFromLedger(root)
	if err != nil {
		t.Fatal(err)
	}
	if l, ok := re.ResolveConnector(ckConnGuest); !ok || l.Kind != ShareLinkKindConnector {
		t.Fatalf("after rebuild: %v %v", l, ok)
	}
	if l, ok := re.Resolve(ckConnGuest); !ok || l.Kind == ShareLinkKindShare {
		t.Fatalf("after rebuild the kind changed: %+v", l)
	}
}
