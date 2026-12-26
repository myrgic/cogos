// cli_doctor_inference.go — "inference surface" doctor group (myrgic/cogos#631).
//
// Split out from cli_doctor.go to keep that file from growing further (it
// was already 2294 lines before this group existed). Same package, same
// report/group/check plumbing (DoctorReport.addGroup, DoctorGroup.add),
// same DoctorOptions.SkipNetwork honor-network-skip convention as every
// other group in cli_doctor.go.
//
// Four mechanical checks, added as the sixth call in RunDoctor:
//
//	(a) providers.yaml endpoints    — every enabled HTTP-backed provider is
//	    constructed exactly as the router constructs it and asked to probe
//	    ITSELF via its own Ping() (and ListModels() when it implements
//	    ModelLister) — so auth scheme, health path, and listing shape are the
//	    provider's, never doctor's. options.health_path is NOT read by any
//	    provider today; doctor does not read it either.
//	(c) provider argv vs installed CLI — each provider's buildArgs()
//	    contract (provider_codex.go, provider_pi.go,
//	    provider_claudecode.go) is checked against what the installed CLI's
//	    own `<bin> <subcmd> --help` actually advertises, so upstream CLI
//	    flag drift (the #627/#628 codex --full-auto removal) is caught
//	    mechanically instead of by a broken subprocess call at request time.
//	(e) alias targets in live catalog — every model id resolve.go's alias
//	    tables promise is actually present in the live GET /v1/models
//	    response.
//	(f) external clients -> kernel — every localhost MCP/API target an
//	    external client config (~/.claude.json, ~/.codex/config.toml,
//	    ~/.hermes/profiles/*/config.yaml) declares is (1) a live TCP port,
//	    not a dead one, and (2) actually authenticates against the kernel's
//	    grant gate with that client's own configured credential.
//
// Two checks from the original #631 issue are intentionally NOT here:
// ModelLister-based per-provider live enumeration and --probe-inference.
// Both depend on sibling PRs (#628, #630) not yet landed; see the PR body
// for #631 for the split rationale. #632 tracks them as a follow-up.
package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// doctorInferenceSurface runs the four inference-surface mechanical checks
// as the sixth (and final) group added by RunDoctor.
func doctorInferenceSurface(report *DoctorReport, root string, opts DoctorOptions) {
	g := report.addGroup("inference surface")

	doctorProviderEndpoints(g, root, opts)
	doctorProviderArgvVsCLI(g, root, opts)
	doctorAliasTargetsInCatalog(g, root, opts)
	doctorExternalClientsToKernel(g, root, opts)
	doctorModelProbes(g, root, opts)
}

// ---------------------------------------------------------------------------
// (a) providers.yaml endpoints
// ---------------------------------------------------------------------------

// providersYAMLShape mirrors just enough of ProviderConfig (provider.go) to
// parse providers.yaml/providers.local.yaml without importing router.go's
// full BuildRouter machinery (which additionally probes local backends,
// auto-registers claude-oauth, etc. — more than a read-only doctor check
// should trigger as a side effect).
// cliProviderTypes overload ProviderConfig.Endpoint as a binary PATH, not an
// HTTP URL (provider_codex.go:156, provider_claudecode.go:88 "abuse Endpoint
// field for binary path", provider_pi.go:75). They have no HTTP surface to
// probe; check (c) validates them via their real CLI instead.
var cliProviderTypes = map[string]bool{"codex": true, "claude-code": true, "pi": true}

// doctorProviderEndpoints asks each enabled HTTP-backed provider to probe
// ITSELF. It loads providers.yaml + providers.local.yaml through the same
// loadProvidersConfig the router uses, constructs each provider with the
// same makeProvider the router uses, and calls the provider's own Ping()
// and (when implemented) ListModels(). The provider already knows its auth
// scheme (Authorization: Bearer for OpenAI-compat, x-api-key for Anthropic),
// its health path, and its listing shape — doctor re-implementing any of
// that is exactly the drift cog-review caught three rounds running on #635
// (no auth → 401; Bearer-only → wrong header for anthropic; endpoint-as-path
// for CLI types). One probe implementation per provider, owned by the provider.
func doctorProviderEndpoints(g *DoctorGroup, root string, opts DoctorOptions) {
	cfg, err := LoadConfig(root, 0)
	if err != nil {
		g.add("providers.yaml endpoints", StatusUnknown, fmt.Sprintf("workspace config not loadable: %v", err))
		return
	}
	pcfg, err := loadProvidersConfig(cfg)
	if err != nil {
		// providers.hidden.yaml is read on its own, as BuildRouter does.
		var hp ProvidersConfig
		applyHiddenConfig(cfg, &hp, loadHiddenConfig(cfg))
		doctorHiddenState(g, hp)
		if os.IsNotExist(err) {
			g.add("providers.yaml endpoints", StatusUnknown, fmt.Sprintf("no providers.yaml at .cog/config: %v", err))
		} else {
			g.add("providers.yaml endpoints", StatusFail, err.Error())
		}
		return
	}

	names := make([]string, 0, len(pcfg.Providers))
	for name := range pcfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)

	doctorHiddenState(g, pcfg)

	outer := g
	var hiddenChecks []*DoctorGroup
	checked := 0
	for _, name := range names {
		pc := pcfg.Providers[name]
		if !pc.IsEnabled() {
			continue
		}
		typ := pc.Type
		if typ == "" {
			typ = name
		}
		if pc.Endpoint == "" || cliProviderTypes[typ] {
			continue
		}
		// An entry of providers.hidden.yaml is listed, labelled hidden, and
		// never counted as routing health: no result of its probe is WARN or
		// FAIL.
		// Its endpoint, and the URLs in the errors its probe gives, are shown
		// as the server alone (serverOnly). A kept hidden endpoint has no
		// user info, query or fragment and no path but /v1 (load drops any
		// other), so a non-2xx ping, which names the bare path, shows at
		// most /v1/models. Its lines are labelled with the file it came
		// from. A providers.yaml entry's lines are unchanged.
		g := outer
		label := "providers.yaml endpoint: " + name
		endpoint := pc.Endpoint
		errText := func(err error) string { return err.Error() }
		if !pc.IsRoutable() {
			g = &DoctorGroup{}
			hiddenChecks = append(hiddenChecks, g)
			label = providersHiddenFileName + " endpoint: " + name + " (hidden; not routing health)"
			endpoint = serverOnly(pc.Endpoint)
			errText = func(err error) string { return serversOnlyInText(err.Error()) }
		} else {
			checked++
		}

		if opts.SkipNetwork {
			g.add(label, StatusUnknown, "skipped (--skip-network)")
			continue
		}

		prov, perr := makeProvider(name, pc, nil)
		if perr != nil {
			g.add(label, StatusUnknown, fmt.Sprintf("cannot construct provider (type %q): %s", typ, errText(perr)))
			continue
		}

		authNote := ""
		if pc.APIKeyEnv != "" {
			if key := os.Getenv(pc.APIKeyEnv); key != "" {
				authNote = fmt.Sprintf(" (auth: $%s, len=%d)", pc.APIKeyEnv, len(key))
			} else {
				authNote = fmt.Sprintf(" (auth: $%s UNSET in this environment)", pc.APIKeyEnv)
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		latency, pingErr := prov.Ping(ctx)
		if pingErr != nil {
			cancel()
			// Severity: a service that is simply not running (connection
			// refused, timeout, no route) or a 401/403 we could not have
			// passed because the provider's credential env var is unset in
			// this environment is a host-state observation, not a defect in
			// the repo -- WARN, so it reports without blocking the pre-push
			// gate. A credential that IS present and gets rejected stays
			// FAIL: that is real drift worth stopping a push for.
			status := StatusFail
			if isUnreachableErr(pingErr) || (isAuthRejectedErr(pingErr) && strings.Contains(authNote, "UNSET")) {
				status = StatusWarn
			}
			g.add(label, status, fmt.Sprintf("%s: %s%s", endpoint, errText(pingErr), authNote))
			continue
		}

		// Declared-model check via the provider's own lister when it has one.
		if lister, ok := prov.(ModelLister); ok && pc.Model != "" {
			ids, lerr := lister.ListModels(ctx)
			cancel()
			if lerr != nil {
				g.add(label, StatusWarn,
					fmt.Sprintf("%s answered ping in %s but ListModels failed: %s%s", endpoint, latency.Round(time.Millisecond), errText(lerr), authNote))
				continue
			}
			present := false
			for _, id := range ids {
				if id == pc.Model {
					present = true
					break
				}
			}
			if !present {
				g.add(label, StatusWarn,
					fmt.Sprintf("%s answered (%d models) but declared model %q is not among them%s", endpoint, len(ids), pc.Model, authNote))
				continue
			}
			g.add(label, StatusOK,
				fmt.Sprintf("%s answered in %s, %d model(s), declared model present%s", endpoint, latency.Round(time.Millisecond), len(ids), authNote))
			continue
		}
		cancel()
		g.add(label, StatusOK,
			fmt.Sprintf("%s answered ping in %s%s", endpoint, latency.Round(time.Millisecond), authNote))
	}
	for _, hg := range hiddenChecks {
		for _, c := range hg.Checks {
			if c.Status == StatusWarn || c.Status == StatusFail {
				c.Status = StatusUnknown
			}
			outer.Checks = append(outer.Checks, c)
		}
	}
	switch {
	case checked == 0 && len(hiddenChecks) > 0:
		g.add("providers.yaml endpoints", StatusOK, "no enabled HTTP-backed routable providers declared; the providers.hidden.yaml entries above are not counted")
	case checked == 0:
		g.add("providers.yaml endpoints", StatusOK, "no enabled HTTP-backed providers declared")
	}
}

func readLimited(r io.Reader, max int64) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r, max))
}

// ---------------------------------------------------------------------------
// (c) provider argv vs installed CLI
// ---------------------------------------------------------------------------

// cliArgvContract describes one provider's buildArgs() contract: the binary
// name, the subcommand whose --help output is authoritative, and the flags
// that provider's buildArgs() emits for a representative request — every one
// of which MUST appear in that subcommand's --help output for the subprocess
// call to succeed.
//
// The flag list is DERIVED by calling the real buildArgs() on a throwaway
// provider with a fully-populated CompletionRequest, not hand-copied. A
// hand-maintained table is exactly the class of drift this check exists to
// catch (cog-review on #635 found "--no-extensions" missing from the pi
// contract on the first round); deriving from buildArgs() cannot miss a flag.
type cliArgvContract struct {
	provider string
	bin      string
	subcmd   []string // args appended before --help, e.g. []string{"exec"}
	flags    []string // every "-x"/"--xyz" token buildArgs() emitted
}

// argvFlagTokens extracts the flag tokens ("-m", "--json", "--config=x" → "--config")
// from a buildArgs() result, in first-seen order, deduplicated.
func argvFlagTokens(args []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, a := range args {
		if !strings.HasPrefix(a, "-") || a == "-" || a == "--" {
			continue
		}
		if i := strings.IndexByte(a, '='); i > 0 {
			a = a[:i]
		}
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out
}

// doctorArgvRequest is a request with every request-gated field populated so
// conditional flags are exercised. Config-gated flags are turned on by the
// ProviderConfig in cliArgvContracts. Between the two, every branch of each
// buildArgs() is live, so the derived contract is the SUPERSET of what any
// real request can emit — any flag the provider CAN emit must be one the
// installed CLI accepts. TestCliArgvContracts_CoverEveryBuildArgsFlag pins
// this by diffing against the flag literals in each provider file.
func doctorArgvRequest() *CompletionRequest {
	cost := 1.0
	return &CompletionRequest{
		SystemPrompt:  "doctor",
		Messages:      []ProviderMessage{{Role: "user", Content: "doctor"}},
		ModelOverride: "doctor-model",
		Metadata: RequestMetadata{
			RequestID:  "doctor", // → --no-session-persistence (claude-code)
			MaxCostUSD: &cost,    // → --max-budget-usd (claude-code)
		},
	}
}

// cliArgvContracts builds the three CLI providers' contracts from their real
// buildArgs(). Providers are constructed with a representative ProviderConfig
// so every config-gated branch that affects argv is on.
func cliArgvContracts() []cliArgvContract {
	req := doctorArgvRequest()
	codex := NewCodexProvider("doctor-codex", ProviderConfig{Model: "doctor-model", Options: map[string]any{"effort": "medium", "sandbox": "read-only"}})
	pi := NewPiProvider("doctor-pi", ProviderConfig{Model: "doctor-model", Options: map[string]any{"provider": "ollama", "thinking": "medium", "tools": "read"}}, nil)
	cc := NewClaudeCodeProvider("doctor-claude", ProviderConfig{Model: "sonnet", Options: map[string]any{
		"effort":           "medium",
		"mcp_config":       "/dev/null", // → --mcp-config + --strict-mcp-config
		"allowed_tools":    "Read",      // → --allowedTools
		"disallowed_tools": "Bash",      // → --disallowedTools
	}}, nil)
	// Complete()/Stream() append transport flags AFTER buildArgs() — the
	// claude-code stream-json trio (provider_claudecode.go Complete+Stream)
	// and pi's --print → --mode json rewrite (provider_pi.go Stream). Those
	// are part of the real argv too; a derived contract that stopped at
	// buildArgs() would miss them (found by TestCliArgvContracts_CoverEveryBuildArgsFlag).
	ccArgv := append(cc.buildArgs(req), "--output-format", "stream-json", "--verbose", "--include-partial-messages")
	piArgv := append(pi.buildArgs(req), "--mode", "json")
	return []cliArgvContract{
		{provider: "codex", bin: "codex", subcmd: []string{"exec"}, flags: argvFlagTokens(codex.buildArgs(req))},
		{provider: "pi", bin: "pi", subcmd: nil, flags: argvFlagTokens(piArgv)},
		{provider: "claude", bin: "claude", subcmd: nil, flags: argvFlagTokens(ccArgv)},
	}
}

// cliHelpTimeout bounds each `<bin> <subcmd> --help` subprocess call.
const cliHelpTimeout = 5 * time.Second

func doctorProviderArgvVsCLI(g *DoctorGroup, root string, opts DoctorOptions) {
	if opts.SkipNetwork {
		// --help spawns subprocesses; treat like the other external probes.
		g.add("argv vs CLI", StatusUnknown, "skipped (--skip-network)")
		return
	}
	checkArgvContractsOnPath(g, cliArgvContracts(), discoverKernelPATH(root, opts))
}

// checkArgvContracts is the testable core of doctorProviderArgvVsCLI: it
// takes the contract list as a parameter so tests can supply a fixture
// contract pointing at a fake `--help` script instead of depending on the
// real codex/pi/claude binaries being installed in CI.
func checkArgvContracts(g *DoctorGroup, contracts []cliArgvContract) {
	checkArgvContractsOnPath(g, contracts, kernelPathInfo{})
}

// checkArgvContractsOnPath is checkArgvContracts resolving each CLI against
// the kernel service's PATH when kp.Found (the kernel is what execs these
// binaries, not the caller's shell), and saying which PATH was used.
func checkArgvContractsOnPath(g *DoctorGroup, contracts []cliArgvContract, kp kernelPathInfo) {
	for _, c := range contracts {
		var binPath, pathNote string
		callerPaths := resolveCLIBinary(c.bin)
		if kp.Found {
			if hits := lookPathInKernel(c.bin, kp.PATH); len(hits) > 0 {
				binPath = hits[0]
				if kp.OtherUser {
					g.add("argv vs CLI: "+c.provider, StatusUnknown, binPath+kernelOtherUserNote)
					continue
				}
				pathNote = " [resolved on the kernel's PATH: " + kp.Source + "]"
			} else {
				detail := fmt.Sprintf("%s is not on the kernel's PATH (from %s); a request routed to this provider fails to spawn it.", c.bin, kp.Source)
				if len(callerPaths) > 0 {
					detail += fmt.Sprintf(" This shell finds it at %s. Fix: add %s to the kernel unit/plist PATH and restart the kernel.", callerPaths[0], filepath.Dir(callerPaths[0]))
					g.add("argv vs CLI: "+c.provider, StatusWarn, detail)
				} else {
					g.add("argv vs CLI: "+c.provider, StatusWarn, detail+" Not on this shell's PATH either. Fix: install it where the kernel can exec it, or add its directory to the kernel unit/plist PATH.")
				}
				continue
			}
		} else if len(callerPaths) > 0 {
			binPath = callerPaths[0]
			pathNote = " [kernel PATH not discoverable (" + kp.Source + "); resolved on this shell's PATH]"
			if kp.Source == "" {
				pathNote = ""
			}
		} else {
			g.add("argv vs CLI: "+c.provider, StatusUnknown, fmt.Sprintf("%s not found on PATH or ~/.nvm/versions/node/*/bin", c.bin))
			continue
		}

		args := append(append([]string{}, c.subcmd...), "--help")
		ctx, cancel := context.WithTimeout(context.Background(), cliHelpTimeout)
		cmd := exec.CommandContext(ctx, binPath, args...)
		out, runErr := cmd.CombinedOutput()
		cancel()
		if runErr != nil && len(out) == 0 {
			g.add("argv vs CLI: "+c.provider, StatusUnknown, fmt.Sprintf("%s %s failed: %v", binPath, strings.Join(args, " "), runErr))
			continue
		}

		helpText := string(out)
		var missing []string
		for _, flag := range c.flags {
			if !helpAdvertisesFlag(helpText, flag) {
				missing = append(missing, flag)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			g.add("argv vs CLI: "+c.provider, StatusFail,
				fmt.Sprintf("%s: buildArgs() emits flag(s) not advertised by `%s %s --help`: %s%s",
					binPath, c.bin, strings.Join(c.subcmd, " "), strings.Join(missing, ", "), pathNote))
			continue
		}
		g.add("argv vs CLI: "+c.provider, StatusOK,
			fmt.Sprintf("%s: every buildArgs() flag present in `%s %s --help`%s", binPath, c.bin, strings.Join(c.subcmd, " "), pathNote))
	}
}

// helpAdvertisesFlag reports whether --help output lists flag as a flag token,
// not merely as a substring. A short flag like "-p" is a literal substring of
// "--dangerously-skip-permissions" and "--provider" (the hyphen before the
// word), so strings.Contains would report it present after the CLI dropped it —
// exactly the silent drift this check exists to catch. A flag token is
// delimited by start/end of text, whitespace, or the punctuation clap/cobra/flag
// put around flags: , | ( ) [ ] < = /
func helpAdvertisesFlag(helpText, flag string) bool {
	for start := 0; ; {
		i := strings.Index(helpText[start:], flag)
		if i < 0 {
			return false
		}
		i += start
		end := i + len(flag)
		before := byte(' ')
		if i > 0 {
			before = helpText[i-1]
		}
		after := byte(' ')
		if end < len(helpText) {
			after = helpText[end]
		}
		if isFlagBoundary(before) && isFlagBoundary(after) {
			return true
		}
		start = i + 1
	}
}

func isFlagBoundary(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\r', ',', '|', '(', ')', '[', ']', '<', '=', '/':
		return true
	}
	return false
}

// resolveCLIBinary resolves name against PATH (via lookPathAll) plus every
// ~/.nvm/versions/node/*/bin directory, since launchd's PATH for a kernel
// daemon commonly differs from an interactive shell's PATH and misses
// nvm-installed binaries (codex, pi) entirely.
func resolveCLIBinary(name string) []string {
	var out []string
	if matches, err := lookPathAll(name); err == nil {
		out = append(out, matches...)
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		nvmGlob := filepath.Join(home, ".nvm", "versions", "node", "*", "bin", name)
		matches, _ := filepathGlobQuiet(nvmGlob)
		for _, m := range matches {
			info, err := os.Stat(m)
			if err != nil || info.IsDir() {
				continue
			}
			out = append(out, m)
		}
	}
	return dedupeStrings(out)
}

func filepathGlobQuiet(pattern string) ([]string, error) {
	return globQuiet(pattern), nil
}

// ---------------------------------------------------------------------------
// (e) alias targets in live catalog
// ---------------------------------------------------------------------------

// aliasCatalogEntry is the minimal GET /v1/models entry shape this check
// needs.
type aliasCatalogEntryList struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

// doctorAliasTargetsInCatalog asserts that every model id resolve.go's
// static alias tables promise the caller (AvailableModelIDs — the exported
// function resolve.go already uses to build the 400 "unknown model" error
// body, so this check does not duplicate resolve.go's literal alias list)
// is actually present in the live GET /v1/models response. A gap here means
// a client selecting a documented/advertised alias would get served
// something the kernel never actually lists — the inverse of the
// admission-parity invariant resolve.go's own doc comments describe.
func doctorAliasTargetsInCatalog(g *DoctorGroup, root string, opts DoctorOptions) {
	if opts.SkipNetwork {
		g.add("alias targets in live catalog", StatusUnknown, "skipped (--skip-network)")
		return
	}

	endpoint := kernelEndpointForDoctor(root)
	url := endpoint + "/v1/models"

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if rerr != nil {
		cancel()
		g.add("alias targets in live catalog", StatusFail, fmt.Sprintf("bad request for %s: %v", url, rerr))
		return
	}
	resp, herr := http.DefaultClient.Do(req)
	if herr != nil {
		cancel()
		g.add("alias targets in live catalog", StatusUnknown, fmt.Sprintf("kernel not reachable at %s: %v (start the kernel to check alias parity)", url, herr))
		return
	}
	body, _ := readLimited(resp.Body, 4<<20)
	resp.Body.Close()
	cancel()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		g.add("alias targets in live catalog", StatusFail, fmt.Sprintf("%s: HTTP %d", url, resp.StatusCode))
		return
	}

	var listing aliasCatalogEntryList
	if err := json.Unmarshal(body, &listing); err != nil {
		g.add("alias targets in live catalog", StatusFail, fmt.Sprintf("%s: could not parse response: %v", url, err))
		return
	}
	live := make(map[string]bool, len(listing.Data))
	for _, m := range listing.Data {
		live[m.ID] = true
	}

	// An alias is a resolver, not a catalog entry: "sonnet" is never in
	// /v1/models, but its ModelOverride target ("claude-sonnet-5") must be.
	// Collect every static alias whose resolution names a concrete model and
	// assert THAT id is live. Aliases with no ModelOverride (provider-only
	// routing such as "codex", "local") have nothing to check here; the
	// provider-registration check covers them.
	promised := map[string]string{} // target id → alias(es) that promise it
	for _, table := range []map[string]ModelResolution{intentAliases, dispatchFrontierAliases} {
		for alias, res := range table {
			if res.ModelOverride == "" {
				continue
			}
			if prev := promised[res.ModelOverride]; prev != "" {
				promised[res.ModelOverride] = prev + "," + alias
			} else {
				promised[res.ModelOverride] = alias
			}
		}
	}

	var missing []string
	for target, aliases := range promised {
		if !live[target] {
			missing = append(missing, fmt.Sprintf("%s (via %s)", target, aliases))
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		g.add("alias targets in live catalog", StatusFail,
			fmt.Sprintf("%s: alias target(s) not present in live catalog (%d entries): %s", url, len(listing.Data), strings.Join(missing, ", ")))
		return
	}
	g.add("alias targets in live catalog", StatusOK,
		fmt.Sprintf("%s: all %d alias target(s) present in live catalog (%d entries)", url, len(promised), len(listing.Data)))
}

// kernelEndpointForDoctor mirrors resolveClientEndpoint's precedence
// (daemon.state.yaml recorded endpoint, else .cog/config/kernel.yaml port,
// else the 6931 default) via LoadConfig + endpointForPort, without needing
// a running daemon just to compute the URL to probe.
func kernelEndpointForDoctor(root string) string {
	if cfg, err := LoadConfig(root, 0); err == nil {
		if state, serr := loadDaemonState(cfg.WorkspaceRoot); serr == nil && state != nil && state.Endpoint != "" {
			return state.Endpoint
		}
		if cfg.Port != 0 {
			return endpointForPort(cfg.Port)
		}
	}
	return endpointForPort(6931)
}

// ---------------------------------------------------------------------------
// (f) external clients -> kernel: dead ports + auth
// ---------------------------------------------------------------------------

// externalClientTarget is one localhost-or-not HTTP target an external
// client config declares, with whatever credential (if any) that client
// would send on a request to it.
type externalClientTarget struct {
	source  string // e.g. "~/.claude.json (mcpServers.cogos-kernel)"
	url     string
	headers map[string]string // header name -> value (redacted at print time, never stored redacted so the real value is still usable for the auth probe)

	// credRef/credSource/unresolved describe a credential that came from a
	// ${env:VAR} reference (Hermes api_key): the reference text, where the
	// value was resolved from, and any variables that could not be resolved.
	// A target with unresolved variables is never probed (sending the literal
	// reference text would 401 and read as a false FAIL).
	credRef    string
	credSource string
	unresolved []string
	credNote   string
	profile    string // config path, for the fix pointer
	// shellOnly is true when the credential came only from the doctor
	// process's environment, so a bad verdict describes this shell, not the
	// profile (a service-managed Hermes does not inherit the shell).
	shellOnly bool
}

func doctorExternalClientsToKernel(g *DoctorGroup, root string, opts DoctorOptions) {
	home, _ := os.UserHomeDir()
	doctorExternalClientsToKernelWithHome(g, root, opts, home)
}

// doctorExternalClientsToKernelWithHome is the testable core of
// doctorExternalClientsToKernel: home is a parameter (rather than resolved
// internally via os.UserHomeDir) so tests can point it at a fixture
// directory instead of the real ~/.claude.json etc. on the machine running
// the test.
func doctorExternalClientsToKernelWithHome(g *DoctorGroup, root string, opts DoctorOptions, home string) {
	if home == "" {
		g.add("external clients -> kernel", StatusUnknown, "could not resolve home directory")
		return
	}

	var targets []externalClientTarget
	targets = append(targets, collectClaudeJSONTargets(home)...)
	targets = append(targets, collectCodexTOMLTargets(home)...)
	targets = append(targets, collectHermesProfileTargetsWith(home, opts.hermesCache())...)
	ledger := loadGrantLedger(root)

	if len(targets) == 0 {
		g.add("external clients -> kernel", StatusUnknown, "no external client config found (~/.claude.json, ~/.codex/config.toml, ~/.hermes/profiles/*/config.yaml)")
		return
	}

	kernelEndpoint := kernelEndpointForDoctor(root)
	kernelHost, kernelPort := splitHostPort(kernelEndpoint)

	localCount := 0
	for _, t := range targets {
		host, port := splitHostPort(t.url)
		if !isLocalHost(host) {
			continue // out of scope for this check per #631's spec
		}
		localCount++
		checkName := "external client: " + t.source

		if len(t.unresolved) > 0 {
			g.add(checkName, StatusUnknown, fmt.Sprintf(
				"credential %s not resolvable (no value for %s%s); not probed. Detail: secrets.command and providers.cogos in %s",
				t.credRef, strings.Join(t.unresolved, ", "), helperClause(t.credNote), t.profile))
			continue
		}

		if opts.SkipNetwork {
			g.add(checkName, StatusUnknown, "skipped (--skip-network)")
			continue
		}

		// (1) TCP dial the port.
		addr := net.JoinHostPort(host, port)
		conn, derr := net.DialTimeout("tcp", addr, 1*time.Second)
		if derr != nil {
			// WARN, not FAIL: a client config pointing at a service that is
			// not running right now is host state (the service may be
			// started on demand), not a repo defect, and must not block the
			// pre-push gate. Auth rejection on a live kernel port below stays
			// FAIL.
			g.add(checkName, StatusWarn, fmt.Sprintf("dead port: %s unreachable: %v (target %s)", addr, derr, redactMCPTarget(t.url)))
			continue
		}
		conn.Close()

		// (2) If this is the kernel's own /mcp endpoint, verify the
		// client's configured credential actually authenticates.
		u, uerr := neturlParseDoctor(t.url)
		isKernelMCP := uerr == nil && u.Path == "/mcp" && port == kernelPort && sameHost(host, kernelHost)
		if !isKernelMCP {
			g.add(checkName, StatusOK, fmt.Sprintf("port open: %s (%s)", addr, redactMCPTarget(t.url)))
			continue
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		req, rerr := http.NewRequestWithContext(ctx, http.MethodPost, t.url, strings.NewReader("{}"))
		if rerr != nil {
			cancel()
			g.add(checkName, StatusUnknown, fmt.Sprintf("bad request for %s: %v", redactMCPTarget(t.url), rerr))
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		var credDesc []string
		for hk, hv := range t.headers {
			req.Header.Set(hk, hv)
			credDesc = append(credDesc, fmt.Sprintf("%s(len=%d)", hk, len(hv)))
		}
		sort.Strings(credDesc)
		resp, herr := http.DefaultClient.Do(req)
		if herr != nil {
			cancel()
			g.add(checkName, StatusFail, fmt.Sprintf("dead port: POST %s: %v", redactMCPTarget(t.url), herr))
			continue
		}
		respBody, _ := readLimited(resp.Body, 1<<16)
		resp.Body.Close()
		cancel()

		if resp.StatusCode == http.StatusUnauthorized {
			errType := grantErrorType(respBody)
			st := StatusFail
			if t.shellOnly {
				st = StatusWarn // verdict is about this shell's env var, not the client profile
			}
			g.add(checkName, st,
				fmt.Sprintf("kernel auth: %s: HTTP 401 (%s), credential(s) sent: %s%s%s",
					redactMCPTarget(t.url), errType, strings.Join(credDesc, ", "), grantProvenanceClause(t, ledger), shellOnlyClause(t)))
			continue
		}
		g.add(checkName, StatusOK,
			fmt.Sprintf("kernel auth: %s: HTTP %d (non-401 = credential accepted), credential(s) sent: %s", redactMCPTarget(t.url), resp.StatusCode, strings.Join(credDesc, ", ")))
	}

	if localCount == 0 {
		g.add("external clients -> kernel", StatusUnknown, fmt.Sprintf("%d client target(s) found, none point at localhost/127.0.0.1", len(targets)))
	}
}

// grantErrorType extracts error.type from the kernel's 401 JSON body
// ("missing_grant" | "invalid_grant"), falling back to a truncated raw body
// when the shape doesn't match (still useful for diagnosis, still bounded).
func grantErrorType(body []byte) string {
	var parsed struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil && parsed.Error.Type != "" {
		return parsed.Error.Type
	}
	s := string(body)
	if len(s) > 120 {
		s = s[:120] + "…"
	}
	return "unrecognized 401 body: " + s
}

// collectClaudeJSONTargets reads ~/.claude.json's top-level mcpServers plus
// every project's mcpServers block, extracting http/url-shaped entries only
// (stdio command-based entries have no network target to check).
func collectClaudeJSONTargets(home string) []externalClientTarget {
	path := filepath.Join(home, ".claude.json")
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc struct {
		McpServers map[string]claudeJSONMCPEntry `json:"mcpServers"`
		Projects   map[string]struct {
			McpServers map[string]claudeJSONMCPEntry `json:"mcpServers"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil
	}

	var out []externalClientTarget
	for name, entry := range doc.McpServers {
		if t, ok := entry.target("~/.claude.json (mcpServers." + name + ")"); ok {
			out = append(out, t)
		}
	}
	for proj, p := range doc.Projects {
		for name, entry := range p.McpServers {
			if t, ok := entry.target(fmt.Sprintf("~/.claude.json (project %s, mcpServers.%s)", proj, name)); ok {
				out = append(out, t)
			}
		}
	}
	return out
}

type claudeJSONMCPEntry struct {
	Type    string            `json:"type"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
}

func (e claudeJSONMCPEntry) target(source string) (externalClientTarget, bool) {
	if e.URL == "" {
		return externalClientTarget{}, false
	}
	return externalClientTarget{source: source, url: e.URL, headers: e.Headers}, true
}

// codexMCPServerHeaderRe matches one `key = "value"` pair inside a TOML
// inline table or a header sub-table body, used to parse both
//
//	http_headers = { X-Cogos-Grant = "..." }      (inline)
//	[mcp_servers.NAME.http_headers]               (sub-table)
//	X-Cogos-Grant = "..."
//
// without a TOML dependency. The key may be bare or quoted: TOML permits bare
// keys containing letters, digits, '-' and '_', which covers every HTTP header
// name in practice (X-Cogos-Grant, Authorization). The previous pattern
// required QUOTED keys and so silently matched nothing against real configs,
// which write them bare.
var codexMCPServerHeaderRe = regexp.MustCompile(`(?:"([^"]+)"|([A-Za-z0-9_-]+))\s*=\s*"([^"]*)"`)

// codexSectionHeaderRe matches a top-level [mcp_servers.NAME] section header
// and nothing deeper. NAME may be quoted or bare, but a bare NAME must not
// contain a '.', because a dot introduces a SUB-TABLE
// ([mcp_servers.NAME.http_headers], [mcp_servers.NAME.env]) — a different
// server-scoped section, not a server named "NAME.http_headers".
//
// The prior pattern used ([^\]]+) for the bare case, which greedily swallowed
// sub-table headers and registered a phantom server. That is the parse bug
// behind the false-positive doctor FAIL: reaching
// [mcp_servers.cogos-v3.http_headers] flushed the real cogos-v3 entry BEFORE
// its credential was ever read, so the auth probe ran with no headers and the
// kernel answered 401 missing_grant on a credential that is in fact valid.
var codexSectionHeaderRe = regexp.MustCompile(`^\[mcp_servers\.(?:"([^"]+)"|([^\].]+))\]$`)

// codexHeaderSubTableRe matches a [mcp_servers.NAME.http_headers] sub-table
// header, capturing NAME so its key/value body can be attached to the server
// of that name.
var codexHeaderSubTableRe = regexp.MustCompile(`^\[mcp_servers\.(?:"([^"]+)"|([^\].]+))\.http_headers\]$`)

// collectCodexTOMLTargets scans ~/.codex/config.toml line-by-line for
// [mcp_servers.NAME] sections carrying a `url`, plus the credentials that
// client would send with it. Credentials appear in BOTH shapes Codex accepts:
//
//	inline:    http_headers = { X-Cogos-Grant = "..." }
//	sub-table: [mcp_servers.NAME.http_headers]
//	           X-Cogos-Grant = "..."
//
// Deliberately NOT a general TOML parser: only the exact shapes client configs
// actually use. Sub-table bodies are collected into headersByName and merged
// onto their server at the end, so declaration ORDER does not matter — a
// sub-table may legally appear before or after the server's own section.
func collectCodexTOMLTargets(home string) []externalClientTarget {
	path := filepath.Join(home, ".codex", "config.toml")
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var out []externalClientTarget
	var curName string
	var curURL string
	var curHeaders map[string]string
	var curEnabled bool
	inSection := false

	// headersByName accumulates [mcp_servers.NAME.http_headers] sub-table
	// bodies keyed by server name, merged onto targets after the scan.
	headersByName := map[string]map[string]string{}
	// inHeaderSubTable names the server whose header sub-table we are inside,
	// or "" when we are not in one.
	inHeaderSubTable := ""

	flush := func() {
		if inSection && curURL != "" && curEnabled {
			out = append(out, externalClientTarget{
				source:  fmt.Sprintf("~/.codex/config.toml ([mcp_servers.%s])", curName),
				url:     curURL,
				headers: curHeaders,
			})
		}
		curName, curURL, curHeaders, curEnabled, inSection = "", "", nil, true, false
	}

	// parseHeaderPair extracts one `key = "value"` pair, handling bare or
	// quoted keys, and reports whether a pair was found.
	parseHeaderPair := func(m []string) (string, string) {
		key := m[1]
		if key == "" {
			key = m[2]
		}
		return key, m[3]
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			flush()
			inHeaderSubTable = ""
			// A header sub-table is checked FIRST: it is server-scoped state,
			// not a new server. Any other section (including [mcp_servers.
			// NAME.env] and unrelated top-level tables) simply ends the
			// previous section, which flush() above already did.
			if m := codexHeaderSubTableRe.FindStringSubmatch(line); m != nil {
				name := m[1]
				if name == "" {
					name = m[2]
				}
				inHeaderSubTable = name
				if headersByName[name] == nil {
					headersByName[name] = map[string]string{}
				}
				continue
			}
			if m := codexSectionHeaderRe.FindStringSubmatch(line); m != nil {
				name := m[1]
				if name == "" {
					name = m[2]
				}
				curName = name
				curEnabled = true
				inSection = true
			}
			continue
		}
		if inHeaderSubTable != "" {
			if m := codexMCPServerHeaderRe.FindStringSubmatch(line); m != nil {
				k, v := parseHeaderPair(m)
				headersByName[inHeaderSubTable][k] = v
			}
			continue
		}
		if !inSection {
			continue
		}
		switch {
		case strings.HasPrefix(line, "url"):
			if eq := strings.Index(line, "="); eq >= 0 {
				curURL = strings.Trim(strings.TrimSpace(line[eq+1:]), `"`)
			}
		case strings.HasPrefix(line, "enabled"):
			if eq := strings.Index(line, "="); eq >= 0 {
				v := strings.TrimSpace(line[eq+1:])
				curEnabled = v != "false"
			}
		case strings.HasPrefix(line, "http_headers"):
			curHeaders = map[string]string{}
			for _, m := range codexMCPServerHeaderRe.FindAllStringSubmatch(line, -1) {
				k, v := parseHeaderPair(m)
				curHeaders[k] = v
			}
		}
	}
	flush()

	// Merge sub-table headers onto their servers. Inline headers on the
	// server's own section win on key collision: they are the more specific
	// declaration and the shape the previous parser already honoured.
	for i := range out {
		name := codexTargetName(out[i].source)
		sub, ok := headersByName[name]
		if !ok || len(sub) == 0 {
			continue
		}
		if out[i].headers == nil {
			out[i].headers = map[string]string{}
		}
		for k, v := range sub {
			if _, exists := out[i].headers[k]; !exists {
				out[i].headers[k] = v
			}
		}
	}
	return out
}

// codexTargetName recovers the server name from a source label built by
// collectCodexTOMLTargets, so sub-table headers can be matched back to it.
func codexTargetName(source string) string {
	const prefix = "~/.codex/config.toml ([mcp_servers."
	const suffix = "])"
	if !strings.HasPrefix(source, prefix) || !strings.HasSuffix(source, suffix) {
		return ""
	}
	return source[len(prefix) : len(source)-len(suffix)]
}

// collectHermesProfileTargets reads every ~/.hermes/profiles/*/config.yaml
// for a top-level providers.cogos entry (base_url + api_key), per #631's
// scope. Sibling provider entries (local-lms, remote-lms, etc.) are out
// of scope for this check — it targets client->kernel auth specifically.
func collectHermesProfileTargets(home string) []externalClientTarget {
	return collectHermesProfileTargetsWith(home, newHermesProfileCache())
}

// collectHermesProfileTargetsWith resolves each profile's api_key the way
// Hermes does (${env:VAR}: process env, else the profile's secrets.command
// helper) before it is used as a credential, so a reference is never sent
// verbatim as a bearer token.
func collectHermesProfileTargetsWith(home string, cache *hermesProfileCache) []externalClientTarget {
	var out []externalClientTarget
	for _, prof := range loadHermesProfiles(home) {
		cogos, ok := prof.Providers["cogos"]
		if !ok || cogos.BaseURL == "" {
			continue
		}
		// base_url is typically ".../v1"; the kernel's /mcp endpoint lives
		// at the host root, not under /v1 — derive it from the same
		// scheme+host rather than assuming a suffix to strip.
		u, uerr := neturlParseDoctor(cogos.BaseURL)
		if uerr != nil {
			continue
		}
		u.Path = "/mcp"
		u.RawQuery = ""
		tgt := externalClientTarget{
			source:  fmt.Sprintf("%s (providers.cogos)", hermesProfileLabel(prof.Path)),
			url:     u.String(),
			profile: prof.Path,
		}
		headers := map[string]string{}
		if cogos.APIKey != "" {
			val, how, unresolved, note, shadowed := cache.resolveX(prof, cogos.APIKey, false)
			if how == "process env" && shadowed {
				// The shell shadows a different helper value; probe with the
				// helper's, as the hygiene check does (the shell is warned about there).
				if hv, _, hun, hnote, _ := cache.resolveX(prof, cogos.APIKey, true); len(hun) == 0 {
					val, how, unresolved, note = hv, "secrets.command helper (shell env ignored)", hun, hnote
				}
			}
			tgt.shellOnly = how == "process env"
			if how != "literal" {
				tgt.credRef, tgt.credSource, tgt.credNote = redactKeyRef(cogos.APIKey), how, note
			}
			tgt.unresolved = unresolved
			if len(unresolved) == 0 {
				headers["Authorization"] = "Bearer " + val
			}
		}
		tgt.headers = headers
		out = append(out, tgt)
	}
	return out
}

// helperClause renders a helper failure note as a trailing clause.
func helperClause(note string) string {
	if note == "" {
		return " in the environment, the profile's .env or a secrets.command helper"
	}
	return "; " + note
}

// shellOnlyClause scopes a verdict to this shell when the credential came only
// from the doctor process's environment.
func shellOnlyClause(t externalClientTarget) string {
	if !t.shellOnly {
		return ""
	}
	return "; this verdict is about the value exported in THIS shell (the profile has no other source); a service-managed Hermes does not inherit it"
}

// grantProvenanceClause classifies the credential a target sent against the
// kernel's grant ledger, by fingerprint only, and names the fix.
func grantProvenanceClause(t externalClientTarget, ledger *grantLedgerView) string {
	tok := ""
	for _, hk := range []string{"Authorization", "X-Cogos-Grant"} {
		if v := t.headers[hk]; v != "" {
			tok = strings.TrimSpace(strings.TrimPrefix(v, "Bearer "))
			break
		}
	}
	if tok == "" {
		return ""
	}
	c := ledger.classify(tok)
	src := ""
	if t.credSource != "" {
		src = fmt.Sprintf(" (resolved from %s via %s)", t.credRef, t.credSource)
	}
	clause := fmt.Sprintf("; %s%s", c.describe(), src)
	switch c.Kind {
	case grantForeign:
		where := t.profile
		if where == "" {
			where = t.source
		}
		surface := "this client"
		if t.profile != "" {
			surface = "the hermes surface"
		}
		clause += fmt.Sprintf(". Fix: point the credential source at a grant issued by this kernel for %s in %s; Detail: %s", surface, where, ledger.path)
	case grantStale:
		clause += fmt.Sprintf(". Fix: refresh the credential from the vault and restart the client (a parent process may hold the old value); Detail: %s", ledger.path)
	case grantLive:
		clause += ". The grant is live here, so the 401 comes from elsewhere (wrong kernel port or header scheme)"
	}
	return clause
}

func hermesProfileLabel(configPath string) string {
	profile := filepath.Base(filepath.Dir(configPath))
	return "~/.hermes/profiles/" + profile + "/config.yaml"
}

// splitHostPort extracts host and port from a URL string. Port defaults to
// "80"/"443" per scheme when absent (matches net/url.Port() semantics via a
// manual default since url.Port() returns "" when the URL omits it).
func splitHostPort(rawURL string) (host, port string) {
	u, err := neturlParseDoctor(rawURL)
	if err != nil {
		return "", ""
	}
	host = u.Hostname()
	port = u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return host, port
}

func sameHost(a, b string) bool {
	// Treat localhost/127.0.0.1/::1 as interchangeable — a client
	// registering "localhost:6931" and a kernel resolved as
	// "127.0.0.1:6931" (or vice versa) name the same endpoint. isLocalHost
	// is shared with provider_lms_model_state.go's own localhost gating.
	return isLocalHost(a) && isLocalHost(b)
}

// neturlParseDoctor parses a URL string, delegating to net/url.Parse
// (imported here as neturl, matching cli_doctor.go's own import alias so
// both files refer to the same package the same way).
func neturlParseDoctor(raw string) (*neturl.URL, error) {
	return neturl.Parse(raw)
}

// isUnreachableErr reports whether err means the remote service could not be
// reached at all (nothing listening, timed out, no route, unknown host), as
// opposed to a service that answered with an error.
func isUnreachableErr(err error) bool {
	if err == nil {
		return false
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	var oe *net.OpError
	if errors.As(err, &oe) {
		return true
	}
	var de *net.DNSError
	if errors.As(err, &de) {
		return true
	}
	// Providers may flatten the error to text; fall back to the stable
	// syscall/net phrases.
	msg := strings.ToLower(err.Error())
	for _, frag := range []string{"connection refused", "no route to host", "no such host", "i/o timeout", "network is unreachable", "deadline exceeded", "connection reset"} {
		if strings.Contains(msg, frag) {
			return true
		}
	}
	return false
}

// isAuthRejectedErr reports whether err carries an HTTP 401/403 from the
// provider's ping.
func isAuthRejectedErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "HTTP 401") || strings.Contains(msg, "HTTP 403")
}

// doctorHiddenState reports what providers.hidden.yaml changed at load: a
// file that does not load (no hidden provider; discovery and probing run as
// without it; the surfaces recovered from it answer 503, or the mapping is
// lost), and each entry load dropped (labelled by the file it came from).
func doctorHiddenState(g *DoctorGroup, pcfg ProvidersConfig) {
	if pcfg.hiddenBroken != "" {
		detail := "does not load, so no hidden provider is active; discovery and probing run as without the file: " + pcfg.hiddenBroken
		if len(pcfg.hiddenReserved) > 0 {
			detail += fmt.Sprintf(". Surfaces recovered from it answer 503 to inference-only requests: %s", strings.Join(pcfg.hiddenReserved, ", "))
		}
		if pcfg.hiddenMappingLost {
			detail += ". Its routing.pure_inference_surface_providers could not be read (in full or in part), so a surface it maps and that is not listed here is served as an unmapped inference-only surface until the file is fixed"
		}
		g.add(providersHiddenFileName, StatusWarn, detail)
	}
	dropped := append([]droppedEntry(nil), pcfg.dropped...)
	sort.Slice(dropped, func(i, j int) bool {
		if dropped[i].file != dropped[j].file {
			return dropped[i].file < dropped[j].file
		}
		return dropped[i].name < dropped[j].name
	})
	for _, d := range dropped {
		detail := "dropped at load: " + d.reason
		if d.file == providersHiddenFileName {
			detail = "dropped at load, its mapped surfaces answer 503: " + d.reason
		}
		g.add(d.file+" entry: "+d.name, StatusWarn, detail)
	}
}
