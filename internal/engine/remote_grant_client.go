package engine

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// remoteGrantToken resolves the grant a remote-reading CLI command presents
// to ANOTHER node's daemon (remote hydrate). The block store's read routes are
// gated by scope blocks:read, so a peer that pulls blocks needs a grant the
// serving node issued with that scope (or that node's root grant).
//
// The grant comes only from an explicit --grant-file, named on the same
// command line as --from, so it cannot ride along to a host the operator did
// not mean it for (an ambient environment variable could). With no file the
// request goes out bare and an enforcing peer answers 401. The token value is
// never printed.
func remoteGrantToken(grantFile string) (string, error) {
	if grantFile != "" {
		b, err := os.ReadFile(grantFile)
		if err != nil {
			return "", fmt.Errorf("read grant file: %w", err)
		}
		t := strings.TrimSpace(string(b))
		if t == "" {
			return "", fmt.Errorf("grant file %s is empty", grantFile)
		}
		return t, nil
	}
	return "", nil
}

// grantTransport adds the X-Cogos-Grant header to requests bound for host
// (the node the grant was issued for) that do not already carry one. It never
// attaches the grant to any other host. It clones the request rather than
// mutating the caller's.
type grantTransport struct {
	token string
	host  string // scheme-less host[:port] of the node the grant belongs to
	base  http.RoundTripper
}

func (t *grantTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.token != "" && strings.EqualFold(r.URL.Host, t.host) && r.Header.Get(GrantHeaderName) == "" {
		r = r.Clone(r.Context())
		r.Header.Set(GrantHeaderName, t.token)
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(r)
}

// errGrantRedirect is returned when a grant-carrying client is redirected.
// The block routes never redirect, so a redirect is either a misconfigured
// --from or someone on the path steering the request: either way, stop.
var errGrantRedirect = errors.New("remote answered with a redirect; refusing to follow it with a grant")

// grantClient returns an http.Client that presents token to the node at
// baseURL, and only to it, and that follows no redirects. An empty token
// yields a plain client, so callers need not branch.
func grantClient(token, baseURL string, timeout time.Duration) *http.Client {
	c := &http.Client{Timeout: timeout}
	if token == "" {
		return c
	}
	host := ""
	if u, err := url.Parse(baseURL); err == nil {
		host = u.Host
	}
	c.Transport = &grantTransport{token: token, host: host}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return errGrantRedirect }
	return c
}

// grantOverCleartext reports whether a grant sent to baseURL would cross a
// network unencrypted at the HTTP layer: plain http to a host that is not
// loopback. A tailnet address still reports true here (the CLI cannot tell),
// which is why the caller only warns.
func grantOverCleartext(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil || !strings.EqualFold(u.Scheme, "http") {
		return false
	}
	h := u.Hostname()
	if strings.EqualFold(h, "localhost") {
		return false
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return false
	}
	return true
}
