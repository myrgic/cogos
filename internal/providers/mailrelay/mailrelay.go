// Package mailrelay is the kernel's mail plane: an SMTP sender that records
// what the kernel mails before it mails it. It is how the kernel wakes a seat
// whose only way in is an inbox (Cog Dot), from the kernel's own sending
// account rather than from a person's mailbox.
//
// Mail is a projection surface, never the record. Every send is written to
// the kernel ledger as mail.message.sending before the SMTP call, and as
// mail.message.sent or mail.message.failed after it. If the first record
// fails, nothing is sent. Only declared recipients can be mailed.
//
// INTERIM(declared-observables): this plane is registered through the
// reconcile provider registry and declared in .cog/config/mail-relay.yaml
// because the declared-observables layer has no kernel code yet. When it
// lands, the plane moves there and every INTERIM(declared-observables)
// marker is removed. Spec: the declared-observables spec
// (.cog/conf/spec/rfc/declared-observables.cog.md in the workspace); this
// plane's own design: docs/rfc-drafts/relay-planes-slack-and-mail.md.
package mailrelay

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/mail"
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
const Type = "mail-relay"

// PasswordEnv carries the sending account's app password, rendered from the
// vault into the kernel's environment at service start. It is read once and
// then unset, so child processes and agents never inherit it.
const (
	PasswordEnv       = "COGOS_MAIL_APP_PASSWORD"
	PasswordVaultItem = "cog-gmail-app-password"
)

// BusMailRelay is the bus every mail-plane event is appended to.
const BusMailRelay = "bus_mail_relay"

// Ledger and bus event types.
const (
	EventMessageSending = "mail.message.sending"
	EventMessageSent    = "mail.message.sent"
	EventMessageFailed  = "mail.message.failed"
)

// INTERIM(declared-observables): registered as a reconcile provider until the
// declared-observables layer exists. Spec: the declared-observables spec
// (.cog/conf/spec/rfc/declared-observables.cog.md in the workspace);
// design: docs/rfc-drafts/relay-planes-slack-and-mail.md.
func init() {
	reconcile.RegisterProvider(Type, NewProvider())
}

// Config is the declared shape of .cog/config/mail-relay.yaml.
//
// INTERIM(declared-observables): this file is the plane's declaration until
// the declared-observables layer gives it a home. Spec: the
// declared-observables spec (.cog/conf/spec/rfc/declared-observables.cog.md
// in the workspace); design: docs/rfc-drafts/relay-planes-slack-and-mail.md.
type Config struct {
	// Enabled is true only when the file was found; an absent file leaves
	// the plane Suspended.
	Enabled bool `yaml:"-"`

	// From is the sending account, which is also the SMTP user.
	From string `yaml:"from"`
	// FromName is the display name on outgoing mail. Optional.
	FromName string `yaml:"from_name"`
	// Host and Port name an implicit-TLS SMTP server. Defaults
	// smtp.gmail.com and 465.
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
	// Recipients maps a short name ("dot") to an address. Only these
	// addresses can be mailed.
	Recipients map[string]string `yaml:"recipients"`
	// MaxBodyBytes caps one message body. Default 20000.
	MaxBodyBytes int `yaml:"max_body_bytes"`
	// SendsPerHour caps outbound mail across all recipients. Default 30.
	SendsPerHour int `yaml:"sends_per_hour"`
	// PasswordItem names the vault item holding the app password, read
	// when the environment does not supply it. It must start with
	// cog-gmail- (fixed in code, see vaultPrefix).
	PasswordItem string `yaml:"password_item"`
}

func (c *Config) host() string {
	if c.Host != "" {
		return c.Host
	}
	return "smtp.gmail.com"
}

func (c *Config) port() int {
	if c.Port > 0 {
		return c.Port
	}
	return 465
}

func (c *Config) maxBodyBytes() int {
	if c.MaxBodyBytes > 0 {
		return c.MaxBodyBytes
	}
	return 20000
}

func (c *Config) sendsPerHour() int {
	if c.SendsPerHour > 0 {
		return c.SendsPerHour
	}
	return 30
}

// resolveRecipient accepts a declared short name or a declared address,
// compared case-insensitively, and returns the declared address.
func (c *Config) resolveRecipient(ref string) (addr, name string, err error) {
	ref = strings.TrimSpace(ref)
	if a, ok := c.Recipients[ref]; ok && a != "" {
		return a, ref, nil
	}
	parsed, perr := mail.ParseAddress(ref)
	if perr == nil {
		for n, a := range c.Recipients {
			if strings.EqualFold(a, parsed.Address) {
				return a, n, nil
			}
		}
	}
	return "", "", fmt.Errorf("recipient %q is not declared in mail-relay.yaml", ref)
}

func configPath(root string) string {
	return filepath.Join(root, ".cog", "config", "mail-relay.yaml")
}

// EventSink is the kernel event seam, the same shape as marginbridge's and
// slackrelay's. Production wiring is installed by internal/providers/all.
type EventSink interface {
	EmitLedgerEvent(eventType string, data map[string]interface{}) error
	EmitBusEvent(busID, eventType, from string, payload map[string]interface{}) error
}

// secret holds the app password. It comes from the environment, read once
// at construction, or failing that from the plane's own vault item.
type secret struct {
	once     sync.Once
	mu       sync.RWMutex
	password string
	// nextTry throttles vault reads after a failure.
	nextTry time.Time
	// filling is set while a vault read runs, so reads never overlap.
	filling bool
}

func (s *secret) load() {
	s.once.Do(func() {
		v, ok := os.LookupEnv(PasswordEnv)
		if !ok {
			return
		}
		_ = os.Unsetenv(PasswordEnv)
		s.mu.Lock()
		s.password = strings.TrimSpace(v)
		s.mu.Unlock()
	})
}

func (s *secret) get() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.password
}

// vaultPrefix is the only part of the vault this plane may read. It is fixed
// here, not in the yaml, so the yaml cannot name another plane's secret.
const vaultPrefix = "cog-gmail-"

// vaultRetry spaces vault reads after a failure.
const vaultRetry = 2 * time.Minute

// fillFromVault reads the password from the item the yaml names when the
// environment did not supply it. A failure leaves the plane unable to send
// (it fails closed) and is retried on a later call after vaultRetry.
func (p *Provider) fillFromVault(ctx context.Context, cfg *Config) {
	if cfg == nil || !cfg.Enabled || cfg.PasswordItem == "" {
		return
	}
	p.mu.Lock()
	read := p.vault
	p.mu.Unlock()
	if read == nil {
		return
	}
	// No lock is held while the vault CLI runs; one read at a time; the
	// read is detached from the caller's cancellation (see slack-relay).
	s := p.sec
	now := p.now()
	s.mu.Lock()
	if s.password != "" || s.filling || now.Before(s.nextTry) {
		s.mu.Unlock()
		return
	}
	s.filling = true
	s.mu.Unlock()

	v, err := read(context.WithoutCancel(ctx), cfg.PasswordItem)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.filling = false
	if err != nil {
		s.nextTry = now.Add(vaultRetry)
		slog.Warn("mail-relay: vault read failed; plane cannot send", "item", cfg.PasswordItem, "err", err)
		return
	}
	if s.password == "" {
		s.password = v
	}
}

// Provider implements reconcile.Reconcilable for the mail plane and owns the
// sender.
type Provider struct {
	mu     sync.Mutex
	config *Config
	sink   EventSink
	sec    *secret
	sender sender
	sends  *rateWindow
	now    func() time.Time
	// caller names who asked for a send, from the request's verified grant.
	// Installed by internal/providers/all.
	caller func(*http.Request) map[string]string
	// root and vault: the workspace and the reader for the plane's own
	// vault item, set in LoadConfig.
	root  string
	vault vaultitem.Reader
}

// NewProvider returns a Provider with production defaults.
//
// The password is read from the environment and unset here, at construction,
// which for the registered provider is package init: before main runs and
// before the kernel starts any child process. Reading it once here also means
// later reads (Health, Send) see a value that never changes.
func NewProvider() *Provider {
	p := &Provider{
		sec:    &secret{},
		sender: &smtpSender{},
		sends:  &rateWindow{window: time.Hour},
		now:    time.Now,
	}
	p.sec.load()
	return p
}

// SetCallerResolver installs how a send request names its caller. The
// resolver must read only verified request state (the grant the kernel's
// gate checked), never a caller-supplied field.
func (p *Provider) SetCallerResolver(f func(*http.Request) map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.caller = f
}

// SetEventSink installs the kernel event path. Without it the plane records
// nothing, so it also sends nothing.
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
		return nil, fmt.Errorf("mail-relay: read config: %w", err)
	default:
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("mail-relay: parse config: %w", err)
		}
		if _, err := mail.ParseAddress(cfg.From); err != nil {
			return nil, fmt.Errorf("mail-relay: from %q: %w", cfg.From, err)
		}
		for n, a := range cfg.Recipients {
			if _, err := mail.ParseAddress(a); err != nil {
				return nil, fmt.Errorf("mail-relay: recipient %s %q: %w", n, a, err)
			}
		}
		if cfg.PasswordItem != "" {
			if err := vaultitem.Check(cfg.PasswordItem, vaultPrefix); err != nil {
				return nil, fmt.Errorf("mail-relay: %w", err)
			}
		}
		cfg.Enabled = true
	}
	p.mu.Lock()
	if p.vault == nil || p.root != root {
		p.vault = vaultitem.CLI(root, vaultPrefix)
	}
	p.root, p.config = root, cfg
	p.mu.Unlock()
	return cfg, nil
}

type live struct {
	From        string `json:"from,omitempty"`
	Recipients  int    `json:"recipients"`
	HasPassword bool   `json:"has_password"`
}

// FetchLive does no network I/O: logging in to SMTP every reconcile tick
// would trip the provider's abuse limits. It reports what is declared and
// whether the password arrived.
func (p *Provider) FetchLive(ctx context.Context, config any) (any, error) {
	cfg, _ := config.(*Config)
	if cfg == nil || !cfg.Enabled {
		return &live{}, nil
	}
	p.sec.load()
	p.fillFromVault(ctx, cfg)
	return &live{From: cfg.From, Recipients: len(cfg.Recipients), HasPassword: p.sec.get() != ""}, nil
}

// ComputePlan never sends; it only warns when the password is missing.
func (p *Provider) ComputePlan(config any, liveState any, _ *reconcile.State) (*reconcile.Plan, error) {
	plan := &reconcile.Plan{ResourceType: Type, GeneratedAt: time.Now().UTC().Format(time.RFC3339), Actions: []reconcile.Action{}}
	cfg, _ := config.(*Config)
	l, _ := liveState.(*live)
	if cfg != nil && cfg.Enabled && l != nil && !l.HasPassword {
		plan.Warnings = append(plan.Warnings, PasswordEnv+" is not set and password_item could not be read; mail relay cannot send")
	}
	return plan, nil
}

// ApplyPlan has nothing to apply: the plane sends on demand.
func (p *Provider) ApplyPlan(context.Context, *reconcile.Plan) ([]reconcile.Result, error) {
	return nil, nil
}

// BuildState records the sending account.
func (p *Provider) BuildState(_ any, liveState any, existing *reconcile.State) (*reconcile.State, error) {
	st := existing
	if st == nil {
		st = reconcile.NewState(Type)
	}
	st.GeneratedAt = time.Now().UTC().Format(time.RFC3339)
	l, _ := liveState.(*live)
	if l == nil || l.From == "" {
		return st, nil
	}
	st.Resources = []reconcile.Resource{{
		Address:       "mail-relay:sender",
		Type:          Type,
		Mode:          reconcile.ModeData,
		ExternalID:    l.From,
		Name:          "sender",
		Attributes:    map[string]any{"recipients": l.Recipients, "has_password": l.HasPassword},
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
	if p.sec.get() == "" {
		s := reconcile.NewResourceStatus(reconcile.SyncStatusUnknown, reconcile.HealthDegraded)
		s.Message = PasswordEnv + " not set"
		return s
	}
	return reconcile.NewResourceStatus(reconcile.SyncStatusSynced, reconcile.HealthHealthy)
}

// emit writes one event to the ledger and the plane's bus. The ledger write
// is the record; a bus failure after it is not fatal.
func (p *Provider) emit(eventType string, data map[string]interface{}) error {
	sink := p.currentSink()
	if sink == nil {
		return fmt.Errorf("mail-relay: no kernel event sink")
	}
	data["plane"] = "mail"
	if err := sink.EmitLedgerEvent(eventType, data); err != nil {
		return err
	}
	_ = sink.EmitBusEvent(BusMailRelay, eventType, Type, data)
	return nil
}

// rateWindow is a sliding window over the last window duration. Each slot
// carries its own id, so a send that gives its slot back removes its own.
type rateWindow struct {
	mu     sync.Mutex
	window time.Duration
	next   uint64
	slots  []rateSlot
}

type rateSlot struct {
	at time.Time
	id uint64
}

// allow takes a slot if fewer than limit were taken in the window, and
// returns its id (never 0) for release.
func (r *rateWindow) allow(now time.Time, limit int) (uint64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cutoff := now.Add(-r.window)
	kept := r.slots[:0]
	for _, s := range r.slots {
		if s.at.After(cutoff) {
			kept = append(kept, s)
		}
	}
	r.slots = kept
	if len(r.slots) >= limit {
		return 0, false
	}
	r.next++
	r.slots = append(r.slots, rateSlot{at: now, id: r.next})
	return r.next, true
}

// release hands back the slot allow returned, for a send that never
// reached SMTP.
func (r *rateWindow) release(id uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, s := range r.slots {
		if s.id == id {
			r.slots = append(r.slots[:i], r.slots[i+1:]...)
			return
		}
	}
}
