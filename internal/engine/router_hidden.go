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
//     declare an explicit loopback endpoint with a plainly written port,
//     no user info, query or fragment, and no path but /v1. A hidden entry
//     that general routing could reach (by name, by a routing reference, or
//     because it may share a server with an address something else dials)
//     is dropped on its own, with an error log; everything else loads. A
//     dropped entry changes nothing else: a routing reference to it
//     (routing.default_local, process_state_routing, ...) is left as it is,
//     and resolves to nothing, exactly as a reference to an entry in no file.
//   - A surface mapped to a dropped, unknown, disabled or routable target
//     stays mapped with no target, so an inference-only request on it gets
//     503, whatever model it names, and is never served by anything else.
//   - A providers.hidden.yaml that does not load gives no hidden provider,
//     an error log and a doctor line. When the file still parses as YAML
//     (a type error, an unknown key, a duplicate key, more than one
//     document, or a shape the strict decode is not run on:
//     hiddenFileShapeError), the surfaces its
//     routing.pure_inference_surface_providers lists are recovered from the
//     node tree (every occurrence of each key, merge keys followed, in
//     bounded work) and held at 503. When it does not (a syntax error, an
//     unreadable file, a file that is not regular or is larger than
//     maxHiddenFileBytes, a dangling symlink, a %TAG directive, which is
//     refused from the raw bytes and never parsed), or the recovery meets
//     anything it cannot read without guessing, the mapping
//     is lost (in full or in part): a surface not recovered routes as an
//     unmapped inference-only surface until the file is fixed.
//
// With no providers.hidden.yaml and no routable key anywhere, nothing in
// this file changes the loaded config.
package engine

import (
	"bytes"
	"context"
	"encoding/binary"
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
	"sync/atomic"
	"unicode/utf16"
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
// reason is cut to maxHiddenErrorBytes (boundedHiddenText) before it is
// stored, logged or used as the log-once key, so a long value a reason
// quotes (a type, a host) costs one short line however often it is met.
func recordDrop(pcfg *ProvidersConfig, file, name, reason string) {
	reason = boundedHiddenText(reason)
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
// that exists (Lstat) but is not read is a file that does not load: a
// dangling symlink, anything but a regular file (a directory, a FIFO, a
// device; opened without blocking, readRegularFileBounded), or a file larger
// than maxHiddenFileBytes.
func loadHiddenConfig(cfg *Config) hiddenConfig {
	var hc hiddenConfig
	if cfg == nil || cfg.CogDir == "" {
		return hc
	}
	hc.path = filepath.Join(cfg.CogDir, "config", providersHiddenFileName)
	if _, err := os.Lstat(hc.path); err != nil {
		if !os.IsNotExist(err) {
			hc.present, hc.err, hc.mappingLost = true, boundedHiddenError(err), true
		}
		return hc
	}
	hc.present = true
	data, skip, err := readRegularFileBounded(hc.path, maxHiddenFileBytes)
	switch {
	case err != nil && os.IsNotExist(err):
		err = fmt.Errorf("%s is a symlink to nothing: %w", hc.path, err)
	case skip != "":
		err = fmt.Errorf("%s: %s", hc.path, skip)
	}
	if err != nil {
		hc.err, hc.mappingLost = boundedHiddenError(err), true
		return hc
	}
	// yaml.v3 writes a %TAG directive's prefix into the tag of every node
	// that uses its handle while it parses, before any budget below can see
	// the node tree (a 120 KB prefix used 20 000 times in a 256 KiB file is
	// gigabytes). No hidden file needs one, so a file with a %TAG directive
	// is refused from its raw bytes, and neither the shape check nor the
	// surface recovery parses it: its mapping is lost.
	if line := hiddenTagDirectiveLine(data); line > 0 {
		hc.err = fmt.Errorf("line %d: a %%TAG directive; providers.hidden.yaml takes none", line)
		hc.mappingLost = true
		return hc
	}
	// The strict decode below is linear only for a file of modest shape
	// (yaml.v3 checks a mapping's keys for duplicates pairwise, and again
	// for each alias of it, and writes an unknown key in full into an error
	// for each alias of its mapping), so a file of another shape is refused
	// first, from its node tree. Its surfaces are still recovered (bounded),
	// and the error text is cut to maxHiddenErrorBytes.
	if err := hiddenFileShapeError(data); err != nil {
		hc.err = boundedHiddenError(err)
		hc.reserved, hc.mappingLost = recoverHiddenSurfaces(data)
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
		hc.err = boundedHiddenError(hc.err)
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

// maxHiddenFileBytes caps the size of providers.hidden.yaml: a larger file
// (or one that is not a regular file) is not read, and does not load.
const maxHiddenFileBytes = 256 << 10

// maxHiddenErrorBytes caps the text of the error a providers.hidden.yaml
// that does not load reports (boundedHiddenError): the doctor line, the log
// line and its once-key carry at most this much of it.
const maxHiddenErrorBytes = 1 << 10

// hiddenErrorTruncated marks an error text boundedHiddenError cut short.
const hiddenErrorTruncated = " … (truncated)"

// boundedHiddenError is err with its text cut to at most
// maxHiddenErrorBytes (boundedHiddenText), so a decode error that repeats a
// key, or lists one error per entry, stays one short report however the
// file is written. Its text is built once, here.
func boundedHiddenError(err error) error {
	msg := err.Error()
	if len(msg) <= maxHiddenErrorBytes {
		return err
	}
	return errors.New(boundedHiddenText(msg))
}

// boundedHiddenText is msg cut to at most maxHiddenErrorBytes, at a rune
// boundary and ending with hiddenErrorTruncated when cut: the most of an
// error or a drop reason this file stores, logs or uses as a log-once key.
func boundedHiddenText(msg string) string {
	if len(msg) <= maxHiddenErrorBytes {
		return msg
	}
	cut := maxHiddenErrorBytes - len(hiddenErrorTruncated)
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return msg[:cut] + hiddenErrorTruncated
}

// maxHiddenMappingKeys, maxHiddenKeyBytes, maxHiddenFileNodes and
// maxHiddenFileTextBytes bound the shape of a providers.hidden.yaml the
// strict decode reads (hiddenFileShapeError): no mapping has more than
// maxHiddenMappingKeys keys, no scalar key (an alias key counted as the
// scalar it names) is longer than maxHiddenKeyBytes, the node tree, with
// each alias counted as the size of what it names, has at most
// maxHiddenFileNodes nodes, and its text (every key, value and explicit
// tag, each alias counted as the text of what it names) is at most
// maxHiddenFileTextBytes. A hidden file is a handful of entries with short
// names and one surface map, far inside all four. The key cap and the text
// budget keep the strict decode's error text, and the drop reasons, linear:
// yaml.v3 writes an unknown key or a node's tag in full into one error each
// time an alias of it is decoded, and a drop reason quotes an entry's type
// or host once for each name an alias gives the entry.
const (
	maxHiddenMappingKeys   = 512
	maxHiddenKeyBytes      = 1 << 10
	maxHiddenFileNodes     = 10000
	maxHiddenFileTextBytes = maxHiddenFileBytes
)

// hiddenFileShapeError reads data as YAML node trees (linear, no duplicate
// check) and returns why the strict decode should not run on it, or nil:
// a document that does not parse, a mapping with more than
// maxHiddenMappingKeys keys, a scalar key longer than maxHiddenKeyBytes, a
// mapping with a key written twice (the same kind and text, as yaml.v3
// compares them), an alias that contains itself, more than
// maxHiddenFileNodes nodes with aliases expanded, or more than
// maxHiddenFileTextBytes of keys, values and explicit tags with aliases
// expanded (an implicit tag is yaml.v3's short name of a core type, a few
// bytes a node, and the node cap bounds those). A file of at most
// maxHiddenFileBytes with no alias is inside the text budget: no node's
// text is longer than the source it is read from, but for a few
// double-quoted escapes. The budget is measured on the parsed tree, so it
// does not bound what yaml.v3 does while parsing: a %TAG directive's prefix
// is written into every tag that uses it then, and a file with one is
// refused before this runs (hiddenTagDirectiveLine). Each of these is a file
// that does not load. The strict decode refuses a duplicate key too (with
// one error for every pair of copies) everywhere but inside a routable
// value, which it decodes into a yaml.Node without that check; there this
// check is stricter, and refuses the whole file rather than one entry.
func hiddenFileShapeError(data []byte) error {
	type state struct {
		size, text int
		busy       bool
	}
	sizes := map[*yaml.Node]*state{}
	var shapeErr error
	// size returns the nodes n stands for and the bytes of their text
	// (keys, values and explicit tags), aliases expanded, each capped just
	// past its limit (maxHiddenFileNodes, maxHiddenFileTextBytes). Each node
	// is examined once (memoized).
	var size func(n *yaml.Node) (int, int)
	size = func(n *yaml.Node) (int, int) {
		if n == nil || shapeErr != nil {
			return 0, 0
		}
		if st, ok := sizes[n]; ok {
			if st.busy {
				shapeErr = fmt.Errorf("line %d: an alias contains itself", n.Line)
				return 0, 0
			}
			return st.size, st.text
		}
		st := &state{busy: true}
		sizes[n] = st
		total, text := 1, 0
		if n.Kind == yaml.AliasNode {
			total, text = size(n.Alias)
		} else {
			text = len(n.Value)
			if n.Style&yaml.TaggedStyle != 0 {
				text += len(n.Tag)
			}
			if n.Kind == yaml.MappingNode {
				if keys := len(n.Content) / 2; keys > maxHiddenMappingKeys {
					shapeErr = fmt.Errorf("line %d: a mapping has %d keys (at most %d)", n.Line, keys, maxHiddenMappingKeys)
					return 0, 0
				}
				type key struct {
					kind  yaml.Kind
					value string
				}
				first := make(map[key]int, len(n.Content)/2)
				for i := 0; i+1 < len(n.Content); i += 2 {
					k := n.Content[i]
					if kd := yamlDeref(k); kd != nil && kd.Kind == yaml.ScalarNode && len(kd.Value) > maxHiddenKeyBytes {
						shapeErr = fmt.Errorf("line %d: a mapping key is %d bytes long (at most %d)", k.Line, len(kd.Value), maxHiddenKeyBytes)
						return 0, 0
					}
					if line, dup := first[key{k.Kind, k.Value}]; dup {
						shapeErr = fmt.Errorf("line %d: mapping key %q already defined at line %d", k.Line, k.Value, line)
						return 0, 0
					}
					first[key{k.Kind, k.Value}] = k.Line
				}
			}
			for _, c := range n.Content {
				cn, ct := size(c)
				total += cn
				text += ct
				if total > maxHiddenFileNodes || text > maxHiddenFileTextBytes {
					break
				}
			}
		}
		if total > maxHiddenFileNodes {
			total = maxHiddenFileNodes + 1
		}
		if text > maxHiddenFileTextBytes {
			text = maxHiddenFileTextBytes + 1
		}
		st.size, st.text, st.busy = total, text, false
		return total, text
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	nodes, text := 0, 0
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		dn, dt := size(&doc)
		nodes += dn
		text += dt
		if shapeErr != nil {
			return shapeErr
		}
		if nodes > maxHiddenFileNodes {
			return fmt.Errorf("more than %d YAML nodes (aliases expanded); providers.hidden.yaml holds a few entries and one surface map", maxHiddenFileNodes)
		}
		if text > maxHiddenFileTextBytes {
			return fmt.Errorf("more than %d bytes of keys, values and tags (aliases expanded); providers.hidden.yaml holds a few entries and one surface map", maxHiddenFileTextBytes)
		}
	}
}

// hiddenTagDirectiveLine returns the line (from 1) of the first %TAG
// directive in data, or 0 when there is none. It reads the raw bytes, with
// no YAML parse, and errs toward finding one: a line counts when it starts
// (after a byte order mark) with %TAG, and every line after it up to a
// document start (---), or to the end of the file, is blank, a comment or
// another directive (a line starting with %), which is where a directive
// stands and the only place yaml.v3 reads one. A %TAG elsewhere (inside a
// value, or a line of a quoted value that runs over several lines and does
// not end there) is text, not a directive. Lines end at every break yaml.v3
// reads (LF, CR, CRLF, NEL, LS, PS), and a file with a UTF-16 byte order
// mark, which yaml.v3 decodes, is read as UTF-16.
func hiddenTagDirectiveLine(data []byte) int {
	lines := yamlSourceLines(yamlSourceText(data))
	// One pass from the end: reach is true when the lines after the one
	// being read, up to a document start or the end, are all blank,
	// comments or directives.
	found, reach := 0, true
	for j := len(lines) - 1; j >= 0; j-- {
		l := strings.TrimPrefix(lines[j], "\ufeff")
		switch rest := strings.TrimLeft(l, " \t"); {
		case strings.HasPrefix(l, "%"):
			if reach && strings.HasPrefix(l, "%TAG") {
				found = j + 1
			}
		case rest == "" || rest[0] == '#':
		case strings.HasPrefix(l, "---") && (len(l) == 3 || l[3] == ' ' || l[3] == '\t'):
			reach = true
		default:
			reach = false
		}
	}
	return found
}

// yamlSourceText is data as text, decoded from UTF-16 when it starts with
// a UTF-16 byte order mark (as yaml.v3 decodes it), and as is otherwise.
func yamlSourceText(data []byte) string {
	var order binary.ByteOrder
	switch {
	case bytes.HasPrefix(data, []byte{0xff, 0xfe}):
		order = binary.LittleEndian
	case bytes.HasPrefix(data, []byte{0xfe, 0xff}):
		order = binary.BigEndian
	default:
		return string(data)
	}
	units := make([]uint16, 0, len(data)/2)
	for i := 2; i+1 < len(data); i += 2 {
		units = append(units, order.Uint16(data[i:]))
	}
	return string(utf16.Decode(units))
}

// yamlSourceLines is text split into lines at every line break yaml.v3
// reads: LF, CR, CRLF, NEL (U+0085), LS (U+2028) and PS (U+2029).
func yamlSourceLines(text string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(text); {
		r, n := utf8.DecodeRuneInString(text[i:])
		switch r {
		case '\n', '\u0085', '\u2028', '\u2029':
			lines = append(lines, text[start:i])
			start = i + n
		case '\r':
			lines = append(lines, text[start:i])
			if strings.HasPrefix(text[i+n:], "\n") {
				n++
			}
			start = i + n
		}
		i += n
	}
	return append(lines, text[start:])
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
// read are held either way. A file with a %TAG directive is not parsed:
// nothing is read, and lost is true.
func recoverHiddenSurfaces(data []byte) (surfaces []string, lost bool) {
	return recoverHiddenSurfacesWith(data, newYAMLMergeBudget())
}

// recoverHiddenSurfacesWith is recoverHiddenSurfaces spending budget, so a
// test can read the work it did (yamlMergeBudget.steps).
func recoverHiddenSurfacesWith(data []byte, budget *yamlMergeBudget) (surfaces []string, lost bool) {
	// A file with a %TAG directive is not parsed at all: yaml.v3 expands its
	// prefix into every tag while parsing (hiddenTagDirectiveLine).
	if hiddenTagDirectiveLine(data) > 0 {
		return nil, true
	}
	seen := map[string]bool{}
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
// recovery (recoverHiddenSurfaces), whatever the file holds: every pair
// yamlMergedPairs lists spends a pair unit, and every merge target it meets
// spends a node unit, whether a mapping it visits (expanded or skipped), a
// value that is not a mapping, an item of a merged list that is not a
// mapping, or an empty merged list. A recovery that runs out is unreadable
// past that point. So one recovery does at most about maxYAMLMergePairs +
// maxYAMLMergeNodes steps of work, however often the file aliases a long
// list or mapping.
const (
	maxYAMLMergePairs = 10000
	maxYAMLMergeNodes = 10000
)

// yamlMergeBudget is the work left to one recovery. steps and calls count
// the work done, whether or not it spent a unit: steps is every walk of a
// mapping and every turn of yamlMergedPairs' loops, and calls is every call
// of yamlMergedPairs. They are read only by tests, which check that steps
// stays within a small multiple of the budget, however the file is built.
type yamlMergeBudget struct {
	pairs, nodes int
	steps, calls int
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
	b.calls++
	spent := false // b ran out: stop listing anything more
	onPath := map[*yaml.Node]bool{}
	expanded := map[*yaml.Node]bool{}
	var walk func(m *yaml.Node, depth int)
	// spend charges one node unit and reports whether one was left.
	spend := func() bool {
		if b.nodes <= 0 {
			ok, spent = false, true
			return false
		}
		b.nodes--
		return true
	}
	walk = func(m *yaml.Node, depth int) {
		b.steps++
		if m == nil || m.Kind != yaml.MappingNode || spent || !spend() {
			return
		}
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
		// m.Content is read in place (no copy), so a walk the budget stops
		// at its first pair costs one step, not the size of m.
		for i := 0; i+1 < len(m.Content); i += 2 {
			b.steps++
			if spent {
				return
			}
			kv := [2]*yaml.Node{m.Content[i], yamlDeref(m.Content[i+1])}
			k := yamlDeref(kv[0])
			if k == nil {
				ok = false
				if !spend() {
					return
				}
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
				if len(v.Content) == 0 && !spend() {
					return
				}
				for _, item := range v.Content {
					b.steps++
					if spent {
						return
					}
					if item = yamlDeref(item); item == nil || item.Kind != yaml.MappingNode {
						// walk charges a mapping item; anything else is
						// charged here, so an aliased long list costs its
						// length once per budget, not once per merge.
						ok = false
						if !spend() {
							return
						}
						continue
					}
					walk(item, depth+1)
				}
			default:
				ok = false
				if !spend() {
					return
				}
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
// serves, and what does. shown, when set, is what a drop reason prints in
// place of endpoint (a bare host:port read from a config value or a file's
// text, whose host may be any word there: bareShown). key is endpoint
// parsed, set once per sanitize pass (sanitizeHiddenProviders); it is what
// is compared.
type probeAddr struct {
	endpoint, source, shown string
	key                     dialKey
	keyOK                   bool
}

// display is the address as a drop reason prints it: shown, or only the
// server of endpoint (serverOnly), never its user info, path or query.
func (p probeAddr) display() string {
	if p.shown != "" {
		return p.shown
	}
	return serverOnly(p.endpoint)
}

// serverOnly is an endpoint as a drop reason, a log line or doctor prints
// it: scheme://host[:port], the server alone. User info, path, query and
// fragment are left out, since any of them may hold a credential (a proxy
// password, a ?token= or ?api_key= value). An endpoint that does not parse
// as a URL with a host is not printed at all.
func serverOnly(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "(an address that does not parse as a URL with a host)"
	}
	return strings.ToLower(u.Scheme) + "://" + u.Host
}

// urlInTextRe matches a URL written in a line of text, up to the first
// space or quote: the form net/http's errors quote the URL they dialed in.
var urlInTextRe = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>` + "`" + `]+`)

// serversOnlyInText is text with every URL in it shown as its server
// (serverOnly). A probe error repeats the URL it dialed, and net/http
// masks only a password in it, so the error a hidden entry's probe gives
// is printed this way.
func serversOnlyInText(text string) string {
	return urlInTextRe.ReplaceAllStringFunc(text, serverOnly)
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
		{endpoint: openaiCompatDefaultEndpoint, source: "the openai-compat default"},
		{endpoint: resolveLocalLLMEndpoint(""), source: "COGOS_LLM_ENDPOINT (or its default) and the harness legacy probe"},
		{endpoint: ollamaDefaultEndpoint, source: "the ollama default"},
		{endpoint: defaultPiBackendURL, source: "pi's default backend"},
	}
	for _, ep := range openaiCompatWellKnownEndpoints {
		eps = append(eps, probeAddr{endpoint: ep.endpoint, source: "auto-discovery (" + ep.name + ")"})
	}
	for _, c := range localBackendProbeCandidates {
		eps = append(eps, probeAddr{endpoint: c.endpoint, source: "the no-config probe (" + c.name + ")"})
	}
	if cfg != nil {
		for _, ep := range []probeAddr{{endpoint: cfg.OllamaEmbedEndpoint, source: "ollama_embed_endpoint"}, {endpoint: cfg.Mod3URL, source: "mod3_url"}} {
			if strings.TrimSpace(ep.endpoint) != "" {
				eps = append(eps, ep)
			}
		}
		if cfg.Port > 0 && cfg.Port <= 65535 {
			eps = append(eps, probeAddr{endpoint: fmt.Sprintf("http://127.0.0.1:%d", cfg.Port), source: "the kernel's own listener"})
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
			eps = append(eps, probeAddr{endpoint: ep, source: label + " listener"})
		}
		if isStageUIUpstreamNone(sc.Upstream) {
			return
		}
		if target, _, err := resolveStageUIUpstream(sc.Upstream); err == nil && target != nil {
			if ep := settingEndpoint(target.String()); ep != "" {
				eps = append(eps, probeAddr{endpoint: ep, source: label + " upstream (the Python Stage)"})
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

// maxAgentConfigTotalBytes caps the bytes one agent-config scan reads over
// every file together (agentScan), maxAgentAuthorityBytes the length of the
// server part (host and port, without any user info) of a value it parses
// as an endpoint (agentSettingAuthority), and maxAgentStageEnvFiles how many
// stage.env files it reads (planAgentScan). Real agent config is a few
// kilobytes in all, and no dialable host and port is a kilobyte long.
const (
	maxAgentConfigTotalBytes = 4 << 20
	maxAgentAuthorityBytes   = 1 << 10
	maxAgentStageEnvFiles    = 64
)

// readAgentConfig reads an agent-side config file for the address
// comparison: readAgentConfigUpTo with the whole per-file cap.
func readAgentConfig(path string) ([]byte, error) {
	data, _, err := readAgentConfigUpTo(path, maxAgentConfigBytes)
	return data, err
}

// readAgentConfigUpTo reads an agent-side config file for the address
// comparison, taking at most limit bytes (at most maxAgentConfigBytes).
// Only a regular file (after symlinks) of at most limit bytes is read; it is
// opened without blocking where the platform allows (contentOpenFlags) and
// read through an io.LimitReader of limit+1 bytes, so a FIFO, a device, a
// directory or a file over limit (by its size, or by what the read finds
// when it grew after the stat) is skipped (with a warning, once per path
// and reason) instead of hanging or exhausting memory. A file over limit
// but not over maxAgentConfigBytes is skipped as not fitting the scan's
// budget (agentScan). A file that exists but cannot be read (permission
// denied, say) is skipped with a warning too, naming the path and the fixed
// reason "unreadable" (never the error text); a missing file is skipped
// silently. A skipped file is an unknown, read as giving no address, like a
// missing one. read is the number of bytes taken from the file, kept or
// not: never more than limit+1.
func readAgentConfigUpTo(path string, limit int64) (data []byte, read int64, err error) {
	r, err := readRegularFileLimit(path, limit)
	var why string
	switch {
	case err != nil:
		if !errors.Is(err, os.ErrNotExist) {
			warnAgentConfigSkipped(path, "unreadable")
		}
		return nil, r.read, err
	case r.notRegular:
		why = "not a regular file"
	case r.statSize > maxAgentConfigBytes || (r.over && limit >= maxAgentConfigBytes):
		why = fmt.Sprintf("larger than %d bytes", maxAgentConfigBytes)
	case r.over:
		why = fmt.Sprintf("the scan reads at most %d bytes of agent config in all, and this file does not fit in what is left; it is not read", maxAgentConfigTotalBytes)
	default:
		return r.data, r.read, nil
	}
	warnAgentConfigSkipped(path, why)
	return nil, r.read, fmt.Errorf("%s: %s", path, why)
}

// warnAgentConfigSkipped logs, once per path and reason, that an agent-side
// config file gives no address to the comparison.
func warnAgentConfigSkipped(path, why string) {
	logHiddenOnce("agentconfig\x00"+path+"\x00"+why, func() {
		slog.Warn("router: agent config skipped for the hidden-provider address comparison; its addresses are unknown",
			"file", path, "reason", why)
	})
}

// maxAgentHermesProfiles, maxAgentYAMLMappingKeys and maxAgentYAMLNodes
// bound the agent-side YAML the comparison reads (Hermes profiles,
// hook-config.yaml). Such YAML is parsed into a node tree (linear) and
// walked with a work budget (yamlMergedPairs), never decoded into Go types:
// yaml.v3's typed decode checks every pair of a mapping's keys for
// duplicates, so a profile of short keys under the size cap took tens of
// seconds on every config load. A file with a mapping of more than
// maxAgentYAMLMappingKeys keys or more than maxAgentYAMLNodes nodes is
// skipped (no address, one warning), and at most maxAgentHermesProfiles
// profiles are read. A real profile holds a few providers and well under a
// thousand nodes.
const (
	maxAgentHermesProfiles  = 64
	maxAgentYAMLMappingKeys = 512
	maxAgentYAMLNodes       = 50000
)

// agentYAMLParse checks the agent-side YAML data read from path
// (agentYAMLShape) and returns the root node of its first document, the
// one yaml.Unmarshal reads, or nil. A file that does not parse, has a %TAG
// directive (whose prefix yaml.v3 expands while it parses), or is larger
// than the bounds above is skipped with a warning.
func agentYAMLParse(path string, data []byte) *yaml.Node {
	root, why := agentYAMLShape(data)
	if why != "" {
		warnAgentConfigSkipped(path, why)
		return nil
	}
	return root
}

// agentYAMLShape parses data as agentYAMLParse does and returns its root, or
// why it is not read. The node count does not follow aliases: the walk that
// reads the tree does, under its own budget.
func agentYAMLShape(data []byte) (*yaml.Node, string) {
	if line := hiddenTagDirectiveLine(data); line != 0 {
		return nil, fmt.Sprintf("line %d: a %%TAG directive", line)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, "does not parse as YAML"
	}
	nodes := 0
	stack := []*yaml.Node{&doc}
	for len(stack) > 0 {
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if nodes++; nodes > maxAgentYAMLNodes {
			return nil, fmt.Sprintf("more than %d YAML nodes", maxAgentYAMLNodes)
		}
		if n.Kind == yaml.MappingNode && len(n.Content)/2 > maxAgentYAMLMappingKeys {
			return nil, fmt.Sprintf("line %d: a mapping has %d keys (at most %d)", n.Line, len(n.Content)/2, maxAgentYAMLMappingKeys)
		}
		stack = append(stack, n.Content...)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, ""
	}
	return doc.Content[0], ""
}

// agentYAMLScalarNodes returns every scalar value node of key in mapping n,
// merged mappings included (yamlMergedValues, spending b), past aliases. A
// null or a value that is not a scalar gives nothing. An alias or a merge
// can return one node many times; callers list each node once per file.
func agentYAMLScalarNodes(n *yaml.Node, key string, b *yamlMergeBudget) []*yaml.Node {
	vals, _ := yamlMergedValues(n, key, b)
	var out []*yaml.Node
	for _, v := range vals {
		if v != nil && v.Kind == yaml.ScalarNode && v.ShortTag() != "!!null" {
			out = append(out, v)
		}
	}
	return out
}

// agentYAMLBudgetOut warns when b ran out on path, so the addresses listed
// from it may be incomplete.
func agentYAMLBudgetOut(path string, b *yamlMergeBudget) {
	if b.pairs <= 0 || b.nodes <= 0 {
		warnAgentConfigSkipped(path, "partly read: more YAML than the comparison walks")
	}
}

// hermesProfileAddr is one base_url a Hermes profile gives the comparison.
type hermesProfileAddr struct{ raw, source string }

// hermesProfilePaths lists the Hermes profiles under home
// (~/.hermes/profiles/*/config.yaml) in path order, at most
// maxAgentHermesProfiles of them; a warning says how many more there are.
func hermesProfilePaths(home string) []string {
	if home == "" {
		return nil
	}
	paths := globQuiet(filepath.Join(home, ".hermes", "profiles", "*", "config.yaml"))
	if len(paths) > maxAgentHermesProfiles {
		dir := filepath.Join(home, ".hermes", "profiles")
		why := fmt.Sprintf("%d profiles; only the first %d are read", len(paths), maxAgentHermesProfiles)
		warnAgentConfigSkipped(dir, why)
		paths = paths[:maxAgentHermesProfiles]
	}
	return paths
}

// hermesProfileAddrs lists the base_urls of the Hermes profiles under home
// (hermesProfilePaths), read under one scan budget (agentScan), as
// hermesProfileFileAddrs lists each.
func hermesProfileAddrs(home string) []hermesProfileAddr {
	s := newAgentScan()
	var out []hermesProfileAddr
	for _, path := range hermesProfilePaths(home) {
		if data, ok := s.read(path); ok {
			out = append(out, hermesProfileFileAddrs(path, data)...)
		}
	}
	return out
}

// hermesProfileFileAddrs lists the base_urls of the Hermes profile at path,
// whose contents are data: its model.base_url, then each
// providers.<name>.base_url by name, with the source text doctor's
// placement check uses. It reads the same fields doctor's
// loadHermesProfiles decodes, as a node walk (agentYAMLParse) rather than a
// typed decode, and errs toward more addresses: every value of a key
// written twice or brought in by a merge key is listed, and a field of the
// wrong type elsewhere in the profile does not hide the rest. Each value
// node is listed once, the first time it is met in that order, however many
// aliases or merges refer to it: a scalar referenced ten thousand times is
// one value, not ten thousand.
func hermesProfileFileAddrs(path string, data []byte) []hermesProfileAddr {
	root := agentYAMLParse(path, data)
	if root == nil {
		return nil
	}
	label := hermesProfile{Name: filepath.Base(filepath.Dir(path))}.label()
	b := newYAMLMergeBudget()
	seen := map[*yaml.Node]bool{}
	var out []hermesProfileAddr
	for _, m := range yamlMergedValuesOnly(root, "model", b) {
		for _, v := range agentYAMLScalarNodes(m, "base_url", b) {
			if seen[v] {
				continue
			}
			seen[v] = true
			if u := strings.TrimSpace(v.Value); u != "null" && u != "None" {
				out = append(out, hermesProfileAddr{u, "model.base_url in " + label})
			}
		}
	}
	type named struct {
		name string
		v    *yaml.Node
	}
	var prov []named
	for _, pm := range yamlMergedValuesOnly(root, "providers", b) {
		pairs, _ := yamlMergedPairs(pm, b)
		for _, kv := range pairs {
			for _, v := range agentYAMLScalarNodes(kv[1], "base_url", b) {
				prov = append(prov, named{kv[0].Value, v})
			}
		}
	}
	sort.SliceStable(prov, func(i, j int) bool { return prov[i].name < prov[j].name })
	for _, p := range prov {
		if !seen[p.v] {
			seen[p.v] = true
			out = append(out, hermesProfileAddr{p.v.Value, "providers." + p.name + ".base_url in " + label})
		}
	}
	agentYAMLBudgetOut(path, b)
	return out
}

// hookConfigEndpoints lists cogdoc_review's ollama_endpoint values in
// .cog/hooks/hook-config.yaml (path, whose contents are data), each value
// node once (as hermesProfileFileAddrs lists them).
func hookConfigEndpoints(path string, data []byte) []string {
	root := agentYAMLParse(path, data)
	if root == nil {
		return nil
	}
	b := newYAMLMergeBudget()
	seen := map[*yaml.Node]bool{}
	var out []string
	for _, cr := range yamlMergedValuesOnly(root, "cogdoc_review", b) {
		for _, v := range agentYAMLScalarNodes(cr, "ollama_endpoint", b) {
			if !seen[v] {
				seen[v] = true
				out = append(out, v.Value)
			}
		}
	}
	agentYAMLBudgetOut(path, b)
	return out
}

// yamlMergedValuesOnly is yamlMergedValues without its ok.
func yamlMergedValuesOnly(n *yaml.Node, key string, b *yamlMergeBudget) []*yaml.Node {
	vals, _ := yamlMergedValues(n, key, b)
	return vals
}

// readRegularFileBounded reads path only when it is a regular file (after
// symlinks) of at most max bytes: it is opened without blocking where the
// platform allows (contentOpenFlags), the open descriptor is checked again
// (fstat), and it is read through a limit, so a FIFO, a device, a directory
// or an oversized file returns at once. skip says why such a file was not
// read; err is any other error (a missing file, say).
func readRegularFileBounded(path string, max int64) (data []byte, skip string, err error) {
	r, err := readRegularFileLimit(path, max)
	switch {
	case err != nil:
		return nil, "", err
	case r.notRegular:
		return nil, "not a regular file", nil
	case r.over:
		return nil, fmt.Sprintf("larger than %d bytes", max), nil
	}
	return r.data, "", nil
}

// limitedRead is what readRegularFileLimit found.
type limitedRead struct {
	data       []byte // the contents, when the file is regular and within the limit
	read       int64  // bytes taken from the file, at most the limit + 1
	statSize   int64  // the size os.Stat gave
	over       bool   // larger than the limit, by its size or by the read
	notRegular bool
}

// readOpenedHook, when set (tests), runs on each path readRegularFileLimit
// has opened and checked, just before it reads.
var readOpenedHook func(path string)

// readRegularFileLimit reads path only when it is a regular file (after
// symlinks) of at most limit bytes (limit < 0 reads as 0): its size is
// checked first, so a file over the limit is not opened; it is opened
// without blocking where the platform allows (contentOpenFlags), the open
// descriptor is checked again (fstat), and it is read through an
// io.LimitReader of limit+1 bytes, so a file that grew past the limit
// after the stat is refused having cost at most limit+1 bytes. err is any
// error other than those (a missing file, say).
func readRegularFileLimit(path string, limit int64) (r limitedRead, err error) {
	limit = max(limit, 0)
	fi, err := os.Stat(path)
	if err != nil {
		return r, err
	}
	if !fi.Mode().IsRegular() {
		r.notRegular = true
		return r, nil
	}
	if r.statSize = fi.Size(); r.statSize > limit {
		r.over = true
		return r, nil
	}
	f, err := os.OpenFile(path, contentOpenFlags, 0)
	if err != nil {
		return r, err
	}
	defer func() { _ = f.Close() }()
	if fi, err = f.Stat(); err != nil || !fi.Mode().IsRegular() {
		r.notRegular = true
		return r, nil
	}
	if readOpenedHook != nil {
		readOpenedHook(path)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	r.read = int64(len(data))
	if err != nil {
		return r, err
	}
	if r.read > limit {
		r.over = true
		return r, nil
	}
	r.data = data
	return r, nil
}

// agentProbeEndpoints lists the endpoints agent-side config dials, read
// without side effects (bounded reads of regular files, readAgentConfig; no
// helper is run): pi's own registry (agent/models.json) for the backend of
// each routable pi provider, env.ANTHROPIC_BASE_URL in Claude Code's
// settings files, every address in the Codex CLI's config.toml,
// cogdoc_review's ollama_endpoint in .cog/hooks/hook-config.yaml, stage.env
// values and Hermes profile base_urls (the same files doctor's placement
// check scans). Values that are not http(s) endpoints are left out.
//
// The work is bounded however the files are built: the files are those
// planAgentScan lists, read in its order under one total byte budget
// (agentScan); each YAML value node is listed once per file, however many
// aliases or merges refer to it; each value is reduced to its server part
// in one pass before it is parsed (agentSettingAuthority), a server part
// longer than maxAgentAuthorityBytes giving no address, and a value met
// again is not parsed again (agentEndpointsOf). Every call reads the files
// afresh: nothing is kept between config loads.
func agentProbeEndpoints(cfg *Config, pcfg ProvidersConfig) []probeAddr {
	return planAgentScan(cfg, pcfg).scan()
}

// agentFileKind is how the scan reads an agent-side config file.
type agentFileKind int

const (
	agentPiRegistry agentFileKind = iota
	agentClaudeSettings
	agentCodexConfig
	agentHookConfig
	agentStageEnv
	agentHermesProfile
)

// agentFile is one file the scan reads.
type agentFile struct {
	path string
	kind agentFileKind
}

// agentPiBackend is a routable, enabled pi provider and the pi registry
// entry it dials.
type agentPiBackend struct{ provider, backend string }

// agentScanPlan is what one agent-config scan reads: its files, in order,
// and the inputs other than those files that its result depends on.
type agentScanPlan struct {
	ws, stageState string
	files          []agentFile
	pi             []agentPiBackend
}

// planAgentScan lists the files the scan reads, in the order it reads them,
// which is the order the total budget (agentScan) reaches them. Single
// files that one agent CLI reads come first, smallest and most direct
// first, and the two directory fan-outs, whose file count anyone who can
// write ~/.hermes chooses, come last, so they can never use up the budget
// before a fixed file is read:
//
//  1. pi's registry, $PI_HOME/agent/models.json, only when a routable,
//     enabled pi provider is configured (the baseUrl its CLI dials);
//  2. Claude Code's settings files: settings.json in its config directory,
//     then the workspace's .claude/settings.json and
//     .claude/settings.local.json;
//  3. the Codex CLI's $CODEX_HOME/config.toml;
//  4. the workspace's .cog/hooks/hook-config.yaml;
//  5. $STAGE_STATE/stage.env;
//  6. the Hermes profiles, ~/.hermes/profiles/*/config.yaml, in path
//     order, at most maxAgentHermesProfiles (hermesProfilePaths);
//  7. the Hermes lanes' stage.env files,
//     ~/.hermes/profiles/*/lanes/runs/stage/stage.env, in path order.
//
// At most maxAgentStageEnvFiles stage.env files are read in all (5 and 7,
// $STAGE_STATE's first); a warning says how many more there are.
func planAgentScan(cfg *Config, pcfg ProvidersConfig) agentScanPlan {
	var p agentScanPlan
	if cfg != nil {
		p.ws = cfg.WorkspaceRoot
	}
	add := func(kind agentFileKind, paths ...string) {
		for _, path := range paths {
			p.files = append(p.files, agentFile{path, kind})
		}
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
		p.pi = append(p.pi, agentPiBackend{n, backend})
	}
	if len(p.pi) > 0 {
		if home, err := piHomeDir(); err == nil {
			add(agentPiRegistry, filepath.Join(home, "agent", "models.json"))
		}
	}
	add(agentClaudeSettings, claudeSettingsFiles(p.ws)...)
	if dir := codexHomeDir(); dir != "" {
		add(agentCodexConfig, filepath.Join(dir, "config.toml"))
	}
	if p.ws != "" {
		add(agentHookConfig, filepath.Join(p.ws, ".cog", "hooks", "hook-config.yaml"))
	}
	home := agentConfigHome()
	envs := stageEnvFiles(home)
	if len(envs) > maxAgentStageEnvFiles {
		why := fmt.Sprintf("%d stage.env files; only the first %d are read", len(envs), maxAgentStageEnvFiles)
		warnAgentConfigSkipped(filepath.Join(home, ".hermes", "profiles"), why)
		envs = envs[:maxAgentStageEnvFiles]
	}
	if st := os.Getenv("STAGE_STATE"); st != "" {
		p.stageState = filepath.Join(st, "stage.env")
	}
	var lanes []string
	for _, f := range envs {
		if f == p.stageState {
			add(agentStageEnv, f)
		} else {
			lanes = append(lanes, f)
		}
	}
	add(agentHermesProfile, hermesProfilePaths(home)...)
	add(agentStageEnv, lanes...)
	return p
}

// scan reads the planned files in order under one budget (agentScan) and
// lists the endpoints they give (agentEndpointsOf).
func (p agentScanPlan) scan() []probeAddr {
	s := newAgentScan()
	var vals []configValue
	for _, f := range p.files {
		data, ok := s.read(f.path)
		if !ok {
			continue
		}
		start := len(vals)
		switch f.kind {
		case agentPiRegistry:
			vals = append(vals, piRegistryBaseURLs(data, p.pi)...)
		case agentClaudeSettings:
			if v, ok := claudeSettingsBaseURL(data); ok {
				vals = append(vals, configValue{value: v, source: "env.ANTHROPIC_BASE_URL in " + f.path})
			}
		case agentCodexConfig:
			vals = append(vals, codexConfigAddrs(f.path, data)...)
		case agentHookConfig:
			for _, u := range hookConfigEndpoints(f.path, data) {
				vals = append(vals, configValue{value: u, source: "cogdoc_review.ollama_endpoint in .cog/hooks/hook-config.yaml"})
			}
		case agentStageEnv:
			vals = append(vals, stageEnvValues(f.path, data)...)
		case agentHermesProfile:
			for _, a := range hermesProfileFileAddrs(f.path, data) {
				vals = append(vals, configValue{value: a.raw, source: a.source})
			}
		}
		for i := start; i < len(vals); i++ {
			vals[i].file = f.path
		}
	}
	return agentEndpointsOf(vals)
}

// agentEndpointsOf turns the values the scan read into the endpoints to
// compare (settingEndpoint), in order. Each value is first reduced, in one
// pass, to what settingEndpoint reads of it (agentSettingAuthority), so a
// long path, query, padding or user info costs one scan of the value and
// does not hide its server; a server part (host and port) longer than
// maxAgentAuthorityBytes gives no address, with one warning naming the file
// (never the value). A reduced value met before is not parsed or listed
// again: the first source that gives it is the one a drop reason names.
// A value with no scheme is a bare host:port, whose host may be any word of
// the file (a stage.env value, say), so it is shown as bareShown shows a
// bare host:port of the Codex text. A URL is shown as its server
// (probeAddr.display).
func agentEndpointsOf(vals []configValue) []probeAddr {
	var eps []probeAddr
	seenValue := map[string]bool{}
	for _, v := range vals {
		reduced, over := agentSettingAuthority(v.value)
		if over {
			warnAgentAuthorityTooLong(v.file)
			continue
		}
		if reduced == "" || seenValue[reduced] {
			continue
		}
		seenValue[reduced] = true
		ep := settingEndpoint(reduced)
		if ep == "" {
			continue
		}
		shown := v.shown
		if shown == "" && !strings.Contains(reduced, "://") {
			shown = bareShown(strings.TrimPrefix(ep, "http://"))
		}
		eps = append(eps, probeAddr{endpoint: ep, source: v.source, shown: shown})
	}
	return eps
}

// agentSettingAuthority reduces raw (a config value) in one linear pass to
// what settingEndpoint reads of it, so the path, query, fragment and
// padding of a value cost one scan and are never parsed:
//
//   - it is trimmed as settingEndpoint trims it (space, then quotes, then
//     space);
//   - a value with "://" in it keeps its scheme and the authority after it,
//     up to the first /, ? or # (where url.Parse ends the authority), then
//     a "/", so trimming the reduced value again (settingEndpoint trims
//     quotes) never takes a character of the authority: a scheme other than
//     http or https gives "" (settingEndpoint reads no address from it);
//   - a bare IPv6 value ([addr]:port) is cut at the first /, ? or #, where
//     bracketedSettingHost cuts it;
//   - any other bare value is cut at its first /, the one place a bare
//     host[:port] may be followed by more (hostOfSetting). What is cut off
//     still counts where hostOfSetting and settingEndpoint read it: a
//     space, tab or line break in it gives "" (bare words are not
//     endpoints), and a colon in it, which both accept as the value's
//     colon, is kept as the path "/:"; any other path is kept as "/".
//
// Past the server part nothing is parsed, so a path, query or fragment
// that url.Parse refuses (a bad escape, a control byte) no longer hides
// the server: for a value whose server part is within the cap, the
// reduction gives an address wherever the whole value does (and may give
// one where the whole value gives none).
//
// over is true, with "", when the server part is longer than
// maxAgentAuthorityBytes and could name a server (it has a colon, or the
// value a scheme). For a URL the server part is the authority after its
// last @, the host and port url.Parse reads, so a long user info (a token
// used as a password) is still compared; for a bare value it is the part
// before the cut. No dialable host and port is that long, and parsing one,
// hostOfSetting's regex in particular, costs time in its length.
func agentSettingAuthority(raw string) (reduced string, over bool) {
	v := strings.TrimSpace(strings.Trim(strings.TrimSpace(raw), `"'`))
	if i := strings.Index(v, "://"); i >= 0 {
		scheme := v[:i]
		if !strings.EqualFold(scheme, "http") && !strings.EqualFold(scheme, "https") {
			return "", false
		}
		auth := v[i+3:]
		if j := strings.IndexAny(auth, "/?#"); j >= 0 {
			auth = auth[:j]
		}
		if len(auth[strings.LastIndexByte(auth, '@')+1:]) > maxAgentAuthorityBytes {
			return "", true
		}
		return scheme + "://" + auth + "/", false
	}
	if strings.HasPrefix(v, "[") {
		auth := v
		if j := strings.IndexAny(v, "/?#"); j >= 0 {
			auth = v[:j]
		}
		if len(auth) > maxAgentAuthorityBytes {
			return "", strings.IndexByte(auth, ':') >= 0
		}
		return auth, false
	}
	auth, rest := v, ""
	if j := strings.IndexByte(v, '/'); j >= 0 {
		auth, rest = v[:j], v[j:]
	}
	if strings.ContainsAny(rest, " \t\n") {
		return "", false
	}
	switch {
	case rest == "":
	case strings.IndexByte(rest, ':') >= 0:
		rest = "/:"
	default:
		rest = "/"
	}
	if len(auth) > maxAgentAuthorityBytes {
		if strings.IndexByte(auth, ':') < 0 && rest != "/:" {
			return "", false
		}
		return "", true
	}
	return auth + rest, false
}

// warnAgentAuthorityTooLong logs, once per file, that a value in the
// agent-side config file at path has a server part too long to compare.
// The value is never logged.
func warnAgentAuthorityTooLong(path string) {
	why := fmt.Sprintf("a value's server part is longer than %d bytes; that value gives no address", maxAgentAuthorityBytes)
	logHiddenOnce("agentauthority\x00"+path, func() {
		slog.Warn("router: agent config value not compared for the hidden-provider address comparison; its address is unknown",
			"file", path, "reason", why)
	})
}

// agentScan is the read budget of one agent-config scan: at most
// maxAgentConfigTotalBytes, summed over every file it reads. Each file is
// read through a limit of what is left (readAgentConfigUpTo): a file that
// does not fit is skipped, with one warning naming it, as an unreadable
// file is (it gives no address), and the scan goes on to the next. A file
// is charged what was read from it, kept or not, so a file that grows past
// the limit between its stat and its read costs at most the limit plus one
// byte. A file over the per-file cap (maxAgentConfigBytes) is skipped with
// its own warning.
type agentScan struct {
	left int64
}

func newAgentScan() *agentScan { return &agentScan{left: maxAgentConfigTotalBytes} }

// agentConfigReads counts the files the scan has tried to read (missing
// ones included), and agentConfigBytesRead the bytes it took from them;
// only tests read them.
var (
	agentConfigReads     atomic.Int64
	agentConfigBytesRead atomic.Int64
)

// read returns path's contents and spends what was read, or false when the
// file is missing, unreadable, skipped or does not fit in what is left.
func (s *agentScan) read(path string) ([]byte, bool) {
	agentConfigReads.Add(1)
	data, n, err := readAgentConfigUpTo(path, min(int64(maxAgentConfigBytes), s.left))
	agentConfigBytesRead.Add(n)
	s.left = max(s.left-n, 0)
	if err != nil {
		return nil, false
	}
	return data, true
}

// configValue is one value read from an agent's config file, and where.
// shown, when set, is what a drop reason prints in place of value; file is
// the path of the file it was read from (set by the scan).
type configValue struct {
	value, source, shown, file string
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

// textAddr is one address found in a file's text: the value compared
// and, for a bare host:port, what a drop reason prints instead (bareShown).
type textAddr struct {
	value, shown string
}

// addressesInText lists, once each, every http(s) URL in text as
// scheme://host[:port] (its path, query and any user info left out: only
// the server is compared), then every bare host:port in what is left of text
// once each URL is cut out of it, so a user name, a password, a query value
// or a path inside a URL is never read as an address. A bare host:port may
// still be any word of the file (a header value, say), so it carries a
// shown form (bareShown) that names no host but an IP address or
// localhost.
func addressesInText(text string) []textAddr {
	seen := map[string]bool{}
	var out []textAddr
	add := func(v, shown string) {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, textAddr{v, shown})
		}
	}
	var rest strings.Builder
	last := 0
	for _, loc := range codexURLRe.FindAllStringIndex(text, -1) {
		m := text[loc[0]:loc[1]]
		rest.WriteString(text[last:loc[0]])
		rest.WriteByte(' ')
		last = loc[1]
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
		add(strings.ToLower(m[:i])+"://"+strings.TrimRight(auth, trim), "")
	}
	rest.WriteString(text[last:])
	for _, m := range codexHostPortRe.FindAllString(rest.String(), -1) {
		if shown := bareShown(m); shown != "" {
			add(m, shown)
		}
	}
	return out
}

// bareShown is a bare host:port as a drop reason prints it: the address and
// port normalized when the host is an IP address or localhost, and only the
// port otherwise (a host name read from a file's text may be a secret that
// happens to sit before a colon and digits). It is "" when m is not a
// host:port that settingEndpoint reads.
func bareShown(m string) string {
	k, ok := parseDialKeyWith("http://"+m, notOwnIP)
	if !ok {
		return ""
	}
	port := strconv.Itoa(k.port)
	if ip := net.ParseIP(k.host); ip != nil {
		return "the bare address " + net.JoinHostPort(ip.String(), port)
	}
	if k.host == "localhost" {
		return "the bare address " + net.JoinHostPort("localhost", port)
	}
	return "a bare host name with port " + port
}

// codexConfigAddrs lists the addresses in the Codex CLI's config.toml (at
// path, whose contents are data), which a routable codex provider's CLI
// dials for its [model_providers.*] entries. It does not parse TOML: it
// takes every http(s) URL and bare host:port anywhere in the file, before
// and after decoding escapes (addressesInText), so a base_url in any TOML
// form is compared; an address that is not a base_url can only drop more
// hidden entries.
func codexConfigAddrs(path string, data []byte) []configValue {
	var out []configValue
	for _, v := range addressesInText(string(data) + "\n" + tomlUnescape(string(data))) {
		out = append(out, configValue{value: v.value, source: "an address in " + path, shown: v.shown})
	}
	return out
}

// claudeSettingsFiles lists Claude Code's settings files: settings.json in
// its config directory (claudeConfigDir) and, under workspaceRoot,
// .claude/settings.json and .claude/settings.local.json.
func claudeSettingsFiles(workspaceRoot string) []string {
	files := []string{filepath.Join(claudeConfigDir(), "settings.json")}
	if workspaceRoot != "" {
		files = append(files,
			filepath.Join(workspaceRoot, ".claude", "settings.json"),
			filepath.Join(workspaceRoot, ".claude", "settings.local.json"))
	}
	return dedupeStrings(files)
}

// claudeSettingsBaseURL reads env.ANTHROPIC_BASE_URL from the contents of a
// Claude Code settings file; a routable claude-code provider's CLI dials
// that URL. Unparseable data gives none.
func claudeSettingsBaseURL(data []byte) (string, bool) {
	var st struct {
		Env map[string]any `json:"env"`
	}
	if json.Unmarshal(data, &st) != nil {
		return "", false
	}
	v, ok := st.Env["ANTHROPIC_BASE_URL"].(string)
	return v, ok
}

// piRegistryBaseURLs returns, for each pi backend, the base URL pi's own
// registry (the contents of $PI_HOME/agent/models.json) gives it, skipping
// a backend whose entry or field is missing.
func piRegistryBaseURLs(data []byte, backends []agentPiBackend) []configValue {
	var reg struct {
		Providers map[string]map[string]any `json:"providers"`
	}
	if json.Unmarshal(data, &reg) != nil {
		return nil
	}
	var out []configValue
	for _, b := range backends {
		for _, k := range []string{"baseUrl", "baseURL", "base_url"} {
			if v, ok := reg.Providers[b.backend][k].(string); ok && strings.TrimSpace(v) != "" {
				out = append(out, configValue{value: v, source: fmt.Sprintf("pi's registry entry %q, the backend of provider %q", b.backend, b.provider)})
				break
			}
		}
	}
	return out
}

// stageEnvValues lists every value of the stage.env file at path (whose
// contents are data), by key.
func stageEnvValues(path string, data []byte) []configValue {
	kv := parseDotenvMap(string(data))
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]configValue, 0, len(keys))
	for _, k := range keys {
		out = append(out, configValue{value: kv[k], source: k + " in " + path})
	}
	return out
}

// settingEndpoint is raw (a config or env value) as an http(s) endpoint to
// compare, or "": a URL as written, or a bare host:port read as http.
func settingEndpoint(raw string) string {
	v := strings.TrimSpace(strings.Trim(strings.TrimSpace(raw), `"'`))
	if v == "" {
		return ""
	}
	if !strings.Contains(v, "://") {
		// A bare value names its port after the host. An IPv6 address is
		// read only in brackets ([::1]:8080), here and not by doctor's
		// placement check (hostOfSetting, as on main).
		if strings.HasPrefix(v, "[") {
			if bracketedSettingHost(v) == "" {
				return ""
			}
		} else if hostOfSetting(v) == "" || !strings.Contains(v, ":") {
			return ""
		}
		v = "http://" + v
	}
	if _, ok := parseDialKeyWith(v, notOwnIP); !ok {
		return ""
	}
	return v
}

// bracketedSettingHost is the IPv6 host of a bare [IPv6]:port value,
// without its brackets, or "" when v is not one: an IPv6 address in the
// brackets and a port. Any path, query or fragment after the port is
// ignored, as the IPv4 form reads only its host and port, so the value is
// still compared; it is shown as its address alone (bareShown).
func bracketedSettingHost(v string) string {
	hostPort := v
	if i := strings.IndexAny(v, "/?#"); i >= 0 {
		hostPort = v[:i]
	}
	u, err := url.Parse("http://" + hostPort)
	if err != nil || u.Host != hostPort || u.Port() == "" || !strings.HasPrefix(u.Host, "[") {
		return ""
	}
	h := u.Hostname()
	if net.ParseIP(h) == nil || !strings.Contains(h, ":") {
		return ""
	}
	return h
}

// notOwnIP is an own-address answer for a parse that only checks an
// endpoint's form, so it does not read the interface list.
func notOwnIP(net.IP) bool { return false }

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
	return parseDialKeyWith(raw, isOwnInterfaceIP)
}

// parseDialKeyWith is parseDialKey with own answering whether an IP address
// (not loopback or unspecified) is one of this machine's.
func parseDialKeyWith(raw string, own func(net.IP) bool) (dialKey, bool) {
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
		k.local = ip.IsLoopback() || ip.IsUnspecified() || own(ip)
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

// ownIPCache answers isOwnInterfaceIP from a single read of the interface
// list (interfaceAddrs), made the first time it is asked, so one sanitize
// pass reads the list at most once however many addresses it compares.
type ownIPCache struct {
	read bool
	ips  []net.IP
}

func (c *ownIPCache) has(ip net.IP) bool {
	if !c.read {
		c.read = true
		if addrs, err := interfaceAddrs(); err == nil {
			for _, a := range addrs {
				if n, ok := a.(*net.IPNet); ok {
					c.ips = append(c.ips, n.IP)
				}
			}
		}
	}
	for _, own := range c.ips {
		if own.Equal(ip) {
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
	return oka && okb && keysMayShareServer(ka, kb)
}

// keysMayShareServer is mayShareServer on parsed endpoints.
func keysMayShareServer(ka, kb dialKey) bool {
	if ka.port != kb.port {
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

// endpointExtraPart names the part of raw past its server that a hidden
// endpoint may not have, or "": user info, a query, a fragment, or a path
// other than none, / or /v1 (one trailing slash allowed: /v1/). A server
// on this machine needs none of them, and any of them may hold a
// credential, which a probe error would repeat (net/http masks only a
// password, and a non-2xx ping names the bare path). The reason names the
// part, never its value.
func endpointExtraPart(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.Contains(raw, "#") {
		return "a fragment"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	switch {
	case u.User != nil:
		return "user info"
	case u.RawQuery != "" || u.ForceQuery:
		return "a query"
	case !hiddenEndpointPaths[u.Path]:
		return "a path other than /v1"
	}
	return ""
}

// hiddenEndpointPaths are the paths a hidden endpoint may have.
var hiddenEndpointPaths = map[string]bool{"": true, "/": true, "/v1": true, "/v1/": true}

// ── load-time checks on the hidden entries ──────────────────────────────────

// dropHidden removes the hidden entry name from pcfg and records why.
func dropHidden(pcfg *ProvidersConfig, name, reason string) {
	delete(pcfg.Providers, name)
	recordDrop(pcfg, providersHiddenFileName, name, reason)
}

// probesByPort holds the probes that parsed (probeAddr.keyOK), by port, each
// port's in their original order. Two endpoints may share a server only
// on the same port (keysMayShareServer), so a hidden entry is compared
// with its own port's probes alone, and the first match, the one its drop
// reason names, is the one a walk of every probe in order would find.
type probesByPort map[int][]probeAddr

// indexProbesByPort is probes, parsed already (probeAddr.key), as a
// probesByPort.
func indexProbesByPort(probes []probeAddr) probesByPort {
	idx := probesByPort{}
	for _, p := range probes {
		if p.keyOK {
			idx[p.key.port] = append(idx[p.key.port], p)
		}
	}
	return idx
}

// hiddenProbeCompares counts the probe comparisons hiddenRefusal makes;
// only tests read it.
var hiddenProbeCompares atomic.Int64

// hiddenRefusal returns why the hidden entry name cannot be kept, or ""
// when it can.
// probes are parsed already and indexed by port (indexProbesByPort); own
// answers which addresses are this machine's for the other endpoints it
// parses.
func hiddenRefusal(cfg *Config, pcfg ProvidersConfig, name string, probes probesByPort, own func(net.IP) bool) string {
	pc := pcfg.Providers[name]
	t := providerTypeOf(name, pc)
	if !hiddenProviderTypes[t] {
		return fmt.Sprintf("type %q cannot be hidden (allowed: an openai-compat family type or ollama)", t)
	}
	if strings.TrimSpace(pc.Endpoint) == "" {
		return "a hidden entry must declare an explicit endpoint"
	}
	if part := endpointExtraPart(pc.Endpoint); part != "" {
		return "the endpoint has " + part + "; a hidden endpoint takes no user info, query or fragment, and no path but /v1 (a server on this machine needs no other)"
	}
	if !strictLoopback(pc.Endpoint) {
		return fmt.Sprintf("endpoint %s is not on localhost or a loopback address", serverOnly(pc.Endpoint))
	}
	k, ok := parseDialKeyWith(pc.Endpoint, own)
	if !ok {
		return fmt.Sprintf("endpoint %s has no valid port", serverOnly(pc.Endpoint))
	}
	if !k.plain {
		return fmt.Sprintf("endpoint %s: write the port as a plain number (%d)", serverOnly(pc.Endpoint), k.port)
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
	ek, eok := parseDialKeyWith(ep, own)
	var same []probeAddr
	if eok {
		same = probes[ek.port]
	}
	for _, probe := range same {
		hiddenProbeCompares.Add(1)
		if keysMayShareServer(ek, probe.key) {
			return fmt.Sprintf("endpoint %s may be the server at %s, which %s dials%s; that server may be reached by general routing, so give the hidden model its own port",
				serverOnly(ep), probe.display(), probe.source, namedHostNote(probe.key, probe.shown != ""))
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
			if oKey, oKeyOK := parseDialKeyWith(oep, own); eok && oKeyOK && keysMayShareServer(ek, oKey) {
				return fmt.Sprintf("endpoint %s may be the server routable provider %q uses (%s%s); that server may be reached by general routing, so give the hidden model its own port",
					serverOnly(ep), n, serverOnly(oep), namedHostNote(oKey, false))
			}
		}
	}
	return ""
}

// namedHostNote explains a match on a host name: a named host, even one on
// another machine, may resolve to this one, so it counts as this machine.
// With hideHost (a bare host:port read from a file's text) the note does not
// name the host.
func namedHostNote(k dialKey, hideHost bool) string {
	switch {
	case !k.named:
		return ""
	case hideHost:
		return "; a host name may resolve to this machine, so the same port there counts as the same server"
	}
	return fmt.Sprintf("; %s is a host name, which may resolve to this machine, so the same port there counts as the same server", k.host)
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
	own := (&ownIPCache{}).has
	probes := localProbeEndpoints(cfg, *pcfg)
	for i := range probes {
		probes[i].key, probes[i].keyOK = parseDialKeyWith(probes[i].endpoint, own)
	}
	byPort := indexProbesByPort(probes)
	refusals := map[string]string{}
	for _, name := range hidden {
		// Decide on the full config before dropping anything, so one
		// entry's removal cannot change another's verdict.
		if why := hiddenRefusal(cfg, *pcfg, name, byPort, own); why != "" {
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
