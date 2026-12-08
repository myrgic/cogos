package engine

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// RemoteGrantEnv names the environment variable a CLI client reads a grant
// token from when it talks to ANOTHER node's daemon (remote hydrate, remote
// manifest). It exists because the block store's read routes are gated by
// scope blocks:read: a peer that pulls blocks needs a grant that the serving
// node issued, carrying that scope (or the serving node's root grant).
const RemoteGrantEnv = "COGOS_REMOTE_GRANT"

// remoteGrantToken resolves the grant a remote-reading CLI command presents.
// A --grant-file path wins; otherwise $COGOS_REMOTE_GRANT; otherwise no grant
// (the request goes out bare and an enforcing peer answers 401). The token
// value is never printed.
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
	return strings.TrimSpace(os.Getenv(RemoteGrantEnv)), nil
}

// grantTransport adds the X-Cogos-Grant header to every request that does not
// already carry one. It clones the request rather than mutating the caller's.
type grantTransport struct {
	token string
	base  http.RoundTripper
}

func (t *grantTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if t.token != "" && r.Header.Get(GrantHeaderName) == "" {
		r = r.Clone(r.Context())
		r.Header.Set(GrantHeaderName, t.token)
	}
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	return base.RoundTrip(r)
}

// grantClient returns an http.Client that presents token on every request.
// An empty token yields a plain client, so callers need not branch.
func grantClient(token string, timeout time.Duration) *http.Client {
	c := &http.Client{Timeout: timeout}
	if token != "" {
		c.Transport = &grantTransport{token: token}
	}
	return c
}
