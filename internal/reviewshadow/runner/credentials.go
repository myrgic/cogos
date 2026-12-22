package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// ClaudeOAuthEnv is the one variable a CLI reviewer with
// claude_oauth_token_from_env gets from the runner's environment: the
// subscription login token the Claude Code CLI reads. PROTOTYPE.
const ClaudeOAuthEnv = "CLAUDE_CODE_OAUTH_TOKEN"

// credentialFromEnv returns the value of the variable name, or an error
// that names the variable (never its value) when it is unset or empty.
func credentialFromEnv(name string) (string, error) {
	v, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(v) == "" {
		return "", fmt.Errorf("%s is unset or empty in the runner's environment", name)
	}
	return v, nil
}

// checkGrantEnv refuses a grant_env that is not a plain variable name or
// that names another credential the runner holds (the CLI login token or
// the GitHub token), which would send that credential to the endpoint.
func checkGrantEnv(name string) error {
	u := strings.ToUpper(name)
	switch {
	case !envNameRe.MatchString(name):
		return fmt.Errorf("grant_env %q is not a variable name", name)
	case u == ClaudeOAuthEnv, strings.HasPrefix(u, "GH_"), strings.HasPrefix(u, "GITHUB_"):
		return fmt.Errorf("grant_env %q names another credential; the kernel grant needs its own variable", name)
	}
	return nil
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
	names  []string
	values []string
}

// newGuard reads the values of own (which must be set; it is the
// reviewer's own credential, if it has one) and of others (skipped when
// unset or empty). An error names a variable, never a value.
func newGuard(own string, others []string) (secretGuard, error) {
	var g secretGuard
	seen := map[string]bool{}
	if own != "" {
		v, err := credentialFromEnv(own)
		if err != nil {
			return secretGuard{}, err
		}
		g.add(own, v)
		seen[own] = true
	}
	for _, n := range others {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		if v, err := credentialFromEnv(n); err == nil {
			g.add(n, v)
		}
	}
	return g, nil
}

func (g *secretGuard) add(name, value string) {
	g.names = append(g.names, name)
	g.values = append(g.values, value)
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
	return fmt.Errorf("%s: the reviewer's output held the value of %s; refusing the review and keeping none of its output", who, name)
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
