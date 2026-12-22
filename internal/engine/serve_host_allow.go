// serve_host_allow.go — Host-header allowlist for the kernel's main HTTP
// listener, and the origin-trust rules corsMiddleware uses.
//
// # Why (DNS rebinding)
//
// The kernel binds 127.0.0.1 by default, and until this file the loopback
// bind was the only thing standing between a web page and the HTTP API. That
// is not enough against DNS rebinding: a page on attacker.example loads, its
// DNS record is then repointed at 127.0.0.1, and the page's next fetch() of
// http://attacker.example:6931/... reaches this kernel as a SAME-ORIGIN
// request. Same-origin requests skip CORS entirely, may carry any header
// without a preflight, and the page can read every response. The one thing the
// browser cannot fake is the Host header: it is the name the page used,
// attacker.example, never a name this kernel answers to.
//
// hostAllowMiddleware therefore runs first on the main listener, before CORS,
// grant auth and every handler, and answers 421 Misdirected Request to any
// request whose Host is not allowed. It does not decide who may call the
// kernel; it decides which NAMES the kernel answers to.
//
// # What is allowed
//
//   - Any IP literal, v4 or v6, with or without a port: 127.0.0.1:6931,
//     [::1]:6931, 192.0.2.10:6931. An IP literal never goes through DNS, so it
//     cannot be rebound: a browser sends Host 192.0.2.10 only for a URL that
//     names that address, and a page on any other origin reaching it is an
//     ordinary cross-origin request that CORS governs. Allowing every literal
//     (not only loopback) keeps LAN, pod and tailnet callers that use an
//     address working when bind_addr is widened.
//   - The name localhost, with or without a port.
//   - Each name listed under allowed_hosts in kernel.yaml (Config.AllowedHosts),
//     for callers that reach the kernel by a DNS name: a container service
//     name, a tailnet name, a proxy's upstream name.
//   - A request with no Host at all (HTTP/1.0). No browser sends one.
//
// Names compare case-insensitively with one trailing dot ignored, and the port
// is never part of the decision. Anything else, including a malformed Host,
// gets 421. A name ending in .localhost is NOT allowed by default; list it if
// a caller uses one.
//
// # Origin trust (used by corsMiddleware)
//
// A browser Origin is trusted, meaning corsMiddleware echoes it and allows
// credentials, only when it is:
//
//   - the kernel's own origin: the Origin's host and port equal the request's
//     Host (localhost, 127.x.x.x and [::1] count as one host when the ports
//     match), so same-origin pages served by the kernel keep working; or
//   - listed under cors_origins in kernel.yaml (Config.CORSOrigins), or the
//     origin of mod3_url (Config.Mod3URL), whose dashboard is the documented
//     cross-origin consumer. A listed loopback origin also matches its other
//     loopback spellings on the same port.
//
// Every other origin, including other ports on localhost, is untrusted: on a
// content route corsMiddleware sends no Access-Control-Allow-Origin, and on a
// permissive route it sends "*" without credentials.
package engine

import (
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// hostAllowList is the set of Host names the main listener answers to beyond
// IP literals and localhost, which are always allowed.
type hostAllowList struct {
	names map[string]struct{}

	// seen dedupes the refusal log line per Host so a page hammering the
	// kernel cannot flood the log. Capped; past the cap refusals log at Debug.
	mu   sync.Mutex
	seen map[string]struct{}
}

const hostAllowLogCap = 256

// newHostAllowList builds the list from configured entries. An entry may carry
// a port (ignored) or a trailing dot; invalid entries are returned so the
// caller can say which ones were dropped.
func newHostAllowList(entries []string) (*hostAllowList, []string) {
	h := &hostAllowList{names: map[string]struct{}{}, seen: map[string]struct{}{}}
	var invalid []string
	for _, e := range entries {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		host, _, ok := splitHostHeader(e)
		if !ok || host == "" {
			invalid = append(invalid, e)
			continue
		}
		h.names[host] = struct{}{}
	}
	return h, invalid
}

// allows reports whether a request Host header value is one this listener
// answers to. See the file header for the rules.
func (h *hostAllowList) allows(hostHeader string) bool {
	if hostHeader == "" {
		return true
	}
	host, _, ok := splitHostHeader(hostHeader)
	if !ok || host == "" {
		return false
	}
	if net.ParseIP(host) != nil || host == "localhost" {
		return true
	}
	if h == nil {
		return false
	}
	_, ok = h.names[host]
	return ok
}

// noteRefusal logs a refused Host once per distinct value (up to a cap).
func (h *hostAllowList) noteRefusal(r *http.Request) {
	first := false
	if h != nil {
		h.mu.Lock()
		if _, dup := h.seen[r.Host]; !dup && len(h.seen) < hostAllowLogCap {
			h.seen[r.Host] = struct{}{}
			first = true
		}
		h.mu.Unlock()
	}
	attrs := []any{"host", r.Host, "remote", r.RemoteAddr, "method", r.Method, "path", r.URL.Path}
	if first {
		slog.Warn("http: refused a request whose Host is not allowed (DNS-rebinding guard); add the name to allowed_hosts in kernel.yaml if it is a real caller", attrs...)
		return
	}
	slog.Debug("http: refused a request whose Host is not allowed", attrs...)
}

// hostAllowMiddleware answers 421 to any request whose Host is not allowed,
// before anything else in the chain runs.
func hostAllowMiddleware(list *hostAllowList, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !list.allows(r.Host) {
			list.noteRefusal(r)
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusMisdirectedRequest)
			_, _ = w.Write([]byte("421 misdirected request: this kernel does not answer to that Host name (allowed_hosts in kernel.yaml)\n"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// splitHostHeader parses a Host header value (or a configured entry) into a
// normalized host and port. The host is lowercased, an IPv6 literal loses its
// brackets, and one trailing dot is dropped. ok is false for anything that is
// not host[:port] with a numeric port: an unbracketed IPv6 address, a path, a
// userinfo part, a space.
func splitHostHeader(v string) (host, port string, ok bool) {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return "", "", true
	}
	if strings.HasPrefix(v, "[") {
		end := strings.IndexByte(v, ']')
		if end < 0 {
			return "", "", false
		}
		host, rest := v[1:end], v[end+1:]
		// Brackets hold an IPv6 literal only; "[127.0.0.1]" or "[name]" is malformed.
		if !strings.Contains(host, ":") || net.ParseIP(host) == nil {
			return "", "", false
		}
		if rest != "" {
			if !strings.HasPrefix(rest, ":") || !validPort(rest[1:]) {
				return "", "", false
			}
			port = rest[1:]
		}
		return host, port, true
	}
	host = v
	if i := strings.LastIndexByte(v, ':'); i >= 0 {
		host, port = v[:i], v[i+1:]
		if !validPort(port) {
			return "", "", false
		}
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" || !validHostName(host) {
		return "", "", false
	}
	return host, port, true
}

func validPort(p string) bool {
	if p == "" || len(p) > 5 {
		return false
	}
	n := 0
	for _, c := range p {
		if c < '0' || c > '9' {
			return false
		}
		n = n*10 + int(c-'0')
	}
	return n <= 65535
}

// validHostName accepts DNS names (letters, digits, hyphen, underscore, dot)
// and dotted IPv4. It rejects anything a Host header should never contain.
func validHostName(h string) bool {
	if len(h) > 253 || strings.HasPrefix(h, ".") || strings.Contains(h, "..") {
		return false
	}
	for _, c := range h {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '.', c == '_':
		default:
			return false
		}
	}
	return true
}

// isLoopbackHost reports whether a normalized host (from splitHostHeader or
// parseOrigin) names this machine's loopback: localhost, 127.0.0.0/8 or ::1.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// parsedOrigin is a browser Origin (or a configured origin) split into parts,
// with the scheme's default port filled in.
type parsedOrigin struct {
	scheme, host, port string
}

// parseOrigin parses a serialized origin, "scheme://host[:port]". A trailing
// slash is tolerated (configured values); a path, query, userinfo or any
// scheme but http/https is not.
func parseOrigin(s string) (parsedOrigin, bool) {
	s = strings.TrimSpace(s)
	u, err := url.Parse(s)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return parsedOrigin{}, false
	}
	if u.Path != "" && u.Path != "/" {
		return parsedOrigin{}, false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return parsedOrigin{}, false
	}
	host, port, ok := splitHostHeader(u.Host)
	if !ok || host == "" {
		return parsedOrigin{}, false
	}
	if port == "" {
		port = defaultPortFor(scheme)
	}
	return parsedOrigin{scheme: scheme, host: host, port: port}, true
}

func defaultPortFor(scheme string) string {
	if scheme == "https" {
		return "443"
	}
	return "80"
}

// sameOriginHost reports whether two normalized hosts name the same place for
// origin purposes: equal, or both loopback.
func sameOriginHost(a, b string) bool {
	return a == b || (isLoopbackHost(a) && isLoopbackHost(b))
}

// originTrust holds the configured origins that may read content routes
// cross-origin with credentials.
type originTrust struct {
	origins []parsedOrigin
}

// newOriginTrust builds the trust set from cors_origins plus the mod3 URL's
// origin. Invalid cors_origins entries are returned; an unparseable mod3 URL
// is skipped silently (it is not a CORS setting).
func newOriginTrust(corsOrigins []string, mod3URL string) (*originTrust, []string) {
	t := &originTrust{}
	var invalid []string
	for _, o := range corsOrigins {
		if strings.TrimSpace(o) == "" {
			continue
		}
		p, ok := parseOrigin(o)
		if !ok {
			invalid = append(invalid, o)
			continue
		}
		t.origins = append(t.origins, p)
	}
	if mod3URL != "" {
		if u, err := url.Parse(strings.TrimSpace(mod3URL)); err == nil && u.Host != "" {
			if p, ok := parseOrigin(u.Scheme + "://" + u.Host); ok {
				t.origins = append(t.origins, p)
			}
		}
	}
	return t, invalid
}

// trusted reports whether a request Origin may be echoed with credentials:
// it is the kernel's own origin for this request's Host, or a configured one.
func (t *originTrust) trusted(origin, reqHost string) bool {
	o, ok := parseOrigin(origin)
	if !ok {
		return false
	}
	// The kernel's own origin. The external scheme is unknown (a TLS proxy may
	// front the kernel), so the default port follows the Origin's scheme when
	// the Host carries none.
	if h, p, ok := splitHostHeader(reqHost); ok && h != "" {
		if p == "" {
			p = defaultPortFor(o.scheme)
		}
		if p == o.port && sameOriginHost(h, o.host) {
			return true
		}
	}
	if t == nil {
		return false
	}
	for _, c := range t.origins {
		if c.scheme == o.scheme && c.port == o.port && sameOriginHost(c.host, o.host) {
			return true
		}
	}
	return false
}

// newServerHostAllowList builds the main listener's Host allowlist from
// config, logging dropped entries. On a non-loopback bind with no names
// listed it says that only IP-literal and localhost Hosts will be answered,
// so an operator whose callers use a DNS name knows where to add it.
func newServerHostAllowList(cfg *Config, bindAddr string) *hostAllowList {
	list, invalid := newHostAllowList(cfg.AllowedHosts)
	if len(invalid) > 0 {
		slog.Warn("config: allowed_hosts entries ignored (want a bare host name)", "entries", invalid)
	}
	if !isLoopbackBindAddr(bindAddr) && len(list.names) == 0 {
		slog.Info("http: non-loopback bind with no allowed_hosts; requests are answered only for IP-literal and localhost Host headers",
			"bind_addr", bindAddr)
	}
	return list
}

// newServerOriginTrust builds corsMiddleware's trusted-origin set from config,
// logging dropped entries.
func newServerOriginTrust(cfg *Config) *originTrust {
	trust, invalid := newOriginTrust(cfg.CORSOrigins, cfg.Mod3URL)
	if len(invalid) > 0 {
		slog.Warn("config: cors_origins entries ignored (want scheme://host[:port])", "entries", invalid)
	}
	return trust
}
