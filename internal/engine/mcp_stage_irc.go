package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/ircrelay"
)

const stageIRCChannel = ircrelay.HomeChannel

type stageIRCLogin struct {
	GrantID  string `json:"grant_id"`
	Password string `json:"password"`
}

type stageIRCConfig struct {
	Address    string         `json:"address"`
	ServerName string         `json:"server_name"`
	CACertPEM  string         `json:"ca_cert_pem"`
	JournalDir string         `json:"journal_dir"`
	OwnerOnly  bool           `json:"owner_only,omitempty"`
	Chaz       stageIRCLogin  `json:"chaz"`
	CogDot     *stageIRCLogin `json:"cogdot,omitempty"`
	// LinkSeats are the accounts IRC seat keys speak as (mcp_stage_irc_links.go).
	LinkSeats []stageIRCLinkSeat `json:"link_seats,omitempty"`
}

type stageIRCClient interface {
	ircrelay.Transport
	Sync(context.Context, ircrelay.SyncRequest) (ircrelay.History, error)
	Status(context.Context) (ircrelay.Status, error)
	Channels(context.Context) ([]ircrelay.Channel, error)
	Members(ctx context.Context, channel string) ([]ircrelay.Person, error)
	Whois(ctx context.Context, nick string) (ircrelay.Person, error)
	Join(ctx context.Context, channel string, create bool) (ircrelay.Channel, error)
	Part(ctx context.Context, channel string) error
	SetTopic(ctx context.Context, channel, topic string) error
	SetAway(ctx context.Context, message string) error
}

type stageIRCSeat struct {
	grantID string
	name    string
	client  stageIRCClient
	// principal is who a link seat's sends are journaled for; "" is the owner.
	principal string
}

type stageIRC struct {
	seats map[string]stageIRCSeat
	// links holds the seats IRC seat keys open, by IRC account. It is apart
	// from seats so a link can never stand in for an OAuth client.
	links   map[string]stageIRCSeat
	journal ircrelay.Journal
}

func loadStageIRC(path string) (*stageIRC, error) {
	bad := errors.New("private IRC configuration unavailable or invalid")
	f, err := os.Open(path)
	if err != nil {
		return nil, bad
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0600 || fi.Size() > 65536 {
		return nil, bad
	}
	d := json.NewDecoder(io.LimitReader(f, 65537))
	d.DisallowUnknownFields()
	var config stageIRCConfig
	if err := d.Decode(&config); err != nil || d.Decode(new(any)) != io.EOF {
		return nil, bad
	}
	if config.Chaz.GrantID == "" || !filepath.IsAbs(config.JournalDir) {
		return nil, bad
	}
	if config.OwnerOnly {
		if config.CogDot != nil {
			return nil, bad
		}
	} else if config.CogDot == nil || config.CogDot.GrantID == "" || config.Chaz.GrantID == config.CogDot.GrantID ||
		config.Chaz.Password == config.CogDot.Password {
		return nil, bad
	}
	chaz, err := ircrelay.NewClient(config.Address, config.ServerName, []byte(config.CACertPEM), "Chaz", config.Chaz.Password)
	if err != nil {
		return nil, bad
	}
	seats := map[string]stageIRCSeat{
		stageOAuthStageWebClient: {grantID: config.Chaz.GrantID, name: "Chaz", client: chaz},
	}
	if !config.OwnerOnly {
		dot, err := ircrelay.NewClient(config.Address, config.ServerName, []byte(config.CACertPEM), "CogDot", config.CogDot.Password)
		if err != nil {
			return nil, bad
		}
		seats[stageOAuthDotClient] = stageIRCSeat{grantID: config.CogDot.GrantID, name: "CogDot", client: dot}
	}
	links, err := loadStageIRCLinkSeats(config)
	if err != nil {
		return nil, bad
	}
	return &stageIRC{journal: ircrelay.LocalJournal{Dir: config.JournalDir}, seats: seats, links: links}, nil
}

// authorize is the seat the caller holds. Which channels that seat may read,
// enter or write is the IRC server's decision, made on the seat's own account.
func (s *stageIRC) authorize(ctx context.Context) (stageIRCSeat, bool) {
	// The typed grant is installed by the native OAuth door, not supplied in
	// tool arguments. It is stable across token refreshes, not grant rotation.
	if s == nil {
		return stageIRCSeat{}, false
	}
	if key := stageKeyScopeFromContext(ctx); key != nil {
		return s.authorizeLink(key)
	}
	p, ok := stageOAuthGrantFromContext(ctx)
	seat, found := s.seats[p.ClientID]
	return seat, ok && found && p.GrantID == seat.grantID
}

type ircSyncInput struct {
	Channel string `json:"channel" jsonschema:"A channel (#name), or a nick for your direct messages with that person"`
	Cursor  string `json:"cursor,omitempty" jsonschema:"The cursor of your last read, for only what came after it; omit to read the latest window"`
	Before  string `json:"before,omitempty" jsonschema:"The before of an earlier read, for the page of older messages before it; not with cursor or wait_s"`
	WaitS   int    `json:"wait_s,omitempty" jsonschema:"With nothing new, hold the call up to this many seconds (at most 25) until a message arrives"`
}

type ircSyncOutput struct {
	ircrelay.History
	Account string `json:"account"`
}

type ircSendInput struct {
	Channel   string `json:"channel" jsonschema:"A channel (#name) you are in, or a nick to send that person a direct message"`
	RequestID string `json:"request_id" jsonschema:"Stable unique ID for this submit; never mint a new ID to retry an unknown outcome"`
	Text      string `json:"text" jsonschema:"Plain chat text, up to 320 UTF-8 bytes"`
	Action    bool   `json:"action,omitempty" jsonschema:"Send it as an action (/me)"`
}

type ircSendOutput struct {
	RequestID    string         `json:"request_id"`
	Account      string         `json:"account"`
	State        ircrelay.State `json:"state"`
	IRCMessageID string         `json:"irc_message_id,omitempty"`
	Reason       string         `json:"reason,omitempty"`
}

func (s *stageIRC) sync(ctx context.Context, _ *mcp.CallToolRequest, in ircSyncInput) (*mcp.CallToolResult, ircSyncOutput, error) {
	seat, ok := s.authorize(ctx)
	if !ok {
		return nil, ircSyncOutput{}, ircrelay.ErrDenied
	}
	return s.syncSeat(ctx, seat, in)
}

func (s *stageIRC) syncSeat(ctx context.Context, seat stageIRCSeat, in ircSyncInput) (*mcp.CallToolResult, ircSyncOutput, error) {
	history, err := seat.client.Sync(ctx, ircrelay.SyncRequest{Target: in.Channel, After: in.Cursor, Before: in.Before,
		Wait: time.Duration(in.WaitS) * time.Second})
	if err != nil {
		return nil, ircSyncOutput{}, stageIRCError(err, "private IRC history unavailable")
	}
	return nil, ircSyncOutput{History: history, Account: seat.name}, nil
}

func (s *stageIRC) send(ctx context.Context, _ *mcp.CallToolRequest, in ircSendInput) (*mcp.CallToolResult, ircSendOutput, error) {
	seat, ok := s.authorize(ctx)
	if !ok {
		return nil, ircSendOutput{}, ircrelay.ErrDenied
	}
	return s.sendSeat(ctx, seat, in, func() bool {
		current, ok := s.authorize(ctx)
		return ok && current.grantID == seat.grantID
	})
}

func (s *stageIRC) sendSeat(ctx context.Context, seat stageIRCSeat, in ircSendInput, authorize func() bool) (*mcp.CallToolResult, ircSendOutput, error) {
	who := ircrelay.Identity{Principal: oauthActor, Seat: seat.name}
	if seat.principal != "" {
		who.Principal = seat.principal
	}
	relay := ircrelay.Relay{Channel: in.Channel, Action: in.Action, Journal: s.journal, Transport: seat.client,
		MaySend: func(_ context.Context, actor ircrelay.Identity, channel string) bool {
			return actor == who && channel == in.Channel && authorize()
		},
	}
	receipt, err := relay.Send(ctx, who, in.Channel, in.RequestID, in.Text)
	if err != nil {
		if errors.Is(err, ircrelay.ErrInvalid) || errors.Is(err, ircrelay.ErrDenied) || errors.Is(err, ircrelay.ErrConflict) {
			return nil, ircSendOutput{}, err
		}
		return nil, ircSendOutput{}, errors.New("private IRC send unavailable; do not retry with a new request ID")
	}
	return nil, ircSendOutput{RequestID: receipt.RequestID, Account: seat.name,
		State: receipt.State, IRCMessageID: receipt.IRCMessageID, Reason: receipt.Reason}, nil
}

func (m *MCPServer) registerStageIRCTools() {
	if path := os.Getenv("COG_STAGE_IRC_CONFIG"); path != "" {
		var err error
		m.stageIRC, err = loadStageIRC(path)
		if err != nil {
			slog.Warn("private Stage IRC disabled: configuration invalid")
		}
	}
	m.addStageIRCTools()
}
