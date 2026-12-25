// router_hidden.go — providers.hidden.yaml: providers general routing never
// selects, reached only by an inference-only grant whose surface is mapped
// to one in routing.pure_inference_surface_providers.
//
// The hidden model is never critical for operations. Nothing in this file
// switches a general path off: auto-discovery, the no-config probe, the
// harness legacy probe and the autonomic cycle run exactly as they do
// without the file. The rules, in the order they are applied:
//
//   - routable and pure_inference_surface_providers are read only from
//     providers.hidden.yaml, next to providers.yaml. providers.yaml and
//     providers.local.yaml load exactly as before this feature, parse
//     failures included. An entry there that carries a routable key (found
//     as a YAML key, never by matching text) is kept as it is when the value
//     is the YAML boolean true (the key is ignored, with a warn log), and is
//     dropped with an error log telling the operator to move it to
//     providers.hidden.yaml for any other value.
//   - Every entry of providers.hidden.yaml must say routable: false and
//     declare an explicit loopback endpoint with a plainly written port. A
//     hidden entry that general routing could reach (by name, by a routing
//     reference, or because it may share a server with an address something
//     else dials) is dropped on its own, with an error log; everything else
//     loads. A dropped entry changes nothing else: a routing reference to it
//     (routing.default_local, process_state_routing, ...) is left as it is,
//     and resolves to nothing, exactly as a reference to an entry in no file.
//   - A surface mapped to a dropped, unknown, disabled or routable target
//     stays mapped with no target, so an inference-only request on it gets
//     503, whatever model it names, and is never served by anything else.
//   - A providers.hidden.yaml that does not load gives no hidden provider,
//     an error log and a doctor line. When the file still parses as YAML
//     (a type error, an unknown key, a duplicate key, more than one
//     document), the surfaces its routing.pure_inference_surface_providers
//     lists are recovered from the node tree (every occurrence of each key,
//     merge keys followed) and held at 503. When it does not (a syntax
//     error, an unreadable file, a directory, a dangling symlink), or the
//     recovery meets anything it cannot read without guessing, the mapping
//     is lost (in full or in part): a surface not recovered routes as an
//     unmapped inference-only surface until the file is fixed.
//
// With no providers.hidden.yaml and no routable key anywhere, nothing in
// this file changes the loaded config.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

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
// that carry a routable key, each with whether its value is the YAML boolean
// true, and whether routing has a pure_inference_surface_providers key. Only
// real mapping keys count: comments, values and model names never do. Data
// that is not YAML gives nothing (its loader already treats it as before).
func misplacedHiddenKeys(data []byte) (routable map[string]bool, surfaceMap bool) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, false
	}
	root := yamlMappingChild(&doc, "")
	for _, kv := range yamlMappingPairs(yamlMappingChild(root, "providers")) {
		if v := yamlMappingChild(kv[1], "routable"); v != nil {
			if routable == nil {
				routable = map[string]bool{}
			}
			routable[kv[0].Value] = yamlPlainBool(v, true)
		}
	}
	return routable, yamlMappingChild(yamlMappingChild(root, "routing"), "pure_inference_surface_providers") != nil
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

const misplacedRoutableReason = "routable: false (or any value but true) is honoured only in providers.hidden.yaml; move the entry there"

// logIgnoredRoutableTrue logs, once, that routable: true in file is ignored:
// every entry there is routable already, so the entry loads as on main.
func logIgnoredRoutableTrue(file, name string) {
	logHiddenOnce("routabletrue\x00"+file+"\x00"+name, func() {
		slog.Warn("router: routable: true is ignored here (every entry of this file is routable); the entry loads as it is",
			"file", file, "name", name)
	})
}

// dropMisplacedHiddenKeys handles the routable keys of the parsed
// providers.yaml (data): an entry whose routable value is the YAML boolean
// true is kept as it is, and any other entry carrying the key is dropped.
// It returns the dropped names. A pure_inference_surface_providers key there
// is ignored (it is never decoded) with an error log.
func dropMisplacedHiddenKeys(pcfg *ProvidersConfig, data []byte, file string) map[string]bool {
	keys, surfaceMap := misplacedHiddenKeys(data)
	logMisplacedSurfaceMap(file, surfaceMap)
	out := map[string]bool{}
	for _, n := range sortedKeys(keys) {
		if keys[n] {
			logIgnoredRoutableTrue(file, n)
			continue
		}
		delete(pcfg.Providers, n)
		recordDrop(pcfg, file, n, misplacedRoutableReason)
		out[n] = true
	}
	return out
}

// dropMisplacedOverlayKeys removes from the parsed providers.local.yaml
// (local, from data) each entry whose routable value is not the YAML
// boolean true, and each entry for a name dropped from providers.yaml
// (baseDropped), before it is merged. The base entry an overlay entry would
// have changed stays as it is. An overlay entry saying routable: true merges
// as on main.
func dropMisplacedOverlayKeys(pcfg, local *ProvidersConfig, data []byte, baseDropped map[string]bool) {
	const file = "providers.local.yaml"
	keys, surfaceMap := misplacedHiddenKeys(data)
	logMisplacedSurfaceMap(file, surfaceMap)
	for _, n := range sortedKeys(keys) {
		if keys[n] {
			logIgnoredRoutableTrue(file, n)
			continue
		}
		delete(local.Providers, n)
		recordDrop(pcfg, file, n, misplacedRoutableReason)
	}
	for _, n := range sortedKeys(baseDropped) {
		if _, ok := local.Providers[n]; ok {
			delete(local.Providers, n)
			recordDrop(pcfg, file, n, "providers.yaml's entry of this name was dropped (routable: false belongs in providers.hidden.yaml), so the overlay entry is not merged")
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
	// For a file that does not load: reserved lists the surfaces of
	// routing.pure_inference_surface_providers recovered from the YAML node
	// tree (held at 503), and mappingLost is true when some or all of that
	// mapping could not be read.
	reserved    []string
	mappingLost bool
}

// loadHiddenConfig reads providers.hidden.yaml next to providers.yaml. A
// missing file gives the zero value: nothing hidden, nothing mapped. A path
// that exists (Lstat) but does not read, such as a directory or a dangling
// symlink, is a file that does not load.
func loadHiddenConfig(cfg *Config) hiddenConfig {
	var hc hiddenConfig
	if cfg == nil || cfg.CogDir == "" {
		return hc
	}
	hc.path = filepath.Join(cfg.CogDir, "config", providersHiddenFileName)
	if _, err := os.Lstat(hc.path); err != nil {
		if !os.IsNotExist(err) {
			hc.present, hc.err, hc.mappingLost = true, err, true
		}
		return hc
	}
	hc.present = true
	data, err := os.ReadFile(hc.path)
	if err != nil {
		if os.IsNotExist(err) {
			err = fmt.Errorf("%s is a symlink to nothing: %w", hc.path, err)
		}
		hc.err, hc.mappingLost = err, true
		return hc
	}
	var f hiddenFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		hc.err = err
	} else if err == nil {
		var extra yaml.Node
		switch err := dec.Decode(&extra); {
		case err == nil:
			hc.err = errors.New("more than one YAML document; providers.hidden.yaml must hold exactly one")
		case !errors.Is(err, io.EOF):
			hc.err = err
		}
	}
	if hc.err != nil {
		hc.reserved, hc.mappingLost = recoverHiddenSurfaces(data)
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
		if !yamlPlainBool(&e.Routable, false) {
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

// recoverHiddenSurfaces reads the surfaces of
// routing.pure_inference_surface_providers from every YAML document of data
// that parses as a node tree. It reads every occurrence of routing and of
// pure_inference_surface_providers (a key written twice is a decode error,
// but each copy may name surfaces) and follows merge keys (<<) into the
// mappings they merge. lost is true when anything it meets cannot be read
// without guessing: a document that does not parse, a routing or
// pure_inference_surface_providers value that is not a mapping, a merge key
// whose value is not a mapping or a list of mappings, a mapping that merges
// itself, merges nested past maxYAMLMergeDepth, more work than
// maxYAMLMergePairs and maxYAMLMergeNodes allow (one budget for the whole
// file), or a surface key that is not a plain scalar. The surfaces it did
// read are held either way.
func recoverHiddenSurfaces(data []byte) (surfaces []string, lost bool) {
	seen := map[string]bool{}
	budget := newYAMLMergeBudget()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			lost = true
			break
		}
		root := yamlMappingChild(&doc, "")
		if root == nil || root.Kind != yaml.MappingNode {
			continue
		}
		routings, ok := yamlMergedValues(root, "routing", budget)
		lost = lost || !ok
		for _, rt := range routings {
			if yamlIsNull(rt) {
				continue
			}
			if rt.Kind != yaml.MappingNode {
				lost = true
				continue
			}
			maps, ok := yamlMergedValues(rt, "pure_inference_surface_providers", budget)
			lost = lost || !ok
			for _, m := range maps {
				if yamlIsNull(m) {
					continue
				}
				if m.Kind != yaml.MappingNode {
					lost = true
					continue
				}
				pairs, ok := yamlMergedPairs(m, budget)
				lost = lost || !ok
				for _, kv := range pairs {
					if kv[0].Kind != yaml.ScalarNode {
						lost = true
						continue
					}
					s := strings.TrimSpace(kv[0].Value)
					if s == "" || seen[s] {
						continue
					}
					seen[s] = true
					surfaces = append(surfaces, s)
				}
			}
		}
	}
	sort.Strings(surfaces)
	return surfaces, lost
}

// maxYAMLMergeDepth bounds how deep yamlMergedPairs follows merge keys:
// merges nested deeper are unreadable.
const maxYAMLMergeDepth = 16

// maxYAMLMergePairs and maxYAMLMergeNodes bound the total work of one
// recovery (recoverHiddenSurfaces): every pair yamlMergedPairs lists and
// every mapping it visits (each merge target, skipped or not) spends one
// unit, and a recovery that runs out is unreadable past that point. With the
// cycle check and expand-once rule they keep a small broken file from
// costing more than a linear walk of it.
const (
	maxYAMLMergePairs = 10000
	maxYAMLMergeNodes = 10000
)

// yamlMergeBudget is the work left to one recovery.
type yamlMergeBudget struct {
	pairs, nodes int
}

func newYAMLMergeBudget() *yamlMergeBudget {
	return &yamlMergeBudget{pairs: maxYAMLMergePairs, nodes: maxYAMLMergeNodes}
}

// yamlMergedPairs lists every key/value pair of mapping n, duplicates
// included, with the pairs of each mapping a merge key (<<) brings in
// appended in place of the merge key. Key aliases are followed. A mapping
// merged more than once in one walk is expanded only the first time (its
// pairs are listed already). ok is false when a merge key's value is not a
// mapping or a list of mappings, when a mapping merges itself (directly or
// through others), when merges nest past maxYAMLMergeDepth, or when b runs
// out; the pairs listed before that are returned.
func yamlMergedPairs(n *yaml.Node, b *yamlMergeBudget) (pairs [][2]*yaml.Node, ok bool) {
	ok = true
	spent := false // b ran out: stop listing anything more
	onPath := map[*yaml.Node]bool{}
	expanded := map[*yaml.Node]bool{}
	var walk func(m *yaml.Node, depth int)
	walk = func(m *yaml.Node, depth int) {
		if spent {
			return
		}
		if b.nodes <= 0 {
			ok, spent = false, true
			return
		}
		b.nodes--
		if depth > maxYAMLMergeDepth || onPath[m] {
			ok = false
			return
		}
		if expanded[m] {
			return
		}
		expanded[m] = true
		onPath[m] = true
		defer delete(onPath, m)
		for _, kv := range yamlMappingPairs(m) {
			if spent {
				return
			}
			k := yamlDeref(kv[0])
			if k == nil {
				ok = false
				continue
			}
			if k.Kind != yaml.ScalarNode || k.ShortTag() != "!!merge" {
				if b.pairs <= 0 {
					ok, spent = false, true
					return
				}
				b.pairs--
				pairs = append(pairs, [2]*yaml.Node{k, kv[1]})
				continue
			}
			v := kv[1]
			switch {
			case v != nil && v.Kind == yaml.MappingNode:
				walk(v, depth+1)
			case v != nil && v.Kind == yaml.SequenceNode:
				for _, item := range v.Content {
					if item = yamlDeref(item); item == nil || item.Kind != yaml.MappingNode {
						ok = false
						continue
					}
					walk(item, depth+1)
				}
			default:
				ok = false
			}
		}
	}
	walk(yamlDeref(n), 0)
	return pairs, ok
}

// yamlMergedValues returns the value of every occurrence of key in mapping
// n, merged mappings included (yamlMergedPairs, spending b). A key with no
// value gives a null node.
func yamlMergedValues(n *yaml.Node, key string, b *yamlMergeBudget) (vals []*yaml.Node, ok bool) {
	pairs, ok := yamlMergedPairs(n, b)
	for _, kv := range pairs {
		if kv[0].Kind == yaml.ScalarNode && kv[0].Value == key {
			v := kv[1]
			if v == nil {
				v = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null"}
			}
			vals = append(vals, v)
		}
	}
	return vals, ok
}

// yamlIsNull reports whether n is a YAML null.
func yamlIsNull(n *yaml.Node) bool {
	return n == nil || (n.Kind == yaml.ScalarNode && n.ShortTag() == "!!null")
}

// yamlPlainBool reports whether n is the YAML boolean want: not a string,
// not null, not absent.
func yamlPlainBool(n *yaml.Node, want bool) bool {
	if n == nil || n.Kind != yaml.ScalarNode || n.ShortTag() != "!!bool" {
		return false
	}
	var b bool
	return n.Decode(&b) == nil && b == want
}

// applyHiddenConfig adds the entries and mapping of hc to pcfg and applies
// the rules in this file's header. With no file it does nothing.
func applyHiddenConfig(cfg *Config, pcfg *ProvidersConfig, hc hiddenConfig) {
	if !hc.present {
		return
	}
	if hc.err != nil {
		pcfg.hiddenBroken = hc.err.Error()
		pcfg.hiddenMappingLost = hc.mappingLost
		pcfg.hiddenReserved = append([]string(nil), hc.reserved...)
		if len(hc.reserved) > 0 {
			pcfg.Routing.PureInferenceSurfaceProviders = make(map[string]string, len(hc.reserved))
			for _, s := range hc.reserved {
				pcfg.Routing.PureInferenceSurfaceProviders[s] = ""
			}
		}
		logHiddenOnce("broken\x00"+hc.path+"\x00"+hc.err.Error(), func() {
			slog.Error("router: providers.hidden.yaml does not load; no hidden provider is active, and discovery and probing run as without the file",
				"path", hc.path, "err", hc.err, "surfaces_held_at_503", hc.reserved, "mapping_lost", hc.mappingLost)
		})
		return
	}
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

// probeAddr is an address something other than a hidden provider dials or
// serves, and what does.
type probeAddr struct {
	endpoint, source string
}

// localProbeEndpoints lists every address something other than a
// configured provider dials or serves by default or from config: the
// openai-compat default and COGOS_LLM_ENDPOINT (also the harness legacy
// probe target, detectLocalLLMTarget), auto-discovery
// (openaiCompatWellKnownEndpoints), the no-config probe
// (probeLocalBackend), the ollama default (also OllamaEmbed's default),
// pi's default backend, ollama_embed_endpoint, mod3_url, the kernel's own
// listen port, the Stage UI listeners and their Python Stage upstream
// (stageUIProbeEndpoints), and the agent-side endpoints agentProbeEndpoints
// reads.
func localProbeEndpoints(cfg *Config, pcfg ProvidersConfig) []probeAddr {
	eps := []probeAddr{
		{openaiCompatDefaultEndpoint, "the openai-compat default"},
		{resolveLocalLLMEndpoint(""), "COGOS_LLM_ENDPOINT (or its default) and the harness legacy probe"},
		{ollamaDefaultEndpoint, "the ollama default"},
		{defaultPiBackendURL, "pi's default backend"},
	}
	for _, ep := range openaiCompatWellKnownEndpoints {
		eps = append(eps, probeAddr{ep.endpoint, "auto-discovery (" + ep.name + ")"})
	}
	for _, c := range localBackendProbeCandidates {
		eps = append(eps, probeAddr{c.endpoint, "the no-config probe (" + c.name + ")"})
	}
	if cfg != nil {
		for _, ep := range []probeAddr{{cfg.OllamaEmbedEndpoint, "ollama_embed_endpoint"}, {cfg.Mod3URL, "mod3_url"}} {
			if strings.TrimSpace(ep.endpoint) != "" {
				eps = append(eps, ep)
			}
		}
		if cfg.Port > 0 && cfg.Port <= 65535 {
			eps = append(eps, probeAddr{fmt.Sprintf("http://127.0.0.1:%d", cfg.Port), "the kernel's own listener"})
		}
		eps = append(eps, stageUIProbeEndpoints(cfg)...)
	}
	return append(eps, agentProbeEndpoints(cfg, pcfg)...)
}

// stageUIProbeEndpoints lists the Stage UI listener addresses (stage_ui.addr
// and each stage_ui_listeners entry's addr) and the Python Stage upstream
// each of them proxies to (stage_ui.upstream; empty is
// DefaultStageUIUpstream, which is listed even with no listener configured,
// since the Python Stage runs on its own). An upstream of none is skipped.
func stageUIProbeEndpoints(cfg *Config) []probeAddr {
	var eps []probeAddr
	add := func(label string, sc StageUIConfig) {
		if ep := listenAddrEndpoint(sc.Addr); ep != "" {
			eps = append(eps, probeAddr{ep, label + " listener"})
		}
		if isStageUIUpstreamNone(sc.Upstream) {
			return
		}
		if target, _, err := resolveStageUIUpstream(sc.Upstream); err == nil && target != nil {
			if ep := settingEndpoint(target.String()); ep != "" {
				eps = append(eps, probeAddr{ep, label + " upstream (the Python Stage)"})
			}
		}
	}
	add("stage_ui", cfg.StageUI)
	for _, l := range cfg.StageUIListeners {
		if l.DecodeErr != nil {
			continue
		}
		add("stage_ui_listeners."+l.Name, l.StageUI)
	}
	return eps
}

// listenAddrEndpoint is a listen address (host:port, :port, [v6]:port) as an
// http endpoint to compare: an empty host listens on every interface, so it
// is written 0.0.0.0. It is "" when addr has no port.
func listenAddrEndpoint(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if strings.Contains(addr, "://") {
		return settingEndpoint(addr)
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		return ""
	}
	if host == "" {
		host = "0.0.0.0"
	}
	return settingEndpoint("http://" + net.JoinHostPort(host, port))
}

// agentConfigHome is the home directory agent-side config is read from
// (Hermes profiles, stage.env files); a variable so a test can point it at a
// temporary directory.
var agentConfigHome = func() string {
	h, _ := os.UserHomeDir()
	return h
}

// maxAgentConfigBytes caps each agent-side config file read for the address
// comparison (readAgentConfig).
const maxAgentConfigBytes = 1 << 20

// readAgentConfig reads an agent-side config file for the address
// comparison. Only a regular file (after symlinks) of at most
// maxAgentConfigBytes is read; it is opened without blocking where the
// platform allows (contentOpenFlags) and read through a limit, so a FIFO, a
// device, a directory or an oversized file is skipped (with a warning, once
// per path) instead of hanging or exhausting memory. A skipped file is an
// unknown, read as giving no address, like a missing one.
func readAgentConfig(path string) ([]byte, error) {
	skip := func(why string) ([]byte, error) {
		logHiddenOnce("agentconfig\x00"+path+"\x00"+why, func() {
			slog.Warn("router: agent config skipped for the hidden-provider address comparison; its addresses are unknown",
				"file", path, "reason", why)
		})
		return nil, fmt.Errorf("%s: %s", path, why)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return skip("not a regular file")
	}
	if fi.Size() > maxAgentConfigBytes {
		return skip(fmt.Sprintf("larger than %d bytes", maxAgentConfigBytes))
	}
	f, err := os.OpenFile(path, contentOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if fi, err = f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return skip("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxAgentConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxAgentConfigBytes {
		return skip(fmt.Sprintf("larger than %d bytes", maxAgentConfigBytes))
	}
	return data, nil
}

// agentProbeEndpoints lists the endpoints agent-side config dials, read
// without side effects (bounded reads of regular files, readAgentConfig; no
// helper is run): Hermes profile base_urls and stage.env values (the same
// files doctor's placement check scans), cogdoc_review's ollama_endpoint in
// .cog/hooks/hook-config.yaml, every address in the Codex CLI's config.toml
// (codexConfigBaseURLs), the
// env.ANTHROPIC_BASE_URL of Claude Code's settings files
// (claudeSettingsBaseURLs), and the baseUrl pi's own registry
// (agent/models.json) gives the backend of each routable pi provider.
// Values that are not http(s) endpoints are left out.
func agentProbeEndpoints(cfg *Config, pcfg ProvidersConfig) []probeAddr {
	var eps []probeAddr
	add := func(raw, source string) {
		if ep := settingEndpoint(raw); ep != "" {
			eps = append(eps, probeAddr{ep, source})
		}
	}
	home := agentConfigHome()
	for _, p := range loadHermesProfilesWith(home, readAgentConfig) {
		add(p.ModelBaseURL, "model.base_url in "+p.label())
		pn := make([]string, 0, len(p.Providers))
		for n := range p.Providers {
			pn = append(pn, n)
		}
		sort.Strings(pn)
		for _, n := range pn {
			add(p.Providers[n].BaseURL, "providers."+n+".base_url in "+p.label())
		}
	}
	for _, f := range stageEnvFiles(home) {
		raw, err := readAgentConfig(f)
		if err != nil {
			continue
		}
		kv := parseDotenvMap(string(raw))
		keys := make([]string, 0, len(kv))
		for k := range kv {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			add(kv[k], k+" in "+f)
		}
	}
	if cfg != nil && cfg.WorkspaceRoot != "" {
		if data, err := readAgentConfig(filepath.Join(cfg.WorkspaceRoot, ".cog", "hooks", "hook-config.yaml")); err == nil {
			var hk struct {
				CogdocReview struct {
					OllamaEndpoint string `yaml:"ollama_endpoint"`
				} `yaml:"cogdoc_review"`
			}
			if yaml.Unmarshal(data, &hk) == nil {
				add(hk.CogdocReview.OllamaEndpoint, "cogdoc_review.ollama_endpoint in .cog/hooks/hook-config.yaml")
			}
		}
	}
	for _, u := range codexConfigBaseURLs() {
		add(u.value, u.source)
	}
	ws := ""
	if cfg != nil {
		ws = cfg.WorkspaceRoot
	}
	for _, u := range claudeSettingsBaseURLs(ws) {
		add(u.value, u.source)
	}
	names := make([]string, 0, len(pcfg.Providers))
	for n := range pcfg.Providers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		pc := pcfg.Providers[n]
		if providerTypeOf(n, pc) != "pi" || !pc.IsRoutable() || !pc.IsEnabled() {
			continue
		}
		backend := defaultLocalPiProvider
		if v, ok := pc.Options["provider"].(string); ok {
			backend = v
		}
		if u := piRegistryBaseURL(backend); u != "" {
			add(u, fmt.Sprintf("pi's registry entry %q, the backend of provider %q", backend, n))
		}
	}
	return eps
}

// configValue is one value read from an agent's config file, and where.
type configValue struct {
	value, source string
}

// codexURLRe and codexHostPortRe find every http(s) URL and every bare
// host:port in a file's text, wherever it is (any key, a comment, a
// multi-line string). tomlEscapeRe and tomlLineContRe are the TOML escapes
// (\uXXXX, \UXXXXXXXX, \xHH) and the line-ending backslash of multi-line
// basic strings, which can spell an address in pieces.
var (
	codexURLRe      = regexp.MustCompile("(?i)https?://[^\\s\"'<>\\\\`]+")
	codexHostPortRe = regexp.MustCompile(`(?i)(?:\[[0-9a-f:.]+\]|[a-z0-9](?:[a-z0-9.-]*[a-z0-9])?):[0-9]{1,5}\b`)
	tomlEscapeRe    = regexp.MustCompile(`\\(?:u[0-9A-Fa-f]{4}|U[0-9A-Fa-f]{8}|x[0-9A-Fa-f]{2})`)
	tomlLineContRe  = regexp.MustCompile(`\\[ \t]*\r?\n\s*`)
)

// tomlUnescape decodes the escapes and line-ending backslashes of text, as
// a TOML basic string would. It is applied to the whole file, literal
// strings and comments included: a decode where TOML would not decode can
// only add addresses.
func tomlUnescape(text string) string {
	text = tomlLineContRe.ReplaceAllString(text, "")
	return tomlEscapeRe.ReplaceAllStringFunc(text, func(m string) string {
		v, err := strconv.ParseUint(m[2:], 16, 32)
		if err != nil || !utf8.ValidRune(rune(v)) {
			return m
		}
		return string(rune(v))
	})
}

// addressesInText lists, once each, every http(s) URL in text as
// scheme://host[:port] (its path, query and any user info left out: only
// the server is compared) and every bare host:port.
func addressesInText(text string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(v string) {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	for _, m := range codexURLRe.FindAllString(text, -1) {
		i := strings.Index(m, "://")
		auth := m[i+3:]
		if j := strings.IndexAny(auth, "/?#"); j >= 0 {
			auth = auth[:j]
		}
		if j := strings.LastIndex(auth, "@"); j >= 0 {
			auth = auth[j+1:]
		}
		trim := ",;)]}"
		if strings.HasPrefix(auth, "[") {
			trim = ",;)}"
		}
		add(strings.ToLower(m[:i]) + "://" + strings.TrimRight(auth, trim))
	}
	for _, m := range codexHostPortRe.FindAllString(text, -1) {
		add(m)
	}
	return out
}

// codexConfigBaseURLs lists the addresses in $CODEX_HOME/config.toml
// (~/.codex/config.toml with no CODEX_HOME; codexHomeDir), which a routable
// codex provider's CLI dials for its [model_providers.*] entries. It does
// not parse TOML: it takes every http(s) URL and bare host:port anywhere in
// the file, before and after decoding escapes (addressesInText), so a
// base_url in any TOML form is compared; an address that is not a base_url
// can only drop more hidden entries. A missing, unreadable or skipped file
// (readAgentConfig) gives none.
func codexConfigBaseURLs() []configValue {
	dir := codexHomeDir()
	if dir == "" {
		return nil
	}
	path := filepath.Join(dir, "config.toml")
	data, err := readAgentConfig(path)
	if err != nil {
		return nil
	}
	var out []configValue
	for _, v := range addressesInText(string(data) + "\n" + tomlUnescape(string(data))) {
		out = append(out, configValue{v, "an address in " + path})
	}
	return out
}

// claudeSettingsBaseURLs reads env.ANTHROPIC_BASE_URL from Claude Code's
// settings files: settings.json in its config directory (claudeConfigDir)
// and, under workspaceRoot, .claude/settings.json and
// .claude/settings.local.json. A routable claude-code provider's CLI dials
// that URL. Missing, unparseable or skipped files (readAgentConfig) give
// none.
func claudeSettingsBaseURLs(workspaceRoot string) []configValue {
	files := []string{filepath.Join(claudeConfigDir(), "settings.json")}
	if workspaceRoot != "" {
		files = append(files,
			filepath.Join(workspaceRoot, ".claude", "settings.json"),
			filepath.Join(workspaceRoot, ".claude", "settings.local.json"))
	}
	var out []configValue
	for _, f := range dedupeStrings(files) {
		data, err := readAgentConfig(f)
		if err != nil {
			continue
		}
		var st struct {
			Env map[string]any `json:"env"`
		}
		if json.Unmarshal(data, &st) != nil {
			continue
		}
		if v, ok := st.Env["ANTHROPIC_BASE_URL"].(string); ok {
			out = append(out, configValue{v, "env.ANTHROPIC_BASE_URL in " + f})
		}
	}
	return out
}

// piRegistryBaseURL returns the base URL pi's own registry
// ($PI_HOME/agent/models.json) gives provider, or "" when the file, the
// entry or the field is missing.
func piRegistryBaseURL(provider string) string {
	home, err := piHomeDir()
	if err != nil {
		return ""
	}
	data, err := readAgentConfig(filepath.Join(home, "agent", "models.json"))
	if err != nil {
		return ""
	}
	var reg struct {
		Providers map[string]map[string]any `json:"providers"`
	}
	if json.Unmarshal(data, &reg) != nil {
		return ""
	}
	for _, k := range []string{"baseUrl", "baseURL", "base_url"} {
		if v, ok := reg.Providers[provider][k].(string); ok && strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// settingEndpoint is raw (a config or env value) as an http(s) endpoint to
// compare, or "": a URL as written, or a bare host:port read as http.
func settingEndpoint(raw string) string {
	v := strings.TrimSpace(strings.Trim(strings.TrimSpace(raw), `"'`))
	if v == "" {
		return ""
	}
	if !strings.Contains(v, "://") {
		if hostOfSetting(v) == "" || !strings.Contains(v, ":") {
			return ""
		}
		v = "http://" + v
	}
	if _, ok := parseDialKey(v); !ok {
		return ""
	}
	return v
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
func hiddenRefusal(cfg *Config, pcfg ProvidersConfig, name string, probes []probeAddr) string {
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
		if mayShareServer(ep, probe.endpoint) {
			return fmt.Sprintf("endpoint %s may be the server at %s, which %s dials%s; that server may be reached by general routing, so give the hidden model its own port",
				ep, probe.endpoint, probe.source, namedHostNote(probe.endpoint))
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
				return fmt.Sprintf("endpoint %s may be the server routable provider %q uses (%s%s); that server may be reached by general routing, so give the hidden model its own port",
					ep, n, oep, namedHostNote(oep))
			}
		}
	}
	return ""
}

// namedHostNote explains a match on a host name: a named host, even one on
// another machine, may resolve to this one, so it counts as this machine.
func namedHostNote(endpoint string) string {
	if k, ok := parseDialKey(endpoint); ok && k.named {
		return fmt.Sprintf("; %s is a host name, which may resolve to this machine, so the same port there counts as the same server", k.host)
	}
	return ""
}

// sanitizeHiddenProviders drops every hidden entry hiddenRefusal refuses
// and checks the mapping. It leaves routing references alone.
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
	probes := localProbeEndpoints(cfg, *pcfg)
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
	// A routing reference to a dropped entry stays as it is: the name is
	// no longer in the config, so general routing treats it exactly as a
	// reference to an entry that is in no file (main's behaviour; for
	// routing.default_local that is 503 on an unmapped inference-only
	// surface). A kept hidden entry is never referenced (hiddenRefusal).
	validateSurfaceMappings(pcfg)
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

// ── a non-inference-only grant on a mapped surface ──────────────────────────

// maxWarnedGrants bounds warnedGrantSet: past it the oldest grant id is
// forgotten (and may be logged again).
const maxWarnedGrants = 256

// warnedGrantSet is the bounded set of grant ids noteNonPureMappedGrant has
// logged, oldest first.
type warnedGrantSet struct {
	mu    sync.Mutex
	seen  map[string]struct{}
	order []string
}

// add records id and reports whether it was new.
func (w *warnedGrantSet) add(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, dup := w.seen[id]; dup {
		return false
	}
	if w.seen == nil {
		w.seen = map[string]struct{}{}
	}
	if len(w.order) >= maxWarnedGrants {
		delete(w.seen, w.order[0])
		w.order = append(w.order[:0:0], w.order[1:]...)
	}
	w.seen[id] = struct{}{}
	w.order = append(w.order, id)
	return true
}

// ids lists the remembered grant ids, oldest first.
func (w *warnedGrantSet) ids() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.order...)
}

// noteNonPureMappedGrant logs at warn, once per grant id (of the last
// maxWarnedGrants), a request whose grant is on a mapped surface but is not
// inference-only (a write, node-root or seat grant). It routes generally, as
// it would without the mapping; the hidden provider is not used.
func (r *SimpleRouter) noteNonPureMappedGrant(ctx context.Context) {
	g, ok := grantFromContext(ctx)
	if !ok || isPureInferenceContext(ctx) {
		return
	}
	r.mu.RLock()
	_, mapped := r.cfg.PureInferenceSurfaceProviders[g.Surface]
	r.mu.RUnlock()
	if !mapped || !r.warnedGrants.add(g.GrantID) {
		return
	}
	slog.Warn("router: a grant on a surface mapped in providers.hidden.yaml is not inference-only, so it routes generally and never reaches the hidden provider",
		"surface", g.Surface, "grant_id", g.GrantID)
}
