package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/ircrelay"
)

// recordingIRC answers each call with what it was asked.
type recordingIRC struct {
	name string
	last string
	err  error
}

func (r *recordingIRC) call(format string, args ...any) error {
	r.last = fmt.Sprintf(format, args...)
	return r.err
}

func (r *recordingIRC) SendAndObserve(_ context.Context, e ircrelay.Entry) (string, error) {
	return "sent-" + r.name, r.call("send %s action=%v", e.Channel, e.Action)
}
func (r *recordingIRC) Sync(_ context.Context, in ircrelay.SyncRequest) (ircrelay.History, error) {
	return ircrelay.History{Messages: []ircrelay.Message{}}, r.call("sync %s after=%s before=%s wait=%s", in.Target, in.After, in.Before, in.Wait)
}
func (r *recordingIRC) Status(context.Context) (ircrelay.Status, error) {
	return ircrelay.Status{Person: ircrelay.Person{Nick: r.name}, Conversations: []ircrelay.Conversation{}}, r.call("status")
}
func (r *recordingIRC) Channels(context.Context) ([]ircrelay.Channel, error) {
	return []ircrelay.Channel{{Name: "#lab"}}, r.call("channels")
}
func (r *recordingIRC) Members(_ context.Context, ch string) ([]ircrelay.Person, error) {
	return []ircrelay.Person{{Nick: r.name}}, r.call("members %s", ch)
}
func (r *recordingIRC) Whois(_ context.Context, nick string) (ircrelay.Person, error) {
	return ircrelay.Person{Nick: nick}, r.call("whois %s", nick)
}
func (r *recordingIRC) Join(_ context.Context, ch string, create bool) (ircrelay.Channel, error) {
	return ircrelay.Channel{Name: ch, Joined: true}, r.call("join %s create=%v", ch, create)
}
func (r *recordingIRC) Part(_ context.Context, ch string) error { return r.call("part %s", ch) }
func (r *recordingIRC) SetTopic(_ context.Context, ch, topic string) error {
	return r.call("topic %s %q", ch, topic)
}
func (r *recordingIRC) SetAway(_ context.Context, message string) error {
	return r.call("away %q", message)
}

func TestIRCToolsActAsTheCallersSeat(t *testing.T) {
	f, _ := newIRCLinkFixture(t, "")
	rook, vroku := &recordingIRC{name: "Rook"}, &recordingIRC{name: "Vroku"}
	f.m.stageIRC.links = map[string]stageIRCSeat{"Rook": {name: "Rook", client: rook}, "Vroku": {name: "Vroku", client: vroku}}
	sess := f.connect(ircKeyRook)
	call := func(tool string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		return probeResultText(res), res.IsError
	}
	type args = map[string]any
	for _, tt := range []struct {
		tool       string
		args       args
		asked, got string
	}{
		{"irc_status", args{}, "status", `"nick":"Rook"`},
		{"irc_status", args{}, "status", `"limits":{"text_bytes":320,"wait_seconds":25}`},
		{"irc_channels", args{}, "channels", `"name":"#lab"`},
		{"irc_members", args{"channel": "#lab"}, "members #lab", `"nick":"Rook"`},
		{"irc_whois", args{"nick": "Vroku"}, "whois Vroku", `"nick":"Vroku"`},
		{"irc_sync", args{"channel": "Vroku", "cursor": "c1", "wait_s": 20}, "sync Vroku after=c1 before= wait=" + (20 * time.Second).String(), `"account":"Rook"`},
		{"irc_sync", args{"channel": "#lab", "before": "b1"}, "sync #lab after= before=b1 wait=0s", `"messages":[]`},
		{"irc_send", args{"channel": "Vroku", "request_id": "direct-message-01", "text": "waves", "action": true}, "send Vroku action=true", `"state":"observed"`},
		{"irc_join", args{"channel": "#new", "create": true}, "join #new create=true", `"joined":true`},
		{"irc_part", args{"channel": "#new"}, "part #new", `"joined":false`},
		{"irc_topic", args{"channel": "#lab", "topic": ""}, `topic #lab ""`, `"topic":""`},
		{"irc_away", args{"message": "lunch"}, `away "lunch"`, `"away":true`},
		{"irc_away", args{}, `away ""`, `"away":false`},
	} {
		got, bad := call(tt.tool, tt.args)
		if bad || rook.last != tt.asked || !strings.Contains(got, tt.got) {
			t.Errorf("%s: asked %q, answered %s", tt.tool, rook.last, got)
		}
	}
	// The server's reason reaches the caller; nothing else about a failure does.
	rook.err = &ircrelay.Refusal{Reason: "No such channel"}
	if got, bad := call("irc_members", args{"channel": "#lab"}); !bad || got != "the IRC server refused: No such channel" {
		t.Errorf("refusal: %s", got)
	}
	if got, bad := call("irc_send", args{"channel": "#gone", "request_id": "refused-message-1", "text": "x"}); bad ||
		!strings.Contains(got, `"state":"refused"`) || !strings.Contains(got, `"reason":"No such channel"`) {
		t.Errorf("refused send: %s", got)
	}
	rook.err = errors.New("dial 127.0.0.1 with a password")
	for _, name := range stageIRCToolNames {
		if name == "irc_send" {
			continue
		}
		if got, bad := call(name, ircToolArgs(name)); !bad || strings.Contains(got, "password") {
			t.Errorf("%s: %s", name, got)
		}
	}
	if vroku.last != "" {
		t.Errorf("Rook's key reached Vroku's account: %s", vroku.last)
	}
}
