// serve_stage_ui_listeners.go — more than one stage_ui listener at a time
// (amendment two-tracks §5.11: the second hostname, stage-next).
//
// The primary listener is still the `stage_ui:` block, read and started
// exactly as before (serve_stage_ui.go). A kernel.yaml that has no
// `stage_ui_listeners:` key runs exactly what it ran before. The list adds
// listeners beside it:
//
//	stage_ui:                         # unchanged: :7873 proxying to Python
//	  addr: 127.0.0.1:7873
//	  public_host: stage.myrgic.com
//	stage_ui_listeners:
//	  - name: stage-next              # required, unique, [a-z0-9-]
//	    addr: 127.0.0.1:7874          # required, loopback
//	    public_host: stage-next.myrgic.com
//	    upstream: none                # required: a URL or none
//	    owned_prefixes: [/mcp, /mcp-connector]
//	    connector_auth: enforce
//
// An entry takes every stage_ui key except supervise, plus name. Its rules:
//
//   - upstream must be written. An empty upstream means the Python Stage
//     (DefaultStageUIUpstream) on the primary block, which is the trap review
//     7 of the amendment found; an added listener must say which it means.
//   - supervise is refused. The supervisor keeps the ONE Python process
//     alive and belongs to the primary block; two would fight over it.
//   - A bad entry is logged and skipped. The other entries and the primary
//     still start: like the primary, a listener never stops the kernel.
//   - owned_prefixes is fixed at start. POST /v1/stage-ui/reload reloads the
//     primary listener's list only.
//
// What each listener has of its own, and what is shared:
//
//	own     the handler, guard, route tally (GET /v1/stage-ui/stats on its
//	        own addr), and the proxy and key_probe counts of the G3-P
//	        counter. Traffic on one listener never moves another's.
//	shared  oauth_notify and supervisor_health (the Server counter; see
//	        serve_stage_ui_upstream_counter.go for why those are not a
//	        listener's), the share-link store, the OAuth store, the kernel
//	        route mux, and the key-guess lockout table (one guessing budget
//	        per IP across every hostname: the keys are the same keys).
//
// Each entry is started and stopped on its own (startStageUIListener,
// stopStageUIListener). Stopping one closes only its socket; its counter is
// kept, so a restart of the entry does not reset a G3-P reading.
//
// What a listener under upstream: none proves, and what it does not. It
// proves the PROXY path to Python is gone on that listener: no proxy and no
// key probe are built, and its proxy/key_probe counts stay 0. It does not
// prove OAuth independence: an OAuth authorization still POSTs the consent
// notice to oauth.stage_notify_url (Python by default), and that count is
// the shared oauth_notify, which a none listener's body shows unchanged. The
// key door and the guest connector are the independence checks (§5.11).
// The kernel has no native guest door yet: /mcp-connector/guest is skipped by
// connector_auth and, under none, answers 404 unless a kernel route is
// registered for it. So guest independence is provable today only at the
// credential level (ShareLinkStore.ResolveConnector), not as a native guest
// tools/list.
package engine

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"sort"
	"time"
)

// StageUIListenerConfig is one resolved stage_ui_listeners entry.
type StageUIListenerConfig struct {
	Name string
	// StageUI is the entry's listener config, resolved the way the primary
	// block is (applyStageUISection onto a zero config).
	StageUI StageUIConfig
	// UpstreamSet records that the entry wrote upstream (required).
	UpstreamSet bool
}

// stageUIListenerSection is one entry of `stage_ui_listeners:`.
type stageUIListenerSection struct {
	Name    string         `yaml:"name"`
	Section stageUISection `yaml:",inline"`
}

// stageUIListenerNameRe is the shape of an entry's name: it appears in logs
// and in the stats body, so it is kept plain.
var stageUIListenerNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// applyStageUIListenersSection overlays a kernel.yaml stage_ui_listeners list
// onto cfg. A non-empty list replaces the one before it (so v3: overrides the
// top level, as a non-empty owned_prefixes does); an empty or absent list
// leaves it alone.
func applyStageUIListenersSection(cfg *Config, list []stageUIListenerSection) {
	if len(list) == 0 {
		return
	}
	out := make([]StageUIListenerConfig, 0, len(list))
	for i := range list {
		e := list[i]
		sec := e.Section
		c := &Config{}
		applyStageUISection(c, &sec)
		out = append(out, StageUIListenerConfig{Name: e.Name, StageUI: c.StageUI, UpstreamSet: sec.Upstream != ""})
	}
	cfg.StageUIListeners = out
}

// validateStageUIListener checks one entry before it starts. The checks the
// handler makes itself (upstream URL, owned prefixes) run there.
func validateStageUIListener(e StageUIListenerConfig) error {
	if !stageUIListenerNameRe.MatchString(e.Name) {
		return fmt.Errorf("stage_ui_listeners: name %q: want [a-z0-9][a-z0-9-]*", e.Name)
	}
	if e.StageUI.Addr == "" {
		return fmt.Errorf("stage_ui_listeners[%s]: addr is required", e.Name)
	}
	if err := validateStageUIAddr(e.StageUI.Addr); err != nil {
		return fmt.Errorf("stage_ui_listeners[%s]: %w", e.Name, err)
	}
	if !e.UpstreamSet {
		return fmt.Errorf("stage_ui_listeners[%s]: upstream is required (a URL, or %q for no proxy); an empty upstream would mean the Python Stage", e.Name, StageUIUpstreamNone)
	}
	if e.StageUI.Supervise.enabled() {
		return fmt.Errorf("stage_ui_listeners[%s]: supervise is not allowed on an added listener (the primary stage_ui block owns the one supervisor)", e.Name)
	}
	return nil
}

// stageUIListener is one running stage_ui_listeners entry.
type stageUIListener struct {
	name    string
	addr    string
	srv     *http.Server
	guard   *stageGuard
	owned   *stageUIOwnedSet
	counter *stageUpstreamCounter
}

// stageGuardLockoutTable returns the Server's shared key-guess lockout table.
func (s *Server) stageGuardLockoutTable() *stageGuardLockouts {
	s.stageUIMu.Lock()
	defer s.stageUIMu.Unlock()
	if s.stageGuardLocks == nil {
		s.stageGuardLocks = newStageGuardLockouts()
	}
	return s.stageGuardLocks
}

// stageListenerCounter returns the G3-P counter of the named entry, created on
// first use and kept for the Server's lifetime.
func (s *Server) stageListenerCounter(name, upstream string) *stageUpstreamCounter {
	shared := s.stageUpstreamCounter()
	s.stageUIMu.Lock()
	defer s.stageUIMu.Unlock()
	if s.stageUIListenerCounters == nil {
		s.stageUIListenerCounters = map[string]*stageUpstreamCounter{}
	}
	c := s.stageUIListenerCounters[name]
	if c == nil {
		c = newStageListenerUpstreamCounter(name, upstream, shared)
		s.stageUIListenerCounters[name] = c
	}
	return c
}

// startStageUIListeners starts every configured entry. A bad or duplicate
// entry is logged and skipped; the rest still start.
func (s *Server) startStageUIListeners() {
	if s.cfg == nil {
		return
	}
	seen := map[string]bool{}
	for _, e := range s.cfg.StageUIListeners {
		if seen[e.Name] {
			slog.Error("stage-ui: listener disabled", "listener", e.Name, "err", "duplicate name")
			continue
		}
		seen[e.Name] = true
		if err := s.startStageUIListener(e.Name); err != nil {
			slog.Error("stage-ui: listener disabled", "listener", e.Name, "err", err)
		}
	}
}

// stageUIListenerEntry finds the configured entry by name (the first one).
func (s *Server) stageUIListenerEntry(name string) (StageUIListenerConfig, bool) {
	if s.cfg == nil {
		return StageUIListenerConfig{}, false
	}
	for _, e := range s.cfg.StageUIListeners {
		if e.Name == name {
			return e, true
		}
	}
	return StageUIListenerConfig{}, false
}

// startStageUIListener binds and serves one entry. It touches no other
// listener. Starting an entry that is already running is an error.
func (s *Server) startStageUIListener(name string) error {
	e, ok := s.stageUIListenerEntry(name)
	if !ok {
		return fmt.Errorf("stage_ui_listeners: no entry named %q", name)
	}
	if err := validateStageUIListener(e); err != nil {
		return err
	}
	s.stageUIMu.Lock()
	_, running := s.stageUIListeners[name]
	s.stageUIMu.Unlock()
	if running {
		return fmt.Errorf("stage_ui_listeners[%s]: already running", name)
	}

	c := e.StageUI
	c.shareLinks = func() *ShareLinkStore { return s.shareLinks }
	c.grants = func() *IdentityGrantRegistry { return s.identityGrants }
	c.oauthPublic = s.oauthPublicHandler
	c.oauth = func() *OAuthStore { return s.oauth }
	c.oauthResource = func() string { return s.oauthSettings().Resource }
	c.kernelRoutes = s.stageUIKernelRoutes()
	// The supervisor is the Python process's, so its status reads the same
	// on every listener.
	c.supervisor = s.stageUISupervisorRef
	c.upstreamCounter = s.stageListenerCounter(name, c.Upstream)
	c.lockouts = s.stageGuardLockoutTable()
	c.ownedSet = newStageUIOwnedSet(c.OwnedPrefixes)
	h, g, err := newStageUIHandlerG(c)
	if err != nil {
		return fmt.Errorf("stage_ui_listeners[%s]: %w", name, err)
	}
	ln, err := net.Listen("tcp", c.Addr)
	if err != nil {
		return fmt.Errorf("stage_ui_listeners[%s]: listen %s: %w", name, c.Addr, err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second}
	l := &stageUIListener{name: name, addr: ln.Addr().String(), srv: srv, guard: g, owned: c.ownedSet, counter: c.upstreamCounter}
	s.stageUIMu.Lock()
	if _, raced := s.stageUIListeners[name]; raced {
		s.stageUIMu.Unlock()
		_ = ln.Close()
		return fmt.Errorf("stage_ui_listeners[%s]: already running", name)
	}
	if s.stageUIListeners == nil {
		s.stageUIListeners = map[string]*stageUIListener{}
	}
	s.stageUIListeners[name] = l
	s.stageUIMu.Unlock()
	slog.Info("stage-ui: listening", "listener", name, "addr", l.addr, "upstream", c.Upstream,
		"public_host", c.PublicHost, "owned_prefixes", c.OwnedPrefixes)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("stage-ui: serve ended", "listener", name, "err", err)
		}
	}()
	return nil
}

// stopStageUIListener closes one entry's listener (idempotent). Its counter
// is kept. Like stopStageUI, Close rather than Shutdown (hijacked websockets).
func (s *Server) stopStageUIListener(name string) {
	s.stageUIMu.Lock()
	l := s.stageUIListeners[name]
	delete(s.stageUIListeners, name)
	s.stageUIMu.Unlock()
	if l != nil {
		_ = l.srv.Close()
	}
}

// stopStageUIListeners closes every running entry.
func (s *Server) stopStageUIListeners() {
	for _, name := range s.stageUIListenerNames() {
		s.stopStageUIListener(name)
	}
}

// stageUIListenerNames lists the running entries, sorted.
func (s *Server) stageUIListenerNames() []string {
	s.stageUIMu.Lock()
	defer s.stageUIMu.Unlock()
	names := make([]string, 0, len(s.stageUIListeners))
	for n := range s.stageUIListeners {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// stageUIListenerAddr is the bound address of a running entry ("" if none).
func (s *Server) stageUIListenerAddr(name string) string {
	s.stageUIMu.Lock()
	defer s.stageUIMu.Unlock()
	if l := s.stageUIListeners[name]; l != nil {
		return l.addr
	}
	return ""
}
