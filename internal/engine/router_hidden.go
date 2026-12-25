// router_hidden.go — load-time checks for providers with routable: false
// and for routing.pure_inference_surface_providers.
//
// A hidden provider must never become part of general routing, and it must
// never be critical for operations. So a hidden entry that general routing
// could reach (by name, by a routing reference, or because it dials a server
// some other path dials) is dropped from the loaded config on its own, with
// an error log, and every other provider loads as usual. A surface mapped to
// a dropped, unknown, disabled or routable target stays mapped with no
// target, so an inference-only request on it gets 503 and is never served
// by anything else. A config with no routable: false entry and no mapping is
// returned unchanged.
package engine

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// ollamaDefaultEndpoint is where an ollama provider with no endpoint dials
// (NewOllamaProvider) and where probeLocalBackend looks for Ollama.
const ollamaDefaultEndpoint = "http://localhost:11434"

// ErrProvidersConfigUnsafe marks a providers.yaml that exists, does not
// parse, and mentions routable or pure_inference_surface_providers. Such a
// file may hide a server on a local port, so BuildRouter starts without any
// local backend and probes no local port (see BuildRouter), and the harness
// legacy local-LLM probe is refused (legacyLocalProbeRefusal).
var ErrProvidersConfigUnsafe = errors.New("providers config: unparseable file declares hidden providers; local backends and local port probes are off")

// hiddenKeysPattern finds the keys this feature adds. A file that does not
// mention them is handled exactly as before this feature.
var hiddenKeysPattern = regexp.MustCompile(`(?i)\broutable\b|\bpure_inference_surface_providers\b`)

func mentionsHiddenKeys(data []byte) bool { return hiddenKeysPattern.Match(data) }

// hiddenProviderTypes are the provider types a routable: false entry may
// have: plain model servers on an HTTP endpoint. Agentic CLIs and cloud
// types are not on-device, so a mapped surface could never use them, and
// mlx-supervised registers a reconciler that keeps its model loaded and
// reports it in kernel health.
var hiddenProviderTypes = map[string]bool{
	"openai-compat": true, "openai": true, "lmstudio": true, "vllm": true, "llamacpp": true, "ollama": true,
}

// providerDialEndpoint is the base URL the provider built from pc dials,
// resolved the same way the constructors resolve it: the openai-compat
// family and mlx-supervised through resolveLocalLLMEndpoint
// (COGOS_LLM_ENDPOINT, then :1234), ollama to :11434. It is "" for a type
// that dials no endpoint of its own (a CLI, or a cloud type left to its
// built-in URL).
func providerDialEndpoint(name string, pc ProviderConfig) string {
	t := pc.Type
	if t == "" {
		t = name
	}
	switch t {
	case "openai-compat", "openai", "lmstudio", "vllm", "llamacpp", mlxSupervisedType:
		return resolveLocalLLMEndpoint(pc.Endpoint)
	case "ollama":
		if strings.TrimSpace(pc.Endpoint) == "" {
			return ollamaDefaultEndpoint
		}
	}
	return normalizeLocalLLMEndpoint(pc.Endpoint)
}

// localProbeEndpoints lists every address a path other than a configured
// provider dials: the openai-compat default and COGOS_LLM_ENDPOINT (also the
// harness legacy probe target, detectLocalLLMTarget), auto-discovery
// (openaiCompatWellKnownEndpoints), the no-config probe (probeLocalBackend)
// and the ollama default.
func localProbeEndpoints() []string {
	eps := []string{openaiCompatDefaultEndpoint, resolveLocalLLMEndpoint(""), ollamaDefaultEndpoint}
	for _, ep := range openaiCompatWellKnownEndpoints {
		eps = append(eps, ep.endpoint)
	}
	for _, c := range localBackendProbeCandidates {
		eps = append(eps, c.endpoint)
	}
	return eps
}

// dialKey is a parsed endpoint for comparing which server two endpoints
// reach. local is true when the host is this machine: localhost, a loopback
// or unspecified address (0.0.0.0, ::), or an address on one of this
// machine's interfaces. named is true for any other host name, which may
// also resolve to this machine.
type dialKey struct {
	host  string
	port  string
	local bool
	named bool
}

func parseDialKey(raw string) (dialKey, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return dialKey{}, false
	}
	k := dialKey{host: strings.ToLower(u.Hostname()), port: u.Port()}
	if k.port == "" {
		k.port = "80"
		if u.Scheme == "https" {
			k.port = "443"
		}
	}
	if ip := net.ParseIP(k.host); ip != nil {
		k.local = ip.IsLoopback() || ip.IsUnspecified() || isOwnInterfaceIP(ip)
	} else {
		k.local = k.host == "localhost"
		k.named = !k.local
	}
	return k, true
}

// isOwnInterfaceIP reports whether ip is assigned to an interface of this
// machine (a server bound to 0.0.0.0 answers on it and on loopback alike).
func isOwnInterfaceIP(ip net.IP) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

// mayShareServer reports whether endpoints a and b may reach the same
// server: the same port on this machine (however the host is spelled), the
// same host and port, or the same port where one side is this machine and
// the other a host name that may resolve to it. Unparseable endpoints never
// match.
func mayShareServer(a, b string) bool {
	ka, oka := parseDialKey(a)
	kb, okb := parseDialKey(b)
	if !oka || !okb || ka.port != kb.port {
		return false
	}
	if ka.host == kb.host || (ka.local && kb.local) {
		return true
	}
	return (ka.local && kb.named) || (ka.named && kb.local)
}

// strictLoopback reports whether raw is an http(s) URL on localhost or a
// loopback address: the only place a hidden provider may listen, since a
// mapped surface serves only an on-device provider (pureInferenceOnDevice).
func strictLoopback(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// dropHidden removes an entry from pcfg and records why: a routable: false
// entry general routing could reach, or (failSafeOverlay) a base entry a
// broken overlay may have hidden.
func dropHidden(pcfg *ProvidersConfig, name, reason string) {
	delete(pcfg.Providers, name)
	if pcfg.droppedHidden == nil {
		pcfg.droppedHidden = map[string]string{}
	}
	pcfg.droppedHidden[name] = reason
	slog.Error("router: dropped a provider entry at load so no hidden server stays reachable; the rest of the config loads and its mapped surfaces answer 503",
		"name", name, "reason", reason)
}

// hiddenRefusal returns why the routable: false entry name cannot be kept,
// or "" when it can.
func hiddenRefusal(cfg *Config, pcfg ProvidersConfig, name string, probes []string) string {
	pc := pcfg.Providers[name]
	t := pc.Type
	if t == "" {
		t = name
	}
	if !hiddenProviderTypes[t] {
		return fmt.Sprintf("type %q cannot be hidden (allowed: an openai-compat family type or ollama)", t)
	}
	if strings.TrimSpace(pc.Endpoint) == "" {
		return "a provider with routable: false must declare an explicit endpoint"
	}
	if !strictLoopback(pc.Endpoint) {
		return fmt.Sprintf("endpoint %s is not on localhost or a loopback address", pc.Endpoint)
	}
	autoNames := map[string]bool{claudeOAuthAutoProviderName: true}
	for _, ep := range openaiCompatWellKnownEndpoints {
		autoNames[ep.name] = true
	}
	for _, c := range localBackendProbeCandidates {
		autoNames[c.name] = true
	}
	if autoNames[name] {
		return "the name is one auto-registration uses; rename it"
	}
	rc := pcfg.Routing
	switch {
	case rc.Default == name:
		return "routing.default names it"
	case rc.DefaultLocal == name:
		return "routing.default_local names it"
	case cfg != nil && cfg.HarnessProvider == name:
		return "harness_provider names it"
	}
	for _, n := range rc.FallbackChain {
		if n == name {
			return "routing.fallback_chain names it"
		}
	}
	states := make([]string, 0, len(rc.ProcessStateRouting))
	for st := range rc.ProcessStateRouting {
		states = append(states, st)
	}
	sort.Strings(states)
	for _, st := range states {
		if rc.ProcessStateRouting[st] == name {
			return "routing.process_state_routing." + st + " names it"
		}
	}
	ep := providerDialEndpoint(name, pc)
	for _, probe := range probes {
		if mayShareServer(ep, probe) {
			return fmt.Sprintf("endpoint %s may be the server at %s, which a probe or auto-discovery dials; give it its own port", ep, probe)
		}
	}
	others := make([]string, 0, len(pcfg.Providers))
	for n := range pcfg.Providers {
		others = append(others, n)
	}
	sort.Strings(others)
	for _, n := range others {
		opc := pcfg.Providers[n]
		if n == name || !opc.IsRoutable() {
			continue
		}
		if oep := providerDialEndpoint(n, opc); mayShareServer(ep, oep) {
			return fmt.Sprintf("endpoint %s may be the server routable provider %q dials (%s); give it its own server", ep, n, oep)
		}
	}
	return ""
}

// sanitizeHiddenProviders applies the rules in this file's header to pcfg.
// Every routable: false entry, kept or dropped, enabled or not, adds the
// endpoint it would dial to pcfg.hiddenClaims, which auto-discovery and the
// harness legacy probe will not dial.
func sanitizeHiddenProviders(cfg *Config, pcfg *ProvidersConfig) {
	var hidden []string
	for name, pc := range pcfg.Providers {
		if !pc.IsRoutable() {
			hidden = append(hidden, name)
		}
	}
	if len(hidden) == 0 && len(pcfg.Routing.PureInferenceSurfaceProviders) == 0 {
		return
	}
	sort.Strings(hidden)
	probes := localProbeEndpoints()
	refusals := map[string]string{}
	for _, name := range hidden {
		if ep := providerDialEndpoint(name, pcfg.Providers[name]); ep != "" {
			pcfg.hiddenClaims = append(pcfg.hiddenClaims, ep)
		}
		// Decide on the full config before dropping anything, so one
		// entry's removal cannot change another's verdict.
		if why := hiddenRefusal(cfg, *pcfg, name, probes); why != "" {
			refusals[name] = why
		}
	}
	for _, name := range hidden {
		if why, bad := refusals[name]; bad {
			dropHidden(pcfg, name, why)
		}
	}
	scrubHiddenReferences(pcfg, hidden)
	validateSurfaceMappings(pcfg)
}

// scrubHiddenReferences removes routing references to the names in hidden
// (all routable: false entries, kept or dropped), so routing never names a
// provider it does not hold. A reference already caused the entry's drop.
func scrubHiddenReferences(pcfg *ProvidersConfig, hidden []string) {
	is := map[string]bool{}
	for _, n := range hidden {
		is[n] = true
	}
	rc := &pcfg.Routing
	if is[rc.Default] {
		rc.Default = ""
	}
	if is[rc.DefaultLocal] {
		rc.DefaultLocal = ""
	}
	if len(rc.FallbackChain) > 0 {
		kept := rc.FallbackChain[:0:0]
		for _, n := range rc.FallbackChain {
			if !is[n] {
				kept = append(kept, n)
			}
		}
		rc.FallbackChain = kept
	}
	for st, n := range rc.ProcessStateRouting {
		if is[n] {
			delete(rc.ProcessStateRouting, st)
		}
	}
}

// validateSurfaceMappings refuses, with a warning, a mapping with an empty
// surface key (removed: no inference-only grant should match it) and a
// mapping whose target is empty, unknown, dropped, disabled or routable (its
// target is cleared: the surface stays reserved and answers 503).
func validateSurfaceMappings(pcfg *ProvidersConfig) {
	m := pcfg.Routing.PureInferenceSurfaceProviders
	if len(m) == 0 {
		return
	}
	out := make(map[string]string, len(m))
	surfaces := make([]string, 0, len(m))
	for s := range m {
		surfaces = append(surfaces, s)
	}
	sort.Strings(surfaces)
	for _, s := range surfaces {
		target := strings.TrimSpace(m[s])
		if strings.TrimSpace(s) == "" {
			slog.Warn("router: refused a pure_inference_surface_providers entry with an empty surface", "target", target)
			continue
		}
		why := ""
		pc, ok := pcfg.Providers[target]
		switch {
		case target == "":
			why = "no target"
		case pcfg.droppedHidden[target] != "":
			why = "target was dropped: " + pcfg.droppedHidden[target]
		case !ok:
			why = "target is not a configured provider"
		case !pc.IsEnabled():
			why = "target is disabled"
		case pc.IsRoutable():
			why = "target is routable; only a provider with routable: false may be mapped"
		}
		if why != "" {
			slog.Warn("router: refused a pure_inference_surface_providers target; the surface answers 503", "surface", s, "target", target, "reason", why)
			target = ""
		}
		out[s] = target
	}
	pcfg.Routing.PureInferenceSurfaceProviders = out
}

// failSafeOverlay is applied when providers.local.yaml exists, does not
// parse, and mentions this feature's keys: it may have set routable: false
// on a base entry, so that entry must not stay routable. When the overlay
// is still readable as YAML (a type error such as routable: "false"), each
// base provider it names is dropped and each surface it maps is reserved
// with no target (503). When it is not (a syntax error), every base provider
// that dials an endpoint on this machine is dropped, and local probing is
// turned off (localUntrusted): cloud providers keep serving general routing
// and nothing dials a local port the broken overlay might have hidden.
func failSafeOverlay(pcfg *ProvidersConfig, overlay []byte, perr error) {
	providers, surfaces, ok := overlayNames(overlay)
	if ok {
		for _, n := range providers {
			if pc, exists := pcfg.Providers[n]; exists {
				if ep := providerDialEndpoint(n, pc); ep != "" {
					pcfg.hiddenClaims = append(pcfg.hiddenClaims, ep)
				}
				dropHidden(pcfg, n, "providers.local.yaml does not parse and may set routable: false on it: "+perr.Error())
			}
		}
		if len(surfaces) > 0 && pcfg.Routing.PureInferenceSurfaceProviders == nil {
			pcfg.Routing.PureInferenceSurfaceProviders = map[string]string{}
		}
		for _, s := range surfaces {
			if strings.TrimSpace(s) != "" {
				pcfg.Routing.PureInferenceSurfaceProviders[s] = ""
			}
		}
		return
	}
	pcfg.localUntrusted = true
	names := make([]string, 0, len(pcfg.Providers))
	for n := range pcfg.Providers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		pc := pcfg.Providers[n]
		ep := providerDialEndpoint(n, pc)
		if k, kok := parseDialKey(ep); kok && (k.local || k.named) && !isCloudNamed(k) {
			pcfg.hiddenClaims = append(pcfg.hiddenClaims, ep)
			dropHidden(pcfg, n, "providers.local.yaml does not parse and may hide a server on this machine: "+perr.Error())
		}
	}
}

// isCloudNamed keeps a named https host on :443 (a cloud API) through the
// syntax-error fail-safe: no local model server is served that way.
func isCloudNamed(k dialKey) bool { return k.named && k.port == "443" }

// overlayNames reads the provider names and mapped surfaces from a YAML
// document that did not decode into ProvidersConfig. ok is false when the
// document is not YAML at all.
func overlayNames(data []byte) (providers, surfaces []string, ok bool) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, nil, false
	}
	root := &doc
	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		root = root.Content[0]
	}
	keys := func(n *yaml.Node) []string {
		var out []string
		if n == nil || n.Kind != yaml.MappingNode {
			return nil
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			out = append(out, n.Content[i].Value)
		}
		return out
	}
	child := func(n *yaml.Node, key string) *yaml.Node {
		if n == nil || n.Kind != yaml.MappingNode {
			return nil
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == key {
				return n.Content[i+1]
			}
		}
		return nil
	}
	if root.Kind != yaml.MappingNode && root.Kind != 0 {
		return nil, nil, false
	}
	return keys(child(root, "providers")), keys(child(child(root, "routing"), "pure_inference_surface_providers")), true
}

// legacyLocalProbeRefusal returns an error when the harness's legacy
// local-LLM probe (detectLocalLLMTarget with no configured endpoint) must
// not dial its target: providers.yaml is unparseable and declares hidden
// providers, a broken overlay turned local probing off, or a routable: false
// entry (kept, dropped or disabled) dials that server. With no hidden entry
// the probe runs exactly as before.
func legacyLocalProbeRefusal(cfg *Config) error {
	if cfg == nil {
		return nil
	}
	pcfg, err := loadProvidersConfig(cfg)
	if errors.Is(err, ErrProvidersConfigUnsafe) {
		return fmt.Errorf("local llm probe refused: %w", err)
	}
	if err != nil {
		return nil
	}
	if pcfg.localUntrusted {
		return errors.New("local llm probe refused: providers.local.yaml does not parse and may hide a local server")
	}
	target := resolveLocalLLMEndpoint("")
	for _, c := range pcfg.hiddenClaims {
		if mayShareServer(target, c) {
			return fmt.Errorf("local llm probe refused: %s may be the server a provider with routable: false uses", target)
		}
	}
	return nil
}
