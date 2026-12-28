package unifi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

// basePath is where UniFi OS proxies the Network application's Integration API.
const basePath = "/proxy/network/integration"

// maxBody caps how much of a response is read, so a misbehaving console cannot
// exhaust kernel memory.
const maxBody = 8 << 20

// seg matches one opaque path segment (UUIDs and similar ids).
const seg = `[A-Za-z0-9._~-]+`

// readAllowlist is the complete set of endpoints this package will ever call.
// Anything else is refused before a request is built. Each is a GET in the
// UniFi Network Integration API v1.
var readAllowlist = []*regexp.Regexp{
	regexp.MustCompile(`^/v1/info$`),
	regexp.MustCompile(`^/v1/sites$`),
	regexp.MustCompile(`^/v1/sites/` + seg + `/devices$`),
	regexp.MustCompile(`^/v1/sites/` + seg + `/devices/` + seg + `$`),
	regexp.MustCompile(`^/v1/sites/` + seg + `/devices/` + seg + `/statistics/latest$`),
	regexp.MustCompile(`^/v1/sites/` + seg + `/clients$`),
	regexp.MustCompile(`^/v1/sites/` + seg + `/clients/` + seg + `$`),
	regexp.MustCompile(`^/v1/sites/` + seg + `/networks$`),
	regexp.MustCompile(`^/v1/sites/` + seg + `/wifi/broadcasts$`),
	regexp.MustCompile(`^/v1/sites/` + seg + `/wans$`),
	regexp.MustCompile(`^/v1/sites/` + seg + `/firewall/zones$`),
	regexp.MustCompile(`^/v1/sites/` + seg + `/firewall/policies$`),
}

// allowedQuery are the only query parameters forwarded.
var allowedQuery = map[string]bool{"offset": true, "limit": true, "filter": true}

// ErrNotAllowed is returned for any path outside the read allowlist.
var ErrNotAllowed = errors.New("unifi: endpoint not in read-only allowlist")

// PathAllowed reports whether path (relative to the Integration API base) is
// on the read allowlist.
func PathAllowed(path string) bool {
	if strings.Contains(path, "..") || strings.Contains(path, "//") {
		return false
	}
	for _, re := range readAllowlist {
		if re.MatchString(path) {
			return true
		}
	}
	return false
}

// Client is a GET-only client for one console.
type Client struct {
	cfg  *Config
	http *http.Client

	mu     sync.Mutex
	siteID string
}

// NewClient builds a client. With a pinned fingerprint, the console's
// self-signed certificate is accepted only if its leaf SHA-256 matches; without
// one, normal CA verification applies.
func NewClient(cfg *Config) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil // a LAN console is never reached through an egress proxy
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.TLSFingerprintSHA256 != "" {
		want, _ := hex.DecodeString(cfg.TLSFingerprintSHA256)
		tlsCfg.InsecureSkipVerify = true // replaced by the pin check below
		tlsCfg.VerifyPeerCertificate = func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("unifi: console presented no certificate")
			}
			got := sha256.Sum256(raw[0])
			if subtle.ConstantTimeCompare(got[:], want) != 1 {
				return fmt.Errorf("unifi: console certificate fingerprint %s does not match pinned value", hex.EncodeToString(got[:]))
			}
			return nil
		}
	}
	tr.TLSClientConfig = tlsCfg
	return &Client{
		cfg: cfg,
		http: &http.Client{
			Transport: tr,
			Timeout:   cfg.timeout(),
			// Never follow redirects: a redirect could carry the key elsewhere.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// APIError is a non-2xx response from the console.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("unifi: console returned HTTP %d: %s", e.Status, e.Body)
}

// Get fetches an allowlisted path and returns the redacted, decoded JSON.
func (c *Client) Get(ctx context.Context, path string, query url.Values) (any, error) {
	if !PathAllowed(path) {
		return nil, fmt.Errorf("%w: %s", ErrNotAllowed, path)
	}
	q := url.Values{}
	for k, vs := range query {
		if !allowedQuery[k] {
			return nil, fmt.Errorf("unifi: query parameter %q not allowed", k)
		}
		for _, v := range vs {
			if v != "" {
				q.Add(k, v)
			}
		}
	}
	u := url.URL{Scheme: "https", Host: c.cfg.Host, Path: basePath + path, RawQuery: q.Encode()}

	key, err := c.cfg.resolveAPIKey(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-KEY", key)
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("unifi: request %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("unifi: read %s: %w", path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return nil, &APIError{Status: resp.StatusCode, Body: msg}
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, fmt.Errorf("unifi: decode %s: %w", path, err)
	}
	return Redact(v), nil
}

// SiteID resolves the configured site (id, internalReference or name) to the
// site id the API wants in paths. Cached after the first lookup.
func (c *Client) SiteID(ctx context.Context) (string, error) {
	c.mu.Lock()
	id := c.siteID
	c.mu.Unlock()
	if id != "" {
		return id, nil
	}
	v, err := c.Get(ctx, "/v1/sites", url.Values{"limit": {"200"}})
	if err != nil {
		return "", err
	}
	page, _ := v.(map[string]any)
	sites, _ := page["data"].([]any)
	want := c.cfg.Site
	for _, s := range sites {
		m, _ := s.(map[string]any)
		for _, f := range []string{"id", "internalReference", "name"} {
			if sv, _ := m[f].(string); sv != "" && strings.EqualFold(sv, want) {
				id, _ = m["id"].(string)
			}
		}
		if id != "" {
			break
		}
	}
	if id == "" {
		return "", fmt.Errorf("unifi: site %q not found on console (%d site(s) visible)", want, len(sites))
	}
	c.mu.Lock()
	c.siteID = id
	c.mu.Unlock()
	return id, nil
}

// ObserveCertificate performs a TLS handshake only (no HTTP request, no key
// sent) and returns the SHA-256 of the console's leaf certificate, so an
// operator can review and pin it.
func ObserveCertificate(ctx context.Context, host string) (string, error) {
	addr := host
	if _, _, err := net.SplitHostPort(host); err != nil {
		addr = net.JoinHostPort(host, strconv.Itoa(443))
	}
	d := tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}} // read-only observation; nothing is sent
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	certs := conn.(*tls.Conn).ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return "", errors.New("no certificate presented")
	}
	sum := sha256.Sum256(certs[0].Raw)
	return hex.EncodeToString(sum[:]), nil
}
