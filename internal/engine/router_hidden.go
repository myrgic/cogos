// router_hidden.go — providers.hidden.yaml: providers general routing never
// selects, reached only by an inference-only grant whose surface is mapped
// to one in routing.pure_inference_surface_providers.
//
// The rules, in the order they are applied:
//
//   - routable and pure_inference_surface_providers are read only from
//     providers.hidden.yaml, next to providers.yaml. providers.yaml and
//     providers.local.yaml load exactly as before this feature, parse
//     failures included; the one difference is that an entry there that
//     carries a routable key (found as a YAML key, never by matching text)
//     is dropped with an error telling the operator to move it.
//   - Every entry of providers.hidden.yaml must say routable: false and
//     declare an explicit loopback endpoint with a plainly written port. A
//     hidden entry that general routing could reach (by name, by a routing
//     reference, or because it may share a server some other path dials) is
//     dropped on its own, with an error log; everything else loads.
//   - A surface mapped to a dropped, unknown, disabled or routable target
//     stays mapped with no target, so an inference-only request on it gets
//     503 and is never served by anything else.
//   - The endpoints every hidden entry would dial (kept, dropped or
//     disabled) are claimed: auto-discovery registers no provider there, and
//     the harness legacy probe treats a claimed target as a server that does
//     not answer. Configured providers are never blocked by a claim.
//   - A providers.hidden.yaml that does not load gives no hidden provider and
//     no mapping. The hidden servers' addresses are then unknown, so local
//     auto-discovery (which only adds providers nobody configured) is off;
//     configured providers, the harness and the autonomic cycle keep working.
//
// With no providers.hidden.yaml and no routable key anywhere, nothing in
// this file changes the loaded config.
package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// providersHiddenFileName is the only file routable and
// pure_inference_surface_providers are read from.
const providersHiddenFileName = "providers.hidden.yaml"

// ollamaDefaultEndpoint is where an ollama provider with no endpoint dials
// (NewOllamaProvider), where probeLocalBackend looks for Ollama, and where
// OllamaEmbed dials with no ollama_embed_endpoint.
const ollamaDefaultEndpoint = "http://localhost:11434"

// mlxSupervisedDefaultPort is the port an mlx-supervised provider launches
// mlx_lm.server on, and health-checks, when its endpoint names no port
// (NewMLXSupervisedProvider).
const mlxSupervisedDefaultPort = 1235

// hiddenProviderTypes are the provider types a hidden entry may have: plain
// model servers on an HTTP endpoint. Agentic CLIs and cloud types are not
// on-device, so a mapped surface could never use them, and mlx-supervised
// registers a reconciler that keeps its model loaded and reports it in
// kernel health.
var hiddenProviderTypes = map[string]bool{
	"openai-compat": true, "openai": true, "lmstudio": true, "vllm": true, "llamacpp": true, "ollama": true,
}

// droppedEntry is one provider entry load dropped.
type droppedEntry struct {
	file, name, reason string
}

// hiddenLogged dedupes the load-time log lines of this file: config is
// loaded on many paths (router, harness dispatch, doctor), and each drop is
// logged once per process.
var hiddenLogged sync.Map

func logHiddenOnce(key string, log func()) {
	if _, dup := hiddenLogged.LoadOrStore(key, struct{}{}); !dup {
		log()
	}
}

// recordDrop notes that load dropped the entry name of file.
func recordDrop(pcfg *ProvidersConfig, file, name, reason string) {
	pcfg.dropped = append(pcfg.dropped, droppedEntry{file: file, name: name, reason: reason})
	logHiddenOnce("drop\x00"+file+"\x00"+name+"\x00"+reason, func() {
		slog.Error("router: dropped a provider entry at load; the rest of the config loads",
			"file", file, "name", name, "reason", reason)
	})
}

// droppedReason is why load dropped name from file, or "".
func (pcfg ProvidersConfig) droppedReason(file, name string) string {
	for _, d := range pcfg.dropped {
		if d.file == file && d.name == name {
			return d.reason
		}
	}
	return ""
}

// wasDropped reports whether load dropped an entry called name, from any file.
func (pcfg ProvidersConfig) wasDropped(name string) (reason string, dropped bool) {
	for _, d := range pcfg.dropped {
		if d.name == name {
			return d.file + ": " + d.reason, true
		}
	}
	return "", false
}

// ── routable keys outside providers.hidden.yaml ─────────────────────────────

// misplacedHiddenKeys reads data as YAML and returns the providers entries
// that carry a routable key, and whether routing has a
// pure_inference_surface_providers key. Only real mapping keys count:
// comments, values and model names never do. Data that is not YAML gives
// nothing (its loader already treats it as before).
func misplacedHiddenKeys(data []byte) (names []string, surfaceMap bool) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, false
	}
	root := yamlMappingChild(&doc, "")
	for _, kv := range yamlMappingPairs(yamlMappingChild(root, "providers")) {
		if yamlMappingChild(kv[1], "routable") != nil {
			names = append(names, kv[0].Value)
		}
	}
	sort.Strings(names)
	return names, yamlMappingChild(yamlMappingChild(root, "routing"), "pure_inference_surface_providers") != nil
}

// yamlDeref follows a document node to its root and an alias to its target.
func yamlDeref(n *yaml.Node) *yaml.Node {
	for n != nil {
		switch {
		case n.Kind == yaml.DocumentNode && len(n.Content) > 0:
			n = n.Content[0]
		case n.Kind == yaml.AliasNode:
			n = n.Alias
		default:
			return n
		}
	}
	return nil
}

// yamlMappingPairs lists the key/value pairs of a mapping node.
func yamlMappingPairs(n *yaml.Node) [][2]*yaml.Node {
	n = yamlDeref(n)
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	out := make([][2]*yaml.Node, 0, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content); i += 2 {
		out = append(out, [2]*yaml.Node{n.Content[i], yamlDeref(n.Content[i+1])})
	}
	return out
}

// yamlMappingChild returns the value under key in mapping n (n itself, past
// any document or alias node, when key is ""), or nil when there is no such
// key.
func yamlMappingChild(n *yaml.Node, key string) *yaml.Node {
	if key == "" {
		return yamlDeref(n)
	}
	for _, kv := range yamlMappingPairs(n) {
		if kv[0].Value == key {
			if kv[1] == nil {
				return &yaml.Node{}
			}
			return kv[1]
		}
	}
	return nil
}

const misplacedRoutableReason = "it carries a routable key, which only providers.hidden.yaml honours; move the entry there"

// dropMisplacedHiddenKeys drops each entry of the parsed providers.yaml
// (data) that carries a routable key, claims the endpoints it would dial,
// and returns the dropped names. A pure_inference_surface_providers key
// there is ignored (it is never decoded) with an error log.
func dropMisplacedHiddenKeys(pcfg *ProvidersConfig, data []byte, file string) map[string]bool {
	names, surfaceMap := misplacedHiddenKeys(data)
	logMisplacedSurfaceMap(file, surfaceMap)
	out := map[string]bool{}
	for _, n := range names {
		if pc, ok := pcfg.Providers[n]; ok {
			pcfg.hiddenClaims = append(pcfg.hiddenClaims, providerDialEndpoints(n, pc)...)
			delete(pcfg.Providers, n)
		}
		recordDrop(pcfg, file, n, misplacedRoutableReason)
		out[n] = true
	}
	return out
}

// dropMisplacedOverlayKeys removes from the parsed providers.local.yaml
// (local, from data) each entry that carries a routable key, and each entry
// for a name dropped from providers.yaml (baseDropped), before it is merged.
// The base entry an overlay entry would have changed stays as it is.
func dropMisplacedOverlayKeys(pcfg, local *ProvidersConfig, data []byte, baseDropped map[string]bool) {
	const file = "providers.local.yaml"
	names, surfaceMap := misplacedHiddenKeys(data)
	logMisplacedSurfaceMap(file, surfaceMap)
	for _, n := range names {
		if oc, ok := local.Providers[n]; ok {
			pc := oc
			if base, ok := pcfg.Providers[n]; ok {
				pc = mergeProviderConfig(base, oc)
			}
			pcfg.hiddenClaims = append(pcfg.hiddenClaims, providerDialEndpoints(n, pc)...)
			delete(local.Providers, n)
		}
		recordDrop(pcfg, file, n, misplacedRoutableReason)
	}
	dropped := make([]string, 0, len(baseDropped))
	for n := range baseDropped {
		dropped = append(dropped, n)
	}
	sort.Strings(dropped)
	for _, n := range dropped {
		if _, ok := local.Providers[n]; ok {
			delete(local.Providers, n)
			recordDrop(pcfg, file, n, "providers.yaml's entry of this name was dropped (it carries a routable key), so the overlay entry is not merged")
		}
	}
}

func logMisplacedSurfaceMap(file string, present bool) {
	if !present {
		return
	}
	logHiddenOnce("surfacemap\x00"+file, func() {
		slog.Error("router: routing.pure_inference_surface_providers is ignored here; only providers.hidden.yaml honours it, move it there", "file", file)
	})
}

// ── providers.hidden.yaml ───────────────────────────────────────────────────

// hiddenFile is the shape of providers.hidden.yaml. Unknown keys are an
// error, so a typo never loads half an entry.
type hiddenFile struct {
	Providers map[string]hiddenFileEntry `yaml:"providers"`
	Routing   struct {
		PureInferenceSurfaceProviders map[string]string `yaml:"pure_inference_surface_providers"`
	} `yaml:"routing"`
}

type hiddenFileEntry struct {
	ProviderConfig `yaml:",inline"`
	// Routable must be the YAML boolean false. Any other value, or none, is
	// an error that drops the entry.
	Routable yaml.Node `yaml:"routable"`
}

// hiddenConfig is providers.hidden.yaml as loaded.
type hiddenConfig struct {
	path    string
	present bool
	err     error // the file exists and does not load
	names   []string
	entries map[string]ProviderConfig // Routable set to false
	// rejected maps an entry whose routable value is not plainly false to why.
	rejected map[string]string
	mapping  map[string]string
	// claims are the endpoints every entry would dial: kept, rejected or
	// disabled.
	claims []string
}

// loadHiddenConfig reads providers.hidden.yaml next to providers.yaml. A
// missing file gives the zero value: nothing hidden, nothing mapped.
func loadHiddenConfig(cfg *Config) hiddenConfig {
	var hc hiddenConfig
	if cfg == nil || cfg.CogDir == "" {
		return hc
	}
	hc.path = filepath.Join(cfg.CogDir, "config", providersHiddenFileName)
	data, err := os.ReadFile(hc.path)
	if err != nil {
		if !os.IsNotExist(err) {
			hc.present, hc.err = true, err
		}
		return hc
	}
	hc.present = true
	var f hiddenFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		hc.err = err
		return hc
	}
	hc.entries = map[string]ProviderConfig{}
	hc.rejected = map[string]string{}
	for name := range f.Providers {
		hc.names = append(hc.names, name)
	}
	sort.Strings(hc.names)
	for _, name := range hc.names {
		e := f.Providers[name]
		pc := e.ProviderConfig
		hc.claims = append(hc.claims, providerDialEndpoints(name, pc)...)
		if !yamlPlainFalse(&e.Routable) {
			hc.rejected[name] = "an entry of providers.hidden.yaml must say routable: false (the YAML boolean)"
			continue
		}
		no := false
		pc.Routable = &no
		hc.entries[name] = pc
	}
	hc.mapping = f.Routing.PureInferenceSurfaceProviders
	return hc
}

// yamlPlainFalse reports whether n is the YAML boolean false: not a string,
// not null, not absent.
func yamlPlainFalse(n *yaml.Node) bool {
	if n == nil || n.Kind != yaml.ScalarNode || n.ShortTag() != "!!bool" {
		return false
	}
	var b bool
	return n.Decode(&b) == nil && !b
}

// skipsDiscovery reports whether auto-discovery must leave endpoint alone:
// an entry of the file may dial it, or the file does not load and so any
// local address may be a hidden server.
func (hc hiddenConfig) skipsDiscovery(endpoint string) bool {
	return hc.err != nil || claimsInclude(hc.claims, endpoint)
}

// applyHiddenConfig adds the entries and mapping of hc to pcfg and applies
// the rules in this file's header. With no file it does nothing.
func applyHiddenConfig(cfg *Config, pcfg *ProvidersConfig, hc hiddenConfig) {
	if !hc.present {
		return
	}
	if hc.err != nil {
		pcfg.hiddenBroken = hc.err.Error()
		logHiddenOnce("broken\x00"+hc.path+"\x00"+hc.err.Error(), func() {
			slog.Error("router: providers.hidden.yaml does not load; no hidden provider and no mapping are active, and local auto-discovery is off until it is fixed",
				"path", hc.path, "err", hc.err)
		})
		return
	}
	pcfg.hiddenClaims = append(pcfg.hiddenClaims, hc.claims...)
	for _, name := range hc.names {
		if why, bad := hc.rejected[name]; bad {
			recordDrop(pcfg, providersHiddenFileName, name, why)
			continue
		}
		_, taken := pcfg.Providers[name]
		if _, dropped := pcfg.wasDropped(name); taken || dropped {
			recordDrop(pcfg, providersHiddenFileName, name, "the name is used in providers.yaml or providers.local.yaml; rename the hidden entry")
			continue
		}
		if pcfg.Providers == nil {
			pcfg.Providers = map[string]ProviderConfig{}
		}
		pcfg.Providers[name] = hc.entries[name]
	}
	if len(hc.mapping) > 0 {
		pcfg.Routing.PureInferenceSurfaceProviders = make(map[string]string, len(hc.mapping))
		for s, t := range hc.mapping {
			pcfg.Routing.PureInferenceSurfaceProviders[s] = t
		}
	}
	sanitizeHiddenProviders(cfg, pcfg)
}

// ── which server an endpoint reaches ────────────────────────────────────────

// providerDialEndpoint is the base URL the provider built from pc dials,
// resolved the same way the constructors resolve it: the openai-compat
// family and mlx-supervised through resolveLocalLLMEndpoint
// (COGOS_LLM_ENDPOINT, then :1234), ollama to :11434. It is "" for a type
// that dials no endpoint of its own (a CLI, or a cloud type left to its
// built-in URL).
func providerDialEndpoint(name string, pc ProviderConfig) string {
	switch providerTypeOf(name, pc) {
	case "openai-compat", "openai", "lmstudio", "vllm", "llamacpp", mlxSupervisedType:
		return resolveLocalLLMEndpoint(pc.Endpoint)
	case "ollama":
		if strings.TrimSpace(pc.Endpoint) == "" {
			return ollamaDefaultEndpoint
		}
	}
	return normalizeLocalLLMEndpoint(pc.Endpoint)
}

// providerDialEndpoints is every address the provider built from pc dials
// or serves: its dial endpoint and, for mlx-supervised, the 127.0.0.1 port
// it launches mlx_lm.server on and health-checks (1235 when the endpoint
// names no port).
func providerDialEndpoints(name string, pc ProviderConfig) []string {
	var out []string
	if ep := providerDialEndpoint(name, pc); ep != "" {
		out = append(out, ep)
	}
	if providerTypeOf(name, pc) == mlxSupervisedType {
		out = append(out, fmt.Sprintf("http://127.0.0.1:%d", extractPort(pc.Endpoint, mlxSupervisedDefaultPort)))
	}
	return out
}

func providerTypeOf(name string, pc ProviderConfig) string {
	if pc.Type == "" {
		return name
	}
	return pc.Type
}

// localProbeEndpoints lists every address something other than a
// configured provider dials by default or from config.yaml: the
// openai-compat default and COGOS_LLM_ENDPOINT (also the harness legacy
// probe target, detectLocalLLMTarget), auto-discovery
// (openaiCompatWellKnownEndpoints), the no-config probe
// (probeLocalBackend), the ollama default (also OllamaEmbed's default),
// pi's default backend, ollama_embed_endpoint and mod3_url.
func localProbeEndpoints(cfg *Config) []string {
	eps := []string{openaiCompatDefaultEndpoint, resolveLocalLLMEndpoint(""), ollamaDefaultEndpoint, defaultPiBackendURL}
	for _, ep := range openaiCompatWellKnownEndpoints {
		eps = append(eps, ep.endpoint)
	}
	for _, c := range localBackendProbeCandidates {
		eps = append(eps, c.endpoint)
	}
	if cfg != nil {
		for _, ep := range []string{cfg.OllamaEmbedEndpoint, cfg.Mod3URL} {
			if strings.TrimSpace(ep) != "" {
				eps = append(eps, ep)
			}
		}
	}
	return eps
}

// dialKey is a parsed endpoint for comparing which server two endpoints
// reach. port is the number the dialer uses ("01234" dials 1234); plain is
// false when the port is not written as that number. local is true when the
// host is this machine: localhost, a loopback or unspecified address
// (0.0.0.0, ::), or an address on one of this machine's interfaces. named
// is true for any other host name, which may also resolve to this machine.
type dialKey struct {
	host  string
	port  int
	plain bool
	local bool
	named bool
}

func parseDialKey(raw string) (dialKey, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return dialKey{}, false
	}
	k := dialKey{host: strings.ToLower(u.Hostname()), plain: true}
	switch ps := u.Port(); ps {
	case "":
		k.port = 80
		if u.Scheme == "https" {
			k.port = 443
		}
	default:
		n, err := strconv.Atoi(ps)
		if err != nil || n < 1 || n > 65535 {
			return dialKey{}, false
		}
		k.port, k.plain = n, strconv.Itoa(n) == ps
	}
	if ip := net.ParseIP(k.host); ip != nil {
		k.local = ip.IsLoopback() || ip.IsUnspecified() || isOwnInterfaceIP(ip)
	} else {
		k.local = k.host == "localhost"
		k.named = !k.local
	}
	return k, true
}

// interfaceAddrs is net.InterfaceAddrs; a variable so a test can give this
// machine an address it does not have.
var interfaceAddrs = net.InterfaceAddrs

// isOwnInterfaceIP reports whether ip is assigned to an interface of this
// machine (a server bound to 0.0.0.0 answers on it and on loopback alike).
func isOwnInterfaceIP(ip net.IP) bool {
	addrs, err := interfaceAddrs()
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
// the other a host name that may resolve to it. Ports compare as numbers.
// Unparseable endpoints never match.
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

// claimsInclude reports whether endpoint may share a server with a claim.
func claimsInclude(claims []string, endpoint string) bool {
	for _, c := range claims {
		if mayShareServer(endpoint, c) {
			return true
		}
	}
	return false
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

// ── load-time checks on the hidden entries ──────────────────────────────────

// dropHidden removes the hidden entry name from pcfg and records why.
func dropHidden(pcfg *ProvidersConfig, name, reason string) {
	delete(pcfg.Providers, name)
	recordDrop(pcfg, providersHiddenFileName, name, reason)
}

// hiddenRefusal returns why the hidden entry name cannot be kept, or ""
// when it can.
func hiddenRefusal(cfg *Config, pcfg ProvidersConfig, name string, probes []string) string {
	pc := pcfg.Providers[name]
	t := providerTypeOf(name, pc)
	if !hiddenProviderTypes[t] {
		return fmt.Sprintf("type %q cannot be hidden (allowed: an openai-compat family type or ollama)", t)
	}
	if strings.TrimSpace(pc.Endpoint) == "" {
		return "a hidden entry must declare an explicit endpoint"
	}
	if !strictLoopback(pc.Endpoint) {
		return fmt.Sprintf("endpoint %s is not on localhost or a loopback address", pc.Endpoint)
	}
	k, ok := parseDialKey(pc.Endpoint)
	if !ok {
		return fmt.Sprintf("endpoint %s has no valid port", pc.Endpoint)
	}
	if !k.plain {
		return fmt.Sprintf("endpoint %s: write the port as a plain number (%d)", pc.Endpoint, k.port)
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
			return fmt.Sprintf("endpoint %s may be the server at %s, which a default, a probe or auto-discovery dials; give it its own port", ep, probe)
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
		for _, oep := range providerDialEndpoints(n, opc) {
			if mayShareServer(ep, oep) {
				return fmt.Sprintf("endpoint %s may be the server routable provider %q uses (%s); give it its own server", ep, n, oep)
			}
		}
	}
	return ""
}

// sanitizeHiddenProviders drops every hidden entry hiddenRefusal refuses,
// scrubs routing references to hidden names, and checks the mapping.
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
	probes := localProbeEndpoints(cfg)
	refusals := map[string]string{}
	for _, name := range hidden {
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
// (all hidden entries, kept or dropped), so routing never names a provider
// it does not hold. A reference already caused the entry's drop.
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

// validateSurfaceMappings trims each surface key and target. It refuses,
// with a warning, a mapping whose surface is empty after trimming (removed:
// no inference-only grant should match it), and clears the target of a
// surface listed twice after trimming or whose target is empty, unknown,
// dropped, disabled or routable: that surface stays reserved and answers
// 503.
func validateSurfaceMappings(pcfg *ProvidersConfig) {
	m := pcfg.Routing.PureInferenceSurfaceProviders
	if len(m) == 0 {
		return
	}
	raw := make([]string, 0, len(m))
	for s := range m {
		raw = append(raw, s)
	}
	sort.Strings(raw)
	seen := map[string]int{}
	for _, s := range raw {
		seen[strings.TrimSpace(s)]++
	}
	out := make(map[string]string, len(m))
	for _, rs := range raw {
		s, target := strings.TrimSpace(rs), strings.TrimSpace(m[rs])
		if s == "" {
			logHiddenOnce("emptysurface\x00"+target, func() {
				slog.Warn("router: refused a pure_inference_surface_providers entry with an empty surface", "target", target)
			})
			continue
		}
		why := ""
		pc, ok := pcfg.Providers[target]
		switch {
		case seen[s] > 1:
			why = "the surface is listed more than once"
		case target == "":
			why = "no target"
		case pcfg.droppedReason(providersHiddenFileName, target) != "":
			why = "target was dropped: " + pcfg.droppedReason(providersHiddenFileName, target)
		case !ok:
			why = "target is not an entry of providers.hidden.yaml"
		case !pc.IsEnabled():
			why = "target is disabled"
		case pc.IsRoutable():
			why = "target is routable; only an entry of providers.hidden.yaml may be mapped"
		}
		if why != "" {
			logHiddenOnce("map\x00"+s+"\x00"+target+"\x00"+why, func() {
				slog.Warn("router: refused a pure_inference_surface_providers target; the surface answers 503", "surface", s, "target", target, "reason", why)
			})
			target = ""
		}
		out[s] = target
	}
	pcfg.Routing.PureInferenceSurfaceProviders = out
}

// ── the harness legacy probe ────────────────────────────────────────────────

// errHiddenClaimed is the probe error the harness legacy probe reports for
// a target providers.hidden.yaml may use: it is not dialled, exactly as if
// nothing answered there.
var errHiddenClaimed = errors.New("not probed: providers.hidden.yaml may use this address")

// hiddenClaimsFor returns the claimed endpoints for cfg: those of the
// loaded config, or of providers.hidden.yaml alone when providers.yaml does
// not load. A broken hidden file claims nothing here, so the legacy probe
// works as before.
func hiddenClaimsFor(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	if pcfg, err := loadProvidersConfig(cfg); err == nil {
		return pcfg.hiddenClaims
	}
	if hc := loadHiddenConfig(cfg); hc.err == nil {
		return hc.claims
	}
	return nil
}

// legacyProbeGuard holds, once per harness controller, the claims the
// legacy local-LLM probe checks its target against, so the autonomic cycle
// does not reload config every cycle.
type legacyProbeGuard struct {
	once   sync.Once
	claims []string
}

// detectLegacyTarget is detectLocalLLMTarget(ctx, "") for the harness
// legacy path (Path 3 and the autonomic cycle). A target that may be a
// server providers.hidden.yaml uses is not dialled and gets the same
// result as a target where no local LLM answers.
func (g *legacyProbeGuard) detectLegacyTarget(ctx context.Context, cfg *Config) (LocalLLMTarget, error) {
	g.once.Do(func() { g.claims = hiddenClaimsFor(cfg) })
	target := resolveLocalLLMEndpoint("")
	claimed := claimsInclude(g.claims, target)
	if claimed {
		logHiddenOnce("legacy\x00"+target, func() {
			slog.Warn("harness: the legacy local-LLM probe target may be a server providers.hidden.yaml uses; treating it as unreachable", "target", target)
		})
	}
	return detectLocalLLMTargetUnless(ctx, "", claimed)
}

// ── a non-inference-only grant on a mapped surface ──────────────────────────

// noteNonPureMappedGrant logs at warn, once per grant id, a request whose
// grant is on a mapped surface but is not inference-only (a write,
// node-root or seat grant). It routes generally, as it would without the
// mapping; the hidden provider is not used.
func (r *SimpleRouter) noteNonPureMappedGrant(ctx context.Context) {
	g, ok := grantFromContext(ctx)
	if !ok || isPureInferenceContext(ctx) {
		return
	}
	r.mu.RLock()
	_, mapped := r.cfg.PureInferenceSurfaceProviders[g.Surface]
	r.mu.RUnlock()
	if !mapped {
		return
	}
	if _, dup := r.warnedGrants.LoadOrStore(g.GrantID, struct{}{}); dup {
		return
	}
	slog.Warn("router: a grant on a surface mapped in providers.hidden.yaml is not inference-only, so it routes generally and never reaches the hidden provider",
		"surface", g.Surface, "grant_id", g.GrantID)
}
