package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

// tokenInRunnerEnv reports whether the runner's own environment holds the
// login token (set and not blank), in any entry (tokenEntries). While it
// does, every program any CLI reviewer runs, as this user, can read it from
// the runner's process (on Linux from /proc/<runner pid>/environ, which
// os.Unsetenv does not clear), whether or not that reviewer is given it.
func tokenInRunnerEnv() bool {
	for _, v := range tokenEntries() {
		if strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// tokenEntries returns the value of every CLAUDE_CODE_OAUTH_TOKEN entry in
// the runner's environment: in os.Environ(), and on Linux also in
// /proc/self/environ, the environment the runner was started with, which
// is what another process of this user reads. The second matters for a
// variable set more than once: Go keeps only the first entry of a
// duplicated name (and clears the rest from os.Environ()), so an empty
// first entry would hide a real token in a later one from os.Getenv.
func tokenEntries() []string {
	prefix := ClaudeOAuthEnv + "="
	var out []string
	for _, kv := range os.Environ() {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			out = append(out, v)
		}
	}
	if b, err := os.ReadFile("/proc/self/environ"); err == nil {
		for _, kv := range strings.Split(string(b), "\x00") {
			if v, ok := strings.CutPrefix(kv, prefix); ok {
				out = append(out, v)
			}
		}
	}
	return out
}

// checkTokenSetOnce refuses a runner whose environment, as it was started
// (/proc/self/environ on Linux) or as it is now, sets the login token's
// variable more than once with different values: the guard and the child
// would see only the first, and any program of this user could read the
// others.
func checkTokenSetOnce() error {
	vals := tokenEntries()
	for _, v := range vals[min(1, len(vals)):] {
		if v != vals[0] {
			return fmt.Errorf("%s is set more than once, with different values, in the runner's environment; set it once", ClaudeOAuthEnv)
		}
	}
	return nil
}

// heldCredentials names the credentials the runner's environment holds
// while it runs a CLI reviewer: the login token (tokenInRunnerEnv), and
// each other name in guarded (the configured grant_env variables) that is
// set and not blank. While any is held, every CLI reviewer must pass a
// token reviewer's checks (checkStrictCLI), since any program it runs
// could read the runner's environment.
func heldCredentials(guarded []string) []string {
	var out []string
	if tokenInRunnerEnv() {
		out = append(out, ClaudeOAuthEnv)
	}
	for _, n := range guarded {
		if n == ClaudeOAuthEnv || slices.Contains(out, n) {
			continue
		}
		if _, _, err := credentialFromEnv(n); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// checkStrictCLI is what a CLI reviewer not given the login token must
// pass while heldCredentials names any credential, at config load and
// again in Review: the same checks as one given the token, apart from its
// rules on a login source (home and env_allow stay allowed, since the
// token is not passed). The review base must pass checkTokenBase, a
// configured home checkNoLinks, env_allow checkStrictEnvAllow, the argv
// checkCLIArgv (tools off, --restricted; skipped when argv is false, for
// tests), and the program planCLIExec, so that what runs, and what it runs
// by name, cannot be another user's program. The error names the reason.
func checkStrictCLI(held, command []string, model, workdir, home string, envAllow []string, argv bool) error {
	wrap := func(err error) error {
		return fmt.Errorf("%s %s in the runner's environment, where any program a cli reviewer runs could read it (from /proc/<runner pid>/environ on Linux), so this reviewer must pass a token reviewer's checks though not given it: %w",
			strings.Join(held, " and "), map[bool]string{true: "is", false: "are"}[len(held) == 1], err)
	}
	if len(command) == 0 {
		return wrap(errors.New("no command"))
	}
	if err := checkTokenSetOnce(); err != nil {
		return wrap(err)
	}
	if _, err := checkTokenBase(workdir); err != nil {
		return wrap(err)
	}
	if home != "" {
		if _, err := checkNoLinks("home", home); err != nil {
			return wrap(err)
		}
	}
	if err := checkStrictEnvAllow(envAllow); err != nil {
		return wrap(err)
	}
	if argv {
		if err := checkCLIArgv(expandCommand(command, model)); err != nil {
			return wrap(err)
		}
	}
	if _, err := planCLIExec(command[0]); err != nil {
		return wrap(err)
	}
	return nil
}

// checkStrictEnvAllow refuses, while a credential is in the runner's
// environment, an env_allow name that changes what a program runs, loads
// or trusts, or where its requests go, so that a CLI reviewer cannot be
// steered into starting another program or sending a request elsewhere:
// LD_* and DYLD_* (the dynamic loader), GIT_* (git's programs, config and
// repository), BASH_ENV and ENV (a shell's start-up file), NODE_OPTIONS,
// NODE_PATH, PYTHON*, PERL5*, PERLLIB, RUBYOPT and RUBYLIB (interpreter
// options and module paths), ANTHROPIC_* and CLAUDE_* (the CLI's endpoint,
// headers and settings), HTTP_PROXY, HTTPS_PROXY, ALL_PROXY and NO_PROXY,
// SSL_CERT_* and NODE_EXTRA_CA_CERTS (proxies and trusted CAs), and PATH,
// HOME, XDG_* and TMPDIR (which the runner sets itself). Names are
// compared without case: programs read the proxy variables in either.
func checkStrictEnvAllow(names []string) error {
	prefixes := []string{"LD_", "DYLD_", "GIT_", "PYTHON", "PERL5", "ANTHROPIC_", "CLAUDE_", "SSL_CERT_", "XDG_"}
	exact := []string{"BASH_ENV", "ENV", "NODE_OPTIONS", "NODE_PATH", "PERLLIB", "RUBYOPT", "RUBYLIB",
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "NODE_EXTRA_CA_CERTS", "PATH", "HOME", "TMPDIR"}
	var errs []error
	for _, n := range names {
		u := strings.ToUpper(n)
		if slices.Contains(exact, u) || slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(u, p) }) {
			errs = append(errs, fmt.Errorf("env_allow %q could change what the command runs or where its requests go", n))
		}
	}
	return errors.Join(errs...)
}

// checkGrantEnv refuses a grant_env that is not a plain variable name, does
// not contain GRANT, or is on CheckEnvAllow's denylist apart from its
// GRANT rule (credential-looking names, the CLI login token, GitHub
// variables, pointers at the operator's config) or the reviewers' base
// environment passes (PATH, locale and
// terminal settings): any of those would send something other than a
// kernel grant to the endpoint.
func checkGrantEnv(name string) error {
	u := strings.ToUpper(name)
	switch {
	case !envNameRe.MatchString(name):
		return fmt.Errorf("grant_env %q is not a variable name", name)
	case !strings.Contains(u, "GRANT"):
		return fmt.Errorf("grant_env %q does not contain GRANT; the kernel grant needs its own variable", name)
	case envDenied(u):
		return fmt.Errorf("grant_env %q looks like another credential or the operator's config; the kernel grant needs its own variable", name)
	}
	for _, b := range baseEnv {
		if strings.EqualFold(b, name) {
			return fmt.Errorf("grant_env %q is a base environment variable", name)
		}
	}
	return nil
}

// grantModel and grantPath are the only model and endpoint path a reviewer
// sending a kernel grant may name. The kernel resolves the model "local"
// to the node's on-device provider; every other name reaches kernel routes
// that can run a tool-enabled agent CLI (a claude-oauth alias falls back on
// a persistent 429 to a claude-code CLI provider run with its permission
// checks skipped; codex, pi and claude-code name such providers directly;
// the Anthropic-style messages route takes "claude" too). The kernel's own
// MCP tools are a separate exposure that this allowlist does not close
// (see the package doc).
const (
	grantModel = "local"
	grantPath  = "/v1/chat/completions"
)

// checkGrantTarget refuses, for a reviewer that sends a kernel grant, any
// model other than exactly "local" and any endpoint whose path is not
// exactly /v1/chat/completions (no escaping, query or fragment).
func checkGrantTarget(model string, u *url.URL) error {
	if model != grantModel {
		return fmt.Errorf("model %q: a reviewer sending a kernel grant must name exactly the model %q, which the kernel resolves to the node's on-device provider", model, grantModel)
	}
	if u.EscapedPath() != grantPath || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" {
		return fmt.Errorf("endpoint path %q: a reviewer sending a kernel grant must use exactly %s, with no query or fragment", u.EscapedPath(), grantPath)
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
// reviewer to send. CLAUDE_CODE_OAUTH_TOKEN is always among the others, so
// its value is guarded whenever the runner's environment holds it, even
// when no reviewer is configured to pass it. Both the trimmed and the raw
// form are guarded, each also as Go's %q and JSON would escape it. An
// error names a variable, never a value.
func newGuard(own string, others []string) (secretGuard, string, error) {
	var g secretGuard
	var ownValue string
	seen := map[string]bool{}
	others = append(append([]string{}, others...), ClaudeOAuthEnv)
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

// add guards trimmed and raw, each as it is and in every escaped form an
// error or a JSON document could show it in: the inside of strconv.Quote
// (what %q prints), of strconv.QuoteToASCII (%+q), and of a JSON string
// with and without HTML escaping. A form is added only when it differs
// from one already held.
func (g *secretGuard) add(name, trimmed, raw string) {
	for _, v := range []string{trimmed, raw} {
		for _, f := range escapedForms(v) {
			if !g.holds(f) {
				g.names = append(g.names, name)
				g.values = append(g.values, f)
			}
		}
	}
}

// escapedForms is v followed by the inner parts (outer quotes removed) of
// its Go-quoted and JSON-encoded forms.
func escapedForms(v string) []string {
	inner := func(q string) string {
		if len(q) >= 2 {
			return q[1 : len(q)-1]
		}
		return q
	}
	out := []string{v, inner(strconv.Quote(v)), inner(strconv.QuoteToASCII(v))}
	if b, err := json.Marshal(v); err == nil {
		out = append(out, inner(string(b)))
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err == nil {
		out = append(out, inner(strings.TrimSuffix(buf.String(), "\n")))
	}
	return out
}

// holds reports whether v is already a guarded value.
func (g secretGuard) holds(v string) bool {
	for _, x := range g.values {
		if x == v {
			return true
		}
	}
	return false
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

// maxDecodes is how many layers of percent-encoding the guard undoes.
const maxDecodes = 3

// window is how many bytes a guarded value can take up in text, encoded
// up to maxDecodes times (each byte of %XX grows by two when encoded
// again: 3, 5, 7 bytes per byte) and, outside or inside that, once as a
// JSON \u00XX escape (6 bytes per byte).
func (g secretGuard) window() int { return 6 * (2*maxDecodes + 1) * g.longest() }

// hit returns the name of the first credential whose exact value appears
// in any of parts, as they are or decoded (a URL or a redirect's Location
// echoed in an error can carry a value as %XX, in either case and up to
// maxDecodes times encoded, or with "+" for a space; a JSON document can
// carry its ASCII characters as \u00XX escapes, in either case, one layer
// outside or inside the percent-encoding), or "".
func (g secretGuard) hit(parts ...[]byte) string {
	for _, p := range parts {
		for _, w := range decodedForms(p) {
			for i, v := range g.values {
				if bytes.Contains(w, []byte(v)) {
					return g.names[i]
				}
			}
		}
	}
	return ""
}

// decodedForms is p, then p percent-decoded once, twice and so on up to
// maxDecodes times (stopping when nothing changes), each also with "+"
// read as a space when it holds one; the same again starting from p with
// its JSON \u00XX escapes of ASCII characters undone; and every one of
// those forms with its \u00XX escapes undone.
func decodedForms(p []byte) [][]byte {
	starts := [][]byte{p}
	if u := unescapeJSONASCII(p); !bytes.Equal(u, p) {
		starts = append(starts, u)
	}
	var out [][]byte
	for _, start := range starts {
		chain := [][]byte{start}
		cur := start
		for i := 0; i < maxDecodes; i++ {
			next := percentDecode(cur)
			if bytes.Equal(next, cur) {
				break
			}
			chain = append(chain, next)
			cur = next
		}
		for _, w := range chain {
			if bytes.IndexByte(w, '+') >= 0 {
				plus := bytes.ReplaceAll(w, []byte("+"), []byte(" "))
				chain = append(chain, plus, percentDecode(plus))
			}
		}
		out = append(out, chain...)
	}
	n := len(out)
	for _, w := range out[:n] {
		if u := unescapeJSONASCII(w); !bytes.Equal(u, w) {
			out = append(out, u)
		}
	}
	return out
}

// unescapeJSONASCII replaces every JSON escape \u00XX (hex digits in either
// case) of an ASCII character (below 0x80) with that character and leaves
// everything else as it is. It does not look at whether the backslash is
// itself escaped, so it may decode more than a JSON parser would; that
// only widens what the guard catches.
func unescapeJSONASCII(p []byte) []byte {
	if !bytes.Contains(p, []byte(`\u00`)) {
		return p
	}
	out := make([]byte, 0, len(p))
	for i := 0; i < len(p); i++ {
		if p[i] == '\\' && i+5 < len(p) && p[i+1] == 'u' && p[i+2] == '0' && p[i+3] == '0' {
			if hi, ok := unhex(p[i+4]); ok && hi < 8 {
				if lo, ok := unhex(p[i+5]); ok {
					out = append(out, hi<<4|lo)
					i += 5
					continue
				}
			}
		}
		out = append(out, p[i])
	}
	return out
}

// percentDecode replaces every %XX (hex digits in either case) with the
// byte it encodes and leaves everything else, malformed escapes included,
// as it is.
func percentDecode(p []byte) []byte {
	if bytes.IndexByte(p, '%') < 0 {
		return p
	}
	out := make([]byte, 0, len(p))
	for i := 0; i < len(p); i++ {
		if p[i] == '%' && i+2 < len(p) {
			if hi, ok := unhex(p[i+1]); ok {
				if lo, ok := unhex(p[i+2]); ok {
					out = append(out, hi<<4|lo)
					i += 2
					continue
				}
			}
		}
		out = append(out, p[i])
	}
	return out
}

func unhex(c byte) (byte, bool) {
	switch {
	case '0' <= c && c <= '9':
		return c - '0', true
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10, true
	case 'A' <= c && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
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

// errEnvAllowWithToken is returned when a CLI reviewer given the login
// token also names env_allow variables: an unremarkable name such as
// ANTHROPIC_BASE_URL, ANTHROPIC_CUSTOM_HEADERS, HTTPS_PROXY, NODE_OPTIONS,
// NODE_EXTRA_CA_CERTS, LD_PRELOAD, BASH_ENV, SHELL or a CLAUDE_CODE_*
// setting can send the token elsewhere or capture it.
var errEnvAllowWithToken = errors.New("claude_oauth_token_from_env is refused with a non-empty env_allow: a passed variable could redirect or capture the token")

// errGrantBeforeKernelFix is returned for grant_env without
// unsafe_grant_before_kernel_fix.
var errGrantBeforeKernelFix = errors.New("grant_env is refused unless unsafe_grant_before_kernel_fix is true: a grant reviewer is not safe until the kernel change the package doc names is live")

// cliFixedHome is a directory the Claude Code CLI reads files from
// whatever HOME is: .claude/remote/.api_key and
// .claude/remote/.session_ingress_token under it (cliFixedFiles). A
// planted .api_key makes the CLI send that key instead of the login token,
// so whoever can write there chooses the account a review runs as. A
// variable so tests can point it elsewhere.
var cliFixedHome = "/home/claude"

// cliFixedFiles are the files below cliFixedHome that checkCLIFixedFiles
// checks.
var cliFixedFiles = []string{".claude/remote/.api_key", ".claude/remote/.session_ingress_token"}

// checkPrivateDir refuses a directory a reviewer given the login token
// works under unless it is an absolute path to an existing directory (not
// a link) owned by this user with mode 0700 (unix; off unix it is always
// refused, since its owner and access cannot be checked here). It looks
// at dir itself only; checkNoLinks checks the path to it.
func checkPrivateDir(dir string) error {
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("workdir %q is not an absolute path", dir)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("workdir: %w", err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("workdir %q is not a directory (links are refused)", dir)
	}
	if err := ownedByUser(fi); err != nil {
		return fmt.Errorf("workdir %q: %w", dir, err)
	}
	if fi.Mode().Perm() != 0o700 {
		return fmt.Errorf("workdir %q has mode %o, want 0700", dir, fi.Mode().Perm())
	}
	return nil
}

// checkNoLinks refuses the path p (what names it in errors) unless it is
// absolute and no component of it, the last included, is a symbolic link
// (filepath.EvalSymlinks(p) == filepath.Clean(p), and an Lstat of each
// component shows no link). It returns filepath.Clean(p), the path every
// later step uses. A link anywhere in the path, another user's or this
// user's, could be pointed elsewhere between a check and its use (the
// review folder made, the command started in it), so none is accepted.
func checkNoLinks(what, p string) (string, error) {
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("%s %q is not an absolute path", what, p)
	}
	clean := filepath.Clean(p)
	for d := clean; ; d = filepath.Dir(d) {
		fi, err := os.Lstat(d)
		if err != nil {
			return "", fmt.Errorf("%s: %w", what, err)
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return "", fmt.Errorf("%s %q goes through the link %s; links are refused anywhere in its path", what, p, d)
		}
		if next := filepath.Dir(d); next == d {
			break
		}
	}
	real, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", fmt.Errorf("%s: %w", what, err)
	}
	if real != clean {
		return "", fmt.Errorf("%s %q resolves to %s; links are refused anywhere in its path", what, p, real)
	}
	return clean, nil
}

// checkTokenBase refuses, for a reviewer given the login token (or any CLI
// reviewer while a credential is in the runner's environment), a base for
// its review folders that someone else could tamper with, and returns the
// base to make them in. A configured workdir must pass checkNoLinks and
// checkPrivateDir, and every directory above it checkAncestors; with no
// workdir the base is the system temp directory (os.TempDir()), which must
// pass checkNoLinks and, with every directory above it, checkAncestors (the
// usual /tmp, sticky and owned by root, does; a TMPDIR reached through a
// link, as on macOS, does not, so set a workdir there). Off unix it always
// refuses, since owners and access cannot be checked there.
func checkTokenBase(workdir string) (string, error) {
	if workdir != "" {
		clean, err := checkNoLinks("workdir", workdir)
		if err != nil {
			return "", err
		}
		if err := checkPrivateDir(clean); err != nil {
			return "", err
		}
		if err := checkAncestors(filepath.Dir(clean)); err != nil {
			return "", fmt.Errorf("workdir %q: %w", workdir, err)
		}
		return clean, nil
	}
	base := os.TempDir()
	clean, err := checkNoLinks("the system temp directory (the base of the review folders with no workdir; set a workdir)", base)
	if err != nil {
		return "", err
	}
	if err := checkAncestors(clean); err != nil {
		return "", fmt.Errorf("the system temp directory %s (the base of the review folders with no workdir): %w", base, err)
	}
	return clean, nil
}

// sharedAncestor reports whether some directory above workdir (links
// resolved) is writable by its group or by others: checkTokenBase accepts
// one only when sticky (as /tmp is), which stops others replacing what is
// below it but not adding names beside it, such as an instruction file or
// a .git above the review folder.
func sharedAncestor(workdir string) bool {
	real, err := filepath.EvalSymlinks(workdir)
	if err != nil {
		return true
	}
	for d := filepath.Dir(real); ; d = filepath.Dir(d) {
		if st, err := os.Lstat(d); err != nil || st.Mode().Perm()&0o022 != 0 {
			return true
		}
		if next := filepath.Dir(d); next == d {
			return false
		}
	}
}

// instructionFiles are the names the Claude Code CLI looks for in each
// directory above its working directory and loads into its context: memory
// files (CLAUDE.md, CLAUDE.local.md, and AGENTS.md, which this CLI loads as
// project instructions), AGENTS.override.md (the override file of another
// agent CLI, which this CLI also knows by name), and a .claude directory
// (rules, settings, .claude/CLAUDE.md).
var instructionFiles = []string{"CLAUDE.md", "CLAUDE.local.md", "AGENTS.md", "AGENTS.override.md", ".claude"}

// checkNoInstructionFiles refuses a review whose folder (root) has, in any
// directory above it, one of instructionFiles: anyone who can write such a
// directory (the system temp directory, for one) could plant instructions
// the CLI would read next to the pull request. By the same token, anyone
// who can write such a directory can stop every review given the token by
// creating one there; a configured private workdir avoids both. It is
// checked just before each run of the command (the tool canary and the
// review); a file planted after the check is not caught.
//
// With git set it also refuses a .git (file or directory) there: the
// Claude Code CLI runs git, by name, when its working directory is inside
// a repository, and a repository planted in a shared directory above the
// folder (the system temp directory, with no workdir) chooses that git's
// configuration.
func checkNoInstructionFiles(root string, git bool) error {
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	for d := filepath.Dir(real); ; d = filepath.Dir(d) {
		if git {
			p := filepath.Join(d, ".git")
			if _, err := os.Lstat(p); err == nil {
				return fmt.Errorf("%s exists above the review's working directory, in a directory others can write, and the Claude Code CLI would run git in that repository; refusing to run a cli reviewer while %s is in the runner's environment (set a private workdir outside shared directories)", p, ClaudeOAuthEnv)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("checking %s: %w", p, err)
			}
		}
		for _, n := range instructionFiles {
			p := filepath.Join(d, n)
			if _, err := os.Lstat(p); err == nil {
				return fmt.Errorf("%s exists above the review's working directory and the Claude Code CLI would load it; refusing to run a cli reviewer while %s is in the runner's environment", p, ClaudeOAuthEnv)
			} else if !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("checking %s: %w", p, err)
			}
		}
		if next := filepath.Dir(d); next == d {
			return nil
		}
	}
}
