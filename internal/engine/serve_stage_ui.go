// serve_stage_ui.go — the kernel-owned Stage UI listener (campaign observable O4).
//
// Purpose: let the kernel stand in front of the Python Stage so the tunnel can
// later point at the kernel instead of the Stage, with ZERO behavior change
// while it is off or on. It is the strangler seam: the kernel takes Stage URLs
// group by group (static files first) and proxies everything else.
//
// Opt-in. kernel.yaml:
//
//	stage_ui:
//	  addr: 127.0.0.1:7873          # empty (default) = no listener at all
//	  upstream: http://127.0.0.1:7872   # the Python stage (default shown)
//	  static_dir: /path/to/ui       # served from disk, never embedded
//	  static_prefixes: [/app-icons/] # URL prefixes eligible for static serving
//	  owned_prefixes: [/v1/rooms]  # route groups the kernel owns (see below)
//	  public_host: stage.myrgic.com  # extra Host the guard accepts (empty = loopback only)
//	  keys: shadow                  # off (default) | shadow | enforce
//	  supervise:                    # optional: keep the Python Stage upstream alive
//	    cmd: [python3, -m, stage]   # argv; an absent block = the kernel just proxies
//	    cwd: /srv/stage
//	    env_file: /etc/cogos/stage.env        # KEY=VALUE lines (optional)
//	    health_url: http://127.0.0.1:7872/healthz   # default: upstream + /healthz
//	    pidfile: /run/cogos/stage.pid         # required with the block
//	    log_file: /var/log/cogos/stage.log    # required with the block
//
// supervise (B4): with this block present the kernel starts and keeps the
// upstream alive, adopting a healthy process launchd already runs. Off by
// default, so the listener proxies to whatever is already there unchanged. The
// full contract — adoption, the 10 s check, the 30 s unhealthy replacement, the
// 2 s→60 s backoff, the Setsid detach, and the rule that env_file VALUES are
// never logged — is in the file header of stage_ui_supervisor.go.
//
//	local_auth: enforce           # off (default) | enforce
//	local_actor: <operator>       # the actor a /local grant must name (enforce)
//	connector_auth: shadow        # off (default) | shadow | enforce: the kernel checks
//	                              # /mcp tokens and /mcp-connector/<key> keys at the edge
//	connector_actor: claude-web   # the principal the key door admits. Unset: the edge
//	                              # check of a listener that proxies to the Python
//	                              # Stage defaults to claude-web (the Stage's own);
//	                              # with upstream: none the edge check and the native
//	                              # key door admit no key. The owner's own identity
//	                              # is refused everywhere: no key is admitted
//	app:                          # optional: one page served as an MCP App (off when absent)
//	  path: /srv/stage/app.html   # absolute; one self-contained HTML file, at most 8 MiB
//	  sha256: <64 hex digits>     # its digest; any other content is not served
//	  clients: [<client_id>]      # the OAuth connector clients that may read it (required)
//	  aliases: [<64 hex digits>]  # digests of earlier pages, at most 8 (optional)
//
// app: with this block present, the kernel's MCP server offers the listed
// clients the tool open_desktop and the page it opens, as the resource
// ui://cogos/desktop/<first 16 digits of sha256>. The page's WHOLE SOURCE is
// sent to the AI host of each client (its vendor's servers included), so list
// only clients of hosts the page may be shared with. A client is named by the
// client_id it signs in with at the OAuth door on /mcp, and must be one the
// kernel registers (stageOAuthRegistered). Nobody else gets the page or the
// tool: not another seat, not a connector key (a key does not say which host
// holds it), not an operator on the main /mcp. The page is the kernel's one
// page, not a listener's: it is read from this block even when addr is empty,
// serves the native doors of every listener, and is refused on a
// stage_ui_listeners entry. The file is read once at start, so a new page
// needs a new sha256 and a restart; list the old digest under aliases and
// conversations that hold its address get the current page. Any fault in the
// block, an unknown key included, is logged as an error and nothing is served;
// the kernel still starts. An empty app: is the same as none. "cogos node
// render stage-ui" does not know this key yet and refuses a file that has it,
// as it does native_doors. See mcp_stage_app.go.
//
// keys (P3b S4): "off" does nothing. "shadow" resolves the key segment of each
// /r/ /k/ /h/ request against the share-link store and compares the kernel's
// verdict with the Stage's, logging "stage-ui: key-disagree" and counting
// agreements/disagreements (GET /v1/stage/keys/shadow, scope stage:keys). It
// never changes a response; the Python Stage stays authoritative. "enforce"
// (S5) additionally answers unknown and revoked keys itself, without reaching
// the Stage; see serve_stage_ui_keys.go.
// An unrecognised value runs as off. See serve_stage_ui_keys.go.
//
// local_auth: "off" (default) trusts the guard's /local rules, exactly as
// before this config existed. "enforce" additionally requires every /local
// request — the raw spelling, the cleaned spellings the guard normalises, and
// websocket upgrades — to present a live grant with scope stage:local naming
// actor "chaz" (X-Cogos-Grant or Authorization: Bearer); otherwise the kernel
// answers 401 itself and nothing is proxied. An unrecognised value runs as
// off. See serve_stage_ui_guard.go (localGrantOK).
//
// Request routing, in order:
//
//  0. The Stage guard's request-level checks (serve_stage_ui_guard.go): lock,
//     Host allowlist, websocket Origin, /local rules, key-guess lockout.
//     A refused request never reaches static serving or the upstream.
//  1. GET /v1/stage-ui/stats is answered by the listener itself (see below).
//     It is never proxied and counts nothing. Only a loopback caller that did
//     not come through a tunnel or proxy gets the counters; anyone else 404.
//  2. GET /v1/stage-ui/supervisor is answered by the listener itself, reporting
//     the upstream supervisor's state (enabled=false when none is configured).
//     Also never proxied; see stage_ui_supervisor.go.
//  3. GET/HEAD whose path starts with one of static_prefixes AND resolves to a
//     regular file under static_dir (full request path, os.Root-confined) is
//     served from disk. The files live on disk, not in the binary, so a UI edit
//     needs no kernel release.
//  4. A cleaned path that matches an owned prefix (stage_ui.owned_prefixes) is
//     served by the listener's own Stage mux when a kernel route there matches
//     it (serve_stage_ui_kernel_routes.go); otherwise it is
//     refused with 502 Bad Gateway instead of being proxied: a route group the
//     kernel claims to own must never quietly fall through to the Python Stage,
//     because that is what hides a migration gap. The match is on the cleaned
//     path and on a path boundary: /v1/rooms owns /v1/rooms and /v1/rooms/a,
//     never /v1/roomsx. An entry that is empty or lacks the leading slash is a
//     config error, so the listener does not start with it.
//  5. Everything else, including a static-prefix path with no such file, is
//     reverse-proxied to the upstream. Falling through on a miss means the
//     static layer can only ever replace a response with a byte-for-byte file,
//     never turn a Stage 404/200 into a different status.
//     Under stage_ui.upstream: none there is no upstream and no proxy is ever
//     built: such a path answers the Stage's plain 404 and counts under
//     no_upstream, never upstream. An empty upstream is NOT none: it still
//     means DefaultStageUIUpstream (the Python Stage).
//
// Counters (P4-0b). The listener counts what it proxies by route group and what
// it refused as owned fallthrough by route group, and serves the totals as JSON
// at GET /v1/stage-ui/stats:
//
//	{"upstream": {"/v1/rooms": 4}, "owned_fallthrough": {"/v1/mods": 2}}
//
// The group key is the first two segments of the cleaned path (/v1/rooms), the
// single segment when there is only one (/health), and / for the root. A
// keyed path counts under its first segment only (/r/…, /k/…, /h/…, /pair/…),
// so no key or pairing code is ever a counter key. Both
// maps are empty until the listener sees traffic. A non-zero
// owned_fallthrough is the loud signal the migration wants: traffic is asking
// for a route the kernel owns but does not serve.
//
// Why only unkeyed paths are static by default: every Stage page shell
// (/r/{key}/dashboard/*, /h/{hkey}/*) is gated by a room or home key that the
// Python side validates, and the guard counts unknown-key misses. Serving
// those from the kernel before key validation moves into Go would change
// behavior, so they stay proxied. Only /app-icons/ (unkeyed, allowlisted
// icons; stage-protocol.md "Not covered by keys") is static by default.
//
// What the proxy forwards, and why (apps/stage/guard.py must behave exactly as
// if the request had hit the Stage port directly):
//   - Method, path (escaped form preserved), query, body, and all request
//     headers, including Cookie, Origin, Sec-Fetch-*, Content-Type, and
//     cf-connecting-ip. The guard reads Origin (cross-site socket hijack and
//     /local cross-site checks), Sec-Fetch-Site, Content-Type (/local JSON
//     only), and cf-connecting-ip (tunnel caller vs. the Stage host itself, and the
//     per-IP lockout key).
//   - Host is forwarded verbatim from the client (not rewritten to the
//     upstream's host). The guard's allowlist (loopback or the tunnel's own
//     hostname) and its /local loopback-only rule are decided on Host.
//   - WebSocket upgrades are tunneled (Upgrade/Connection and the
//     Sec-WebSocket-* headers survive), so /r/{key}/ws/pad works unchanged.
//   - Responses are streamed with immediate flushing (SSE/long polls).
//
// What it does NOT forward: the proxy adds no X-Forwarded-* / Forwarded
// headers and strips any the client sent (httputil.ReverseProxy Rewrite
// semantics). The guard does not read them; passing client-supplied ones
// through would only let a caller forge provenance.
//
// The one thing the Stage cannot see is the TCP peer: it is always the kernel
// (loopback). guard.is_self() treats a loopback peer with no cf-connecting-ip
// as "the Stage host itself" (never locked out, /local allowed). That is only safe if
// nothing but the Stage host can reach this listener, so the listener REFUSES a
// non-loopback bind address. Tunnel traffic still carries cf-connecting-ip, so
// it is classified exactly as before.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Defaults for the Stage UI listener. The address default is empty on purpose:
// the listener is opt-in.
const (
	DefaultStageUIUpstream = "http://127.0.0.1:7872"

	// StageUIUpstreamNone is the stage_ui.upstream value that means "this
	// listener has no upstream at all". An EMPTY upstream does not mean that:
	// it defaults to DefaultStageUIUpstream, the Python Stage. Under none the
	// reverse proxy and the key probe are never built, so nothing can dial an
	// upstream, and every path the listener does not serve itself (static,
	// stats, supervisor status, the OAuth metadata, status and token paths,
	// kernel routes under an owned prefix) answers the Stage's plain 404.
	// /oauth/authorize is withheld too: it POSTs the consent notice to
	// oauth.stage_notify_url, which defaults to the Python Stage. An owned
	// prefix with no
	// kernel route still answers 502, the loud migration-gap signal, and
	// counts as owned_fallthrough. "none" was never a valid upstream (it has
	// no scheme or host, so it was refused), so reserving it changes no
	// config that worked before.
	StageUIUpstreamNone = "none"
)

// resolveStageUIUpstream maps the configured upstream to its target. none
// reports the explicit no-upstream mode (target is nil). Empty keeps its
// historical meaning, DefaultStageUIUpstream.
func resolveStageUIUpstream(raw string) (target *url.URL, none bool, err error) {
	if isStageUIUpstreamNone(raw) {
		return nil, true, nil
	}
	upstream := raw
	if upstream == "" {
		upstream = DefaultStageUIUpstream
	}
	target, err = url.Parse(upstream)
	if err != nil || target.Scheme == "" || target.Host == "" {
		return nil, false, fmt.Errorf("stage_ui.upstream %q: want scheme://host:port or %q", upstream, StageUIUpstreamNone)
	}
	return target, false, nil
}

// isStageUIUpstreamNone reports whether raw is the explicit no-upstream mode.
func isStageUIUpstreamNone(raw string) bool {
	return strings.EqualFold(strings.TrimSpace(raw), StageUIUpstreamNone)
}

// DefaultStageUIStaticPrefixes are the URL prefixes served from static_dir
// when none are configured. See the file header for why only this one.
var DefaultStageUIStaticPrefixes = []string{"/app-icons/"}

// StageUIConfig is the resolved config of the Stage UI listener.
type StageUIConfig struct {
	Addr           string   // listen address; empty disables the listener
	Upstream       string   // Python stage base URL
	StaticDir      string   // directory of static front-end files (may be empty)
	StaticPrefixes []string // URL path prefixes eligible for static serving
	OwnedPrefixes  []string // route groups the kernel owns: never proxied (502 instead)
	PublicHost     string   // public hostname (e.g. stage.myrgic.com) the guard accepts besides loopback; empty = loopback only
	Keys           string   // key resolution mode: off (default) | shadow | enforce (S5)
	LocalAuth      string   // /local grant mode: off (default) | enforce
	LocalActor     string   // the actor a /local grant must name under enforce (empty refuses all)
	ConnectorAuth  string   // connector door checks: off (default) | shadow | enforce (serve_stage_ui_connector.go)
	ConnectorActor string   // the principal the /mcp-connector/<key> door admits; empty = claude-web at the edge check, nothing on the native door

	// NativeDoors turns on the kernel's own Stage connector doors
	// (serve_stage_ui_native_doors.go). Honoured only with Upstream: none; on a
	// listener that proxies to the Python Stage it is ignored (and logged).
	NativeDoors bool

	// AppLanding enables the public root and owner-only IRC preflight on this
	// native, no-upstream listener. Does not enable the relay or grant access.
	AppLanding   bool
	IRCBrowser   bool // temporary owner-only browser admission; off unless explicitly enabled
	appFrontDoor http.Handler

	// App is the page the kernel serves as an MCP App (mcp_stage_app.go).
	App StageUIAppConfig

	// Supervise, when enabled, makes the kernel start and keep the Python
	// Stage upstream alive (stage_ui_supervisor.go). An absent block leaves the
	// listener proxying to whatever is already there, exactly as before.
	Supervise StageUISupervisorConfig

	// shareLinks supplies the share-link store for Keys=shadow. Set by
	// startStageUI; nil in handler-only tests that do not use shadow mode.
	shareLinks func() *ShareLinkStore

	// supervisor supplies the running supervisor to the handler for the status
	// route (GET /v1/stage-ui/supervisor). Set by startStageUI; nil in
	// handler-only tests, where the route reports enabled=false.
	supervisor func() *stageUISupervisor
	// grants supplies the identity-grant registry for LocalAuth=enforce. Set
	// by startStageUI; nil means no grant can verify (the guard fails closed).
	grants func() *IdentityGrantRegistry

	// oauthPublic supplies the handler for the four public OAuth AS paths
	// (serve_oauth_public.go). Set by startStageUI; nil (or a nil handler,
	// when oauth.enabled is off) means those paths are proxied like any other.
	oauthPublic func() http.Handler
	// oauthNativeConsent reports oauth.native_consent (Server.nativeConsentOn).
	// With it on, /oauth/authorize dials nothing, so a listener with no
	// upstream may serve it. Set by startStageUI; nil means off.
	oauthNativeConsent func() bool
	// approvalPublic supplies the owner's public approval page
	// (serve_approval_public.go); nil, or a nil handler when approval.native
	// is off, means those paths are not served by the kernel. Set by
	// startStageUI and the stage_ui_listeners start path.
	approvalPublic func() http.Handler

	// oauth and oauthResource supply the OAuth store and the resource (token
	// audience) for ConnectorAuth's /mcp check. Set by startStageUI; nil
	// leaves the /mcp door undecided (the key door needs only shareLinks).
	oauth         func() *OAuthStore
	oauthResource func() string
	oauthGemini   func() OAuthGeminiConfig

	// kernelRoutes is the listener's own Stage mux: an owned path that a
	// pattern there matches is served by the kernel instead of answering 502
	// (serve_stage_ui_kernel_routes.go). Set by startStageUI; nil in
	// handler-only tests, where every owned path answers 502 as before.
	kernelRoutes *http.ServeMux

	// nativeMCP supplies the kernel MCP server the native doors hand a
	// resolved caller to. Set by startStageUI when NativeDoors is honoured.
	nativeMCP func() *MCPServer

	// connectorActorRefused is set by the stage_ui_listeners builder when the
	// entry's connector_actor names the owner (stageConnectorActorIsOwner):
	// the builder clears ConnectorActor, and the edge check and the native
	// key door then admit no share key. The one exception is the native door
	// (no upstream), which still admits an IRC seat key, since that key does
	// not depend on connector_actor; a listener with an upstream admits none.
	connectorActorRefused bool

	// mcpEvents supplies the MCP Events service the OAuth door answers
	// events/* with (stage_mcp_events.go). Set with nativeMCP; nil serves no
	// events.
	mcpEvents func() *stageMCPEvents

	// ownedSet, when set, is the reloadable owned-prefix list the handler
	// reads per request. Set by startStageUI; nil means the handler builds a
	// fixed set from OwnedPrefixes.
	ownedSet *stageUIOwnedSet

	// upstreamCounter counts the listener's requests toward the Python Stage
	// (proxy and key probe; serve_stage_ui_upstream_counter.go). Set by
	// startStageUI to the Server's one counter; nil means the handler builds
	// its own, so the stats body always carries one.
	upstreamCounter *stageUpstreamCounter

	// lockouts, when set, is the key-guess lockout table the guard shares
	// with the other listeners (serve_stage_ui_listeners.go). Set by
	// startStageUI to the Server's table; nil gives the guard its own.
	lockouts *stageGuardLockouts

	// kernelUpstream, when set, supplies the kernel-wide G3-P reading added
	// to the stats body (nil result = omitted). Set by startStageUI.
	kernelUpstream func() *stageUpstreamKernelStats
	// supervisorStatusSelfOnly answers GET /v1/stage-ui/supervisor only to
	// an unforwarded loopback caller, like stats (set on stage_ui_listeners
	// entries: the supervisor's state is the Python process's, not theirs to
	// publish on a second hostname).
	supervisorStatusSelfOnly bool
}

// StageUIAppConfig is the resolved stage_ui.app block. The zero value (no
// block) serves nothing.
type StageUIAppConfig struct {
	Present bool     // an app block appeared in kernel.yaml (even a broken one)
	Path    string   // absolute path of the HTML file
	SHA256  string   // its full sha256, hex
	Clients []string // client_ids of the OAuth clients that may read it
	Aliases []string // sha256 of earlier pages, whose URIs answer with this one
	Err     error    // the block could not be decoded
}

// StageUISupervisorConfig is the resolved stage_ui.supervise block: the command
// that IS the Stage upstream, and where its pid, log and environment live. An
// empty Cmd means the block was absent and the supervisor is off.
type StageUISupervisorConfig struct {
	Present   bool     // a supervise block appeared in kernel.yaml (even an incomplete one)
	Cmd       []string // argv of the upstream process; empty = supervisor off
	Cwd       string   // working directory for the child (optional)
	EnvFile   string   // KEY=VALUE file layered over the parent environment (optional)
	HealthURL string   // health probe; default: upstream + /healthz
	PidFile   string   // where the running upstream's pid is recorded (required)
	LogFile   string   // where the child's stdout/stderr append (required)
}

// enabled reports whether the supervise block is present (a command is set).
// enabled reports whether a supervise block was written at all. A block that
// is present but incomplete (no cmd, pidfile or log_file) still counts, so it
// reaches newStageUISupervisor and is reported as a config error instead of
// silently reading as "no block" (cog-review on #700).
func (s StageUISupervisorConfig) enabled() bool { return s.Present || len(s.Cmd) > 0 }

// stageUISection is the `stage_ui:` block of kernel.yaml.
type stageUISection struct {
	Addr           string                    `yaml:"addr"`
	Upstream       string                    `yaml:"upstream"`
	StaticDir      string                    `yaml:"static_dir"`
	StaticPrefixes []string                  `yaml:"static_prefixes"`
	OwnedPrefixes  []string                  `yaml:"owned_prefixes"`
	PublicHost     string                    `yaml:"public_host"`
	Keys           string                    `yaml:"keys"`
	LocalAuth      string                    `yaml:"local_auth"`
	LocalActor     string                    `yaml:"local_actor"`
	ConnectorAuth  string                    `yaml:"connector_auth"`
	ConnectorActor string                    `yaml:"connector_actor"`
	NativeDoors    bool                      `yaml:"native_doors"`
	AppLanding     *bool                     `yaml:"app_landing"`
	IRCBrowser     *bool                     `yaml:"irc_browser"`
	App            *stageUIAppSection        `yaml:"app"`
	Supervise      *stageUISupervisorSection `yaml:"supervise"`
}

// stageUIAppSection is the `stage_ui.app:` sub-block. A pointer for the same
// reason as stageUISupervisorSection.
type stageUIAppSection struct {
	Path    string   `yaml:"path"`
	SHA256  string   `yaml:"sha256"`
	Clients []string `yaml:"clients"`
	Aliases []string `yaml:"aliases"`
	err     error
}

// UnmarshalYAML keeps a decode error for registerStageApp to log instead of
// returning it: LoadConfig drops the whole kernel.yaml on any decode error, and
// a page is not worth that.
func (a *stageUIAppSection) UnmarshalYAML(n *yaml.Node) error {
	type plain stageUIAppSection
	if a.err = n.Decode((*plain)(a)); a.err != nil {
		return nil
	}
	// A misspelled key would otherwise be dropped in silence.
	var keys map[string]yaml.Node
	if a.err = n.Decode(&keys); a.err != nil {
		return nil
	}
	for k := range keys {
		if k != "path" && k != "sha256" && k != "clients" && k != "aliases" {
			a.err = fmt.Errorf("unknown key %q (want path, sha256, clients, aliases)", k)
		}
	}
	return nil
}

// stageUISupervisorSection is the `stage_ui.supervise:` sub-block. It is a
// pointer so "absent" and "present but empty" stay distinguishable: the former
// leaves the supervisor off, the latter is a config error.
type stageUISupervisorSection struct {
	Cmd       []string `yaml:"cmd"`
	Cwd       string   `yaml:"cwd"`
	EnvFile   string   `yaml:"env_file"`
	HealthURL string   `yaml:"health_url"`
	PidFile   string   `yaml:"pidfile"`
	LogFile   string   `yaml:"log_file"`
}

// applyStageUISection overlays a kernel.yaml stage_ui block onto cfg.
func applyStageUISection(cfg *Config, s *stageUISection) {
	if s == nil {
		return
	}
	if s.Addr != "" {
		cfg.StageUI.Addr = s.Addr
	}
	if s.Upstream != "" {
		cfg.StageUI.Upstream = s.Upstream
	}
	if s.StaticDir != "" {
		cfg.StageUI.StaticDir = s.StaticDir
	}
	if s.PublicHost != "" {
		cfg.StageUI.PublicHost = s.PublicHost
	}
	if s.Keys != "" {
		cfg.StageUI.Keys = s.Keys
	}
	if s.LocalAuth != "" {
		cfg.StageUI.LocalAuth = s.LocalAuth
	}
	if s.LocalActor != "" {
		cfg.StageUI.LocalActor = s.LocalActor
	}
	if s.ConnectorAuth != "" {
		cfg.StageUI.ConnectorAuth = s.ConnectorAuth
	}
	if s.IRCBrowser != nil {
		cfg.StageUI.IRCBrowser = *s.IRCBrowser
	}
	if s.AppLanding != nil {
		cfg.StageUI.AppLanding = *s.AppLanding
	}
	if s.NativeDoors {
		cfg.StageUI.NativeDoors = true
	}
	if s.ConnectorActor != "" {
		cfg.StageUI.ConnectorActor = s.ConnectorActor
	}
	if len(s.StaticPrefixes) > 0 {
		cfg.StageUI.StaticPrefixes = s.StaticPrefixes
	}
	if len(s.OwnedPrefixes) > 0 {
		cfg.StageUI.OwnedPrefixes = s.OwnedPrefixes
	}
	if a := s.App; a != nil {
		// Replaced whole, never merged: path and sha256 belong together.
		cfg.StageUI.App = StageUIAppConfig{Present: true, Path: a.Path, SHA256: a.SHA256, Clients: a.Clients, Aliases: a.Aliases, Err: a.err}
	}
	if sp := s.Supervise; sp != nil {
		// Overlay rather than replace: a sub-block that names only some fields
		// keeps the defaults for the rest. An absent block (sp == nil) leaves
		// Supervise untouched, i.e. off.
		cfg.StageUI.Supervise.Present = true
		if len(sp.Cmd) > 0 {
			cfg.StageUI.Supervise.Cmd = sp.Cmd
		}
		if sp.Cwd != "" {
			cfg.StageUI.Supervise.Cwd = sp.Cwd
		}
		if sp.EnvFile != "" {
			cfg.StageUI.Supervise.EnvFile = sp.EnvFile
		}
		if sp.HealthURL != "" {
			cfg.StageUI.Supervise.HealthURL = sp.HealthURL
		}
		if sp.PidFile != "" {
			cfg.StageUI.Supervise.PidFile = sp.PidFile
		}
		if sp.LogFile != "" {
			cfg.StageUI.Supervise.LogFile = sp.LogFile
		}
	}
}

// validateStageUIOwnedPrefixes rejects owned_prefixes entries that cannot be a
// path prefix on a cleaned request path: an empty entry, or one without a
// leading slash. A bad entry disables the listener rather than silently
// dropping it, because a dropped entry would let an owned group proxy again,
// which is exactly the failure this config exists to prevent.
func validateStageUIOwnedPrefixes(prefixes []string) error {
	for i, p := range prefixes {
		if p == "" {
			return fmt.Errorf("stage_ui.owned_prefixes[%d]: empty", i)
		}
		if !strings.HasPrefix(p, "/") {
			return fmt.Errorf("stage_ui.owned_prefixes[%d] %q: must start with /", i, p)
		}
		if strings.ContainsAny(p, "{}") {
			return fmt.Errorf("stage_ui.owned_prefixes[%d] %q: write a wildcard segment as *, not {name}", i, p)
		}
		if p == "/" {
			continue
		}
		for j, seg := range strings.Split(strings.TrimSuffix(strings.TrimPrefix(p, "/"), "/"), "/") {
			// A cleaned request path never holds an empty, "." or ".."
			// segment, so such an entry would own nothing and let the group
			// it names proxy again.
			if seg == "" || seg == "." || seg == ".." {
				return fmt.Errorf("stage_ui.owned_prefixes[%d] %q: empty, . or .. segment (write the cleaned path)", i, p)
			}
			if strings.Contains(seg, "*") && seg != "*" {
				return fmt.Errorf("stage_ui.owned_prefixes[%d] %q: * must be a whole segment", i, p)
			}
			if seg == "*" && j == 0 {
				return fmt.Errorf("stage_ui.owned_prefixes[%d] %q: the first segment must be literal", i, p)
			}
		}
	}
	return nil
}

// ownedPrefixMatch reports whether the cleaned path p belongs to an owned
// prefix. The match is on a path boundary: "/v1/rooms" owns "/v1/rooms" and
// "/v1/rooms/a", but not "/v1/roomsx", which is a different route group. A
// trailing slash on the entry is not significant ("/v1/rooms/" is the same
// entry); "/" owns everything.
//
// A "*" segment in the entry stands for exactly one non-empty path segment,
// so one route under a keyed prefix can be owned without the rest:
// "/r/*/board.json" owns "/r/<key>/board.json" and leaves "/r/<key>/" and
// every other room page with the Python Stage. A literal entry segment never
// matches a "*" in p (route prefixes use "*" for a pattern wildcard, see
// stageUIPatternPrefix), so "/r/abc" does not own the route "/r/{key}".
func ownedPrefixMatch(p, prefix string) bool {
	pre := strings.TrimRight(prefix, "/")
	if pre == "" {
		return true
	}
	if !strings.Contains(pre, "*") {
		return p == pre || strings.HasPrefix(p, pre+"/")
	}
	ps := strings.Split(strings.TrimPrefix(p, "/"), "/")
	es := strings.Split(strings.TrimPrefix(pre, "/"), "/")
	if len(ps) < len(es) {
		return false
	}
	for i, e := range es {
		switch {
		case e == "*":
			if ps[i] == "" {
				return false
			}
		case e != ps[i]:
			return false
		}
	}
	return true
}

// validateStageUIAddr requires a loopback host:port (see the file header).
func validateStageUIAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("stage_ui.addr %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("stage_ui.addr %q: host must be loopback (the Stage guard treats the kernel as the Stage host itself)", addr)
	}
	return nil
}

// Stage UI /local grant modes (stage_ui.local_auth).
const (
	// StageUILocalAuthOff trusts the loopback rule alone: any request the
	// guard already accepts may reach /local. This is the default and exactly
	// the pre-local_auth behaviour.
	StageUILocalAuthOff = "off"
	// StageUILocalAuthEnforce additionally requires every /local request to
	// present a live grant with scope stage:local naming stage_ui.local_actor.
	StageUILocalAuthEnforce = "enforce"
)

// normalizeStageUILocalAuthMode maps the config value to the effective mode.
// ok=false means the value was unrecognised (effective mode is off), matching
// normalizeStageUIKeysMode.
func normalizeStageUILocalAuthMode(v string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", StageUILocalAuthOff:
		return StageUILocalAuthOff, true
	case StageUILocalAuthEnforce:
		return StageUILocalAuthEnforce, true
	}
	return StageUILocalAuthOff, false
}

// newStageUIHandler builds the static-then-proxy handler.
func newStageUIHandler(c StageUIConfig) (http.Handler, error) {
	h, _, err := newStageUIHandlerG(c)
	return h, err
}

// newStageUIHandlerG is newStageUIHandler that also returns the guard (tests).
func newStageUIHandlerG(c StageUIConfig) (http.Handler, *stageGuard, error) {
	target, noUpstream, err := resolveStageUIUpstream(c.Upstream)
	if err != nil {
		return nil, nil, err
	}
	if err := validateStageUIOwnedPrefixes(c.OwnedPrefixes); err != nil {
		return nil, nil, err
	}
	guard := newStageGuard(c.PublicHost)
	guard.useLockouts(c.lockouts)
	upstreamCounter := c.upstreamCounter
	if upstreamCounter == nil {
		upstreamCounter = newStageUpstreamCounter(c.Upstream)
	}
	if noUpstream {
		// No upstream: the probe is never built. keyKnown is only consulted
		// on a proxied response (afterResponse), which cannot happen here;
		// the stub answers like "upstream trouble" (known, no lockout) and
		// dials nothing, so key_probe stays 0.
		guard.keyKnown = func(context.Context, string) bool { return true }
	} else {
		guard.keyKnown = probeKeyKnown(target, upstreamCounter)
	}
	mode, ok := normalizeStageUIKeysMode(c.Keys)
	if !ok {
		slog.Warn("stage-ui: unknown keys mode, running as off", "keys", c.Keys)
	}
	if (mode == StageUIKeysShadow || mode == StageUIKeysEnforce) && c.shareLinks != nil {
		guard.keysMode = mode
		guard.shadow = newKeyShadow(c.shareLinks)
	} else if mode != StageUIKeysOff {
		slog.Warn("stage-ui: keys mode without a share-link store, running as off", "keys", mode)
	}
	localMode, localOK := normalizeStageUILocalAuthMode(c.LocalAuth)
	if !localOK {
		slog.Warn("stage-ui: unknown local_auth mode, running as off", "local_auth", c.LocalAuth)
	}
	// Unlike keys=shadow (which only observes and so can degrade to off), an
	// authorization gate must never silently open: enforce stays on even with
	// no registry, and localGrantOK then refuses every /local request.
	if localMode == StageUILocalAuthEnforce {
		guard.localAuthEnforce = true
		guard.grants = c.grants
		guard.localActor = strings.TrimSpace(c.LocalActor)
		if guard.localActor == "" {
			slog.Warn("stage-ui: local_auth=enforce without local_actor; every /local request will be refused")
		}
		if c.grants == nil {
			slog.Warn("stage-ui: local_auth=enforce without a grant registry; every /local request will be refused")
		}
	}
	connMode, connOK := normalizeStageUIConnectorAuthMode(c.ConnectorAuth)
	if !connOK {
		slog.Warn("stage-ui: unknown connector_auth mode, running as off", "connector_auth", c.ConnectorAuth)
	}
	if connMode != StageUIConnectorAuthOff {
		links := c.shareLinks
		if links == nil {
			links = func() *ShareLinkStore { return nil }
		}
		// No default actor where the native door has none either: a listener
		// with no upstream, or an entry whose connector_actor was refused.
		// A listener that proxies to the Python Stage keeps the Stage's own
		// claude-web default (DefaultStageConnectorActor).
		noDefault := noUpstream || c.connectorActorRefused
		// The IRC seat-key branch is the native door's: only a listener with no
		// upstream runs it, so a refused connector_actor still closes the edge
		// of a proxying listener to every key.
		guard.connector = newConnectorAuth(connMode, c.ConnectorActor, noDefault, noUpstream, links, c.oauth, c.oauthResource)
		if guard.connector.closed {
			if stageConnectorActorIsOwner(c.ConnectorActor) {
				slog.Error("stage-ui: the edge check refuses every key: stage_ui.connector_actor names the owner, and a share key never acts as the owner",
					"addr", c.Addr)
			} else {
				slog.Warn("stage-ui: the edge check refuses every key: stage_ui.connector_actor is not set to an actor id", "addr", c.Addr)
			}
		}
	}
	prefixes := c.StaticPrefixes
	if len(prefixes) == 0 {
		prefixes = DefaultStageUIStaticPrefixes
	}
	ownedSet := c.ownedSet
	if ownedSet == nil {
		ownedSet = newStageUIOwnedSet(c.OwnedPrefixes)
	}
	kernelRoutes := c.kernelRoutes
	tally := newStageUITally()
	// The native connector doors exist only on a listener with no upstream.
	var native *stageNativeDoors
	if c.NativeDoors {
		if noUpstream && c.nativeMCP != nil {
			native = newStageNativeDoors(c, tally)
		} else if !noUpstream {
			slog.Error("stage-ui: native_doors ignored: the listener has an upstream; native doors need upstream: none")
		} else {
			// native_doors + upstream: none with no MCP server wired in: the
			// listener would come up with NO doors and say nothing. Every
			// start path sets nativeMCP (prepareStageNativeDoors); reaching
			// here means one did not.
			slog.Error("stage-ui: native_doors set with upstream: none but no MCP server is wired; this listener serves NO native doors",
				"addr", c.Addr, "public_host", c.PublicHost)
		}
	}
	var oauthPublic http.Handler
	if c.oauthPublic != nil {
		oauthPublic = c.oauthPublic()
	}
	var approvalPublic http.Handler
	if c.approvalPublic != nil {
		approvalPublic = c.approvalPublic()
	}

	// Under upstream: none the proxy is never constructed: there is no target,
	// no transport and no connection pool, so no request can dial anything.
	var proxy *httputil.ReverseProxy
	if !noUpstream {
		upstream := c.Upstream
		if upstream == "" {
			upstream = DefaultStageUIUpstream
		}
		proxy = &httputil.ReverseProxy{
			Rewrite: func(r *httputil.ProxyRequest) {
				r.SetURL(target)
				// SetURL rewrites Host to the upstream's; the guard decides on the
				// client's Host, so put it back.
				r.Out.Host = r.In.Host
				// The guard listing is merged in ModifyResponse, which needs the
				// plain JSON body: drop the client's Accept-Encoding so the Stage
				// answers uncompressed (a gzip body would skip the merge).
				if r.In.Method == http.MethodGet && r.In.URL.Path == guardListPath {
					r.Out.Header.Del("Accept-Encoding")
				}
			},
			ModifyResponse: guard.afterResponse,
			FlushInterval:  -1, // stream (SSE, long polls) without buffering
			// Every forwarded request and websocket upgrade counts toward the
			// G3-P upstream counter, before it is sent (a refused dial counts).
			Transport: upstreamCounter.transport(stageUpstreamProxy, nil),
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				slog.Warn("stage-ui: upstream error", "upstream", upstream, "err", err)
				if r.Method == http.MethodGet && r.URL.Path == guardListPath {
					// Answer from the kernel's own lockouts.
					writeJSONResp(w, http.StatusOK, json.RawMessage(guard.mergeGuardList(nil)))
					return
				}
				http.Error(w, "stage upstream unavailable", http.StatusBadGateway)
			},
		}
	}

	serve := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ok bool
		if r, ok = guard.handle(w, r); !ok {
			return
		}
		if guard.keysMode == StageUIKeysEnforce && guard.shadow != nil {
			if info, _ := r.Context().Value(stageReqKey{}).(*stageReqInfo); info != nil {
				if refuse, count := guard.shadow.keyRefusal(info.path); refuse {
					if count && !info.self {
						guard.noteMiss(info.ip, info.path)
					}
					writeStageKeyRefusal(w, info.ws)
					return
				}
				if ans := guard.shadow.roleRefusal(r.Method, info.path, info.ws); ans != nil {
					writeStageRoleRefusal(w, ans, info.path)
					return
				}
			}
		}
		if guard.connector != nil {
			if info, _ := r.Context().Value(stageReqKey{}).(*stageReqInfo); info != nil {
				if v, decided := guard.connector.verdict(r, info); decided {
					if !v.known && guard.connector.mode == StageUIConnectorAuthEnforce {
						guard.connector.writeRefusal(w, r, v)
						return
					}
					info.conn = &v
				}
			}
		}
		// The app front door is an exact, per-listener opt-in. It handles no
		// other path, never consumes a legacy upstream root, and never dials.
		if noUpstream && c.NativeDoors && c.AppLanding && c.appFrontDoor != nil &&
			isStageAppPath(r.URL.EscapedPath(), c.IRCBrowser) {
			tally.noteKernel(r.URL.Path)
			c.appFrontDoor.ServeHTTP(w, r)
			return
		}
		// The public OAuth AS paths (K5): answered by the kernel, after the
		// guard (host/lockout) and before static and the proxy. Exact
		// allowlist on the raw path; see serve_oauth_public.go. Never the
		// prefix helper, never /v1/oauth/*.
		if oauthPublic != nil && isOAuthListenerPath(r.URL.Path) {
			if noUpstream && r.URL.Path == oauthAuthorizePath &&
				(c.oauthNativeConsent == nil || !c.oauthNativeConsent()) {
				// /oauth/authorize is the one OAuth path that dials: it
				// POSTs the consent notice to oauth.stage_notify_url, whose
				// default is the Python Stage (serve_oauth.go). A listener
				// with no upstream must not reach Python by any route, so it
				// does not serve authorize unless native consent is on, in
				// which case the notice is delivered in process and nothing
				// is dialled. Metadata, status and token stay served.
				tally.noteNoUpstream(path.Clean(r.URL.Path))
				writeStageKeyRefusal(w, false)
				return
			}
			oauthPublic.ServeHTTP(w, r)
			return
		}
		// The OAuth paths the kernel serves only where it serves the OAuth
		// door natively: the stage-hosted CIMD client documents and the
		// paired screen's consent page (serve_stage_ui_oauth_door.go). A
		// listener that proxies to Python leaves them to Python unless the
		// operator owns them (owned_prefixes).
		if oauthPublic != nil && isOAuthNativeListenerPath(r.URL.Path) &&
			(noUpstream || hasAnyOwnedPrefix(path.Clean(r.URL.Path), ownedSet.load())) {
			tally.noteKernel(path.Clean(r.URL.Path))
			oauthPublic.ServeHTTP(w, r)
			return
		}
		// The owner's approval page (serve_approval_public.go): only where the
		// kernel serves the doors natively (native_doors, upstream: none) or
		// the operator owns the path. Exact allowlist on the raw path.
		if approvalPublic != nil && isApprovalPublicPath(r.URL.Path) &&
			((noUpstream && c.NativeDoors) || hasAnyOwnedPrefix(path.Clean(r.URL.Path), ownedSet.load())) {
			tally.noteKernel(path.Clean(r.URL.Path))
			approvalPublic.ServeHTTP(w, r)
			return
		}
		clean := path.Clean(r.URL.Path)
		if native != nil && native.serve(w, r, clean) {
			return
		}
		if clean == stageUIStatsPath {
			// Operators only: a loopback caller that did not come through the
			// tunnel (the guard's "self") and carries no proxy or tunnel
			// header at all (uiForwardingHeaders: tailscale serve/funnel dials
			// from loopback too, without Cf-Connecting-Ip). Anyone else gets
			// the Stage's own plain 404, the same answer an unknown path gives.
			if info, _ := r.Context().Value(stageReqKey{}).(*stageReqInfo); info == nil || !info.self || stageUIForwarded(r) {
				writeStageKeyRefusal(w, false)
				return
			}
			serveStageUIStats(w, r, tally, upstreamCounter, c.kernelUpstream)
			return
		}
		if clean == stageUISupervisorPath {
			if c.supervisorStatusSelfOnly {
				if info, _ := r.Context().Value(stageReqKey{}).(*stageReqInfo); info == nil || !info.self || stageUIForwarded(r) {
					writeStageKeyRefusal(w, false)
					return
				}
			}
			serveStageUISupervisorStatus(w, r, stageUIInjectedSupervisor(c))
			return
		}
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
			c.StaticDir != "" && hasAnyPrefix(clean, prefixes) &&
			serveStageUIStatic(w, r, c.StaticDir) {
			return
		}
		ownedNow := ownedSet.load()
		if hasAnyOwnedPrefix(clean, ownedNow) {
			if serveStageUIKernelRoute(kernelRoutes, w, r, clean, ownedNow) {
				tally.noteKernel(clean)
				return
			}
			tally.noteOwned(clean)
			// Path and method only: no query, headers, cookies or body.
			slog.Warn("stage-ui: owned-fallthrough", "path", stageGuardLogPath(clean), "method", r.Method)
			http.Error(w, "stage-ui: route is owned by the kernel but not served here", http.StatusBadGateway)
			return
		}
		if proxy == nil {
			// upstream: none. Not served here means not found; nothing is
			// proxied, so the upstream tally never moves.
			tally.noteNoUpstream(clean)
			writeStageKeyRefusal(w, false)
			return
		}
		tally.noteUpstream(clean)
		proxy.ServeHTTP(w, r)
	})
	return &stageUIHandler{serve: serve, proxy: proxy, target: target, tally: tally}, guard, nil
}

// stageUIHandler is the listener's handler. The fields beyond serve are kept
// so tests can see what was built: under upstream: none, proxy and target are
// nil (no proxy was ever constructed, so nothing can dial an upstream).
type stageUIHandler struct {
	serve  http.HandlerFunc
	proxy  *httputil.ReverseProxy // nil under upstream: none
	target *url.URL               // nil under upstream: none
	tally  *stageUITally
}

func (h *stageUIHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) { h.serve(w, r) }

// hasAnyOwnedPrefix reports whether the cleaned path is the owned prefix itself
// or a path under it. See ownedPrefixMatch for the boundary rule.
func hasAnyOwnedPrefix(clean string, owned []string) bool {
	for _, pre := range owned {
		if ownedPrefixMatch(clean, pre) {
			return true
		}
	}
	return false
}

// stageUIStatsPath is served by the listener itself, never proxied.
const stageUIStatsPath = "/v1/stage-ui/stats"

// stageUIRouteStats is the JSON body of GET /v1/stage-ui/stats.
type stageUIRouteStats struct {
	Upstream         map[string]int64 `json:"upstream"`
	OwnedFallthrough map[string]int64 `json:"owned_fallthrough"`
	Kernel           map[string]int64 `json:"kernel"`
	// StageUpstream is the G3-P counter: every request the kernel sent toward
	// the Python Stage, by caller (serve_stage_ui_upstream_counter.go).
	StageUpstream *stageUpstreamStats `json:"stage_upstream,omitempty"`
	// NoUpstream counts the 404s a listener under upstream: none answered
	// for paths it does not serve. omitempty: a listener with an upstream
	// never notes one, so its stats body is unchanged.
	NoUpstream map[string]int64 `json:"no_upstream,omitempty"`
}

// stageUITally counts the listener's traffic by route group: what was proxied
// and what was refused as owned fallthrough. The handler's goroutines share
// one, so every access holds the mutex.
type stageUITally struct {
	mu               sync.Mutex
	upstream         map[string]int64
	ownedFallthrough map[string]int64
	kernel           map[string]int64
	noUpstream       map[string]int64
}

func newStageUITally() *stageUITally {
	return &stageUITally{
		upstream:         map[string]int64{},
		ownedFallthrough: map[string]int64{},
		kernel:           map[string]int64{},
		noUpstream:       map[string]int64{},
	}
}

func (t *stageUITally) noteUpstream(clean string) { t.note(t.upstream, clean) }
func (t *stageUITally) noteOwned(clean string)    { t.note(t.ownedFallthrough, clean) }
func (t *stageUITally) noteKernel(clean string)   { t.note(t.kernel, clean) }
func (t *stageUITally) noteNoUpstream(clean string) {
	t.note(t.noUpstream, clean)
}

func (t *stageUITally) note(m map[string]int64, clean string) {
	k := stageUIRouteGroup(clean)
	t.mu.Lock()
	defer t.mu.Unlock()
	m[k]++
}

// snapshot copies the counters for the stats endpoint.
func (t *stageUITally) snapshot() stageUIRouteStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := stageUIRouteStats{
		Upstream:         make(map[string]int64, len(t.upstream)),
		OwnedFallthrough: make(map[string]int64, len(t.ownedFallthrough)),
		Kernel:           make(map[string]int64, len(t.kernel)),
	}
	for k, v := range t.upstream {
		s.Upstream[k] = v
	}
	for k, v := range t.ownedFallthrough {
		s.OwnedFallthrough[k] = v
	}
	for k, v := range t.kernel {
		s.Kernel[k] = v
	}
	if len(t.noUpstream) > 0 {
		s.NoUpstream = make(map[string]int64, len(t.noUpstream))
		for k, v := range t.noUpstream {
			s.NoUpstream[k] = v
		}
	}
	return s
}

// stageUIRouteGroup is the counter key of a cleaned path: its first two
// segments (/v1/rooms), its single segment (/health), or / for the root.
// A keyed path (/r/ /k/ /h/ /pair/) keeps only its first segment and "…":
// the key or code never becomes a counter key.
func stageUIRouteGroup(clean string) string {
	rest := strings.Trim(strings.TrimPrefix(clean, "/"), "/")
	if rest == "" {
		return "/"
	}
	segs := strings.SplitN(rest, "/", 3)
	if len(segs) < 2 {
		return "/" + segs[0]
	}
	if g, ok := stageConnectorRouteGroup(segs[0], segs[1]); ok {
		return g
	}
	if stageUIKeyedGroup[segs[0]] {
		// The second segment of a keyed path is a room, member or home key
		// (or a pairing code): a bearer secret. A counter key is shown by
		// /v1/stage-ui/stats, so it must never carry one.
		return "/" + segs[0] + "/…"
	}
	return "/" + segs[0] + "/" + segs[1]
}

// stageUIForwarded reports whether r carries any header a reverse proxy or
// tunnel adds (uiForwardingHeaders, serve_ui_artifacts.go).
func stageUIForwarded(r *http.Request) bool {
	for _, h := range uiForwardingHeaders {
		if len(r.Header.Values(h)) > 0 {
			return true
		}
	}
	return false
}

// stageUIKeyedGroup lists the first path segments whose second segment is a
// key or code (see keyedClass). stageUIRouteGroup redacts that segment.
var stageUIKeyedGroup = map[string]bool{"r": true, "k": true, "h": true, "pair": true}

// serveStageUIStats answers GET /v1/stage-ui/stats from the counters. It runs
// behind the guard like every other request, and touches no counter itself.
func serveStageUIStats(w http.ResponseWriter, r *http.Request, t *stageUITally, up *stageUpstreamCounter, kernel func() *stageUpstreamKernelStats) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "stage-ui: stats is GET only", http.StatusMethodNotAllowed)
		return
	}
	s := t.snapshot()
	s.StageUpstream = up.snapshot()
	if s.StageUpstream != nil && kernel != nil {
		s.StageUpstream.Kernel = kernel()
	}
	writeJSONResp(w, http.StatusOK, s)
}

// stageUIInjectedSupervisor returns the supervisor startStageUI wired into the
// handler, or nil when no supervise block is running (including handler-only
// tests). The status route reads it; it is never set by config parsing.
func stageUIInjectedSupervisor(c StageUIConfig) *stageUISupervisor {
	if c.supervisor == nil {
		return nil
	}
	return c.supervisor()
}

// hasAnyPrefix reports whether the cleaned path p is under a prefix. The caller
// cleans first: checking the raw path would let /app-icons/../x pass the prefix
// test and then clean to /x.
func hasAnyPrefix(p string, prefixes []string) bool {
	for _, pre := range prefixes {
		if strings.HasPrefix(p, pre) {
			return true
		}
	}
	return false
}

// serveStageUIStatic serves the file at dir + request path. It returns false,
// having written nothing, when there is no such regular file, so the caller
// can fall through to the proxy.
func serveStageUIStatic(w http.ResponseWriter, r *http.Request, dir string) bool {
	clean := path.Clean(strings.TrimPrefix(r.URL.Path, "/"))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return false
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("stage-ui: static_dir unreadable", "dir", dir, "err", err)
		}
		return false
	}
	defer root.Close()
	st, err := root.Stat(clean)
	if err != nil || !st.Mode().IsRegular() {
		return false
	}
	f, err := root.Open(clean)
	if err != nil {
		return false
	}
	defer f.Close()
	if ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(clean))); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", "no-cache") // UI is edited in place
	http.ServeContent(w, r, path.Base(clean), st.ModTime(), f)
	return true
}

// startStageUI binds and serves the listener if configured, and starts the
// upstream supervisor if one is configured. Either half may run without the
// other: a supervise block with no addr keeps the Stage up while the listener
// stays off. A bad config or a bind failure is logged, never fatal: the kernel
// must come up either way.
func (s *Server) startStageUI() {
	s.startStageUIPrimary()
	s.startStageUIListeners()
}

// startStageUIPrimary is startStageUI for the primary stage_ui block, exactly
// as it ran before stage_ui_listeners existed.
func (s *Server) startStageUIPrimary() {
	c := s.cfg.StageUI
	c.shareLinks = func() *ShareLinkStore { return s.shareLinks }
	// The Server counter: the primary's proxy and key probe, and the
	// Server-wide oauth_notify and supervisor health. With
	// stage_ui_listeners entries the body also carries the kernel-wide sum.
	c.upstreamCounter = s.stageUpstreamCounter()
	c.kernelUpstream = s.stageUpstreamKernel
	c.lockouts = s.stageGuardLockoutTable()

	// The supervisor comes first: it is what keeps the upstream the listener
	// proxies to alive, and it does not depend on the listener's addr.
	if c.Supervise.enabled() {
		sup, err := newStageUISupervisor(c)
		if err != nil {
			slog.Error("stage-ui: supervisor disabled", "err", err)
		} else {
			s.stageUIMu.Lock()
			s.stageUISup = sup
			s.stageUIMu.Unlock()
			c.supervisor = s.stageUISupervisorRef
			sup.start()
			slog.Info("stage-ui: supervisor started", "cmd", c.Supervise.Cmd[0],
				"pidfile", c.Supervise.PidFile, "log_file", c.Supervise.LogFile)
		}
	}

	if c.Addr == "" {
		return
	}
	if err := validateStageUIAddr(c.Addr); err != nil {
		slog.Error("stage-ui: disabled", "err", err)
		return
	}
	c.grants = func() *IdentityGrantRegistry { return s.identityGrants }
	c.oauthPublic = s.oauthPublicHandler
	c.oauthNativeConsent = s.nativeConsentOn
	c.appFrontDoor = s.stageAppHandler(c)
	c.approvalPublic = s.approvalPublicHandler
	c.oauth = func() *OAuthStore { return s.oauth }
	c.oauthResource = func() string { return s.oauthSettings().Resource }
	c.oauthGemini = func() OAuthGeminiConfig { return s.oauthSettings().PersonalGemini }
	c.kernelRoutes = s.stageUIKernelRoutes()
	c = s.prepareStageNativeDoors(c)
	// newStageUIHandlerG validates OwnedPrefixes and refuses to start on a
	// bad list, so the set is only used when the list is valid.
	c.ownedSet = newStageUIOwnedSet(c.OwnedPrefixes)
	h, g, err := newStageUIHandlerG(c)
	if err != nil {
		slog.Error("stage-ui: disabled", "err", err)
		return
	}
	ln, err := net.Listen("tcp", c.Addr)
	if err != nil {
		slog.Error("stage-ui: listen failed", "addr", c.Addr, "err", err)
		return
	}
	// Only now, with the config validated and the port bound, is the shared
	// MCP server given its stage backend (c.NativeDoors is still true only for
	// an upstream: none listener, see above).
	s.wireStageNativeDoors(c)
	// No Read/WriteTimeout: WebSocket and SSE connections are long-lived.
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second}
	s.stageUIMu.Lock()
	s.stageUISrv = srv
	s.stageUIGuard = g
	s.stageUIOwned = c.ownedSet
	s.stageUIAddr = ln.Addr().String()
	s.stageUIMu.Unlock()
	slog.Info("stage-ui: listening", "addr", ln.Addr().String(), "upstream", c.Upstream,
		"static_dir", c.StaticDir, "owned_prefixes", c.OwnedPrefixes)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("stage-ui: serve ended", "err", err)
		}
	}()
}

// prepareStageNativeDoors honours native_doors on a listener config, for the
// primary block and every stage_ui_listeners entry alike: under upstream: none
// it gives the doors the shared MCP server; with an upstream it turns the flag
// off and says so. The one place both start paths share, so an added listener
// cannot silently come up with no doors (review of #793 rebase).
func (s *Server) prepareStageNativeDoors(c StageUIConfig) StageUIConfig {
	if !c.NativeDoors {
		return c
	}
	if isStageUIUpstreamNone(c.Upstream) {
		c.nativeMCP = func() *MCPServer { return s.mcpServer }
		c.mcpEvents = s.stageMCPEventsFor
	} else {
		slog.Error("stage-ui: native_doors ignored: the listener has an upstream; native doors need upstream: none")
		c.NativeDoors = false
	}
	return c
}

// wireStageNativeDoors gives the shared MCP server its stage backend, once a
// native_doors listener has validated and bound. It is the only caller of
// wireStageNativeBackend (TestStageBackendHasNoProductionCaller pins it), and
// both start paths (startStageUIPrimary, startStageUIListener) call it, with
// exactly the primary's previous behaviour: wire after a successful bind.
func (s *Server) wireStageNativeDoors(c StageUIConfig) {
	if c.NativeDoors {
		s.wireStageNativeBackend()
	}
}

// stageUISupervisorRef returns the running supervisor for the listener's status
// route, or nil when none is running.
func (s *Server) stageUISupervisorRef() *stageUISupervisor {
	s.stageUIMu.Lock()
	defer s.stageUIMu.Unlock()
	return s.stageUISup
}

// stopStageUI closes the listener and stops the supervisor's check loop
// (idempotent). It never touches the supervised upstream: the Stage outlives
// the kernel by design (Setsid), and stopping the kernel is not a reason to
// take it down. Close, not graceful Shutdown: hijacked WebSockets are not
// tracked by Shutdown and would block it.
func (s *Server) stopStageUI() {
	s.stopStageUIPrimary()
	s.stopStageUIListeners()
	// A full stop drops the shared lockout table, so a restart starts with a
	// fresh one, as it did when each guard held its own. Stopping one
	// listener alone keeps it.
	s.stageUIMu.Lock()
	s.stageGuardLocks = nil
	s.stageUIMu.Unlock()
}

// stopStageUIPrimary is stopStageUI for the primary stage_ui listener and its
// supervisor only; stage_ui_listeners entries keep serving.
func (s *Server) stopStageUIPrimary() {
	s.stageUIMu.Lock()
	srv := s.stageUISrv
	sup := s.stageUISup
	s.stageUISrv = nil
	s.stageUIGuard = nil
	s.stageUIOwned = nil
	s.stageUISup = nil
	s.stageUIMu.Unlock()
	if srv != nil {
		_ = srv.Close()
	}
	if sup != nil {
		sup.stop() // stops the loop, never the child
	}
}
