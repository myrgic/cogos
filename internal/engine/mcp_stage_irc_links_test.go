// mcp_stage_irc_links_test.go — IRC seat keys at the real native key door.
package engine

import (
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/ircrelay"
)

const (
	ircKeyVroku = "IRCSEATKEYFORVROKU0000000001"
	ircKeyRook  = "IRCSEATKEYFORROOK00000000001"
	ircKeyNone  = "IRCSEATKEYWITHNOACCOUNT00001"
	ircKeyOwner = "IRCSEATKEYNAMINGTHEOWNER0001"
)

func ircLink(surface, actor, tok string) ShareLinkImport {
	return ShareLinkImport{Kind: ShareLinkKindConnector, Surface: surface, Actor: actor, Role: "guest",
		Scope: []string{"stage:irc"}, IntegrityHash: sha256Hex(tok)}
}

func ircLinkBaseConfig(t *testing.T, dir string) stageIRCConfig {
	return stageIRCConfig{
		Address: "127.0.0.1:16697", ServerName: "irc.test", JournalDir: dir, OwnerOnly: true,
		CACertPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: newFakeCIMDHost(t).srv.Certificate().Raw})),
		Chaz:      stageIRCLogin{GrantID: "CHAZ_GRANT", Password: "fixture-chaz"},
	}
}

func writeIRCLinkConfig(t *testing.T, path string, cfg stageIRCConfig) {
	t.Helper()
	body, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
}

func newIRCLinkFixture(t *testing.T, connectorActor string) (*nativeFixture, map[string]*fakeStageIRC) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "irc.json")
	writeIRCLinkConfig(t, path, ircLinkBaseConfig(t, t.TempDir()))
	t.Setenv("COG_STAGE_IRC_CONFIG", path)
	// Enforce on the edge check too: it must agree with the door.
	f := newNativeFixtureWith(t, StageUIUpstreamNone, true, func(c *StageUIConfig) {
		c.ConnectorAuth, c.ConnectorActor = StageUIConnectorAuthEnforce, connectorActor
	})
	for _, in := range []ShareLinkImport{
		ircLink("stage/irc/Vroku", "vroku", ircKeyVroku),
		ircLink("stage/irc/Rook", "rook", ircKeyRook),
		ircLink("stage/irc/Nobody", "vroku", ircKeyNone),
		ircLink("stage/irc/Chaz", oauthActor, ircKeyOwner),
	} {
		if _, err := f.links.Import(in, ""); err != nil {
			t.Fatal(err)
		}
	}
	dir := filepath.Join(t.TempDir(), "journal")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	fakes := map[string]*fakeStageIRC{"Vroku": {name: "Vroku"}, "Rook": {name: "Rook"}, "Chaz": {name: "Chaz"}}
	// The tools hold the provider the server was built with, so fill that one.
	*f.m.stageIRC = stageIRC{
		journal: ircrelay.LocalJournal{Dir: dir},
		seats:   map[string]stageIRCSeat{stageOAuthStageWebClient: {grantID: "CHAZ_GRANT", name: "Chaz", client: fakes["Chaz"]}},
		links: map[string]stageIRCSeat{
			"Vroku": {name: "Vroku", client: fakes["Vroku"]},
			"Rook":  {name: "Rook", client: fakes["Rook"]},
		},
	}
	return f, fakes
}

func ircCall(t *testing.T, sess *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	args["channel"] = stageIRCChannel
	res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return probeResultText(res), res.IsError
}

func TestIRCSeatKey_OpensItsOwnAccountAndNothingElse(t *testing.T) {
	// No connector_actor: the door admits no other key, and still this one.
	f, fakes := newIRCLinkFixture(t, "")
	if code, _, _ := f.raw("POST", "/mcp-connector/"+nativeKeyWeb+"/mcp", nil, keyScopeInit); code != 403 {
		t.Fatalf("home key with no connector_actor: %d, want 403", code)
	}
	for key, account := range map[string]string{ircKeyVroku: "Vroku", ircKeyRook: "Rook"} {
		sess := f.connect(key)
		listed, err := sess.ListTools(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := sortedToolNames(listed.Tools); !slices.Equal(got, slices.Sorted(slices.Values(stageIRCToolNames))) {
			t.Fatalf("%s: tools = %v", account, got)
		}
		if got, bad := ircCall(t, sess, "irc_sync", map[string]any{}); bad || !strings.Contains(got, `"account":"`+account+`"`) {
			t.Fatalf("%s: irc_sync = %s", account, got)
		}
		// Both callers use one request id: each is its own sender.
		for range 2 {
			got, bad := ircCall(t, sess, "irc_send", map[string]any{"request_id": "same-request-id-01", "text": "hello"})
			if bad || !strings.Contains(got, `"state":"observed"`) || !strings.Contains(got, `"account":"`+account+`"`) {
				t.Fatalf("%s: irc_send = %s", account, got)
			}
		}
		if fakes[account].sends != 1 {
			t.Fatalf("%s: %d wire sends, want 1", account, fakes[account].sends)
		}
		for _, tool := range []string{"list_rooms", "memory_search", "post_message"} {
			res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: map[string]any{}})
			if err == nil && !res.IsError {
				t.Errorf("%s: %s ran", account, tool)
			}
		}
	}
	if fakes["Chaz"].sends+fakes["Chaz"].reads != 0 {
		t.Fatal("a seat key reached the owner's account")
	}
}

func TestIRCSeatKey_ClosedWithoutAccountOrLiveLink(t *testing.T) {
	f, fakes := newIRCLinkFixture(t, DefaultStageConnectorActor)
	if got, bad := ircCall(t, f.connect(ircKeyNone), "irc_sync", map[string]any{}); !bad || got != ircrelay.ErrDenied.Error() {
		t.Errorf("link with no configured account: %s", got)
	}
	initialize := func(key string) int {
		code, _, _ := f.raw("POST", "/mcp-connector/"+key+"/mcp",
			map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}, keyScopeInit)
		return code
	}
	if code := initialize(ircKeyOwner); code != 403 {
		t.Errorf("link naming the owner: %d, want 403", code)
	}
	if code := initialize(nativeKeyGuest); code != 403 {
		t.Errorf("guest-surface connector key: %d, want 403", code)
	}
	sess := f.connect(ircKeyVroku)
	l, _ := f.links.Resolve(ircKeyVroku)
	if _, err := f.links.Revoke(l.LinkID); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "irc_send",
		Arguments: map[string]any{"channel": stageIRCChannel, "request_id": "after-revoke-0001", "text": "hello"}}); err == nil {
		t.Error("an open session outlived its revoked key")
	}
	if fakes["Vroku"].sends != 0 {
		t.Error("a revoked key sent")
	}
}

// Any other share key is still not offered, or able to call, the IRC tools.
func TestIRCSeatKey_OtherKeysUnchanged(t *testing.T) {
	f, _ := newIRCLinkFixture(t, DefaultStageConnectorActor)
	sess := f.connect(nativeKeyWeb)
	listed, err := sess.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range sortedToolNames(listed.Tools) {
		if strings.HasPrefix(name, "irc_") {
			t.Errorf("a home key is offered %s", name)
		}
	}
	if got, bad := ircCall(t, sess, "irc_sync", map[string]any{}); !bad {
		t.Errorf("a home key read IRC: %s", got)
	}
}

func TestStageIRCConfigLinkSeats(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "irc.json")
	base := ircLinkBaseConfig(t, dir)
	for name, tc := range map[string]struct {
		seats []stageIRCLinkSeat
		valid bool
	}{
		"none":               {nil, true},
		"two":                {[]stageIRCLinkSeat{{"Vroku", "a"}, {"Rook", "b"}}, true},
		"repeat, other case": {[]stageIRCLinkSeat{{"Vroku", "a"}, {"vroku", "b"}}, false},
		"owner's account":    {[]stageIRCLinkSeat{{"chaz", "a"}}, false},
		"dot's account":      {[]stageIRCLinkSeat{{"CogDot", "a"}}, false},
		"owner's password":   {[]stageIRCLinkSeat{{"Vroku", "fixture-chaz"}}, false},
		"shared password":    {[]stageIRCLinkSeat{{"Vroku", "a"}, {"Rook", "a"}}, false},
		"no password":        {[]stageIRCLinkSeat{{"Vroku", ""}}, false},
		"bad account":        {[]stageIRCLinkSeat{{"Vroku x", "a"}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := base
			cfg.LinkSeats = tc.seats
			writeIRCLinkConfig(t, path, cfg)
			got, err := loadStageIRC(path)
			if (err == nil) != tc.valid {
				t.Fatalf("err = %v, want valid %v", err, tc.valid)
			}
			// The owner's browser page needs exactly one OAuth seat.
			if tc.valid && (len(got.links) != len(tc.seats) || len(got.seats) != 1) {
				t.Fatalf("links = %d, seats = %d", len(got.links), len(got.seats))
			}
		})
	}
}

// A link seat's send is journaled for the key's own actor, never for the
// owner: the claim and the receipt name the link's actor and the seat.
func TestIRCSeatKey_SendJournaledUnderKeyActor(t *testing.T) {
	f, _ := newIRCLinkFixture(t, "")
	l, ok := f.links.Resolve(ircKeyVroku)
	if !ok {
		t.Fatal("the fixture has no Vroku key")
	}
	if got, bad := ircCall(t, f.connect(ircKeyVroku), "irc_send", map[string]any{"request_id": "journal-actor-0001", "text": "hello"}); bad {
		t.Fatalf("irc_send = %s", got)
	}
	dir := f.m.stageIRC.journal.(ircrelay.LocalJournal).Dir
	files, err := filepath.Glob(filepath.Join(dir, "*.*"))
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, p := range files {
		body, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var e ircrelay.Entry
		if err := json.Unmarshal(body, &e); err != nil {
			t.Fatal(err)
		}
		if e.RequestID != "journal-actor-0001" {
			continue
		}
		kinds[filepath.Ext(p)] = true
		if e.Principal != l.Actor || e.Seat != "Vroku" {
			t.Errorf("%s: journaled for principal %q seat %q, want %q and Vroku", filepath.Base(p), e.Principal, e.Seat, l.Actor)
		}
	}
	if !kinds[".claim"] || !kinds[".receipt"] {
		t.Fatalf("journal has %v for the send, want a claim and a receipt", kinds)
	}
}
