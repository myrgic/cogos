// serve_stage_ui_upstream_counter.go — the Stage upstream request counter
// (amendment two-tracks §5.6 G3-P, "the listener's upstream request counter").
//
// G3-P, the production gate of the snapshot cutover, passes only if real seats
// complete their sequence with Python stopped AND a counter of requests the
// kernel sent toward the Python Stage has not moved. This file is that counter.
//
// What it counts: every outbound HTTP request the kernel makes on a code path
// whose destination is the Python Stage by construction. There are four such
// paths today, and each is counted in its HTTP transport, so the count is of
// attempts, not of successes. An attempt against a stopped Python fails
// with connection refused and still counts: that is the point, because a
// dependency that fails is still a dependency.
//
//	proxy              the listener's reverse proxy (serve_stage_ui.go, step 5):
//	                   every request and websocket upgrade forwarded upstream,
//	                   including /mcp and /mcp-connector/* while they are not
//	                   kernel-owned.
//	key_probe          the guard's key probe (probeKeyKnown): after a keyed 404
//	                   from the Stage, GET /r/<k>/device and /h/<k>/ upstream.
//	oauth_notify       the OAuth consent notice (serve_oauth_authorize.go):
//	                   POST to oauth.stage_notify_url, whose default is the
//	                   Python Stage's /local/oauth-consent. Counted whatever
//	                   the URL is: the config defines it as "where the Stage
//	                   is", and a count that is too high fails loud, which is
//	                   the safe direction for a gate.
//	supervisor_health  the stage_ui.supervise health probe (stage_ui_supervisor.go).
//	                   A kernel that supervises the Stage restarts it, so a
//	                   kernel configured that way must not pass G3-P; counting
//	                   its probes makes that visible instead of exempt.
//
// What it deliberately does not count, and why:
//   - The node watcher's generic service probe (node_probe.go). It probes every
//     service in the node manifest the same way and reports a refused port as
//     "down"; it is an observer, not a dependency, and nothing it learns is
//     served to a seat.
//   - Python reaching the kernel (keys_sync, board_sync). That is inbound; with
//     Python stopped it cannot happen, and G3-P's pgrep check covers it.
//   - Child processes the kernel starts (managed sessions, agent harnesses).
//     A child that talks to :7872 itself (e.g. through stage-cli) is outside
//     the kernel's transports. With Python stopped such a call fails, so the
//     seat sequence of G3-P (which needs a front-turn reply) fails instead of
//     passing silently; the counter does not claim to see it.
//
// Reset detection. The counters live in memory and start at 0 when the kernel
// process starts. A restart between the two reads of the gate would make any
// delta read 0, a false pass. So the reading carries the process id and the
// time the counter started (since); the runbook's two reads are comparable only
// when both match. The Server counter is created once per Server (not per
// listener start), and each stage_ui_listeners entry's counter once per entry
// name, so stopping and starting a listener does not reset either.
//
// With stage_ui_listeners entries, proxy and key_probe are per listener and
// every listener's body also carries "kernel": the kernel-wide sum (each
// listener's own dials plus the shared callers once). The G3-P read is then
// kernel.total, never one listener's total.
//
// Where it is read: GET /v1/stage-ui/stats on the listener (loopback,
// unforwarded callers only, like the rest of that body), as "stage_upstream":
//
//	{"stage_upstream": {"target": "127.0.0.1:7872", "pid": 4242,
//	  "since": "2026-12-13T04:00:00Z", "total": 0,
//	  "requests": {"proxy": 0, "key_probe": 0, "oauth_notify": 0, "supervisor_health": 0}}}
//
// The G3-P read is total before the seats run and total after, with pid and
// since unchanged; pass is a delta of exactly 0.
package engine

import (
	"net/http"
	"net/url"
	"os"
	"sync/atomic"
	"time"
)

// Callers of the Stage upstream. Each one is a fixed key in the stats body,
// present (as 0) before any traffic, so "absent" never reads as "zero".
const (
	stageUpstreamProxy            = "proxy"
	stageUpstreamKeyProbe         = "key_probe"
	stageUpstreamOAuthNotify      = "oauth_notify"
	stageUpstreamSupervisorHealth = "supervisor_health"
)

// stageUpstreamCounter counts the kernel's requests toward the Python Stage by
// caller. Safe for concurrent use; a nil counter counts nothing (handler-only
// tests that do not care).
//
// Per listener vs Server-wide (serve_stage_ui_listeners.go). proxy and
// key_probe belong to the listener that dialled: each stage_ui_listeners entry
// has its own counter for them, so traffic on one listener never shows on
// another's stats. oauth_notify and supervisor_health are not a listener's:
// OAuth authorization is wired at the authorize level (whichever listener
// served the request, the notice goes to oauth.stage_notify_url), and the
// supervisor watches the Python process. A listener counter built with a
// shared counter reads and writes those two there, so every listener's body
// shows the same Server-wide numbers for them, and a G3-P read on any
// listener still fails loud on an OAuth dependency.
type stageUpstreamCounter struct {
	target string // the configured upstream host:port, for the reader
	since  time.Time
	pid    int

	// listener names a stage_ui_listeners entry; "" for the primary
	// stage_ui block (the Server counter), whose stats body is unchanged.
	listener string
	// shared, when set, holds oauth_notify and supervisor_health (see above).
	shared *stageUpstreamCounter

	proxy            atomic.Int64
	keyProbe         atomic.Int64
	oauthNotify      atomic.Int64
	supervisorHealth atomic.Int64
}

// newStageListenerUpstreamCounter starts the counter of a stage_ui_listeners
// entry: its own proxy and key_probe, oauth_notify and supervisor_health in
// shared (the Server counter).
func newStageListenerUpstreamCounter(name, upstream string, shared *stageUpstreamCounter) *stageUpstreamCounter {
	c := newStageUpstreamCounter(upstream)
	c.listener = name
	c.shared = shared
	return c
}

// stageUpstreamSharedCallers are the callers a listener counter delegates to
// its shared counter, in the stats body's order.
var stageUpstreamSharedCallers = []string{stageUpstreamOAuthNotify, stageUpstreamSupervisorHealth}

// newStageUpstreamCounter starts a counter for the given upstream URL (empty
// means the default upstream).
func newStageUpstreamCounter(upstream string) *stageUpstreamCounter {
	if upstream == "" {
		upstream = DefaultStageUIUpstream
	}
	target := upstream
	if u, err := url.Parse(upstream); err == nil && u.Host != "" {
		target = u.Host
	}
	return &stageUpstreamCounter{target: target, since: time.Now().UTC(), pid: os.Getpid()}
}

// slot returns the counter for a caller, or nil for an unknown one.
func (c *stageUpstreamCounter) slot(caller string) *atomic.Int64 {
	if c == nil {
		return nil
	}
	switch caller {
	case stageUpstreamProxy:
		return &c.proxy
	case stageUpstreamKeyProbe:
		return &c.keyProbe
	case stageUpstreamOAuthNotify:
		if c.shared != nil {
			return c.shared.slot(caller)
		}
		return &c.oauthNotify
	case stageUpstreamSupervisorHealth:
		if c.shared != nil {
			return c.shared.slot(caller)
		}
		return &c.supervisorHealth
	}
	return nil
}

// note counts one attempt by caller.
func (c *stageUpstreamCounter) note(caller string) {
	if n := c.slot(caller); n != nil {
		n.Add(1)
	}
}

// transport wraps base so every round trip through it counts for caller. A nil
// base is http.DefaultTransport (what a zero http.Client and a ReverseProxy
// with no Transport use). A nil counter returns base unchanged.
func (c *stageUpstreamCounter) transport(caller string, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	n := c.slot(caller)
	if n == nil {
		return base
	}
	return &stageUpstreamCountingTransport{base: base, n: n}
}

// stageUpstreamCountingTransport counts before it sends, so a refused
// connection still counts as the attempt it was.
type stageUpstreamCountingTransport struct {
	base http.RoundTripper
	n    *atomic.Int64
}

func (t *stageUpstreamCountingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.n.Add(1)
	return t.base.RoundTrip(r)
}

// stageUpstreamStats is the "stage_upstream" object of GET /v1/stage-ui/stats.
type stageUpstreamStats struct {
	Target   string           `json:"target"`
	PID      int              `json:"pid"`
	Since    string           `json:"since"`
	Total    int64            `json:"total"`
	Requests map[string]int64 `json:"requests"`
	// Listener and Shared are set only on a stage_ui_listeners entry's body:
	// its name, and the callers whose numbers are the Server-wide ones
	// (oauth_notify, supervisor_health), the same on every listener. The
	// primary stage_ui block's body is unchanged (both omitted).
	Listener string   `json:"listener,omitempty"`
	Shared   []string `json:"shared,omitempty"`
	// Kernel is the kernel-wide G3-P reading: every request the kernel sent
	// toward the Python Stage through ANY listener (review of #793, M1).
	// Present on every listener's body only when stage_ui_listeners has
	// entries; absent otherwise, so a single-listener body is unchanged.
	// The G3-P gate reads Kernel.Total when it is present, never one
	// listener's total.
	Kernel *stageUpstreamKernelStats `json:"kernel,omitempty"`
}

// stageUpstreamKernelStats sums every listener's counter. ByListener is each
// listener's own proxy + key_probe ("primary" is the stage_ui block); the
// shared callers are counted once, in Shared. Total = sum(ByListener) +
// sum(Shared).
type stageUpstreamKernelStats struct {
	Total      int64            `json:"total"`
	ByListener map[string]int64 `json:"by_listener"`
	Shared     map[string]int64 `json:"shared"`
}

// stageUIPrimaryListenerName is the primary stage_ui block's name in
// kernel-wide readings. An entry may not take it.
const stageUIPrimaryListenerName = "primary"

// ownDials is a counter's own proxy + key_probe (never the shared callers).
func (c *stageUpstreamCounter) ownDials() int64 {
	if c == nil {
		return 0
	}
	return c.proxy.Load() + c.keyProbe.Load()
}

// stageUpstreamKernel is the kernel-wide reading, or nil when there are no
// stage_ui_listeners entries (the primary's own counter is then the whole
// kernel, as before). Counters of stopped entries are included: what they
// sent still went to Python.
func (s *Server) stageUpstreamKernel() *stageUpstreamKernelStats {
	if s.cfg == nil || len(s.cfg.StageUIListeners) == 0 {
		return nil
	}
	server := s.stageUpstreamCounter()
	k := &stageUpstreamKernelStats{
		ByListener: map[string]int64{stageUIPrimaryListenerName: server.ownDials()},
		Shared:     map[string]int64{},
	}
	for _, caller := range stageUpstreamSharedCallers {
		k.Shared[caller] = server.slot(caller).Load()
	}
	s.stageUIMu.Lock()
	for name, c := range s.stageUIListenerCounters {
		k.ByListener[name] = c.ownDials()
	}
	s.stageUIMu.Unlock()
	for _, v := range k.ByListener {
		k.Total += v
	}
	for _, v := range k.Shared {
		k.Total += v
	}
	return k
}

// snapshot reads the counters. Every caller key is present. On a listener
// counter, oauth_notify and supervisor_health are read from the shared one.
func (c *stageUpstreamCounter) snapshot() *stageUpstreamStats {
	if c == nil {
		return nil
	}
	req := map[string]int64{}
	for _, k := range []string{stageUpstreamProxy, stageUpstreamKeyProbe, stageUpstreamOAuthNotify, stageUpstreamSupervisorHealth} {
		req[k] = c.slot(k).Load()
	}
	var total int64
	for _, v := range req {
		total += v
	}
	s := &stageUpstreamStats{
		Target:   c.target,
		PID:      c.pid,
		Since:    c.since.Format(time.RFC3339Nano),
		Total:    total,
		Requests: req,
		Listener: c.listener,
	}
	if c.shared != nil {
		s.Shared = append([]string(nil), stageUpstreamSharedCallers...)
	}
	return s
}

// stageUpstreamCounter returns the Server's counter, created on first use from
// the configured upstream. One per Server for its lifetime, so a listener
// restart inside the process never resets it.
func (s *Server) stageUpstreamCounter() *stageUpstreamCounter {
	s.stageUpstreamOnce.Do(func() {
		upstream := ""
		if s.cfg != nil {
			upstream = s.cfg.StageUI.Upstream
		}
		s.stageUpstream = newStageUpstreamCounter(upstream)
	})
	return s.stageUpstream
}
