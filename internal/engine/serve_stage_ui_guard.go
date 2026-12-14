// serve_stage_ui_guard.go — the Stage guard's request-level protections,
// enforced by the kernel's Stage UI listener before anything is proxied.
//
// This is a port of the request-level half of apps/stage/guard.py (P3a of the
// stage-into-kernel campaign). Evaluation order is part of the contract and
// matches guard.check: lock, host, websocket Origin, then the /local rules
// (404 not local, 403 cross-site, 415 json only).
//
// Scope. Key VALIDATION stays in the Python Stage for now; the kernel only
// enforces what guard.py enforces at the request level. The Python guard keeps
// running behind this one (defense in depth), so a request must satisfy both.
//
// Deliberate deviations from guard.py (each is stricter, never looser):
//   - Host header must be exactly host[:port] ("localhost:80@evil.example" is
//     refused here; guard.py's first-colon split lets it through).
//   - A non-GET/HEAD /local request with a chunked body (no Content-Length) is
//     treated as having a body, so text/plain chunked cannot bypass the 415.
//   - The /local rules also apply when the CLEANED path is under /local
//     (//local/x, /./local/x), spellings Python would only 404 later. The
//     lockout exemption still uses the raw path, as guard.py does.
//   - Websocket refusals are a bare HTTP 403 (what the ASGI close 4403 looks
//     like on the wire), whatever the reason.
//
// Key-guess lockout. guard.py counts a 404 (or a websocket close 4404) on a
// keyed path (/r/ /k/ /h/ /pair/) only when the key segment is unknown. The
// kernel cannot see keys, so on such a response it asks the Stage whether the
// key opens something (GET /r/<k>/device or GET /h/<k>/ answers non-404) and
// counts a miss only when it does not. The probe runs as the Stage host itself
// (no cf-connecting-ip), so it is never counted by the Python guard.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Lockout constants, identical to guard.py.
const (
	stageGuardLimit   = 20
	stageGuardWindowS = 600
	stageGuardLockS   = 3600
)

// stageLocalAuthReason is the refusal reason for a /local request that does
// not carry the grant. It names no token value and no actor.
const stageLocalAuthReason = "a live grant with scope " + ScopeStageLocal + " acting for the Stage operator is required for /local"

var stageGuardLoopbackHosts = map[string]bool{"localhost": true, "127.0.0.1": true, "[::1]": true}

var (
	stageGuardPortRe   = regexp.MustCompile(`^(:[0-9]*)?$`)
	stageGuardSchemeRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.\-]*:$`)
	stageGuardSegRe    = regexp.MustCompile(`^[A-Za-z0-9_\-]+$`)
	stageGuardKeyLogRe = regexp.MustCompile(`/(r|k|h)/[A-Za-z0-9_\-]{12,}`)
	// Pairing codes are short (devices.py), so /pair/ scrubs any segment (cog-review #686).
	stageGuardPairLogRe = regexp.MustCompile(`/pair/[^/?#]+`)
)

// stageGuard holds the front-door state: public host, lockout tables, clock.
type stageGuard struct {
	publicHost string // lower-case host, no port; "" = loopback hosts only
	now        func() time.Time
	// keyKnown reports whether the key segment of a keyed path opens something
	// upstream. Replaced in tests.
	keyKnown func(ctx context.Context, seg string) bool

	// keysMode is the effective stage_ui.keys mode (off|shadow|enforce); shadow is nil
	// when off. See serve_stage_ui_keys.go.
	keysMode string
	shadow   *keyShadow

	// connector is stage_ui.connector_auth (serve_stage_ui_connector.go); nil
	// when off.
	connector *connectorAuth

	// localAuthEnforce is stage_ui.local_auth=enforce: every /local request
	// must present a live grant with scope stage:local naming localActor
	// (see localGrantOK) naming localActor. grants supplies the registry it is verified against;
	// nil means no grant can verify, so /local is refused (fail closed).
	localAuthEnforce bool
	grants           func() *IdentityGrantRegistry
	// localActor is stage_ui.local_actor: the actor a /local grant must name
	// (the Stage host's operator). Empty under enforce refuses every request.
	localActor string

	// mu guards fails and locked. A pointer so stage_ui_listeners entries can
	// share one lockout table with the primary listener (useLockouts): a key
	// guesser locked out on one hostname is locked out on all of them.
	mu     *sync.Mutex
	fails  map[string][]time.Time
	locked map[string]time.Time
}

// stageGuardLockouts is a lockout table several guards can share
// (serve_stage_ui_listeners.go). The keys are the same on every listener, so
// the guessing budget is per IP across all of them, not per listener.
type stageGuardLockouts struct {
	mu     sync.Mutex
	fails  map[string][]time.Time
	locked map[string]time.Time
}

func newStageGuardLockouts() *stageGuardLockouts {
	return &stageGuardLockouts{fails: map[string][]time.Time{}, locked: map[string]time.Time{}}
}

// useLockouts makes g read and write the shared table l. Call before g serves.
func (g *stageGuard) useLockouts(l *stageGuardLockouts) {
	if l == nil {
		return
	}
	g.mu, g.fails, g.locked = &l.mu, l.fails, l.locked
}

func newStageGuard(publicHost string) *stageGuard {
	return &stageGuard{
		publicHost: stageGuardHostOnly(normalizeStagePublicHost(publicHost)),
		now:        time.Now,
		mu:         &sync.Mutex{},
		fails:      map[string][]time.Time{},
		locked:     map[string]time.Time{},
	}
}

// normalizeStagePublicHost accepts "stage.myrgic.com", "stage.myrgic.com:443"
// or "https://stage.myrgic.com/" and returns the netloc.
func normalizeStagePublicHost(s string) string {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "://") {
		return stageGuardNetloc(s)
	}
	return strings.TrimRight(s, "/")
}

// stageGuardHostOnly mirrors guard._host_only, plus a strictness check: what
// follows the host must be empty or ":digits". Returns "" when malformed.
func stageGuardHostOnly(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if strings.HasPrefix(h, "[") {
		i := strings.Index(h, "]")
		if i < 0 {
			return ""
		}
		if !stageGuardPortRe.MatchString(h[i+1:]) {
			return ""
		}
		return h[:i+1]
	}
	host, rest, _ := strings.Cut(h, ":")
	if rest != "" && !stageGuardPortRe.MatchString(":"+rest) {
		return ""
	}
	return host
}

// stageGuardNetloc mirrors urlsplit(u).netloc: the authority after "//", only
// when the prefix is empty or a scheme ("null" and "localhost:3000" have none).
func stageGuardNetloc(u string) string {
	i := strings.Index(u, "//")
	if i < 0 {
		return ""
	}
	if pre := u[:i]; pre != "" && !stageGuardSchemeRe.MatchString(pre) {
		return ""
	}
	rest := u[i+2:]
	if j := strings.IndexAny(rest, "/?#"); j >= 0 {
		rest = rest[:j]
	}
	return rest
}

func (g *stageGuard) allowedHost(h string) bool {
	h = stageGuardHostOnly(h)
	return stageGuardLoopbackHosts[h] || (h != "" && h == g.publicHost)
}

func (g *stageGuard) originAllowed(origin string) bool {
	return g.allowedHost(stageGuardNetloc(origin))
}

// stageReqInfo is the per-request classification, carried to ModifyResponse.
type stageReqInfo struct {
	ip   string
	path string
	self bool
	ws   bool
	// conn is the kernel's connector verdict for a request it let through,
	// compared with the Stage's answer in afterResponse. nil when undecided.
	conn *connectorVerdict
	// guard is the listener's guard that let the request through, so a
	// kernel route on any listener counts a key miss on that listener's
	// lockout table (stageUINoteKeyMiss), not only on the primary's.
	guard *stageGuard
}

func stageIsWebSocket(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

func stageHasHeader(r *http.Request, name string) bool {
	return len(r.Header.Values(name)) > 0
}

func stageClassify(r *http.Request) stageReqInfo {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	cf := r.Header.Get("Cf-Connecting-Ip")
	ip := cf
	if ip == "" {
		ip = peer
	}
	// guard.is_self: a loopback peer that did not come through the tunnel.
	self := (peer == "127.0.0.1" || peer == "::1") && !stageHasHeader(r, "Cf-Connecting-Ip")
	return stageReqInfo{ip: ip, path: r.URL.Path, self: self, ws: stageIsWebSocket(r)}
}

func (g *stageGuard) isLocked(ip string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if t, ok := g.locked[ip]; ok {
		if g.now().Before(t) {
			return true
		}
		delete(g.locked, ip)
	}
	return false
}

func (g *stageGuard) noteMiss(ip, p string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	var xs []time.Time
	for _, t := range g.fails[ip] {
		if now.Sub(t) < stageGuardWindowS*time.Second {
			xs = append(xs, t)
		}
	}
	xs = append(xs, now)
	g.fails[ip] = xs
	if _, locked := g.locked[ip]; len(xs) > stageGuardLimit && !locked {
		g.locked[ip] = now.Add(stageGuardLockS * time.Second)
		slog.Warn("stage-ui: guard-lockout", "ip", ip, "misses", len(xs), "last_path", stageGuardLogPath(p))
	}
}

// unlock lifts one IP (or all when ip is empty), like guard.unlock.
func (g *stageGuard) unlock(ip string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var ips []string
	if ip != "" {
		ips = []string{ip}
	} else {
		seen := map[string]bool{}
		for k := range g.locked {
			seen[k] = true
		}
		for k := range g.fails {
			seen[k] = true
		}
		for k := range seen {
			ips = append(ips, k)
		}
	}
	for _, k := range ips {
		delete(g.locked, k)
		delete(g.fails, k)
	}
	slog.Info("stage-ui: guard-unlock", "ips", ips)
	return ips
}

// guardListPath is the owner's lockout listing (stage-cli guard list); the
// Stage answers it from its own table, so the kernel merges its own in.
const guardListPath = "/local/dev/guard"

// snapshot returns the kernel's live lockouts and recent miss counts.
func (g *stageGuard) snapshot() (locked []string, misses map[string]int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	misses = map[string]int{}
	for ip, t := range g.locked {
		if now.Before(t) {
			locked = append(locked, ip)
		}
	}
	sort.Strings(locked)
	for ip, xs := range g.fails {
		n := 0
		for _, t := range xs {
			if now.Sub(t) < stageGuardWindowS*time.Second {
				n++
			}
		}
		if n > 0 {
			misses[ip] = n
		}
	}
	return locked, misses
}

// mergeGuardList unions the kernel's lockouts and miss counts into the Stage's
// listing body (nil body = the Stage was unreachable). With neither a kernel
// lockout nor a kernel miss count and a body to pass through, the body is
// returned untouched (byte-identical).
func (g *stageGuard) mergeGuardList(body []byte) []byte {
	locked, misses := g.snapshot()
	doc := map[string]any{}
	if body != nil {
		if len(locked) == 0 && len(misses) == 0 {
			return body
		}
		if err := json.Unmarshal(body, &doc); err != nil {
			return body
		}
	}
	seen := map[string]bool{}
	merged := []string{}
	if xs, ok := doc["locked"].([]any); ok {
		for _, x := range xs {
			if ip, ok := x.(string); ok && !seen[ip] {
				seen[ip] = true
				merged = append(merged, ip)
			}
		}
	}
	for _, ip := range locked {
		if !seen[ip] {
			seen[ip] = true
			merged = append(merged, ip)
		}
	}
	m := map[string]any{}
	if old, ok := doc["misses"].(map[string]any); ok {
		for k, v := range old {
			m[k] = v
		}
	}
	for ip, n := range misses {
		if old, ok := m[ip].(float64); !ok || int(old) < n {
			m[ip] = n
		}
	}
	doc["locked"] = merged
	doc["misses"] = m
	if _, ok := doc["limit"]; !ok {
		doc["limit"] = stageGuardLimit
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return out
}

func stageGuardLogPath(p string) string {
	p = stageGuardKeyLogRe.ReplaceAllString(p, "/$1/…")
	p = stageGuardPairLogRe.ReplaceAllString(p, "/pair/…")
	p = stageScrubConnectorPath(p)
	if len(p) > 80 {
		p = p[:80]
	}
	return p
}

// localGrantOK reports whether r presents a live grant that may act on the
// Stage UI's /local routes: scope "stage:local" naming the configured actor.
// It reuses the kernel's own grant plumbing — grantTokenFromRequest (the
// X-Cogos-Grant / Authorization: Bearer carrier) and VerifyAny/grantHasScope
// (serve_grant_auth.go) — rather than parsing or hashing a token here, and it
// never logs the token. A missing registry is a refusal, not a pass.
func (g *stageGuard) localGrantOK(r *http.Request) bool {
	if g.grants == nil {
		return false
	}
	reg := g.grants()
	if reg == nil {
		return false
	}
	token := grantTokenFromRequest(r)
	if token == "" {
		return false
	}
	grant, ok := reg.VerifyAny(token)
	if !ok {
		return false
	}
	return g.localActor != "" && grant.Actor == g.localActor && grantHasScope(grant, ScopeStageLocal)
}

// check returns a refusal (status, reason) or (0, "") to let the request on.
// It is guard.check, in the same order.
func (g *stageGuard) check(r *http.Request, info stageReqInfo) (int, string) {
	p := r.URL.Path
	isLocalRaw := strings.HasPrefix(p, "/local")
	// isLocal covers the raw spelling and the cleaned-path spellings the
	// /local rules below already normalise (//local/x, /./local/x). isLocalRaw
	// stays the raw path: the lockout exemption is decided on it, as guard.py
	// does.
	isLocal := isLocalRaw || strings.HasPrefix(path.Clean(p), "/local")
	// local_auth=enforce: the one credential this guard verifies. Computed
	// once and shared by the lockout exemption and the gate below; the token
	// itself is never logged.
	localGranted := isLocal && g.localAuthEnforce && g.localGrantOK(r)
	// The /local lockout exemption ("the owner's own door is never locked
	// out") applies only to a request that may act on /local: always when
	// local_auth is off, and otherwise only with a valid grant.
	if !info.self && g.isLocked(info.ip) && !(isLocalRaw && (!g.localAuthEnforce || localGranted)) {
		return http.StatusTooManyRequests, "locked out"
	}
	// A /local request without the grant is refused by the kernel here, before
	// host/origin/content checks and before anything is proxied.
	if isLocal && g.localAuthEnforce && !localGranted {
		return http.StatusUnauthorized, stageLocalAuthReason
	}
	if !g.allowedHost(r.Host) {
		return http.StatusMisdirectedRequest, "unknown host"
	}
	origin := r.Header.Get("Origin")
	if info.ws && origin != "" && !g.originAllowed(origin) {
		return http.StatusForbidden, "foreign origin"
	}
	if isLocal {
		if stageHasHeader(r, "Cf-Connecting-Ip") || !stageGuardLoopbackHosts[stageGuardHostOnly(r.Host)] {
			return http.StatusNotFound, "not local"
		}
		sfs := r.Header.Get("Sec-Fetch-Site")
		if sfs == "cross-site" || sfs == "same-site" || (origin != "" && !g.originAllowed(origin)) {
			return http.StatusForbidden, "cross-site"
		}
		if !info.ws && r.Method != http.MethodGet && r.Method != http.MethodHead {
			ct, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
			ct = strings.ToLower(strings.TrimSpace(ct))
			// ContentLength != 0 includes -1 (chunked): see the file header.
			if ct != "application/json" && r.ContentLength != 0 {
				return http.StatusUnsupportedMediaType, "json only"
			}
		}
	}
	return 0, ""
}

// stageParseUnlock reads the owner's lockout-lift body. ok=false for anything
// but a JSON object whose "ip" key is present and is a string or null:
// {"ip": "1.2.3.4"} lifts one IP, {"ip": null} lifts all (stage-cli guard unlock).
func stageParseUnlock(b []byte) (ip string, all bool, ok bool) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil || m == nil {
		return "", false, false
	}
	raw, present := m["ip"]
	if !present {
		return "", false, false
	}
	if string(bytes.TrimSpace(raw)) == "null" {
		return "", true, true
	}
	if err := json.Unmarshal(raw, &ip); err != nil || strings.TrimSpace(ip) == "" {
		return "", false, false
	}
	return ip, false, true
}

// stageIsKeyedPath: paths whose second segment is a key. Whether a key is
// known is decided by probeKeyKnown, which (like guard.py key_known) accepts a
// segment only if it is a room key or a home key, whatever the prefix: /k/ keys
// are room keys, and a /pair/ code that 404s counts as a miss in guard.py too.
func stageIsKeyedPath(p string) bool {
	for _, pre := range []string{"/r/", "/k/", "/h/", "/pair/"} {
		if strings.HasPrefix(p, pre) {
			return true
		}
	}
	return false
}

// refuse writes the refusal: JSON for http, a bare 403 for websocket. The one
// exception is 401, the kernel's own local_auth=enforce answer — an
// authentication challenge the caller must be able to read, so it is written
// as a normal JSON response even on a websocket upgrade rather than collapsed
// to the Stage's close-4403 bare 403.
func (g *stageGuard) refuse(w http.ResponseWriter, r *http.Request, info stageReqInfo, code int, why string) {
	slog.Warn("stage-ui: guard-refused", "why", why, "code", code, "path", stageGuardLogPath(r.URL.Path),
		"ip", info.ip, "host", truncate80(r.Host))
	if info.ws && code != http.StatusUnauthorized {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	body, _ := json.Marshal(map[string]string{"error": why})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	_, _ = w.Write(body)
}

func truncate80(s string) string {
	if len(s) > 80 {
		return s[:80]
	}
	return s
}

// handle runs the guard. It returns the (possibly body-restored) request and
// true when the request may proceed.
func (g *stageGuard) handle(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	info := stageClassify(r)
	if code, why := g.check(r, info); code != 0 {
		g.refuse(w, r, info, code, why)
		return r, false
	}
	// Owner lift of a lockout also clears the kernel's table.
	if r.Method == http.MethodPost && r.URL.Path == "/local/dev/guard" {
		b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		r.Body = io.NopCloser(bytes.NewReader(b))
		ip, all, ok := stageParseUnlock(b)
		if !ok {
			// Never fall through to "unlock everyone" on a malformed or
			// ambiguous body (cog-review #686). The owner CLI always sends
			// the ip key: a string for one IP, null for all.
			g.refuse(w, r, info, http.StatusBadRequest, `unlock body must be {"ip": "<ip>"} or {"ip": null}`)
			return r, false
		}
		if all {
			g.unlock("")
		} else {
			g.unlock(ip)
		}
	}
	info.guard = g
	ctx := context.WithValue(r.Context(), stageReqKey{}, &info)
	return r.WithContext(ctx), true
}

type stageReqKey struct{}

// afterResponse is the proxy's ModifyResponse: count unknown-key guesses.
func (g *stageGuard) afterResponse(resp *http.Response) error {
	info, _ := resp.Request.Context().Value(stageReqKey{}).(*stageReqInfo)
	if info != nil && info.path == guardListPath && resp.Request.Method == http.MethodGet {
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Encoding") != "" {
			return nil
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil {
			return err
		}
		out := g.mergeGuardList(b)
		resp.Body = io.NopCloser(bytes.NewReader(out))
		resp.ContentLength = int64(len(out))
		resp.Header.Set("Content-Length", strconv.Itoa(len(out)))
		return nil
	}
	if info != nil && info.conn != nil && g.connector != nil {
		g.connector.observe(*info.conn, resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	if info == nil || !stageIsKeyedPath(info.path) {
		return nil
	}
	// http: 404. websocket: the pre-accept close 4404 is an HTTP 403 on the
	// wire (indistinguishable from 4403), so any non-101 error counts as a
	// candidate and the key probe decides.
	candidate := resp.StatusCode == http.StatusNotFound || (info.ws && resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode >= 400)
	parts := strings.Split(info.path, "/")
	seg := ""
	if len(parts) > 2 {
		seg = parts[2]
	}
	// The probe runs at most once per response; the lockout and the shadow
	// comparison share its answer.
	var probed, probeVal bool
	stageKnown := func() bool {
		if !candidate {
			return true // the Stage accepted the key
		}
		if !probed {
			probed = true
			probeVal = seg != "" && g.keyKnown(resp.Request.Context(), seg)
		}
		return probeVal
	}
	if g.shadow != nil {
		g.shadow.observe(resp.Request.Context(), info, resp, stageKnown)
	}
	if info.self || !candidate {
		return nil
	}
	if stageKnown() {
		return nil
	}
	g.noteMiss(info.ip, info.path)
	return nil
}

// probeKeyKnown builds the default keyKnown: a room/member key answers
// GET /r/<k>/device non-404, a home key answers GET /h/<k>/ non-404. Each
// probe request counts toward the G3-P upstream counter (key_probe).
func probeKeyKnown(upstream *url.URL, counter *stageUpstreamCounter) func(context.Context, string) bool {
	client := &http.Client{Timeout: 3 * time.Second,
		Transport:     counter.transport(stageUpstreamKeyProbe, nil),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, seg string) bool {
		if !stageGuardSegRe.MatchString(seg) {
			return false
		}
		for _, p := range []string{"/r/" + seg + "/device", "/h/" + seg + "/"} {
			req, err := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodGet, upstream.ResolveReference(&url.URL{Path: p}).String(), nil)
			if err != nil {
				return true
			}
			req.Host = "127.0.0.1"
			resp, err := client.Do(req)
			if err != nil {
				return true // upstream trouble is not a guess
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound {
				return true
			}
		}
		return false
	}
}
