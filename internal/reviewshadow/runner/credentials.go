package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

// ClaudeOAuthEnv is the one variable a CLI reviewer with
// claude_oauth_token_from_env gets from the runner's environment: the
// subscription login token the Claude Code CLI reads. PROTOTYPE.
const ClaudeOAuthEnv = "CLAUDE_CODE_OAUTH_TOKEN"

// credentialFromEnv returns the value of the variable name with
// surrounding white space trimmed, and the value as it is set, or an error
// that names the variable (never its value) when it is unset or blank.
func credentialFromEnv(name string) (trimmed, raw string, err error) {
	raw, ok := os.LookupEnv(name)
	trimmed = strings.TrimSpace(raw)
	if !ok || trimmed == "" {
		return "", "", fmt.Errorf("%s is unset or empty in the runner's environment", name)
	}
	return trimmed, raw, nil
}

// checkGrantEnv refuses a grant_env that is not a plain variable name, does
// not contain GRANT, or is one CheckEnvAllow refuses (credential-looking
// names, the CLI login token, GitHub variables, pointers at the operator's
// config) or the reviewers' base environment passes (PATH, locale and
// terminal settings): any of those would send something other than a
// kernel grant to the endpoint.
func checkGrantEnv(name string) error {
	u := strings.ToUpper(name)
	switch {
	case !envNameRe.MatchString(name):
		return fmt.Errorf("grant_env %q is not a variable name", name)
	case !strings.Contains(u, "GRANT"):
		return fmt.Errorf("grant_env %q does not contain GRANT; the kernel grant needs its own variable", name)
	case CheckEnvAllow([]string{name}) != nil:
		return fmt.Errorf("grant_env %q looks like another credential or the operator's config; the kernel grant needs its own variable", name)
	}
	for _, b := range baseEnv {
		if strings.EqualFold(b, name) {
			return fmt.Errorf("grant_env %q is a base environment variable", name)
		}
	}
	return nil
}

// kernelToolAliases are the kernel's model aliases for which its chat route
// adds the kernel's own MCP tools to a request that names none and runs
// them server-side. A blind reviewer sent through the kernel with one of
// them would let a prompt injection in the diff drive those tools, so they
// are refused whenever a grant is sent.
var kernelToolAliases = map[string]bool{"kernel-agent": true, "ollama": true}

// checkGrantModel refuses a kernel tool alias as the model of a reviewer
// that sends a kernel grant (compared without case, trimmed).
func checkGrantModel(model string) error {
	if kernelToolAliases[strings.ToLower(strings.TrimSpace(model))] {
		return fmt.Errorf("model %q makes the kernel add and run its own tools; a reviewer sending a kernel grant must name a plain inference model", model)
	}
	return nil
}

// loopbackDialer refuses to connect anywhere but a loopback address, after
// name resolution: "localhost" resolved through a search domain or a
// changed hosts file still cannot reach another machine.
func loopbackDialer() *net.Dialer {
	return &net.Dialer{Timeout: 30 * time.Second, Control: loopbackOnly}
}

// loopbackOnly is a net.Dialer Control that refuses a non-loopback remote
// address.
func loopbackOnly(network, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("http reviewer: dial %s: %w", address, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("http reviewer: refusing to send a kernel grant to non-loopback address %s", address)
	}
	return nil
}

// grantTransport is the transport a request carrying a grant uses when no
// client is configured: built fresh (no shared state with
// http.DefaultTransport), with no proxy, and dialling loopback only.
func grantTransport() *http.Transport {
	d := loopbackDialer()
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return d.DialContext(ctx, network, addr)
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          1,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// loopbackHosts are the only endpoint hosts a kernel grant is sent to.
var loopbackHosts = map[string]bool{"127.0.0.1": true, "::1": true, "localhost": true}

// checkLoopback refuses an endpoint whose host is not 127.0.0.1, ::1 or
// localhost (compared without case and without a trailing dot).
func checkLoopback(u *url.URL) error {
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if !loopbackHosts[host] {
		return fmt.Errorf("endpoint host %q is not loopback (127.0.0.1, ::1 or localhost); a kernel grant is sent only to a loopback endpoint", u.Hostname())
	}
	return nil
}

// secretGuard holds credential values, by variable name, that no
// reviewer output, error text or verdict may carry. PROTOTYPE.
type secretGuard struct {
	vars   []string // every guarded variable, set or not
	names  []string // the variable each value came from
	values []string
}

// newGuard reads the values of own (which must be set; it is the
// reviewer's own credential, if it has one) and of others (skipped when
// unset or empty), each once, and returns own's trimmed value for the
// reviewer to send. Both the trimmed and the raw form are guarded. An
// error names a variable, never a value.
func newGuard(own string, others []string) (secretGuard, string, error) {
	var g secretGuard
	var ownValue string
	seen := map[string]bool{}
	for _, n := range append([]string{own}, others...) {
		if n != "" {
			g.vars = append(g.vars, n)
		}
	}
	if own != "" {
		v, raw, err := credentialFromEnv(own)
		if err != nil {
			return secretGuard{}, "", err
		}
		g.add(own, v, raw)
		seen[strings.ToUpper(own)] = true
		ownValue = v
	}
	for _, n := range others {
		if n == "" || seen[strings.ToUpper(n)] {
			continue
		}
		seen[strings.ToUpper(n)] = true
		if v, raw, err := credentialFromEnv(n); err == nil {
			g.add(n, v, raw)
		}
	}
	return g, ownValue, nil
}

func (g *secretGuard) add(name, trimmed, raw string) {
	g.names = append(g.names, name)
	g.values = append(g.values, trimmed)
	if raw != trimmed {
		g.names = append(g.names, name)
		g.values = append(g.values, raw)
	}
}

// guards reports whether name is one of the guarded variables (compared
// without case).
func (g secretGuard) guards(name string) bool {
	for _, n := range g.vars {
		if strings.EqualFold(n, name) {
			return true
		}
	}
	return false
}

// longest is the length of the longest guarded value.
func (g secretGuard) longest() int {
	n := 0
	for _, v := range g.values {
		if len(v) > n {
			n = len(v)
		}
	}
	return n
}

// hit returns the name of the first credential whose exact value appears
// in any of parts, or "".
func (g secretGuard) hit(parts ...[]byte) string {
	for i, v := range g.values {
		for _, p := range parts {
			if bytes.Contains(p, []byte(v)) {
				return g.names[i]
			}
		}
	}
	return ""
}

// refusal is the error a review gets when its output carries a guarded
// value: it names the variable, holds none of the output, and keeps no
// verdict.
func (g secretGuard) refusal(who, name string) error {
	if who == "" {
		return fmt.Errorf("the reviewer's output held the value of %s; refusing the review and keeping none of its output", name)
	}
	return fmt.Errorf("%s: %w", who, g.refusal("", name))
}

// check is the last step of every review: if the verdict or the error
// text carries a guarded value, it drops both and returns refusal.
func (g secretGuard) check(who string, v ReviewerVerdict, err error) (ReviewerVerdict, error) {
	if len(g.values) == 0 {
		return v, err
	}
	var parts [][]byte
	if err != nil {
		parts = append(parts, []byte(err.Error()))
	}
	// Each text field as it is, and the whole verdict as JSON.
	parts = append(parts, []byte(v.Summary))
	for _, f := range v.Findings {
		parts = append(parts, []byte(f.File), []byte(f.Line), []byte(f.Issue), []byte(f.Scenario), []byte(f.Severity))
	}
	if b, mErr := json.Marshal(v); mErr == nil {
		parts = append(parts, b)
	}
	if name := g.hit(parts...); name != "" {
		return ReviewerVerdict{}, g.refusal(who, name)
	}
	return v, err
}

// errTwoLoginSources is returned when a CLI reviewer is given both a
// login profile and the login token.
var errTwoLoginSources = errors.New("claude_oauth_token_from_env and home are two login sources; set one")
