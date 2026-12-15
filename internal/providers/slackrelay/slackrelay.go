// Package slackrelay is the kernel's Slack plane: a Socket Mode listener that
// records what arrives in the declared Slack channels, and a poster that
// records what the kernel sends before it sends it.
//
// Slack is a projection surface, never the record. Every inbound event
// becomes an observation in the kernel ledger, tagged with its plane
// ("slack") and its sender, and only then is it acknowledged to Slack; every
// outbound post is written to the ledger before chat.postMessage is called.
// When Slack and the ledger disagree, the ledger wins. A post's "seat" is a
// claim; only a post from the declared bot user is marked verified.
//
// INTERIM(declared-observables): this plane is registered through the
// reconcile provider registry and declared in .cog/config/slack-relay.yaml
// because the declared-observables layer has no kernel code yet. When it
// lands, the plane moves there and every INTERIM(declared-observables)
// marker is removed. Spec: the declared-observables spec
// (.cog/conf/spec/rfc/declared-observables.cog.md in the workspace); this
// plane's own design: docs/rfc-drafts/relay-planes-slack-and-mail.md.
package slackrelay

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/myrgic/cogos/internal/providers/vaultitem"
	"github.com/myrgic/cogos/pkg/substrate/reconcile"
	"gopkg.in/yaml.v3"
)

// Type is the resource type identifier registered with pkg/reconcile.
const Type = "slack-relay"

// Secret env vars, rendered from the vault into the kernel's environment at
// service start (the same path as COGOS_STAGE_REFS_HMAC_KEY). Each is read
// once and then unset, so child processes and agents never inherit it.
const (
	BotTokenEnv       = "COGOS_SLACK_BOT_TOKEN"
	BotTokenVaultItem = "slack/myrgic/cog-bot"
	AppTokenEnv       = "COGOS_SLACK_APP_TOKEN"
	AppTokenVaultItem = "slack/myrgic/cog-socket"
)

// BusSlackRelay is the bus every Slack-plane event is appended to.
const BusSlackRelay = "bus_slack_relay"

// Ledger and bus event types. Inbound observations are ".received"; the
// outbound path writes ".sending" before the call and ".sent" or ".failed"
// after it.
const (
	EventMessageReceived  = "slack.message.received"
	EventReactionReceived = "slack.reaction.received"
	EventActionReceived   = "slack.action.received"
	EventMessageSending   = "slack.message.sending"
	EventMessageSent      = "slack.message.sent"
	EventMessageFailed    = "slack.message.failed"
	EventListenerState    = "slack.listener.state"
)

// INTERIM(declared-observables): registered as a reconcile provider until
// the plane is declared as an observable. Spec: the declared-observables
// spec (.cog/conf/spec/rfc/declared-observables.cog.md in the workspace);
// design: docs/rfc-drafts/relay-planes-slack-and-mail.md.
func init() {
	reconcile.RegisterProvider(Type, NewProvider())
}

// Config is the declared shape of .cog/config/slack-relay.yaml.
//
// INTERIM(declared-observables): this file is the plane's declaration until
// declared observables have a schema of their own. Spec: the
// declared-observables spec (.cog/conf/spec/rfc/declared-observables.cog.md
// in the workspace); design: docs/rfc-drafts/relay-planes-slack-and-mail.md.
type Config struct {
	// Enabled is true only when the file was found; an absent file leaves
	// the plane Suspended rather than failing the reconcile cycle.
	Enabled bool `yaml:"-"`

	TeamID    string `yaml:"team_id"`
	BotUserID string `yaml:"bot_user_id"`
	// Channels maps a short name ("relay", "beats", "alerts") to a channel
	// id. Only these channels are observed or posted to.
	Channels map[string]string `yaml:"channels"`
	// MaxTextBytes caps one outbound post. Default 3000.
	MaxTextBytes int `yaml:"max_text_bytes"`
	// PostsPerMinute caps outbound posts across all channels. Default 20.
	PostsPerMinute int `yaml:"posts_per_minute"`
	// BotTokenItem and AppTokenItem name the vault items that hold the
	// tokens, read when the environment does not supply them. Both must
	// be under slack/ (fixed in code, see vaultPrefix).
	BotTokenItem string `yaml:"bot_token_item"`
	AppTokenItem string `yaml:"app_token_item"`
}

func (c *Config) maxTextBytes() int {
	if c.MaxTextBytes > 0 {
		return c.MaxTextBytes
	}
	return 3000
}

func (c *Config) postsPerMinute() int {
	if c.PostsPerMinute > 0 {
		return c.PostsPerMinute
	}
	return 20
}

// channelName returns the declared short name for a channel id.
func (c *Config) channelName(id string) (string, bool) {
	for name, cid := range c.Channels {
		if cid == id {
			return name, true
		}
	}
	return "", false
}

// resolveChannel accepts a declared short name or a declared channel id.
func (c *Config) resolveChannel(ref string) (id, name string, err error) {
	if cid, ok := c.Channels[ref]; ok && cid != "" {
		return cid, ref, nil
	}
	if n, ok := c.channelName(ref); ok {
		return ref, n, nil
	}
	return "", "", fmt.Errorf("channel %q is not declared in slack-relay.yaml", ref)
}

func configPath(root string) string {
	return filepath.Join(root, ".cog", "config", "slack-relay.yaml")
}

// EventSink is the kernel event seam, the same shape as marginbridge's, so
// this leaf package stays out of internal/engine (ADR-085). Production wiring
// is installed by internal/providers/all.
type EventSink interface {
	EmitLedgerEvent(eventType string, data map[string]interface{}) error
	EmitBusEvent(busID, eventType, from string, payload map[string]interface{}) error
}

// secrets holds the two tokens. Each comes from the environment, read once
// at construction, or failing that from the plane's own vault item.
type secrets struct {
	once     sync.Once
	mu       sync.RWMutex
	botToken string
	appToken string
	// nextTry throttles vault reads after a failure.
	nextTry time.Time
	// filling is set while a vault read runs, so reads never overlap.
	filling bool
}

func (s *secrets) load() {
	s.once.Do(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.botToken = takeEnv(BotTokenEnv)
		s.appToken = takeEnv(AppTokenEnv)
	})
}

func (s *secrets) bot() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.botToken
}

func (s *secrets) app() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.appToken
}

// vaultPrefix is the only part of the vault this plane may read. It is fixed
// here, not in the yaml, so the yaml cannot name another plane's secret.
const vaultPrefix = "slack/"

// vaultRetry spaces vault reads after a failure; the reconcile tick is 30s.
const vaultRetry = 2 * time.Minute

// fillFromVault reads any token the environment did not supply from the
// item the yaml names. A failure leaves the plane without that token (it
// fails closed) and is retried on a later call after vaultRetry.
//
// The vault CLI is a subprocess that can take seconds, so no lock is held
// while it runs: the plan is made under the lock, the reads run without it,
// and the results are stored under it again. Only one fill runs at a time;
// a caller that finds one running goes on without waiting for it. The read
// is detached from the caller's cancellation, so a client that hangs up
// does not count as a vault failure.
func (p *Provider) fillFromVault(ctx context.Context, cfg *Config) {
	if cfg == nil || !cfg.Enabled {
		return
	}
	p.mu.Lock()
	read := p.vault
	p.mu.Unlock()
	if read == nil {
		return
	}
	s := p.sec
	now := p.now()
	s.mu.Lock()
	if s.filling || now.Before(s.nextTry) {
		s.mu.Unlock()
		return
	}
	var wantBot, wantApp string
	if cfg.BotTokenItem != "" && s.botToken == "" {
		wantBot = cfg.BotTokenItem
	}
	if cfg.AppTokenItem != "" && s.appToken == "" {
		wantApp = cfg.AppTokenItem
	}
	if wantBot == "" && wantApp == "" {
		s.mu.Unlock()
		return
	}
	s.filling = true
	s.mu.Unlock()

	ctx = context.WithoutCancel(ctx)
	failed := false
	get := func(item string) string {
		if item == "" {
			return ""
		}
		v, err := read(ctx, item)
		if err != nil {
			failed = true
			slog.Warn("slack-relay: vault read failed; plane stays without this token", "item", item, "err", err)
			return ""
		}
		return v
	}
	bot, app := get(wantBot), get(wantApp)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.filling = false
	if bot != "" && s.botToken == "" {
		s.botToken = bot
	}
	if app != "" && s.appToken == "" {
		s.appToken = app
	}
	if failed {
		s.nextTry = now.Add(vaultRetry)
	}
}

func takeEnv(name string) string {
	v, ok := os.LookupEnv(name)
	if !ok {
		return ""
	}
	_ = os.Unsetenv(name)
	return strings.TrimSpace(v)
}

// Provider implements reconcile.Reconcilable for the Slack plane and owns
// the listener goroutine and the outbound poster.
type Provider struct {
	mu     sync.Mutex
	root   string
	config *Config
	sink   EventSink
	api    *apiClient
	sec    *secrets

	auth        authInfo
	authErr     string
	authChecked time.Time

	listener *listener
	recent   *recentIDs
	replay   *replayState
	// msgMu serializes "seen? record, note" for messages, so a live event
	// and a gap-fill page carrying the same message record it once.
	msgMu sync.Mutex
	// caller names who asked for an outbound post, from the request's
	// verified grant. Installed by internal/providers/all.
	caller func(*http.Request) map[string]string
	// vault reads the plane's own items; set per root in LoadConfig.
	vault vaultitem.Reader
	// records reads the plane's own past records back from the kernel's
	// record, to rebuild the replay state at start. Installed by
	// internal/providers/all.
	records RecordReader
	posts   *rateWindow
	now     func() time.Time
}

// NewProvider returns a Provider with production defaults.
//
// The tokens are read from the environment and unset here, at construction,
// which for the registered provider is package init: before main runs and
// before the kernel starts any child process. (Unsetenv cannot clear the
// process's initial /proc/<pid>/environ, which only the same user can read.)
func NewProvider() *Provider {
	p := &Provider{
		api:    newAPIClient(),
		sec:    &secrets{},
		recent: newRecentIDs(1024),
		posts:  &rateWindow{},
		now:    time.Now,
	}
	p.sec.load()
	return p
}

// RecordReader returns the data of the kernel's records of one event type
// since a time, at most limit of them.
type RecordReader func(eventType string, since time.Time, limit int) ([]map[string]interface{}, error)

// SetRecordReader installs how the plane reads its own records back.
func (p *Provider) SetRecordReader(f RecordReader) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.records = f
}

// SetCallerResolver installs how a post request names its caller. The
// resolver must read only verified request state (the grant the kernel's
// gate checked), never a caller-supplied field.
func (p *Provider) SetCallerResolver(f func(*http.Request) map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.caller = f
}

// SetEventSink installs the kernel event path. Without it the plane records
// nothing, so it also posts nothing and acknowledges nothing.
func (p *Provider) SetEventSink(sink EventSink) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sink = sink
}

func (p *Provider) currentSink() EventSink {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sink
}

func (p *Provider) currentConfig() *Config {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.config
}

// Type implements reconcile.Reconcilable.
func (p *Provider) Type() string { return Type }

// LoadConfig implements reconcile.Reconcilable.
func (p *Provider) LoadConfig(root string) (any, error) {
	cfg := &Config{}
	data, err := os.ReadFile(configPath(root))
	switch {
	case os.IsNotExist(err):
	case err != nil:
		return nil, fmt.Errorf("slack-relay: read config: %w", err)
	default:
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("slack-relay: parse config: %w", err)
		}
		cfg.Enabled = true
		for _, item := range []string{cfg.BotTokenItem, cfg.AppTokenItem} {
			if item == "" {
				continue
			}
			if err := vaultitem.Check(item, vaultPrefix); err != nil {
				return nil, fmt.Errorf("slack-relay: %w", err)
			}
		}
	}
	p.mu.Lock()
	if p.replay == nil || p.root != root {
		p.replay = newReplayState(root)
	}
	if p.vault == nil || p.root != root {
		p.vault = vaultitem.CLI(root, vaultPrefix)
	}
	p.root, p.config = root, cfg
	p.mu.Unlock()
	return cfg, nil
}

// live is FetchLive's snapshot.
type live struct {
	TeamID    string `json:"team_id,omitempty"`
	BotUserID string `json:"bot_user_id,omitempty"`
	AuthError string `json:"auth_error,omitempty"`
	Listener  string `json:"listener"`
}

// authRecheck bounds auth.test calls; the reconcile daemon ticks every 30s.
const authRecheck = 10 * time.Minute

// FetchLive checks the bot identity and makes sure the listener is running.
func (p *Provider) FetchLive(ctx context.Context, config any) (any, error) {
	cfg, _ := config.(*Config)
	if cfg == nil || !cfg.Enabled {
		return &live{Listener: "disabled"}, nil
	}
	p.sec.load()
	p.fillFromVault(ctx, cfg)
	p.mu.Lock()
	due := p.now().Sub(p.authChecked) >= authRecheck
	p.mu.Unlock()
	if bot := p.sec.bot(); due && bot != "" {
		info, err := p.api.authTest(ctx, bot)
		p.mu.Lock()
		p.authChecked = p.now()
		if err != nil {
			p.authErr = err.Error()
		} else {
			p.auth, p.authErr = info, ""
		}
		p.mu.Unlock()
	}
	p.ensureListener()
	p.mu.Lock()
	defer p.mu.Unlock()
	l := &live{TeamID: p.auth.TeamID, BotUserID: p.auth.UserID, AuthError: p.authErr, Listener: p.listenerStateLocked()}
	if p.sec.bot() == "" {
		l.AuthError = BotTokenEnv + " not set and no bot_token_item could be read"
	}
	return l, nil
}

// ComputePlan never mutates Slack; it only reports where the declared bot
// identity and the live one differ.
func (p *Provider) ComputePlan(config any, liveState any, _ *reconcile.State) (*reconcile.Plan, error) {
	plan := &reconcile.Plan{ResourceType: Type, GeneratedAt: time.Now().UTC().Format(time.RFC3339), Actions: []reconcile.Action{}}
	cfg, _ := config.(*Config)
	l, _ := liveState.(*live)
	if cfg == nil || !cfg.Enabled || l == nil {
		return plan, nil
	}
	if l.AuthError != "" {
		plan.Warnings = append(plan.Warnings, "slack bot identity unchecked: "+l.AuthError)
	}
	if l.BotUserID != "" && cfg.BotUserID != "" && l.BotUserID != cfg.BotUserID {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("bot user is %s, declared %s", l.BotUserID, cfg.BotUserID))
	}
	if l.TeamID != "" && cfg.TeamID != "" && l.TeamID != cfg.TeamID {
		plan.Warnings = append(plan.Warnings, fmt.Sprintf("team is %s, declared %s", l.TeamID, cfg.TeamID))
	}
	return plan, nil
}

// ApplyPlan has nothing to apply: the plane observes and posts on demand.
func (p *Provider) ApplyPlan(context.Context, *reconcile.Plan) ([]reconcile.Result, error) {
	return nil, nil
}

// BuildState records the bot identity and listener state.
func (p *Provider) BuildState(config any, liveState any, existing *reconcile.State) (*reconcile.State, error) {
	st := existing
	if st == nil {
		st = reconcile.NewState(Type)
	}
	st.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
	l, _ := liveState.(*live)
	if l == nil {
		return st, nil
	}
	st.Resources = []reconcile.Resource{{
		Address:       "slack-relay:bot",
		Type:          Type,
		Mode:          reconcile.ModeData,
		ExternalID:    l.BotUserID,
		Name:          "bot",
		Attributes:    map[string]any{"team_id": l.TeamID, "listener": l.Listener},
		LastRefreshed: st.GeneratedAt,
	}}
	return st, nil
}

// Health implements reconcile.Reconcilable without I/O.
func (p *Provider) Health() reconcile.ResourceStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.config == nil || !p.config.Enabled {
		return reconcile.NewResourceStatus(reconcile.SyncStatusUnknown, reconcile.HealthSuspended)
	}
	state := p.listenerStateLocked()
	switch {
	case p.authErr != "":
		s := reconcile.NewResourceStatus(reconcile.SyncStatusUnknown, reconcile.HealthDegraded)
		s.Message = p.authErr
		return s
	case state == "connected":
		return reconcile.NewResourceStatus(reconcile.SyncStatusSynced, reconcile.HealthHealthy)
	default:
		s := reconcile.NewResourceStatus(reconcile.SyncStatusUnknown, reconcile.HealthProgressing)
		s.Message = "listener " + state
		return s
	}
}

func (p *Provider) listenerStateLocked() string {
	if p.listener == nil {
		if p.sec.app() == "" {
			return "no-app-token"
		}
		return "stopped"
	}
	return p.listener.state()
}

// ensureListener starts the Socket Mode loop once, when the app token is
// present. It runs for the life of the process.
func (p *Provider) ensureListener() {
	p.seedReplay()
	p.mu.Lock()
	defer p.mu.Unlock()
	app := p.sec.app()
	if p.listener != nil || app == "" {
		return
	}
	p.listener = newListener(p.api, app, p.handleFrame, p.recordListenerState)
	p.listener.onHello = p.beginGapFill
	p.listener.onConnect = p.gapFill
	go p.listener.run(context.Background())
}

// emit writes one event to the ledger and the plane's bus. The ledger write
// is the record; a bus failure after it is logged by the caller, not fatal.
func (p *Provider) emit(eventType string, data map[string]interface{}) error {
	sink := p.currentSink()
	if sink == nil {
		return fmt.Errorf("slack-relay: no kernel event sink")
	}
	data["plane"] = "slack"
	if err := sink.EmitLedgerEvent(eventType, data); err != nil {
		return err
	}
	_ = sink.EmitBusEvent(BusSlackRelay, eventType, Type, data)
	return nil
}

func (p *Provider) recordListenerState(state, detail string) {
	_ = p.emit(EventListenerState, map[string]interface{}{"state": state, "detail": detail})
}
