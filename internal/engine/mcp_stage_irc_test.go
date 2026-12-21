package engine

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/ircrelay"
)

type fakeStageIRC struct {
	name  string
	sends int
	reads int
}

func (f *fakeStageIRC) SendAndObserve(_ context.Context, e ircrelay.Entry) (string, error) {
	if e.Seat != f.name {
		return "", errors.New("wrong identity")
	}
	f.sends++
	return "server-id-" + f.name, nil
}

func (f *fakeStageIRC) Sync(_ context.Context, channel, cursor string) (ircrelay.History, error) {
	if channel != stageIRCChannel {
		return ircrelay.History{}, errors.New("wrong channel")
	}
	f.reads++
	return ircrelay.History{Cursor: cursor, Messages: []ircrelay.Message{{ID: "other-msg", Account: "CogDot"}}}, nil
}

func TestStageIRCRequiresExactClientAndGrantForEachIdentity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "journal")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	chaz, dot := &fakeStageIRC{name: "Chaz"}, &fakeStageIRC{name: "CogDot"}
	s := &stageIRC{
		journal: ircrelay.LocalJournal{Dir: dir},
		seats: map[string]stageIRCSeat{
			stageOAuthStageWebClient: {grantID: "CHAZ_GRANT", name: "Chaz", client: chaz},
			stageOAuthDotClient:      {grantID: "DOT_GRANT", name: "CogDot", client: dot},
		},
	}
	ctx := t.Context()
	verified := func(client, grant string) context.Context {
		return withStageOAuthGrant(ctx, stageOAuthPrincipal{Actor: oauthActor, ClientID: client, GrantID: grant})
	}
	for _, denied := range []context.Context{
		ctx,
		withStageKeyLink(ctx, "CHAZ_GRANT"),
		withStageAttribution(ctx, StageAttribution{ClientID: stageOAuthStageWebClient, Who: "Chaz"}),
		verified(stageOAuthStageWebClient, "DOT_GRANT"),
		verified(stageOAuthDotClient, "CHAZ_GRANT"),
		verified(stageOAuthStageWebClient, "REVOKED_OR_OTHER_GRANT"),
		verified(stageOAuthDuetClient, "CHAZ_GRANT"),
	} {
		if _, _, err := s.sync(denied, nil, ircSyncInput{Channel: stageIRCChannel}); !errors.Is(err, ircrelay.ErrDenied) {
			t.Errorf("unexpected read result: %v", err)
		}
		if _, _, err := s.send(denied, nil, ircSendInput{Channel: stageIRCChannel, RequestID: "valid-request-id-1", Text: "synthetic"}); !errors.Is(err, ircrelay.ErrDenied) {
			t.Errorf("unexpected send result: %v", err)
		}
	}
	if chaz.sends+dot.sends+chaz.reads+dot.reads != 0 {
		t.Fatal("denied request touched transport")
	}
	human, bot := verified(stageOAuthStageWebClient, "CHAZ_GRANT"), verified(stageOAuthDotClient, "DOT_GRANT")
	if _, _, err := s.sync(human, nil, ircSyncInput{Channel: "#not-myrgic"}); !errors.Is(err, ircrelay.ErrDenied) {
		t.Errorf("another channel was not denied: %v", err)
	}
	_, h, err := s.sync(human, nil, ircSyncInput{Channel: stageIRCChannel, Cursor: "retained"})
	if err != nil || h.Account != "Chaz" || h.Cursor != "retained" || len(h.Messages) != 1 || h.Messages[0].Account != "CogDot" {
		t.Fatalf("human read: %+v %v", h, err)
	}
	for _, test := range []struct {
		ctx  context.Context
		name string
	}{{human, "Chaz"}, {bot, "CogDot"}, {bot, "CogDot"}} {
		// Same request ID may have been minted by different callers; only the
		// repeated request of the SAME actor deduplicates.
		_, got, err := s.send(test.ctx, nil, ircSendInput{Channel: stageIRCChannel, RequestID: "valid-request-id-1", Text: "synthetic"})
		if err != nil || got.Account != test.name || got.State != ircrelay.Observed || got.IRCMessageID != "server-id-"+test.name {
			t.Fatalf("send as %s: %+v %v", test.name, got, err)
		}
	}
	if chaz.sends != 1 || dot.sends != 1 {
		t.Fatalf("wire sends=%d,%d", chaz.sends, dot.sends)
	}
}

func TestStageIRCToolsRegisterAndFailClosedWhenUnconfigured(t *testing.T) {
	t.Setenv("COG_STAGE_IRC_CONFIG", "")
	m, _ := newToolSetTestServer(t)
	if m.stageIRC != nil {
		t.Fatal("unconfigured server retained an IRC backend")
	}
	srv := serveWithToolSets(t, m)
	client := connectAs(t, srv.URL, strp(string(MCPToolSetStage)))
	for _, name := range []string{"irc_sync", "irc_send"} {
		args := map[string]any{"channel": stageIRCChannel}
		if name == "irc_send" {
			args["request_id"], args["text"] = "valid-request-id-1", "synthetic"
		}
		result, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil || !result.IsError || probeResultText(result) != ircrelay.ErrDenied.Error() {
			t.Fatalf("unconfigured %s: %+v %v", name, result, err)
		}
	}
}

// Configuration loads one native provider and retains it for the lifetime of
// the server. No fixture here dials an IRC service.
func TestStageIRCRetainsConfiguredProvider(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "relay.json")
	testCA := newFakeCIMDHost(t).srv.Certificate()
	conf := map[string]any{
		"address": "127.0.0.1:1", "server_name": testCIMDHost,
		"ca_cert_pem": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: testCA.Raw})),
		"journal_dir": filepath.Join(dir, "journal"),
		"chaz":        stageIRCLogin{GrantID: "fixture-chaz", Password: "test-only-chaz"},
		"cogdot":      stageIRCLogin{GrantID: "fixture-cogdot", Password: "test-only-cogdot"},
	}
	raw, err := json.Marshal(conf)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COG_STAGE_IRC_CONFIG", path)
	m, _ := newToolSetTestServer(t)
	provider := m.stageIRC
	if provider == nil {
		t.Fatal("configured provider was not retained")
	}
	journal, ok := provider.journal.(ircrelay.LocalJournal)
	if !ok || journal.Dir != conf["journal_dir"] {
		t.Fatal("configured journal was not retained")
	}
	if seat, ok := provider.authorize(t.Context(), stageIRCChannel); ok || seat.client != nil {
		t.Fatal("presence of the provider granted authority")
	}
	p := stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthStageWebClient, GrantID: "fixture-chaz"}
	if seat, ok := provider.authorize(withStageOAuthGrant(t.Context(), p), stageIRCChannel); !ok || seat.name != "Chaz" {
		t.Fatal("exact configured seat was not retained")
	}
}
