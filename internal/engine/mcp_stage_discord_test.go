package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/discord"
	"gopkg.in/yaml.v3"
)

const (
	discordTestGuild = "100000000000000001"
	discordTestOpen  = "200000000000000001"
	discordTestShut  = "200000000000000002"
	discordTestReq   = "0123456789abcdef"
)

type fakeDiscord struct {
	calls []string
	err   error
}

func (f *fakeDiscord) Channels(context.Context) ([]discord.ChatChannel, error) {
	f.calls = append(f.calls, "channels")
	return []discord.ChatChannel{{ID: discordTestOpen, Name: "isles-releases"}, {ID: discordTestShut, Name: "lounge"}}, f.err
}

func (f *fakeDiscord) Read(_ context.Context, channel, _, _ string, limit int) ([]discord.ChatMessage, error) {
	f.calls = append(f.calls, fmt.Sprintf("read %s %d", channel, limit))
	return make([]discord.ChatMessage, min(limit, 30)), f.err
}

func (f *fakeDiscord) Send(_ context.Context, channel, text, file, nonce string) (string, error) {
	f.calls = append(f.calls, strings.Join([]string{"send", channel, text, file, nonce}, " "))
	return "300000000000000001", f.err
}

func newDiscordFixture() (*stageDiscord, *fakeDiscord) {
	f := &fakeDiscord{}
	return &stageDiscord{chat: f, clients: []string{stageOAuthDuetClient}, sendChannels: []string{discordTestOpen}}, f
}

// callAll calls the three tools as ctx and returns their errors by name.
func (d *stageDiscord) callAll(ctx context.Context) map[string]error {
	_, _, e1 := d.channels(ctx, nil, struct{}{})
	_, _, e2 := d.read(ctx, nil, discordReadInput{Channel: discordTestOpen})
	_, _, e3 := d.send(ctx, nil, discordSendInput{Channel: discordTestOpen, RequestID: discordTestReq, Text: "hi"})
	return map[string]error{"discord_channels": e1, "discord_read": e2, "discord_send": e3}
}

func TestStageDiscord_WhoMayCall(t *testing.T) {
	d, f := newDiscordFixture()
	for name, ctx := range map[string]context.Context{
		"no caller":            context.Background(),
		"an unlisted seat":     keyOwnerSeat(stageOAuthClaudeAIClient),
		"the page":             keyOwnerSeat(stageOAuthStageWebClient),
		"a seat without grant": withStageAttribution(context.Background(), StageAttribution{ClientID: stageOAuthDuetClient}),
	} {
		for tool, err := range d.callAll(ctx) {
			if err == nil || err.Error() != stageDiscordNotSeat {
				t.Errorf("%s: %s = %v, want the refusal", name, tool, err)
			}
		}
	}
	if len(f.calls) != 0 {
		t.Fatalf("a refused caller reached Discord: %v", f.calls)
	}
	for tool, err := range d.callAll(keyOwnerSeat(stageOAuthDuetClient)) {
		if err != nil {
			t.Errorf("the listed seat: %s = %v", tool, err)
		}
	}
	// Not set up: everybody is refused.
	for tool, err := range (*stageDiscord)(nil).callAll(keyOwnerSeat(stageOAuthDuetClient)) {
		if err == nil || err.Error() != stageDiscordOff {
			t.Errorf("not set up: %s = %v", tool, err)
		}
	}
}

func TestStageDiscord_Send(t *testing.T) {
	d, f := newDiscordFixture()
	ctx := keyOwnerSeat(stageOAuthDuetClient)
	send := func(channel, req string) error {
		_, _, err := d.send(ctx, nil, discordSendInput{Channel: channel, RequestID: req, Text: "hi"})
		return err
	}
	if err := send(discordTestShut, discordTestReq); err == nil || err.Error() != stageDiscordNotChannel {
		t.Errorf("a channel not listed: %v", err)
	}
	if err := send(discordTestOpen, "short"); err == nil {
		t.Error("a short request_id was taken")
	}
	if len(f.calls) != 0 {
		t.Fatalf("a refused send reached Discord: %v", f.calls)
	}
	for _, req := range []string{discordTestReq, discordTestReq, discordTestReq + "x"} {
		if err := send(discordTestOpen, req); err != nil {
			t.Fatal(err)
		}
	}
	if f.calls[0] != f.calls[1] || f.calls[0] == f.calls[2] {
		t.Errorf("the nonce does not follow request_id: %q", f.calls)
	}
	if nonce := f.calls[0][strings.LastIndex(f.calls[0], " ")+1:]; len(nonce) != 25 {
		t.Errorf("nonce %q: Discord takes at most 25 characters", nonce)
	}
	f.err = fmt.Errorf("%w: status 502", discord.ErrChatUnknown)
	if err := send(discordTestOpen, discordTestReq); err == nil || err.Error() != stageDiscordUnknown {
		t.Errorf("an unclear answer: %v", err)
	}
	f.err = errors.New("token command: secret detail")
	for tool, err := range d.callAll(ctx) {
		if err == nil || err.Error() != stageDiscordFailed {
			t.Errorf("%s shows an inner error: %v", tool, err)
		}
	}
}

func TestStageDiscord_Answers(t *testing.T) {
	d, _ := newDiscordFixture()
	ctx := keyOwnerSeat(stageOAuthDuetClient)
	_, chans, err := d.channels(ctx, nil, struct{}{})
	if err != nil || len(chans.Channels) != 2 || !chans.Channels[0].CanSend || chans.Channels[1].CanSend {
		t.Errorf("channels = %+v, %v", chans, err)
	}
	for limit, want := range map[int]struct {
		n    int
		full bool
	}{0: {25, true}, 100: {30, false}} {
		_, got, err := d.read(ctx, nil, discordReadInput{Channel: discordTestShut, Limit: limit})
		if err != nil || len(got.Messages) != want.n || got.Full != want.full {
			t.Errorf("limit %d: %d messages, full %v, %v", limit, len(got.Messages), got.Full, err)
		}
	}
}

func TestStageDiscord_Config(t *testing.T) {
	var s kernelConfigSection
	if err := yaml.Unmarshal([]byte(`
stage_discord:
  guild: "`+discordTestGuild+`"
  token_command: [bin/token]
  clients: [`+stageOAuthDuetClient+`, `+stageOAuthStageWebClient+`, "*"]
  send_channels: ["`+discordTestOpen+`", "#general", "*"]
  file_sources: ["https://example.com/news/"]
`), &s); err != nil {
		t.Fatal(err)
	}
	d := newStageDiscord(s.StageDiscord, t.TempDir())
	if d == nil {
		t.Fatal("a good block gives nothing")
	}
	if !slices.Equal(d.clients, []string{stageOAuthDuetClient}) || !slices.Equal(d.sendChannels, []string{discordTestOpen}) {
		t.Errorf("clients %v, send_channels %v", d.clients, d.sendChannels)
	}
	if newStageDiscord(nil, "") != nil {
		t.Error("no block turns the tools on")
	}
	if newStageDiscord(&stageDiscordConfigSection{Guild: "myrgic"}, "") != nil {
		t.Error("an unusable block turns the tools on")
	}
}

func TestStageDiscord_ToolsList(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	stage := string(MCPToolSetStage)
	listed := map[string]*mcp.Tool{}
	for _, tool := range listToolsAs(t, srv.URL, &stage) {
		listed[tool.Name] = tool
	}
	for _, name := range stageDiscordToolNames {
		if tool := listed[name]; tool == nil {
			t.Errorf("%s is not listed", name)
		} else if tool.Annotations.ReadOnlyHint != (name != "discord_send") {
			t.Errorf("%s: readOnlyHint = %v", name, tool.Annotations.ReadOnlyHint)
		}
	}
	// An operator's session lists every scoped tool, and is refused these.
	res, err := connectAs(t, srv.URL, nil).CallTool(t.Context(), &mcp.CallToolParams{Name: "discord_channels", Arguments: map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	if b := asJSONValue(t, res); !res.IsError || !strings.Contains(fmt.Sprint(b), "nothing was done") {
		t.Errorf("an operator's call = %v", b)
	}
}
