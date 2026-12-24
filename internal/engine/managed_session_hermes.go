// managed_session_hermes.go — HermesACPDriver: the kernel owns Hermes ACP
// agent processes (`hermes --profile <p> acp`) and the ACP sessions inside
// them, behind the ADR-093 ManagedSession lifecycle.
//
// Brief: cog apps/stage/docs/briefs/agent-processes-in-kernel.md. The stage
// used to spawn these processes as its own children, so restarting the stage
// meant waiting for (or killing) every in-flight turn. With this driver the
// kernel holds the pipes, the in-flight session/prompt calls and any parked
// session/request_permission; the stage becomes a reconnectable view over
// the HTTP/WS surface in serve_managed_sessions.go.
//
// Shape:
//   - hermesProcess: one agent subprocess + its acprpc.Conn. ACP multiplexes
//     sessions over one connection, and session/fork must run in the process
//     that holds the parent, so a fork shares its parent's process; a fresh
//     session (or a load of an on-disk session) gets its own process.
//   - HermesACPSession: one ACP session — event ring, lifecycle state,
//     at-most-one in-flight turn, and parked permission requests.
//
// Crash policy (ADR-093 §4): a process that dies within CrashWindow of its
// start marks its sessions Crashed and is not retried (a broken install or
// bad profile surfaces instead of looping). A later death restarts the
// process with exponential backoff up to MaxRestarts, re-initializes and
// session/load's each of its sessions; the turn that was in flight is lost
// and reported as a turn_end with error "agent process exited".
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/myrgic/cogos/internal/acprpc"
	"github.com/myrgic/cogos/internal/approval"
)

// DriverHermesACP is the driver name accepted by POST /v1/managed-sessions.
const DriverHermesACP = "hermes-acp"

// Errors surfaced by the driver (mapped to HTTP statuses by the handlers).
var (
	ErrManagedSessionNotFound = errors.New("managed session: not found")
	ErrTurnInFlight           = errors.New("managed session: a turn is already in flight")
	ErrInvalidManagedSession  = errors.New("managed session: invalid request")
	ErrPermissionNotFound     = errors.New("managed session: no such pending permission request")
	// ErrPermissionTypedOnly: an allow (any option id) was sent to the untyped
	// permission route. Approval is a typed approval.Response from the owner
	// on a paired device; the route only cancels. See PermissionTypedOnlyError.
	ErrPermissionTypedOnly = errors.New("managed session: permission answers other than cancel are typed approvals")
	// ErrManagedSessionForbidden: the request is well-formed but the caller
	// may not do it (today: a fork naming a room other than its parent's).
	ErrManagedSessionForbidden = errors.New("managed session: forbidden")
)

// HermesACPOpts configures one Create call.
type HermesACPOpts struct {
	Profile    string            `json:"profile,omitempty"`
	Cwd        string            `json:"cwd,omitempty"`
	ForkOf     string            `json:"fork_of,omitempty"`     // parent session id (must be managed here)
	Load       string            `json:"load,omitempty"`        // existing on-disk session id to session/load
	McpServers []json.RawMessage `json:"mcp_servers,omitempty"` // passed through verbatim
	Room       string            `json:"room,omitempty"`        // declared room this session lives in (validated)
	// Class names a kernel-declared runtime class (managed_session_classes.go).
	// Empty = the built-in default class: today's behavior, request profile.
	Class string `json:"class,omitempty"`
	// AllowClass is the caller's class authority, set by the HTTP layer from
	// the grant (json:"-": a body can never supply it). nil = unrestricted.
	// It is asked about the EFFECTIVE class ("" for the default class).
	AllowClass func(class string) bool `json:"-"`
	// Actor is the person acting, taken from the authenticated grant by the
	// HTTP layer. json:"-" so a request body can never supply it.
	Actor string `json:"-"`
	// Owner and LeaseTTLSecs are the optional client lease (session-eol.md):
	// Owner labels who holds the session ("stage:room:8a3e29"); a positive
	// LeaseTTLSecs makes the reaper detach the session once that long passes
	// with no renewal (POST {id}/lease or any write on the session). On a
	// resume of a resident session they replace the held lease.
	Owner        string `json:"owner,omitempty"`
	LeaseTTLSecs int    `json:"lease_ttl_secs,omitempty"`
	// Restricted is set by the HTTP layer when the caller's grant holds
	// neither write nor node-root (json:"-": a body can never supply it).
	// A restricted caller may not choose a default-class (class-less)
	// session's MCP servers, profile or working directory: it gets the
	// default profile, no request servers and a cwd under the driver's
	// CwdRoots. A runtime class's own policy (cwdPolicy, mcpServers)
	// decides for a classed session, whoever the caller is.
	Restricted bool `json:"-"`
	// requested holds what the caller itself sent, captured by Create before
	// a session record fills any gaps, so the Restricted checks look only at
	// the caller's own choices.
	requested requestedSessionShape
}

// requestedSessionShape is the part of a create or resume request a
// restricted caller may not choose.
type requestedSessionShape struct {
	profile, cwd string
	mcp          bool
}

// actorMayTake reports whether the caller in opts may fork or resume a
// session whose actor is owner. A caller with write (not Restricted) may; a
// caller without it may take only its own actor's sessions. A session with
// no actor (made with the gate off, by a legacy surface grant, or recorded
// before records kept the actor) is not bound to one, as before.
func actorMayTake(opts HermesACPOpts, owner string) bool {
	return !opts.Restricted || owner == "" || owner == opts.Actor
}

// classForkCwd is the cwd a fork of the classed parent runs in, held to the
// parent class's policy the way a create is (RuntimeClassRegistry.Resolve):
// the class owns the profile, so the request may not send one; a cwd other
// than the parent's is resolved through the class, and cwdPolicy fixed
// refuses it. MCP servers are refused for every fork before this is asked.
func (d *HermesACPDriver) classForkCwd(parent *HermesACPSession, req requestedSessionShape) (string, error) {
	if req.profile != "" {
		return "", fmt.Errorf("%w: profile comes from the forked session's runtime class and may not be sent", ErrInvalidManagedSession)
	}
	if req.cwd == "" || req.cwd == parent.cwd {
		return parent.cwd, nil
	}
	base := d.cfg.Env
	if base == nil {
		base = os.Environ()
	}
	class, err := d.cfg.Classes.Resolve(parent.class, base, req.cwd)
	if err != nil {
		return "", err
	}
	return class.Cwd, nil
}

// roomIDPattern bounds a managed session's room name. 64 characters at
// most, so a kernel room id (64 lowercase hex, the Stage front turner's
// room) fits as well as a short Stage room id.
const roomIDPattern = `^[a-z0-9][a-z0-9-]{0,63}$`

var roomIDRe = regexp.MustCompile(roomIDPattern)

func validRoomID(s string) bool { return roomIDRe.MatchString(s) }

// stageRoomOwnerPrefix is the owner label a Stage room's front session
// carries ("stage:room:<room>"): stage-python creates its front sessions
// with that owner and no room, and sessions made before kernel room ids fit
// roomIDPattern carry it with no room too.
const stageRoomOwnerPrefix = "stage:room:"

// roomFromOwner is the room an owner label names: only the exact form
// "stage:room:<room>" with a valid room id, else "". It is used only where
// the same request could already name that room itself (a fresh create, or
// a cold load of a record that has no room), so it gives a caller no room it
// could not already declare; an explicit room always wins.
func roomFromOwner(owner string) string {
	r, ok := strings.CutPrefix(owner, stageRoomOwnerPrefix)
	if !ok || !validRoomID(r) {
		return ""
	}
	return r
}

// HermesACPDriverConfig tunes the driver. Zero values pick defaults.
type HermesACPDriverConfig struct {
	// Command builds the agent argv for a profile. Default:
	// ["hermes", "--profile", profile, "acp"] (profile omitted when empty).
	Command func(profile string) []string
	// Env is the subprocess environment (default os.Environ()).
	Env []string
	// Classes is the runtime class registry (kernel.yaml managedSessions).
	// nil = no named classes; every named class is refused as unknown.
	Classes *RuntimeClassRegistry
	// RecordDir persists each session's runtime class (managed_session_records.go)
	// so a cold resume after a restart checks the recorded class, not the
	// request's. "" = no durable records: every cold resume reads as the
	// legacy default class.
	RecordDir string
	// DrainDir is where drain-cancel records go (managed_session_drain.go).
	// "" = a drain-cancelled sibling of RecordDir; "" with no RecordDir = no
	// durable record (logged as an error when a turn is cancelled).
	DrainDir string
	// JournalDir is where this driver's session journals are written —
	// <workspace>/.cog/run/sessions for the kernel's own workspace. Per driver,
	// never a process global: two kernels in one process each keep their own
	// (internal/testkernel boots two; ADR-101's isolation discipline). "" = the
	// standalone fallback in DefaultSessionJournalDir.
	JournalDir string
	// CwdRoots are the directories a restricted caller (HermesACPOpts.
	// Restricted) may name as a default-class session's cwd, the path or
	// anything below it. Empty: such a caller may name no cwd at all.
	CwdRoots []string
	// RingSize bounds each session's replay buffer.
	RingSize int
	// Approvals is the typed approval broker (serve_approval_native.go). When
	// set, every session/request_permission becomes a broker hold, answered
	// only by the owner's typed approval.Response. Nil (approval.native off):
	// no request can be allowed; it waits until it is cancelled or
	// PermissionTimeout passes, then resolves cancelled (a deny).
	Approvals *approval.Broker
	// PermissionTimeout is how long a permission request waits in the kernel
	// for an answer before resolving as cancelled. Default approval.DefaultTTL
	// (5 minutes), the same as the broker's hold, so a hold the owner sees is
	// one the agent still waits on. kernel.yaml approval.wait sets both.
	PermissionTimeout time.Duration
	// OnHeld is called once a permission request is held in Approvals, with
	// the session's room and the hold. It may answer the hold under a
	// standing grant (room autonomy) and returns what answered it ("" when
	// it did not), which the ring records as "by". Nil: nothing answers
	// automatically.
	OnHeld func(sessionID, room string, h approval.Hold) string
	// WaitFromHold makes a held request wait until its hold's own deadline
	// (the broker's TTL when it was raised, which developer mode on the
	// owner's page can change) instead of PermissionTimeout.
	WaitFromHold bool
	// InitTimeout bounds initialize + session/new|fork|load. Default 3 min.
	InitTimeout time.Duration
	// CrashWindow, MaxRestarts, RestartBackoff: ADR-093 §4 restart policy.
	CrashWindow    time.Duration // default 10s
	MaxRestarts    int           // default 3
	RestartBackoff time.Duration // default 1s, doubled per restart

	// ProbeCacheTTL is how long a class readiness result (probed or recorded
	// from a successful create) is served before the class is probed again.
	// Default 60s.
	ProbeCacheTTL time.Duration

	// IdleTimeout is ADR-093 §4's abandonment bound: Reap detaches a session
	// with no activity for this long (managed_session_reaper.go). Default 1 h;
	// negative = never for idleness (an expired lease still reaps).
	IdleTimeout time.Duration
	// ReapInterval is how often the serving loop calls Reap. Default 60 s.
	ReapInterval time.Duration
	// Retention is how long the per-session files of a session the driver no
	// longer holds (its journal in JournalDir, its record in RecordDir) are
	// kept after their last write (SweepRetention). 0 = forever (the default:
	// the operator turns it on; nothing already on disk is removed unasked).
	Retention time.Duration

	// now is a test seam for the readiness cache clock; nil = time.Now.
	now func() time.Time

	// afterProbeWait is a test seam: called in a probe joiner right after the
	// leader signals completion, before the joiner returns.
	afterProbeWait func(name string)

	// afterRestartLoad is a test seam: called after each restart's
	// session/load returns, before its state write.
	afterRestartLoad func(*HermesACPSession)
	// afterCreateCall is a test seam: called in Create after the agent's
	// session/new|load|fork returned, before the session is registered Live.
	afterCreateCall func(*hermesProcess)
	// afterRingCreate is a test seam: called the moment a loaded session's
	// event ring exists, before the session/load call that may fail. It lets a
	// test hold the ring of a load that never goes live (Create returns nil on
	// error, so the ring cannot be read off the result).
	afterRingCreate func(*EventRing)
}

func (c *HermesACPDriverConfig) defaults() {
	if c.Command == nil {
		c.Command = func(profile string) []string {
			if profile == "" {
				return []string{"hermes", "acp"}
			}
			return []string{"hermes", "--profile", profile, "acp"}
		}
	}
	if c.RingSize <= 0 {
		c.RingSize = DefaultManagedEventRingSize
	}
	if c.PermissionTimeout <= 0 {
		c.PermissionTimeout = approval.DefaultTTL
	}
	if c.InitTimeout <= 0 {
		c.InitTimeout = 3 * time.Minute
	}
	if c.CrashWindow <= 0 {
		c.CrashWindow = 10 * time.Second
	}
	if c.MaxRestarts <= 0 {
		c.MaxRestarts = 3
	}
	if c.RestartBackoff <= 0 {
		c.RestartBackoff = time.Second
	}
	if c.ProbeCacheTTL <= 0 {
		c.ProbeCacheTTL = 60 * time.Second
	}
	if c.IdleTimeout == 0 {
		c.IdleTimeout = DefaultManagedSessionIdleTimeout
	}
	if c.ReapInterval <= 0 {
		c.ReapInterval = DefaultManagedSessionReapInterval
	}
}

// HermesACPDriver owns Hermes ACP processes and the sessions inside them.
type HermesACPDriver struct {
	cfg HermesACPDriverConfig

	mu       sync.Mutex
	sessions map[string]*HermesACPSession
	loads    map[string]*loadClaim // in-flight Create{Load: id}, one per id
	closed   bool

	// draining is set by BeginDrain before any record or cancel; drainRecorded
	// holds the turns already recorded ("session/turn" -> record path).
	draining      atomic.Bool
	drainRecorded map[string]string

	classProbeMu       sync.Mutex
	classProbeCache    map[string]ManagedSessionClassStatus
	classProbeInflight map[string]*classProbeFlight

	reaps reapLog       // what the reaper detached (managed_session_reaper.go)
	procs procTreeCache // agent process-tree stats (managed_session_procs.go)
}

// classProbeFlight is one in-flight class probe. The leader stores res before
// closing done, so a joiner returns the leader's actual result and never
// depends on the shared cache still holding it (invalidateClassReadiness can
// drop the entry between close(done) and the joiner waking).
type classProbeFlight struct {
	done chan struct{}
	res  ManagedSessionClassStatus
}

// loadClaim is the single in-flight load of one session id. A second
// Create{Load: id} (an overlapping /resume) waits on done and returns the
// same result instead of spawning a second process for the same session.
type loadClaim struct {
	done      chan struct{}
	sess      *HermesACPSession
	err       error
	cancelled bool // Delete(id) arrived while the load was in flight; guarded by HermesACPDriver.mu
}

// NewHermesACPDriver returns a driver with no sessions.
func NewHermesACPDriver(cfg HermesACPDriverConfig) *HermesACPDriver {
	cfg.defaults()
	return &HermesACPDriver{cfg: cfg, sessions: map[string]*HermesACPSession{}, loads: map[string]*loadClaim{}, classProbeCache: map[string]ManagedSessionClassStatus{}, classProbeInflight: map[string]*classProbeFlight{}}
}

// invalidateClassReadiness drops a class's cached readiness entry.
func (d *HermesACPDriver) invalidateClassReadiness(name string) {
	d.classProbeMu.Lock()
	delete(d.classProbeCache, name)
	d.classProbeMu.Unlock()
}

// clockNow is the readiness cache clock (time.Now unless a test seam is set).
func (d *HermesACPDriver) clockNow() time.Time {
	if d.cfg.now != nil {
		return d.cfg.now()
	}
	return time.Now()
}

// ── process ─────────────────────────────────────────────────────────────────

type hermesProcess struct {
	d       *HermesACPDriver
	profile string
	cwd     string
	class   *ResolvedRuntimeClass // nil = the built-in default class

	mu                sync.Mutex
	cmd               *exec.Cmd
	stdin             io.WriteCloser
	conn              *acprpc.Conn
	startedAt         time.Time
	restarts          int
	stopping          bool
	sessions          map[string]*HermesACPSession
	agentInfo         json.RawMessage
	protocolVersion   int
	agentCapabilities json.RawMessage
}

func (d *HermesACPDriver) newProcess(profile, cwd string, class *ResolvedRuntimeClass) *hermesProcess {
	return &hermesProcess{d: d, profile: profile, cwd: cwd, class: class, sessions: map[string]*HermesACPSession{}}
}

// start spawns the subprocess and runs initialize. The process is NOT tied
// to any request context: the kernel owns its lifetime.
func (p *hermesProcess) start(ctx context.Context) (*acprpc.Conn, error) {
	var argv, env []string
	if p.class != nil {
		// A runtime class owns argv and env outright (allowlist, resolved at
		// create from the driver's base env). A restart reuses it verbatim.
		argv, env = p.class.Argv, p.class.Env
	} else {
		argv = p.d.cfg.Command(p.profile)
		env = p.d.cfg.Env
		if env == nil {
			env = os.Environ()
		}
	}
	if len(argv) == 0 {
		return nil, errors.New("hermes-acp: empty command")
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = p.cwd
	cmd.Env = env
	cmd.Stderr = io.Discard
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, newClassFailure("pipe setup failed", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, newClassFailure("pipe setup failed", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, newProcessStartError(err)
	}
	conn := acprpc.NewConn(stdout, stdin, p)
	p.mu.Lock()
	p.cmd, p.stdin, p.conn, p.startedAt = cmd, stdin, conn, time.Now()
	p.mu.Unlock()

	ictx, cancel := context.WithTimeout(ctx, p.d.cfg.InitTimeout)
	defer cancel()
	var res struct {
		ProtocolVersion   int             `json:"protocolVersion"`
		AgentInfo         json.RawMessage `json:"agentInfo"`
		AgentCapabilities json.RawMessage `json:"agentCapabilities"`
	}
	err = conn.Call(ictx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{"fs": map[string]any{"readTextFile": false, "writeTextFile": false}, "terminal": false},
		"clientInfo":         map[string]any{"name": "cogos-kernel", "version": "0.1"},
	}, &res)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, newClassFailure("initialize failed", fmt.Errorf("hermes-acp: initialize: %w", err))
	}
	if res.ProtocolVersion != 1 {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, newClassFailure(fmt.Sprintf("unsupported protocol version %d", res.ProtocolVersion), fmt.Errorf("hermes-acp: initialize: unsupported protocol version %d", res.ProtocolVersion))
	}
	p.mu.Lock()
	p.agentInfo = res.AgentInfo
	p.protocolVersion = res.ProtocolVersion
	p.agentCapabilities = res.AgentCapabilities
	p.mu.Unlock()
	go p.watch(cmd, conn)
	return conn, nil
}

// processStartError is a subprocess start failure whose message is safe to
// expose (it lands in ManagedSessionClassStatus.Reason and create errors):
// the OS error from cmd.Start embeds the resolved executable path, so the
// public text is a fixed, path-free reason. The full error stays reachable
// through Unwrap (errors.Is/As) and is written to the kernel log only.
type processStartError struct {
	reason string
	err    error
}

func (e *processStartError) Error() string { return "hermes-acp: start process: " + e.reason }
func (e *processStartError) Unwrap() error { return e.err }

// classFailure tags a subprocess-setup error with a fixed, category-level
// reason for ManagedSessionClassStatus.Reason. Error() is unchanged (the
// create path still returns the full text); only the public Reason is
// category-level, because the cause can embed paths, argv, or env values. The
// full cause is written to the kernel log by newClassFailure.
type classFailure struct {
	reason string
	err    error
}

func (e *classFailure) Error() string { return e.err.Error() }
func (e *classFailure) Unwrap() error { return e.err }

func newClassFailure(reason string, err error) *classFailure {
	log.Printf("managed-sessions: class setup failed (%s): %v", reason, err)
	return &classFailure{reason: reason, err: err}
}

// classUnavailableReason is the only text that may reach
// ManagedSessionClassStatus.Reason from a setup error: a fixed category,
// never err.Error().
func classUnavailableReason(err error) string {
	var pe *processStartError
	if errors.As(err, &pe) {
		return pe.Error()
	}
	var cf *classFailure
	if errors.As(err, &cf) {
		return cf.reason
	}
	if err != nil {
		log.Printf("managed-sessions: class marked unavailable (start failed): %v", err)
	}
	return "start failed"
}

func newProcessStartError(err error) *processStartError {
	reason := "start failed"
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, exec.ErrNotFound):
		reason = "executable not found"
	case errors.Is(err, fs.ErrPermission):
		reason = "executable not permitted"
	}
	log.Printf("managed-sessions: subprocess start failed (%s): %v", reason, err)
	return &processStartError{reason: reason, err: err}
}

func (p *hermesProcess) currentConn() *acprpc.Conn {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.conn
}

// watch waits for the process to exit and applies the crash policy.
func (p *hermesProcess) watch(cmd *exec.Cmd, conn *acprpc.Conn) {
	<-conn.Done()
	waitErr := cmd.Wait()

	p.mu.Lock()
	stopping := p.stopping
	lived := time.Since(p.startedAt)
	restarts := p.restarts
	sessions := make([]*HermesACPSession, 0, len(p.sessions))
	for _, s := range p.sessions {
		sessions = append(sessions, s)
	}
	p.mu.Unlock()

	if stopping {
		for _, s := range sessions {
			s.setState(StateDetached, nil)
		}
		return
	}
	exitErr := waitErr
	if exitErr == nil {
		exitErr = errors.New("agent process exited")
	}
	if lived < p.d.cfg.CrashWindow || restarts >= p.d.cfg.MaxRestarts {
		// The class's agent is down for good: its cached readiness is stale.
		// Drop it so the next read re-probes (before the Crashed state is
		// visible, so a reader that sees Crashed never sees the old receipt).
		if p.class != nil {
			p.d.invalidateClassReadiness(p.class.Name)
		}
		for _, s := range sessions {
			s.setState(StateCrashed, exitErr)
		}
		return
	}
	for _, s := range sessions {
		s.setState(StateStarting, exitErr)
	}
	time.Sleep(p.d.cfg.RestartBackoff << restarts)
	p.mu.Lock()
	p.restarts++
	if p.stopping {
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()
	conn, err := p.start(context.Background())
	if err != nil {
		if p.class != nil {
			p.d.invalidateClassReadiness(p.class.Name)
		}
		for _, s := range sessions {
			s.setState(StateCrashed, err)
		}
		return
	}
	for _, s := range sessions {
		// A session deleted during the backoff or the restart is gone from
		// p.sessions: do not load it into the new process.
		if p.session(s.id) != s {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), p.d.cfg.InitTimeout)
		err := conn.Call(ctx, "session/load", map[string]any{
			"sessionId": s.id, "cwd": s.cwd, "mcpServers": s.mcpServers(),
		}, nil)
		if err == nil {
			s.reapplySettings(ctx, conn) // load rebuilds with defaults: put back the client's model and mode
		}
		cancel()
		if hook := p.d.cfg.afterRestartLoad; hook != nil {
			hook(s)
		}
		if err != nil {
			p.setIfCurrent(conn, s, StateCrashed, fmt.Errorf("restart: session/load: %w", err))
			continue
		}
		p.setIfCurrent(conn, s, StateLive, nil)
	}
}

// setIfCurrent applies a state change decided by a restart that loaded
// sessions into conn, but only while conn is still this process's current
// connection and has not died. This goroutine is the OLD generation's
// watcher: the new generation has its own watch() that decides its own
// crash policy, and a stale Live (or Crashed) landing after that decision
// would overwrite it, leaving a session "live" over a dead connection with
// no retry. Checked under p.mu, the lock the new watcher takes to snapshot
// its sessions, so either this write lands first and the new watcher's
// verdict follows it, or conn is already Done and this write is skipped.
func (p *hermesProcess) setIfCurrent(conn *acprpc.Conn, s *HermesACPSession, st ManagedSessionState, err error) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn != conn {
		return false
	}
	select {
	case <-conn.Done():
		return false
	default:
	}
	s.setState(st, err)
	return true
}

// stop closes stdin (graceful), then kills after a grace period.
func (p *hermesProcess) stop() {
	p.mu.Lock()
	p.stopping = true
	cmd, stdin, conn := p.cmd, p.stdin, p.conn
	p.mu.Unlock()
	if cmd == nil {
		return
	}
	_ = stdin.Close()
	select {
	case <-conn.Done():
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
	}
}

func (p *hermesProcess) session(id string) *HermesACPSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sessions[id]
}

// HandleNotification routes session/update into the owning session's ring.
func (p *hermesProcess) HandleNotification(method string, params json.RawMessage) {
	if method != "session/update" {
		return
	}
	var u struct {
		SessionID string          `json:"sessionId"`
		Update    json.RawMessage `json:"update"`
	}
	if json.Unmarshal(params, &u) != nil {
		return
	}
	if s := p.session(u.SessionID); s != nil {
		s.ring.Append(MSEventSessionUpdate, u.Update)
	}
}

// HandleRequest answers agent→client requests. session/request_permission
// parks in the kernel until a client answers or the timeout fires.
func (p *hermesProcess) HandleRequest(method string, params json.RawMessage) (any, error) {
	if method != "session/request_permission" {
		return nil, &acprpc.Error{Code: acprpc.CodeMethodNotFound, Message: "cogos kernel client does not support " + method}
	}
	var hdr struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(params, &hdr)
	s := p.session(hdr.SessionID)
	if s == nil {
		return permissionOutcome(""), nil
	}
	return permissionOutcome(s.parkPermission(params)), nil
}

func permissionOutcome(optionID string) map[string]any {
	if optionID == "" {
		return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
	}
	return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": optionID}}
}

// ── session ─────────────────────────────────────────────────────────────────

// HermesACPSession is one kernel-managed ACP session.
type HermesACPSession struct {
	id        string
	profile   string
	cwd       string
	forkOf    string
	room      string // declared room; immutable after create
	class     string // runtime class name ("" = default); immutable after create
	receipt   *RuntimeClassReceipt
	actor     string // person from the creating grant; immutable after create
	createdAt time.Time
	proc      *hermesProcess
	ring      *EventRing
	permTO    time.Duration
	approvals *approval.Broker // nil = approval.native off: nothing can allow
	onHeld    func(sessionID, room string, h approval.Hold) string
	waitHold  bool
	mcp       []json.RawMessage

	mu         sync.Mutex
	state      ManagedSessionState
	lastErr    error
	turn       *hermesTurn
	mode       string
	model      string
	perms      map[string]*pendingPermission
	permSeq    atomic.Uint64
	turnSeq    atomic.Uint64
	fwdPending int // forwarded prompts (Redirect) not yet answered or adopted; Prompt refuses (409) until they resolve
	detached   bool

	// End of life (managed_session_reaper.go). lastActivity is the client
	// side of the idle clock (the ring's newest event is the agent side);
	// a lease is held while leaseTTL > 0. reaped is the reason the reaper
	// took the session ("" = not reaped): once set, every call refuses
	// with ErrManagedSessionNotFound so the client resumes it.
	lastActivity time.Time
	owner        string
	leaseTTL     time.Duration
	leaseExpires time.Time
	reaped       string

	recMu sync.Mutex // orders this session's record rewrites (persistSettings)
}

type hermesTurn struct {
	id        string
	startedAt time.Time
	prompt    json.RawMessage   // the ACP content blocks the turn was started with (drain record)
	forwards  []json.RawMessage // prompts forwarded into it (Redirect) that may not have landed; guarded by HermesACPSession.mu
}

type pendingPermission struct {
	ID        string          `json:"request_id"`
	Params    json.RawMessage `json:"params"`
	CreatedAt time.Time       `json:"created_at"`
	// HoldID and ContentHash name the broker hold (approval.native on): the
	// owner answers it at /v1/approvals/<hold_id>. Empty when off.
	HoldID      string `json:"hold_id,omitempty"`
	ContentHash string `json:"content_hash,omitempty"`
	answer      chan string
}

// PermissionTypedOnlyError is ResolvePermission's refusal of an allow sent to
// the untyped route. errors.Is(err, ErrPermissionTypedOnly) holds.
type PermissionTypedOnlyError struct {
	RequestID string
	HoldID    string
}

func (e *PermissionTypedOnlyError) Error() string {
	if e.HoldID != "" {
		return fmt.Sprintf("approval is a typed answer: the owner answers %s on a paired device at /v1/approvals/%s; "+
			"this route only cancels (option_id \"\"); nothing was approved", e.RequestID, e.HoldID)
	}
	return fmt.Sprintf("approval is a typed answer from the owner's paired device, and approval.native is off, so %s "+
		"cannot be allowed: it resolves as a deny when cancelled (option_id \"\") or when it times out; nothing was approved", e.RequestID)
}

func (e *PermissionTypedOnlyError) Is(target error) bool { return target == ErrPermissionTypedOnly }

// ManagedSessionInfo is the JSON view of a session (GET routes).
type ManagedSessionInfo struct {
	SessionID          string               `json:"session_id"`
	Driver             string               `json:"driver"`
	Profile            string               `json:"profile,omitempty"`
	Cwd                string               `json:"cwd,omitempty"`
	ForkOf             string               `json:"fork_of,omitempty"`
	Room               string               `json:"room,omitempty"`
	Class              string               `json:"class,omitempty"`
	Receipt            *RuntimeClassReceipt `json:"receipt,omitempty"`
	Actor              string               `json:"actor,omitempty"`
	State              string               `json:"state"`
	Error              string               `json:"error,omitempty"`
	Mode               string               `json:"mode,omitempty"`
	Model              string               `json:"model,omitempty"`
	CreatedAt          time.Time            `json:"created_at"`
	LastSeq            uint64               `json:"last_seq"`
	TurnInFlight       string               `json:"turn_in_flight,omitempty"`
	PendingPermissions []*pendingPermission `json:"pending_permissions"`

	// End of life and cost (session-eol.md). LastActivityAt/IdleSecs are the
	// reaper's clock; TurnRunning is true while a turn or a forwarded prompt
	// is running. The process fields describe the agent process this session
	// runs in (its whole tree: the agent plus its MCP servers); a fork shares
	// its parent's process, so SharedProcess counts the sessions on it and
	// the tree's cost is not this session's alone. They are filled by the
	// list/get handlers (ProcessStats), and are absent when unknown.
	LastActivityAt time.Time  `json:"last_activity_at"`
	IdleSecs       int64      `json:"idle_secs"`
	Owner          string     `json:"owner,omitempty"`
	LeaseTTLSecs   int64      `json:"lease_ttl_secs,omitempty"`
	LeaseExpiresAt *time.Time `json:"lease_expires_at,omitempty"`
	TurnRunning    bool       `json:"turn_running"`
	PID            int        `json:"pid,omitempty"`
	ProcCount      int        `json:"proc_count,omitempty"`
	RSSBytes       int64      `json:"rss_bytes,omitempty"`
	SharedProcess  int        `json:"shared_process,omitempty"`
}

func (s *HermesACPSession) ID() string         { return s.id }
func (s *HermesACPSession) Events() *EventRing { return s.ring }
func (s *HermesACPSession) mcpServers() []json.RawMessage {
	if s.mcp == nil {
		return []json.RawMessage{}
	}
	return s.mcp
}

// State returns the current ADR-093 lifecycle state.
func (s *HermesACPSession) State() ManagedSessionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *HermesACPSession) setState(st ManagedSessionState, err error) {
	s.mu.Lock()
	// Detached is terminal: Delete() removed the session, so a restart that
	// snapshotted it earlier must not resurrect it (Starting/Live/Crashed).
	if s.state == StateDetached || (s.state == st && err == nil) {
		s.mu.Unlock()
		return
	}
	s.state, s.lastErr = st, err
	s.mu.Unlock()
	data := map[string]any{"state": st.String()}
	if err != nil {
		data["error"] = err.Error()
	}
	s.ring.Append(MSEventState, data)
	// A parked permission belongs to the agent process that asked. It is
	// cancelled (and its approval hold ended) whenever that process is gone:
	// a crash (terminal), a detach, and a restart (Starting with the exit
	// error), where the reloaded session never re-sends the request, so an
	// owner answer to the old hold would reach nobody.
	if st == StateCrashed || st == StateDetached || (st == StateStarting && err != nil) {
		s.cancelAllPermissions("session " + st.String())
	}
}

// Info snapshots the session for the HTTP surface.
func (s *HermesACPSession) Info() ManagedSessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	info := ManagedSessionInfo{
		SessionID: s.id, Driver: DriverHermesACP, Profile: s.profile, Cwd: s.cwd, ForkOf: s.forkOf, Room: s.room, Class: s.class, Receipt: s.receipt, Actor: s.actor,
		State: s.state.String(), Mode: s.mode, Model: s.model, CreatedAt: s.createdAt, LastSeq: s.ring.LastSeq(),
		PendingPermissions: make([]*pendingPermission, 0, len(s.perms)),
	}
	if s.lastErr != nil {
		info.Error = s.lastErr.Error()
	}
	if s.turn != nil {
		info.TurnInFlight = s.turn.id
	}
	for _, p := range s.perms {
		info.PendingPermissions = append(info.PendingPermissions, p)
	}
	now := time.Now()
	last := s.lastActivityLocked()
	info.LastActivityAt = last.UTC()
	if idle := now.Sub(last); idle > 0 {
		info.IdleSecs = int64(idle / time.Second)
	}
	info.Owner = s.owner
	if s.leaseTTL > 0 {
		info.LeaseTTLSecs = int64(s.leaseTTL / time.Second)
		exp := s.leaseExpires.UTC()
		info.LeaseExpiresAt = &exp
	}
	info.TurnRunning = s.turn != nil || s.fwdPending > 0
	return info
}

// lastActivityLocked is the session's idle clock: the later of the last client
// activity and the newest event on its ring (agent output, a permission ask, a
// turn's start or end). Caller holds s.mu; the ring's own lock nests inside it,
// the order Info already uses.
func (s *HermesACPSession) lastActivityLocked() time.Time {
	last := s.lastActivity
	if s.ring != nil {
		if at := s.ring.LastEventAt(); at.After(last) {
			last = at
		}
	}
	if last.IsZero() {
		last = s.createdAt
	}
	return last
}

// touch records client activity that is not a write: a new event subscription
// (attach/follow). It resets the idle clock and leaves a lease alone.
func (s *HermesACPSession) touch() {
	now := time.Now()
	s.mu.Lock()
	s.lastActivity = now
	s.mu.Unlock()
}

// noteActivity records a client write on the session (prompt, cancel, mode,
// model, permission answer, resume): it resets the idle clock and renews a
// held lease.
func (s *HermesACPSession) noteActivity() {
	now := time.Now()
	s.mu.Lock()
	s.lastActivity = now
	if s.leaseTTL > 0 {
		s.leaseExpires = now.Add(s.leaseTTL)
	}
	s.mu.Unlock()
}

// setLease sets the session's owner (when given) and lease. ttl > 0 holds a
// lease of that length from now; ttl == 0 renews a held lease at its own
// length (a no-op without one); clear drops the lease. It is not activity:
// an owner that renews its leases must not keep an idle session warm.
func (s *HermesACPSession) setLease(owner string, ttl time.Duration, clear bool) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if owner != "" {
		s.owner = owner
	}
	switch {
	case clear:
		s.leaseTTL, s.leaseExpires = 0, time.Time{}
	case ttl > 0:
		s.leaseTTL, s.leaseExpires = ttl, now.Add(ttl)
	case s.leaseTTL > 0:
		s.leaseExpires = now.Add(s.leaseTTL)
	}
}

// RenewLease is POST /v1/managed-sessions/{id}/lease: renew (or set, or clear)
// the session's lease. A session the reaper already took is not found.
//
// active is the owner reporting that the session is in use even though no
// call reaches it: work running inside the agent process after the turn ended
// (a Hermes background delegation). It counts as activity, so it resets the
// idle clock; a plain renewal does not. An owner sends it only while it can
// name that work.
func (s *HermesACPSession) RenewLease(owner string, ttl time.Duration, clear, active bool) error {
	if ttl < 0 {
		return fmt.Errorf("%w: ttl_secs must not be negative", ErrInvalidManagedSession)
	}
	s.mu.Lock()
	reaped := s.reaped
	s.mu.Unlock()
	if reaped != "" {
		return fmt.Errorf("%w: session %s was detached (%s); resume it", ErrManagedSessionNotFound, s.id, reaped)
	}
	s.setLease(owner, ttl, clear)
	if active {
		s.noteActivity()
	}
	return nil
}

func (s *HermesACPSession) live() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveLocked()
}

// liveLocked is live() with s.mu held. A session the reaper took reads as
// gone, not as a conflict: the client's answer to a 404 is to resume it.
func (s *HermesACPSession) liveLocked() error {
	if s.reaped != "" {
		return fmt.Errorf("%w: session %s was detached (%s); resume it", ErrManagedSessionNotFound, s.id, s.reaped)
	}
	if s.state != StateLive {
		return fmt.Errorf("%w: session %s is %s", ErrSessionNotLive, s.id, s.state)
	}
	return nil
}

// Prompt starts a turn and returns its id at once; the turn runs in the
// kernel and ends with a turn_end event. content is either a string or an
// ACP content-block array (passed through verbatim).
func (s *HermesACPSession) Prompt(content json.RawMessage) (string, error) {
	if err := s.live(); err != nil {
		return "", err
	}
	blocks := content
	var text string
	if json.Unmarshal(content, &text) == nil {
		blocks, _ = json.Marshal([]map[string]any{{"type": "text", "text": text}})
	}
	s.mu.Lock()
	if err := s.liveLocked(); err != nil { // re-check under the lock that registers the turn: it may have changed since live()
		s.mu.Unlock()
		return "", err
	}
	// A forward not yet answered may still turn out to be a turn of its own (see Redirect): starting one now
	// would run two on the session and leave the forward untracked.
	if s.turn != nil || s.fwdPending > 0 {
		s.mu.Unlock()
		return "", ErrTurnInFlight
	}
	// Checked under the lock that registers the turn: BeginDrain sets the flag
	// first and then snapshots every session under this same lock, so a turn
	// that registers here is either refused or seen by the drain record.
	if s.proc.d.draining.Load() {
		s.mu.Unlock()
		return "", ErrDraining
	}
	turn := &hermesTurn{id: "t" + strconv.FormatUint(s.turnSeq.Add(1), 10), startedAt: time.Now(), prompt: blocks}
	s.turn = turn
	// Registered under the same lock the reaper decides under (reapVerdict):
	// a session with a turn is never reaped, and one already reaped refused above.
	s.lastActivity = turn.startedAt
	if s.leaseTTL > 0 {
		s.leaseExpires = turn.startedAt.Add(s.leaseTTL)
	}
	s.mu.Unlock()

	s.ring.Append(MSEventTurnStart, map[string]any{"turn_id": turn.id, "prompt": blocks})
	conn := s.proc.currentConn()
	go func() {
		var res struct {
			StopReason string `json:"stopReason"`
		}
		err := conn.Call(context.Background(), "session/prompt", map[string]any{"sessionId": s.id, "prompt": blocks}, &res)
		end := map[string]any{"turn_id": turn.id, "stop_reason": res.StopReason}
		if err != nil {
			if errors.Is(err, acprpc.ErrClosed) {
				err = errors.New("agent process exited")
			}
			end["error"] = err.Error()
		}
		s.mu.Lock()
		if s.turn == turn {
			s.turn = nil
		}
		s.mu.Unlock()
		s.ring.Append(MSEventTurnEnd, end)
	}()
	return turn.id, nil
}

// redirectAck is the text Hermes streams when it folds a prompt into the running turn
// (acp_adapter/server.py: "Redirected the active turn with your correction."). Hermes answers a fold-in
// with this one message and stopReason end_turn; an agent that instead ran the prompt as a turn of its
// own does not say it. Speed cannot tell the two apart, so the kernel requires the ack.
const redirectAck = "Redirected the active turn"

// sawRedirectAck reports whether an agent_message_chunk carrying redirectAck was appended after seq.
func (s *HermesACPSession) sawRedirectAck(seq uint64) bool {
	sub := s.ring.Subscribe(seq, 1)
	defer s.ring.Unsubscribe(sub)
	for _, ev := range sub.Replay {
		if ev.Kind != MSEventSessionUpdate {
			continue
		}
		var u struct {
			Variant string `json:"sessionUpdate"`
			Content struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(ev.Data, &u) == nil && u.Variant == "agent_message_chunk" && strings.Contains(u.Content.Text, redirectAck) {
			return true
		}
	}
	return false
}

// ErrNoTurnInFlight is returned by Redirect when the turn it would redirect
// has already ended; the caller starts a normal turn instead.
var ErrNoTurnInFlight = errors.New("managed session: no turn in flight")

// forwardGrace is how long a forwarded prompt may stay unanswered before the
// kernel concludes the agent took it as a NEW turn, not a redirect. A redirect
// is answered at once ("Redirected the active turn", stopReason end_turn).
var forwardGrace = 2 * time.Second

// promptIsTextOnly reports whether every block is a text block. Hermes
// redirects only text-only prompts; rich media falls back to its own
// next-turn queue, which the kernel could not track.
func promptIsTextOnly(blocks json.RawMessage) bool {
	var bs []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(blocks, &bs) != nil || len(bs) == 0 {
		return false
	}
	for _, b := range bs {
		if b.Type != "text" {
			return false
		}
	}
	return true
}

// Redirect sends content to the agent as a session/prompt WHILE a turn runs.
// ACP has no separate redirect method: an agent that supports it (Hermes:
// state.is_running, agent.redirect) folds the prompt into the running turn and
// answers end_turn at once. The kernel does not open a second turn: the running
// turn keeps its id and ends with its own turn_end; the forward is recorded as
// a prompt_forwarded event. Returns the id of the turn it was sent into.
//
// Text-only content only (ErrTurnInFlight otherwise, the old behaviour).
// ErrNoTurnInFlight means the turn ended first: call Prompt.
//
// Race: if the turn ends between this check and the agent receiving the
// prompt, the agent starts a fresh turn. That shows as a call still pending
// after forwardGrace; the kernel then adopts it as the session's turn
// (turn_start ... turn_end) so a running turn is never untracked.
func (s *HermesACPSession) Redirect(content json.RawMessage) (string, error) {
	blocks := content
	var text string
	if json.Unmarshal(content, &text) == nil {
		blocks, _ = json.Marshal([]map[string]any{{"type": "text", "text": text}})
	}
	s.mu.Lock()
	if err := s.liveLocked(); err != nil {
		s.mu.Unlock()
		return "", err
	}
	turn := s.turn
	if turn == nil {
		s.mu.Unlock()
		return "", ErrNoTurnInFlight
	}
	if !promptIsTextOnly(blocks) {
		s.mu.Unlock()
		return "", ErrTurnInFlight
	}
	if s.fwdPending > 0 { // one forward at a time: a second could not be told apart from the first's answer
		s.mu.Unlock()
		return "", ErrTurnInFlight
	}
	if s.proc.d.draining.Load() {
		s.mu.Unlock()
		return "", ErrDraining
	}
	s.fwdPending++ // released below, in the same critical section that adopts or resolves the forward
	turn.forwards = append(turn.forwards, blocks)
	s.lastActivity = time.Now()
	if s.leaseTTL > 0 {
		s.leaseExpires = s.lastActivity.Add(s.leaseTTL)
	}
	s.mu.Unlock()
	fid := "f" + strconv.FormatUint(s.turnSeq.Add(1), 10)
	conn := s.proc.currentConn()
	startSeq := s.ring.LastSeq()
	grace := forwardGrace // read here, on the caller's goroutine: the forward goroutine outlives tests that retune it
	go func() {
		type outcome struct {
			stop string
			err  error
		}
		done := make(chan outcome, 1)
		go func() {
			var res struct {
				StopReason string `json:"stopReason"`
			}
			err := conn.Call(context.Background(), "session/prompt", map[string]any{"sessionId": s.id, "prompt": blocks}, &res)
			done <- outcome{res.StopReason, err}
		}()
		var adopted *hermesTurn
		var o outcome
		select {
		case o = <-done:
		case <-time.After(grace):
			// Still unanswered: Hermes answers a redirect at once, so the agent took this as a turn of its own.
			// Prompt() is refused while fwdPending > 0, so nothing else can hold the slot unless the original turn
			// is somehow still running; then the call is just slow, and we keep waiting for it.
			s.mu.Lock()
			if s.turn == nil {
				adopted = &hermesTurn{id: fid, startedAt: time.Now(), prompt: blocks}
				s.turn = adopted
			}
			s.mu.Unlock()
			if adopted != nil {
				s.ring.Append(MSEventTurnStart, map[string]any{"turn_id": adopted.id, "prompt": blocks})
				// A forward adopted as a turn while the kernel drains is a turn the
				// drain snapshot never saw: record it before Close cancels it.
				if s.proc.d.draining.Load() {
					s.proc.d.recordDrainCancel(s, time.Now().Add(drainBudget))
				}
			}
			o = <-done
		}
		confirmed := adopted == nil && o.err == nil && o.stop == "end_turn" && s.sawRedirectAck(startSeq)
		s.mu.Lock()
		s.fwdPending--
		if adopted != nil && s.turn == adopted {
			s.turn = nil
		}
		s.mu.Unlock()
		if o.err != nil && errors.Is(o.err, acprpc.ErrClosed) {
			o.err = errors.New("agent process exited")
		}
		errText := ""
		if o.err != nil {
			errText = o.err.Error()
		}
		switch {
		case adopted != nil: // the agent ran it as a turn that outlived the grace
			end := map[string]any{"turn_id": adopted.id, "stop_reason": o.stop}
			if errText != "" {
				end["error"] = errText
			}
			s.ring.Append(MSEventTurnEnd, end)
		case confirmed: // Hermes folded it into the running turn
			s.ring.Append(MSEventPromptForwarded, map[string]any{"turn_id": turn.id, "forward_id": fid, "prompt": blocks, "stop_reason": o.stop, "confirmed": true})
		case errText != "": // the call failed: say so, claim nothing
			s.ring.Append(MSEventPromptForwarded, map[string]any{"turn_id": turn.id, "forward_id": fid, "prompt": blocks, "stop_reason": o.stop, "confirmed": false, "error": errText})
		default: // answered without the ack: the agent ran it as a turn of its own, and fast
			s.ring.Append(MSEventTurnStart, map[string]any{"turn_id": fid, "prompt": blocks})
			s.ring.Append(MSEventTurnEnd, map[string]any{"turn_id": fid, "stop_reason": o.stop})
		}
	}()
	return turn.id, nil
}

// Cancel sends session/cancel and resolves parked permissions as cancelled
// (the ACP contract: a cancelled turn's pending permission requests answer
// "cancelled").
func (s *HermesACPSession) Cancel() error {
	if err := s.live(); err != nil {
		return err
	}
	s.noteActivity()
	s.cancelAllPermissions("turn cancelled")
	conn, sent := s.proc.currentConn(), make(chan error, 1)
	go func() { sent <- conn.Notify("session/cancel", map[string]any{"sessionId": s.id}) }()
	select {
	case err := <-sent:
		return err
	case <-time.After(cancelWriteWait):
		return errAgentNotReading
	}
}

// cancelWriteWait bounds the write of a session/cancel. An agent that stopped
// reading leaves the write waiting behind its full pipe, and whoever stops the
// turn has to get as far as stopping the process, which also ends that write.
const cancelWriteWait = time.Second

var errAgentNotReading = errors.New("managed session: the agent is not reading its input")

// permissionKeepingModes are the session modes known to keep every guarded
// action behind session/request_permission. Hermes offers default |
// accept_edits | dont_ask: accept_edits applies file edits without asking and
// dont_ask asks nothing, so either would take an action around the typed
// approval. "plan" (no actions at all) is allowed for agents that offer it.
// Anything not listed is refused, so a new or renamed bypass mode
// (bypassPermissions, yolo, auto-approve, ...) fails closed.
var permissionKeepingModes = map[string]bool{"default": true, "plan": true}

// ErrModeBypassesApproval: the mode would let the agent act without asking.
var ErrModeBypassesApproval = errors.New("managed session: mode would bypass permission requests")

// ModeRefusedError is SetMode's refusal of a mode outside
// permissionKeepingModes. errors.Is(err, ErrModeBypassesApproval) holds.
type ModeRefusedError struct{ Mode string }

func (e *ModeRefusedError) Error() string {
	return fmt.Sprintf("mode %q is refused: only modes that keep every action behind a permission request "+
		"(default, plan) may be set; approval is a typed answer from the owner, and a mode may not skip it", e.Mode)
}

func (e *ModeRefusedError) Is(target error) bool { return target == ErrModeBypassesApproval }

func checkPermissionMode(modeID string) error {
	if permissionKeepingModes[modeID] {
		return nil
	}
	return &ModeRefusedError{Mode: modeID}
}

// SetMode calls session/set_mode with a mode from permissionKeepingModes;
// any other mode is refused (typed, logged) before it reaches the agent.
func (s *HermesACPSession) SetMode(ctx context.Context, modeID string) error {
	if err := checkPermissionMode(modeID); err != nil {
		log.Printf("managed session %s: set_mode refused: %v", s.id, err)
		return err
	}
	if err := s.live(); err != nil {
		return err
	}
	s.noteActivity()
	if err := s.proc.currentConn().Call(ctx, "session/set_mode", map[string]any{"sessionId": s.id, "modeId": modeID}, nil); err != nil {
		return err
	}
	s.mu.Lock()
	s.mode = modeID
	s.mu.Unlock()
	s.proc.d.persistSettings(s)
	return nil
}

// SetModel calls session/set_model (Hermes rebuilds the session's agent on
// modelId and keeps its history; an agent without it gets set_config_option,
// see callSetModel). Hermes resolves a named custom provider
// only from the full "custom:<provider>:<model>" form; the id is passed
// through verbatim and remembered so a crash-restart re-applies it.
func (s *HermesACPSession) SetModel(ctx context.Context, modelID string) error {
	if err := s.live(); err != nil {
		return err
	}
	s.noteActivity()
	if err := callSetModel(ctx, s.proc.currentConn(), s.id, modelID); err != nil {
		return err
	}
	s.mu.Lock()
	s.model = modelID
	s.mu.Unlock()
	s.proc.d.persistSettings(s)
	return nil
}

// callSetModel moves a session to modelID: ACP session/set_model, or, for an
// agent that does not implement it (JSON-RPC method-not-found), the
// session/set_config_option "model" option, which is how opencode's ACP agent
// changes models (runtime class "opencode"; it takes "<provider>/<model>").
// Any other refusal is returned as is: the agent knew the method and said no.
func callSetModel(ctx context.Context, conn *acprpc.Conn, sessionID, modelID string) error {
	err := conn.Call(ctx, "session/set_model", map[string]any{"sessionId": sessionID, "modelId": modelID}, nil)
	var rpcErr *acprpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != acprpc.CodeMethodNotFound {
		return err
	}
	return conn.Call(ctx, "session/set_config_option",
		map[string]any{"sessionId": sessionID, "configId": "model", "value": modelID}, nil)
}

// reapplySettings restores the mode and model a client chose after a
// crash-restart's session/load, which rebuilds the session from the agent's
// store with its defaults. Best effort: a failure is recorded on the event
// stream, not fatal (the session is usable, only on the default setting).
func (s *HermesACPSession) reapplySettings(ctx context.Context, conn *acprpc.Conn) {
	s.mu.Lock()
	mode, model := s.mode, s.model
	s.mu.Unlock()
	if model != "" {
		if err := callSetModel(ctx, conn, s.id, model); err != nil {
			s.ring.Append(MSEventState, map[string]any{"state": s.State().String(), "error": "restart: re-apply model: " + err.Error()})
		}
	}
	if mode != "" {
		if err := checkPermissionMode(mode); err != nil {
			// A mode recorded before the allowlist (or edited on disk) is not
			// put back: the agent restarts in its default mode.
			log.Printf("managed session %s: restart: recorded mode not re-applied: %v", s.id, err)
			s.ring.Append(MSEventState, map[string]any{"state": s.State().String(), "error": "restart: re-apply mode: " + err.Error()})
			s.mu.Lock()
			s.mode = ""
			s.mu.Unlock()
			return
		}
		if err := conn.Call(ctx, "session/set_mode", map[string]any{"sessionId": s.id, "modeId": mode}, nil); err != nil {
			s.ring.Append(MSEventState, map[string]any{"state": s.State().String(), "error": "restart: re-apply mode: " + err.Error()})
		}
	}
}

// parkPermission records a request, emits it, and blocks until answered,
// cancelled or timed out. Returns the chosen option id ("" = cancelled).
//
// With an approval broker (approval.native on) the request is also a broker
// hold, and the only answer that can select an option is the owner's typed
// approval.Response on that hold. Without one, nothing can select an option:
// the request resolves cancelled when cancelled or at the timeout.
func (s *HermesACPSession) parkPermission(params json.RawMessage) string {
	pp := &pendingPermission{
		ID:        "perm-" + strconv.FormatUint(s.permSeq.Add(1), 10),
		Params:    params,
		CreatedAt: time.Now().UTC(),
		answer:    make(chan string, 1),
	}
	broker := s.approvals
	var held approval.Hold
	if broker != nil {
		h, err := broker.Raise(params)
		if err != nil {
			// A request the broker cannot hold (no options, duplicate ids, not
			// JSON) cannot be answered by anyone: deny it now.
			log.Printf("managed session %s: permission request not held, denied: %v", s.id, err)
			s.ring.Append(MSEventPermissionRequest, map[string]any{"request_id": pp.ID, "params": params})
			s.ring.Append(MSEventPermissionResolved, map[string]any{"request_id": pp.ID, "outcome": "cancelled", "by": "unholdable"})
			return ""
		}
		pp.HoldID, pp.ContentHash = string(h.ID), h.ContentHash
		held = h
	}
	s.mu.Lock()
	if s.perms == nil {
		s.perms = map[string]*pendingPermission{}
	}
	s.perms[pp.ID] = pp
	s.mu.Unlock()
	ev := map[string]any{"request_id": pp.ID, "params": params}
	if pp.HoldID != "" {
		ev["hold_id"], ev["content_hash"], ev["answer_at"] = pp.HoldID, pp.ContentHash, "/v1/approvals/"+pp.HoldID
	}
	s.ring.Append(MSEventPermissionRequest, ev)

	var typed chan acpOutcome
	if broker != nil {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		typed = make(chan acpOutcome, 1)
		go func() {
			r := broker.Await(ctx, approval.HoldID(pp.HoldID))
			if r.Outcome.Selected != nil {
				typed <- acpOutcome{option: string(r.Outcome.Selected.OptionId)}
				return
			}
			typed <- acpOutcome{}
		}()
	}
	// The wait is the driver's, or with WaitFromHold the hold's own
	// deadline (the broker's TTL when it was raised).
	wait := s.permTO
	if broker != nil && s.waitHold && !held.ExpiresAt.IsZero() {
		wait = time.Until(held.ExpiresAt)
	}
	// A standing grant (room autonomy) may answer it now; the broker records
	// that answer as such, and the select below releases it as usual.
	answeredBy := "owner"
	if broker != nil && s.onHeld != nil {
		if by := s.onHeld(s.id, s.room, held); by != "" {
			answeredBy = by
		}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case opt := <-pp.answer: // cancelled (ResolvePermission "", cancelAllPermissions)
		if broker != nil {
			broker.Cancel(approval.HoldID(pp.HoldID))
			// An owner answer accepted in the same instant lost the race: the
			// agent is told cancelled, and the record says so.
			broker.NoteUnreleased(approval.HoldID(pp.HoldID), "the request was cancelled before the answer reached the agent")
		}
		return opt
	case o := <-typed:
		if s.takePermission(pp.ID) == nil {
			// Cancelled at the same moment: the cancel path already answered
			// the ring, and the agent is told cancelled.
			if o.option != "" {
				broker.NoteUnreleased(approval.HoldID(pp.HoldID), "the request was cancelled before the answer reached the agent")
			}
			return ""
		}
		if o.option == "" {
			s.ring.Append(MSEventPermissionResolved, map[string]any{"request_id": pp.ID, "outcome": "cancelled", "by": "timeout", "hold_id": pp.HoldID})
			return ""
		}
		s.noteActivity()
		s.ring.Append(MSEventPermissionResolved, map[string]any{"request_id": pp.ID, "outcome": "selected", "option_id": o.option,
			"by": answeredBy, "hold_id": pp.HoldID})
		return o.option
	case <-timer.C:
		if broker != nil {
			broker.Expire(approval.HoldID(pp.HoldID))
			broker.NoteUnreleased(approval.HoldID(pp.HoldID), "the request timed out before the answer reached the agent")
		}
		if s.takePermission(pp.ID) != nil {
			s.ring.Append(MSEventPermissionResolved, map[string]any{"request_id": pp.ID, "outcome": "cancelled", "by": "timeout"})
		}
		return ""
	}
}

// acpOutcome is a broker hold's result as the driver needs it: the selected
// option id, or "" for cancelled.
type acpOutcome struct{ option string }

func (s *HermesACPSession) takePermission(id string) *pendingPermission {
	s.mu.Lock()
	defer s.mu.Unlock()
	pp := s.perms[id]
	delete(s.perms, id)
	return pp
}

// ResolvePermission answers a parked request through the untyped route. Only
// a cancel (optionID "") is accepted: it resolves the request as cancelled, a
// deny, and ends its broker hold. Any option id is an allow (or a choice the
// agent would act on) and is refused with *PermissionTypedOnlyError, which
// names the hold the owner answers at /v1/approvals/<id>; the request stays
// parked.
func (s *HermesACPSession) ResolvePermission(requestID, optionID string) error {
	s.mu.Lock()
	pp := s.perms[requestID]
	s.mu.Unlock()
	if pp == nil {
		return ErrPermissionNotFound
	}
	if optionID != "" {
		err := &PermissionTypedOnlyError{RequestID: requestID, HoldID: pp.HoldID}
		log.Printf("managed session %s: untyped permission answer refused (option %q): %v", s.id, optionID, err)
		return err
	}
	pp = s.takePermission(requestID)
	if pp == nil {
		return ErrPermissionNotFound
	}
	s.noteActivity()
	outcome := "selected"
	if optionID == "" {
		outcome = "cancelled"
	}
	s.ring.Append(MSEventPermissionResolved, map[string]any{"request_id": requestID, "outcome": outcome, "option_id": optionID, "by": "client"})
	pp.answer <- optionID
	return nil
}

func (s *HermesACPSession) cancelAllPermissions(by string) {
	s.mu.Lock()
	perms := s.perms
	s.perms = map[string]*pendingPermission{}
	s.mu.Unlock()
	for id, pp := range perms {
		s.ring.Append(MSEventPermissionResolved, map[string]any{"request_id": id, "outcome": "cancelled", "by": by})
		pp.answer <- ""
	}
}

// ── driver operations ───────────────────────────────────────────────────────

// Create starts a new session (fresh process + session/new), forks an
// existing managed session (its process + session/fork), or loads an
// on-disk session (fresh process + session/load). A load of an id that is
// already Live or restarting returns that session (idempotent attach,
// ADR-093 §6); overlapping loads of one id share a single process.
func (d *HermesACPDriver) Create(ctx context.Context, opts HermesACPOpts) (*HermesACPSession, error) {
	if opts.ForkOf != "" && opts.Load != "" {
		return nil, fmt.Errorf("%w: fork_of and load are mutually exclusive", ErrInvalidManagedSession)
	}
	if opts.Room != "" && !validRoomID(opts.Room) {
		return nil, fmt.Errorf("%w: room must match %s", ErrInvalidManagedSession, roomIDPattern)
	}
	if opts.LeaseTTLSecs < 0 {
		return nil, fmt.Errorf("%w: lease_ttl_secs must not be negative", ErrInvalidManagedSession)
	}
	opts.requested = requestedSessionShape{profile: opts.Profile, cwd: opts.Cwd, mcp: len(opts.McpServers) > 0}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil, errors.New("hermes-acp: driver closed")
	}
	if d.draining.Load() {
		d.mu.Unlock()
		return nil, ErrDraining
	}
	var parent *HermesACPSession
	if opts.ForkOf != "" {
		parent = d.sessions[opts.ForkOf]
		if parent == nil {
			d.mu.Unlock()
			return nil, fmt.Errorf("%w: fork_of %s", ErrManagedSessionNotFound, opts.ForkOf)
		}
	}
	if opts.Load == "" {
		d.mu.Unlock()
		if parent == nil && opts.Room == "" {
			opts.Room = roomFromOwner(opts.Owner)
		}
		return d.create(ctx, opts, parent, nil)
	}
	// resume is the durable record of a cold load (the id is not resident):
	// its recorded mode and model are put back once the load succeeds.
	var resume *managedSessionRecord
	// Decided under d.mu so two resumes of one id cannot both start a
	// process. Live: return it. Starting: the driver's own crash-restart is
	// in flight; return it too (the caller sees state=starting and tails
	// events) instead of racing it with a second process for the same id.
	if existing := d.sessions[opts.Load]; existing != nil {
		if st := existing.State(); st == StateLive || st == StateStarting {
			d.mu.Unlock()
			if opts.AllowClass != nil && !opts.AllowClass(existing.class) {
				return nil, fmt.Errorf("%w: caller may not attach this session", ErrManagedSessionForbidden)
			}
			if !actorMayTake(opts, existing.actor) {
				return nil, fmt.Errorf("%w: caller may not attach this session", ErrManagedSessionForbidden)
			}
			// Every resume path (live, crashed, cold, shared load) refuses a
			// request that names a class other than the session's own.
			if opts.Class != "" && opts.Class != existing.class {
				return nil, fmt.Errorf("%w: a resume cannot change a session's class", ErrManagedSessionForbidden)
			}
			// An attach is a client using the session: it resets the idle
			// clock, renews a held lease, and may set (or move) the lease.
			existing.noteActivity()
			if opts.Owner != "" || opts.LeaseTTLSecs > 0 {
				existing.setLease(opts.Owner, time.Duration(opts.LeaseTTLSecs)*time.Second, false)
			}
			return existing, nil
		}
		// Registered but not running (e.g. Crashed): the resume keeps the
		// session's original class, and the caller needs authority over it.
		// Authority is checked first and no refusal names the recorded class,
		// so a caller cannot probe another session's class.
		if opts.AllowClass != nil && !opts.AllowClass(existing.class) {
			d.mu.Unlock()
			return nil, fmt.Errorf("%w: caller may not attach this session", ErrManagedSessionForbidden)
		}
		if !actorMayTake(opts, existing.actor) {
			d.mu.Unlock()
			return nil, fmt.Errorf("%w: caller may not attach this session", ErrManagedSessionForbidden)
		}
		if existing.actor != "" {
			opts.Actor = existing.actor // the actor is the creator's, kept across a resume
		}
		if opts.Class != "" && opts.Class != existing.class {
			d.mu.Unlock()
			return nil, fmt.Errorf("%w: a resume cannot change a session's class", ErrManagedSessionForbidden)
		}
		opts.Class = existing.class
		if opts.Room != "" && opts.Room != existing.room {
			d.mu.Unlock()
			return nil, fmt.Errorf("%w: a resume cannot change a session's room", ErrManagedSessionForbidden)
		}
		opts.Room = existing.room
		// Same resume shape as a cold load, from the registered session.
		rec := existing.sessionRecord()
		if opts.Class == "" && opts.Profile == "" {
			opts.Profile = rec.Profile
		}
		if opts.Cwd == "" {
			opts.Cwd = rec.Cwd
		}
		resume = &rec
	}
	if d.sessions[opts.Load] == nil && d.loads[opts.Load] == nil {
		// Cold load: the id is not resident (kernel restart). The recorded
		// class is the ground truth: the request may not change it, and
		// omitting it inherits the record (never a downgrade to the default).
		rec, err := d.loadRecord(opts.Load)
		if err != nil {
			// Fail closed and classify it the way DeleteAuthorized does: an
			// unreadable record is a data-integrity refusal (403), not an
			// upstream agent failure (502).
			d.mu.Unlock()
			return nil, fmt.Errorf("%w: %v", ErrManagedSessionForbidden, err)
		}
		if opts.AllowClass != nil && !opts.AllowClass(rec.Class) {
			d.mu.Unlock()
			return nil, fmt.Errorf("%w: caller may not attach this session", ErrManagedSessionForbidden)
		}
		// Records written before the actor was kept carry none, and any
		// caller with authority over the class may resume them, as before.
		if !actorMayTake(opts, rec.Actor) {
			d.mu.Unlock()
			return nil, fmt.Errorf("%w: caller may not attach this session", ErrManagedSessionForbidden)
		}
		if rec.Actor != "" {
			opts.Actor = rec.Actor
		}
		if opts.Class != "" && opts.Class != rec.Class {
			d.mu.Unlock()
			return nil, fmt.Errorf("%w: a resume cannot change a session's class", ErrManagedSessionForbidden)
		}
		opts.Class = rec.Class
		if rec.Room != "" {
			if opts.Room != "" && opts.Room != rec.Room {
				d.mu.Unlock()
				return nil, fmt.Errorf("%w: a resume cannot change a session's room", ErrManagedSessionForbidden)
			}
			opts.Room = rec.Room
		} else if opts.Room == "" {
			// A record with no room accepts the request's room, so the
			// owner label may name it the same way.
			opts.Room = roomFromOwner(opts.Owner)
		}
		// The recorded creation shape fills what the request left out: a
		// default-class session comes back under the profile it was created
		// with (a class owns its profile, so a classed one never takes it
		// from here), in its cwd.
		if opts.Class == "" && opts.Profile == "" {
			opts.Profile = rec.Profile
		}
		if opts.Cwd == "" {
			opts.Cwd = rec.Cwd
		}
		resume = &rec
	}
	if claim := d.loads[opts.Load]; claim != nil { // a load of this id is in flight: share it
		d.mu.Unlock()
		select {
		case <-claim.done:
			// Every caller needs authority over the class the load resolved to.
			if claim.sess != nil && opts.AllowClass != nil && !opts.AllowClass(claim.sess.class) {
				return nil, fmt.Errorf("%w: caller may not attach this session", ErrManagedSessionForbidden)
			}
			if claim.sess != nil && !actorMayTake(opts, claim.sess.actor) {
				return nil, fmt.Errorf("%w: caller may not attach this session", ErrManagedSessionForbidden)
			}
			// Same rule as the resident and cold paths: a resume cannot
			// change the session's class, even when it joins a shared load.
			if claim.sess != nil && opts.Class != "" && opts.Class != claim.sess.class {
				return nil, fmt.Errorf("%w: a resume cannot change a session's class", ErrManagedSessionForbidden)
			}
			return claim.sess, claim.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	claim := &loadClaim{done: make(chan struct{})}
	d.loads[opts.Load] = claim
	d.mu.Unlock()

	claim.sess, claim.err = d.create(ctx, opts, parent, resume)

	d.mu.Lock()
	delete(d.loads, opts.Load)
	cancelled := claim.cancelled
	d.mu.Unlock()
	if cancelled && claim.sess != nil {
		// Delete(id) landed while the load was in flight and found nothing
		// registered yet: honour it now, so a deleted id is not resurrected.
		_ = d.Delete(claim.sess.id)
		claim.sess, claim.err = nil, fmt.Errorf("%w: %s deleted during load", ErrManagedSessionNotFound, opts.Load)
	}
	close(claim.done)
	return claim.sess, claim.err
}

// create does the spawning for Create; callers have already resolved the
// fork parent and (for loads) claimed the id. resume, for a load, is the
// session's recorded shape: its mode and model are put back after the load.
func (d *HermesACPDriver) create(ctx context.Context, opts HermesACPOpts, parent *HermesACPSession, resume *managedSessionRecord) (*HermesACPSession, error) {
	mcp := opts.McpServers
	if mcp == nil {
		mcp = []json.RawMessage{}
	}
	var proc *hermesProcess
	var receipt *RuntimeClassReceipt
	if parent != nil {
		if err := parent.live(); err != nil {
			return nil, err
		}
		proc = parent.proc
		if opts.Cwd == "" {
			opts.Cwd = parent.cwd
		}
		if opts.Profile == "" {
			opts.Profile = parent.profile
		}
		// Room and actor are inherited. Cross-room fork is not in G0, so a
		// room that differs from the parent's is refused.
		// Authority over the parent's class comes first, and no refusal
		// names the parent's class or room.
		if opts.AllowClass != nil && !opts.AllowClass(parent.class) {
			return nil, fmt.Errorf("%w: caller may not fork this session", ErrManagedSessionForbidden)
		}
		if !actorMayTake(opts, parent.actor) {
			return nil, fmt.Errorf("%w: caller may not fork this session", ErrManagedSessionForbidden)
		}
		if opts.Room != "" && opts.Room != parent.room {
			return nil, fmt.Errorf("%w: cross-room fork is not supported", ErrManagedSessionForbidden)
		}
		opts.Room = parent.room
		if parent.actor != "" {
			opts.Actor = parent.actor
		}
		// A fork runs in its parent's process, so it has the parent's class.
		if opts.Class != "" && opts.Class != parent.class {
			return nil, fmt.Errorf("%w: a fork cannot change its parent's class", ErrManagedSessionForbidden)
		}
		opts.Class = parent.class
		// A fork runs in the parent's process and inherits the parent's class,
		// so no class policy is re-resolved here to check request-supplied
		// servers against; and the fork's receipt is the parent's receipt,
		// which records the servers the PARENT was started with. Refuse
		// mcp_servers on the fork path outright rather than thread them into
		// the session/fork RPC under a receipt that never mentions them (the
		// pre-fix bypass: POST fork_of=<parent> + mcp_servers handed a forked
		// session tools no audit trail records, on any parent class).
		if len(opts.McpServers) > 0 {
			return nil, fmt.Errorf("%w: mcp_servers come from the forked session's parent and may not be sent", ErrInvalidManagedSession)
		}
		// A restricted caller forks a default-class parent into the
		// parent's own profile and cwd. A classed parent's fork is held to
		// the class's policy, whoever the caller, as a create is: the class
		// owns the profile, and a cwd other than the parent's is resolved
		// through the class (cwdPolicy fixed refuses it).
		if parent.class != "" {
			cwd, err := d.classForkCwd(parent, opts.requested)
			if err != nil {
				return nil, err
			}
			opts.Cwd = cwd
		} else if opts.Restricted && ((opts.requested.cwd != "" && opts.requested.cwd != parent.cwd) ||
			(opts.requested.profile != "" && opts.requested.profile != parent.profile)) {
			return nil, fmt.Errorf("%w: choosing a fork's profile or cwd needs the write scope", ErrManagedSessionForbidden)
		}
		receipt = parent.receipt
		if opts.AllowClass != nil && !opts.AllowClass(opts.Class) {
			return nil, fmt.Errorf("%w: caller may not fork this session", ErrManagedSessionForbidden)
		}
	} else {
		var class *ResolvedRuntimeClass
		if opts.AllowClass != nil && !opts.AllowClass(opts.Class) {
			return nil, fmt.Errorf("%w: caller may not create runtime class %q", ErrManagedSessionForbidden, opts.Class)
		}
		if opts.Class == "" && opts.Restricted {
			resolved, err := d.checkDefaultClassRequest(opts.requested, resume)
			if err != nil {
				return nil, err
			}
			if resolved != "" {
				opts.Cwd = resolved
			}
		}
		if opts.Class != "" {
			base := d.cfg.Env
			if base == nil {
				base = os.Environ()
			}
			var err error
			if class, err = d.cfg.Classes.Resolve(opts.Class, base, opts.Cwd); err != nil {
				return nil, err
			}
			// The class owns the profile. It accepts the request's
			// mcp_servers only when its policy says "request"; every other
			// policy (none, configured) keeps the old refusal, so this is
			// the same message such a request got before.
			if opts.Profile != "" || (len(opts.McpServers) > 0 && class.McpServers != RuntimeClassMcpRequest) {
				return nil, fmt.Errorf("%w: profile and mcp_servers come from runtime class %q and may not be sent", ErrInvalidManagedSession, opts.Class)
			}
			opts.Profile, opts.Cwd = class.Profile, class.Cwd
			receipt = class.Receipt()
			if class.McpServers == RuntimeClassMcpRequest {
				// The class accepts the request's servers: they travel with
				// the session/new call and are recorded on the receipt.
				receipt.McpServers = mcp
			} else {
				mcp = []json.RawMessage{}
			}
		}
		proc = d.newProcess(opts.Profile, opts.Cwd, class)
		if _, err := proc.start(ctx); err != nil {
			// A failure caused by the caller's own context ending says
			// nothing about the class; only a genuine failure (or the
			// InitTimeout deadline, which leaves ctx live) is cached.
			if class != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
				d.markClassUnavailable(class.Name, err)
			}
			return nil, err
		}
		if class != nil {
			d.recordClassReadinessFromProcess(class, proc)
		}
	}

	cctx, cancel := context.WithTimeout(ctx, d.cfg.InitTimeout)
	defer cancel()
	var sid string
	var err error
	// Register before session/load returns: load replays history as
	// session/update notifications, which must land in the ring.
	sess := &HermesACPSession{
		profile: opts.Profile, cwd: opts.Cwd, forkOf: opts.ForkOf, room: opts.Room, class: opts.Class, receipt: receipt, actor: opts.Actor, createdAt: time.Now().UTC(),
		proc: proc, permTO: d.cfg.PermissionTimeout, approvals: d.cfg.Approvals, onHeld: d.cfg.OnHeld, waitHold: d.cfg.WaitFromHold, mcp: opts.McpServers, state: StateStarting,
		perms: map[string]*pendingPermission{},
	}
	sess.lastActivity = sess.createdAt
	if opts.Owner != "" || opts.LeaseTTLSecs > 0 {
		sess.setLease(opts.Owner, time.Duration(opts.LeaseTTLSecs)*time.Second, false)
	}
	switch {
	case parent != nil:
		var r struct {
			SessionID string `json:"sessionId"`
		}
		err = proc.currentConn().Call(cctx, "session/fork", map[string]any{"sessionId": parent.id, "cwd": opts.Cwd, "mcpServers": mcp}, &r)
		sid = r.SessionID
	case opts.Load != "":
		sid = opts.Load
		sess.id, sess.ring = sid, NewEventRing(sid, d.cfg.RingSize)
		// Both of these belong here, and the merge is the only place they meet: the test seam lets a test capture a
		// ring that is created before the load can fail (so the close below is testable at all), and the journal is
		// what 706 wires onto the same ring. The seam runs first, while the ring is still bare.
		if hook := d.cfg.afterRingCreate; hook != nil {
			hook(sess.ring)
		}
		// session/load replays the whole conversation as session/update
		// events. A session the kernel has never journaled gets that replay
		// as the start of its record; one it already has (the usual case once
		// idle sessions are reaped and resumed, session-eol.md) would get a
		// full copy of its history appended on every resume, so its journal
		// attaches after the load and records only what happens from here.
		j := newSessionJournalForSession(sess, d.cfg.JournalDir)
		if j != nil && !j.HasRecord() {
			sess.ring.SetJournal(j)
			j = nil
		}
		proc.mu.Lock()
		proc.sessions[sid] = sess
		proc.mu.Unlock()
		err = proc.currentConn().Call(cctx, "session/load", map[string]any{"sessionId": sid, "cwd": opts.Cwd, "mcpServers": mcp}, nil)
		if j != nil {
			if err == nil {
				sess.ring.SetJournal(j)
			} else {
				j.Close()
			}
		}
		if err == nil && resume != nil && (resume.Mode != "" || resume.Model != "") {
			// session/load rebuilds the session on the agent's defaults: put
			// back the mode and model it had when it was reaped (or crashed),
			// before anyone can prompt it. Best effort, like a crash-restart.
			sess.mu.Lock()
			sess.mode, sess.model = resume.Mode, resume.Model
			sess.mu.Unlock()
			sess.reapplySettings(cctx, proc.currentConn())
		}
	default:
		var r struct {
			SessionID string `json:"sessionId"`
		}
		err = proc.currentConn().Call(cctx, "session/new", map[string]any{"cwd": opts.Cwd, "mcpServers": mcp}, &r)
		sid = r.SessionID
	}
	if err == nil && sid == "" {
		err = errors.New("agent returned no sessionId")
	}
	if err != nil {
		proc.mu.Lock()
		delete(proc.sessions, sid)
		empty := len(proc.sessions) == 0
		proc.mu.Unlock()
		// The session is leaving proc.sessions without ever going live, so
		// nothing else will ever end its ring: close it here, exactly once.
		// Only the opts.Load branch has created a ring before the call; the
		// other branches leave sess.ring nil until after this point.
		if sess.ring != nil {
			sess.ring.Close()
		}
		if parent == nil && empty {
			proc.stop()
		}
		return nil, fmt.Errorf("hermes-acp: create session: %w", err)
	}
	if sess.ring == nil {
		sess.id, sess.ring = sid, NewEventRing(sid, d.cfg.RingSize)
		if j := newSessionJournalForSession(sess, d.cfg.JournalDir); j != nil {
			sess.ring.SetJournal(j)
		}
		proc.mu.Lock()
		proc.sessions[sid] = sess
		proc.mu.Unlock()
	}
	if hook := d.cfg.afterCreateCall; hook != nil {
		hook(proc)
	}
	// The process may have died while the session/new|load|fork call was in
	// flight; its watcher then already decided this session's fate. Only go
	// Live over a connection that is still current and alive (same guard as
	// the restart path), else report the death instead of registering a
	// "live" session over a dead process.
	if !proc.setIfCurrent(proc.currentConn(), sess, StateLive, nil) {
		d.detach(sess)
		return nil, fmt.Errorf("hermes-acp: create session: agent process exited during session setup")
	}

	if err := d.saveRecord(sess.sessionRecord()); err != nil && sess.class != "" {
		d.detach(sess)
		return nil, fmt.Errorf("hermes-acp: persist session class: %w", err)
	}
	d.mu.Lock()
	replaced := d.sessions[sid]
	d.sessions[sid] = sess
	d.mu.Unlock()
	if replaced != nil && replaced != sess {
		// A Crashed/Detached entry for this id (a resume of a dead session):
		// detach it so its process is stopped and its watchers see the end,
		// instead of overwriting the registry entry and orphaning both.
		d.detach(replaced)
	}
	return sess, nil
}

// Get returns a managed session or nil.
func (d *HermesACPDriver) Get(id string) *HermesACPSession {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sessions[id]
}

// List snapshots every managed session.
func (d *HermesACPDriver) List() []ManagedSessionInfo {
	d.mu.Lock()
	all := make([]*HermesACPSession, 0, len(d.sessions))
	for _, s := range d.sessions {
		all = append(all, s)
	}
	d.mu.Unlock()
	out := make([]ManagedSessionInfo, 0, len(all))
	for _, s := range all {
		out = append(out, s.Info())
	}
	return out
}

// Delete detaches a session: cancels its turn and parked permissions,
// removes it from the registry, and stops its process once no session uses
// it. Idempotent (ADR-093 §6): an unknown id is not an error.
func (d *HermesACPDriver) Delete(id string) error {
	d.removeRecord(id)
	return d.drop(id)
}

// DeleteAuthorized is Delete behind the class-authority predicate (nil = no
// restriction). The class is the resident session's, else the durable
// record's (a cold id): a record is never removed by a caller who could not
// attach the session it describes. An unreadable record fails closed.
func (d *HermesACPDriver) DeleteAuthorized(id string, allow func(class string) bool) error {
	if allow != nil {
		var class string
		if sess := d.Get(id); sess != nil {
			class = sess.class
		} else {
			rec, err := d.loadRecord(id)
			if err != nil {
				return fmt.Errorf("%w: %v", ErrManagedSessionForbidden, err)
			}
			class = rec.Class
		}
		if !allow(class) {
			return fmt.Errorf("%w: caller may not delete this session", ErrManagedSessionForbidden)
		}
	}
	return d.Delete(id)
}

// DetachAuthorized is ADR-093 §2's Detach for a client (POST {id}/detach):
// the session's process is let go (stopped once no session runs in it) and
// the session stays resumable, its durable record kept, unlike Delete. A
// client that holds a session it is not using right now (an idle room front)
// detaches it this way; the next resume reloads the conversation with its
// recorded profile, mode and model. Idempotent: an unknown id is not an error.
func (d *HermesACPDriver) DetachAuthorized(id string, allow func(class string) bool) error {
	sess := d.Get(id)
	if sess == nil {
		return nil
	}
	if allow != nil && !allow(sess.class) {
		return fmt.Errorf("%w: caller may not detach this session", ErrManagedSessionForbidden)
	}
	const why = "detached by client"
	sess.mu.Lock()
	if sess.reaped == "" {
		sess.reaped = why // every later call on it is "not found: resume it"
	}
	sess.mu.Unlock()
	d.mu.Lock()
	if d.sessions[id] == sess {
		delete(d.sessions, id)
	}
	if claim := d.loads[id]; claim != nil {
		claim.cancelled = true
	}
	d.mu.Unlock()
	d.detachWith(sess, errors.New(why+"; resume to continue"))
	return nil
}

// drop unregisters and detaches a session but keeps its durable record (Close
// at kernel shutdown must not forget which class a session belongs to).
func (d *HermesACPDriver) drop(id string) error {
	d.mu.Lock()
	s := d.sessions[id]
	delete(d.sessions, id)
	if claim := d.loads[id]; claim != nil {
		claim.cancelled = true
	}
	d.mu.Unlock()
	if s == nil {
		return nil
	}
	d.detach(s)
	return nil
}

// detach ends a session that is no longer in (or never made it into) the
// registry: cancels its turn, leaves its process, and closes its ring.
func (d *HermesACPDriver) detach(s *HermesACPSession) { d.detachWith(s, nil) }

// detachWith is detach with a reason on the final detached state event (the
// reaper says why it let the session go; nil for a client's DELETE).
func (d *HermesACPDriver) detachWith(s *HermesACPSession, why error) {
	if s.State() == StateLive {
		_ = s.Cancel() // a reaped session refuses (nothing runs in it to cancel)
	}
	p := s.proc
	p.mu.Lock()
	if p.sessions[s.id] == s {
		delete(p.sessions, s.id)
	}
	empty := len(p.sessions) == 0
	p.mu.Unlock()
	s.setState(StateDetached, why)
	if empty {
		p.stop()
	}
	s.ring.Close()
}

// recordClassReadinessFromProcess caches a ready receipt derived from a
// process that successfully initialized, so a later probe/create does not
// spawn a second expensive child for the same class.
func (d *HermesACPDriver) recordClassReadinessFromProcess(class *ResolvedRuntimeClass, p *hermesProcess) {
	p.mu.Lock()
	pv := p.protocolVersion
	caps := p.agentCapabilities
	p.mu.Unlock()
	name := class.Name
	st := ManagedSessionClassStatus{
		Class:             name,
		Status:            "ready",
		ProbedAt:          d.clockNow().UTC(),
		ProtocolVersion:   pv,
		AgentCapabilities: caps,
		Receipt:           class.Receipt(),
	}
	d.classProbeMu.Lock()
	d.classProbeCache[name] = st
	d.classProbeMu.Unlock()
}

func (d *HermesACPDriver) markClassUnavailable(name string, err error) {
	reason := ""
	if err != nil {
		reason = classUnavailableReason(err)
	}
	st := ManagedSessionClassStatus{
		Class:    name,
		Status:   "unavailable",
		ProbedAt: d.clockNow().UTC(),
		Reason:   reason,
	}
	d.classProbeMu.Lock()
	d.classProbeCache[name] = st
	d.classProbeMu.Unlock()
}

// ClassNames returns the declared (sorted) class names.
func (d *HermesACPDriver) ClassNames() []string {
	if d.cfg.Classes == nil {
		return nil
	}
	return d.cfg.Classes.Names()
}

func (d *HermesACPDriver) getCachedClassReadiness(name string) (ManagedSessionClassStatus, bool) {
	d.classProbeMu.Lock()
	defer d.classProbeMu.Unlock()
	st, ok := d.classProbeCache[name]
	return st, ok
}

// ClassStatus probes (or returns the cached receipt for) one declared class.
func (d *HermesACPDriver) ClassStatus(ctx context.Context, name string) ManagedSessionClassStatus {
	return d.probeClass(ctx, name)
}

// ProbeClass is an alias for ClassStatus.
func (d *HermesACPDriver) ProbeClass(ctx context.Context, name string) ManagedSessionClassStatus {
	return d.probeClass(ctx, name)
}

// ProbeClasses probes every declared class.
func (d *HermesACPDriver) ProbeClasses(ctx context.Context) []ManagedSessionClassStatus {
	names := d.ClassNames()
	out := make([]ManagedSessionClassStatus, 0, len(names))
	for _, n := range names {
		out = append(out, d.probeClass(ctx, n))
	}
	return out
}

// ClassStatuses is an alias for ProbeClasses.
func (d *HermesACPDriver) ClassStatuses(ctx context.Context) []ManagedSessionClassStatus {
	return d.ProbeClasses(ctx)
}

// ClassReadiness is an alias for ProbeClasses.
func (d *HermesACPDriver) ClassReadiness(ctx context.Context) []ManagedSessionClassStatus {
	return d.ProbeClasses(ctx)
}

// ReadinessReceipts is an alias for ProbeClasses.
func (d *HermesACPDriver) ReadinessReceipts(ctx context.Context) []ManagedSessionClassStatus {
	return d.ProbeClasses(ctx)
}

func (d *HermesACPDriver) probeClass(ctx context.Context, name string) ManagedSessionClassStatus {
	d.classProbeMu.Lock()
	if cached, ok := d.classProbeCache[name]; ok {
		if d.clockNow().Sub(cached.ProbedAt) < d.cfg.ProbeCacheTTL {
			d.classProbeMu.Unlock()
			return cached
		}
		// Expired: drop it and re-probe (an inflight probe is joined below).
		delete(d.classProbeCache, name)
	}
	if fl, ok := d.classProbeInflight[name]; ok {
		d.classProbeMu.Unlock()
		select {
		case <-fl.done:
		case <-ctx.Done():
			return ManagedSessionClassStatus{Class: name, Status: "unavailable", ProbedAt: d.clockNow().UTC(), Reason: ctx.Err().Error()}
		}
		if d.cfg.afterProbeWait != nil {
			d.cfg.afterProbeWait(name)
		}
		return fl.res // written before close(done): safe to read
	}
	fl := &classProbeFlight{done: make(chan struct{})}
	d.classProbeInflight[name] = fl
	d.classProbeMu.Unlock()

	// The result lands in a cache shared by every caller, so the probe must
	// not die with this caller's context. It stays bounded by InitTimeout.
	res := d.runClassProbe(context.WithoutCancel(ctx), name)

	d.classProbeMu.Lock()
	d.classProbeCache[name] = res
	delete(d.classProbeInflight, name)
	fl.res = res
	d.classProbeMu.Unlock()
	close(fl.done)
	return res
}

// classProbeFailure builds an unavailable status with a fixed category-level
// Reason; the full error goes to the kernel log only.
func (d *HermesACPDriver) classProbeFailure(name string, ts time.Time, reason string, err error) ManagedSessionClassStatus {
	log.Printf("managed-sessions: class %q probe: %s: %v", name, reason, err)
	return ManagedSessionClassStatus{Class: name, Status: "unavailable", ProbedAt: ts, Reason: reason}
}

func (d *HermesACPDriver) runClassProbe(ctx context.Context, name string) ManagedSessionClassStatus {
	ts := d.clockNow().UTC()
	if d.cfg.Classes == nil || !d.cfg.Classes.Has(name) {
		return ManagedSessionClassStatus{Class: name, Status: "unavailable", ProbedAt: ts, Reason: "unknown runtime class"}
	}
	base := d.cfg.Env
	if base == nil {
		base = os.Environ()
	}
	rc, err := d.cfg.Classes.Resolve(name, base, "")
	if err != nil {
		log.Printf("managed-sessions: class %q probe: resolve failed: %v", name, err)
		return ManagedSessionClassStatus{Class: name, Status: "unavailable", ProbedAt: ts, Reason: "class not resolvable"}
	}
	argv, env := rc.Argv, rc.Env
	cwd := rc.Cwd
	if len(argv) == 0 {
		return ManagedSessionClassStatus{Class: name, Status: "unavailable", ProbedAt: ts, Reason: "empty argv"}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = cwd
	cmd.Env = env
	cmd.Stderr = io.Discard
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return d.classProbeFailure(name, ts, "pipe setup failed", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return d.classProbeFailure(name, ts, "pipe setup failed", err)
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return ManagedSessionClassStatus{Class: name, Status: "unavailable", ProbedAt: ts, Reason: newProcessStartError(err).Error()}
	}

	conn := acprpc.NewConn(stdout, stdin, acpProbeHandler{})
	ictx, cancel := context.WithTimeout(ctx, d.cfg.InitTimeout)
	var res struct {
		ProtocolVersion   int             `json:"protocolVersion"`
		AgentInfo         json.RawMessage `json:"agentInfo"`
		AgentCapabilities json.RawMessage `json:"agentCapabilities"`
	}
	callErr := conn.Call(ictx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{"fs": map[string]any{"readTextFile": false, "writeTextFile": false}, "terminal": false},
		"clientInfo":         map[string]any{"name": "cogos-kernel", "version": "0.1"},
	}, &res)
	cancel()
	// kill and reap
	_ = cmd.Process.Kill()
	_ = cmd.Wait()

	if callErr != nil {
		return d.classProbeFailure(name, d.clockNow().UTC(), "initialize failed", callErr)
	}
	if res.ProtocolVersion != 1 {
		return ManagedSessionClassStatus{Class: name, Status: "unavailable", ProbedAt: d.clockNow().UTC(), Reason: fmt.Sprintf("unsupported protocol version %d", res.ProtocolVersion)}
	}
	caps := res.AgentCapabilities
	st := ManagedSessionClassStatus{
		Class:             name,
		Status:            "ready",
		ProbedAt:          d.clockNow().UTC(),
		ProtocolVersion:   res.ProtocolVersion,
		AgentCapabilities: caps,
		Receipt:           rc.Receipt(),
	}
	return st
}

type acpProbeHandler struct{}

func (acpProbeHandler) HandleRequest(string, json.RawMessage) (any, error) {
	return nil, &acprpc.Error{Code: acprpc.CodeMethodNotFound, Message: "not supported"}
}
func (acpProbeHandler) HandleNotification(string, json.RawMessage) {}

// TurnsInFlight counts sessions with a running turn (self-update gate seam:
// the brief says the kernel should refuse to restart while one is running).
func (d *HermesACPDriver) TurnsInFlight() int {
	n := 0
	for _, info := range d.List() {
		if info.TurnInFlight != "" {
			n++
		}
	}
	return n
}

// Close detaches every session and stops every process, a few at a time:
// each stop waits up to 3 s for its process to exit, and a kernel holding
// dozens of sessions (62 on one busy node, 2026-10-24) must not take minutes to
// shut down.
func (d *HermesACPDriver) Close() {
	d.draining.Store(true)
	d.mu.Lock()
	d.closed = true
	ids := make([]string, 0, len(d.sessions))
	all := make([]*HermesACPSession, 0, len(d.sessions))
	for id, s := range d.sessions {
		ids = append(ids, id)
		all = append(all, s)
	}
	d.mu.Unlock()
	// Record before cancelling (managed_session_drain.go): a no-op for turns
	// BeginDrain already recorded, the record for the rest.
	d.recordDrainCancels(all)
	var wg sync.WaitGroup
	sem := make(chan struct{}, reapConcurrency)
	for _, id := range ids {
		wg.Add(1)
		sem <- struct{}{}
		go func(id string) {
			defer func() { <-sem; wg.Done() }()
			_ = d.drop(id)
		}(id)
	}
	wg.Wait()
}

// checkDefaultClassRequest holds a restricted caller's request for the
// default class (no runtime class) to the default shape: no request MCP
// servers, the default profile (or the one the resumed session already
// records), and an existing cwd under one of the driver's CwdRoots. It
// returns the cwd with every symlink resolved ("" when the request sent
// none), which is what the session must be launched in: the path that was
// checked, not the one the caller spelled.
func (d *HermesACPDriver) checkDefaultClassRequest(req requestedSessionShape, resume *managedSessionRecord) (string, error) {
	if req.mcp {
		return "", fmt.Errorf("%w: sending mcp_servers needs the write scope", ErrManagedSessionForbidden)
	}
	if req.profile != "" && (resume == nil || req.profile != resume.Profile) {
		return "", fmt.Errorf("%w: a profile other than the default needs the write scope", ErrManagedSessionForbidden)
	}
	if req.cwd == "" {
		return "", nil
	}
	resolved, ok := pathUnderRoots(req.cwd, d.cfg.CwdRoots)
	if !ok {
		return "", fmt.Errorf("%w: a cwd outside the allowed roots needs the write scope", ErrManagedSessionForbidden)
	}
	return resolved, nil
}

// CheckRestrictedRequest applies, before anything is started, the checks
// Create applies to a restricted caller's new default-class session
// (checkDefaultClassRequest): POST /v1/runs uses it so a refusal leaves no
// run on the board. Requests that are not restricted, or that name a
// runtime class (whose own policy decides), pass.
func (d *HermesACPDriver) CheckRestrictedRequest(opts HermesACPOpts) error {
	if d == nil || !opts.Restricted || opts.Class != "" {
		return nil
	}
	_, err := d.checkDefaultClassRequest(requestedSessionShape{profile: opts.Profile, cwd: opts.Cwd, mcp: len(opts.McpServers) > 0}, nil)
	return err
}

// pathUnderRoots reports whether p is an existing absolute path
// equal to or below one of roots, and returns p with its symlinks resolved.
// A ".." segment anywhere in p is refused outright, before any cleaning, so
// "root/link/.." cannot climb out through a link; p itself is resolved as
// spelled (filepath.EvalSymlinks), and so is each root, and the comparison
// is between the resolved forms. A path that does not exist, or a root that
// does not, matches nothing.
func pathUnderRoots(p string, roots []string) (string, bool) {
	if !filepath.IsAbs(p) {
		return "", false
	}
	for _, seg := range strings.Split(filepath.ToSlash(p), "/") {
		if seg == ".." {
			return "", false
		}
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", false
	}
	for _, root := range roots {
		if root == "" || !filepath.IsAbs(root) {
			continue
		}
		r, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		if resolved == r || r == string(filepath.Separator) || strings.HasPrefix(resolved, r+string(filepath.Separator)) {
			return resolved, true
		}
	}
	return "", false
}
