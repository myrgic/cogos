package daemon

import (
	"gopkg.in/yaml.v3"
)

// routableKeyEntries returns the providers entries of data (a parsed
// providers.yaml or providers.local.yaml) whose routable key has any value
// but the YAML boolean true. The engine honours routable only in
// providers.hidden.yaml, which these readers never read: it loads an entry
// saying routable: true as it is, and drops an entry with any other routable
// value at load (and, for one in providers.yaml, the overlay entry of the
// same name too), so the readers skip the same entries: a dropped entry is
// neither kept loaded nor reported in kernel health. Only a real mapping key
// counts; comments, values and model names never do. Data that does not
// parse gives nothing, and the readers handle it exactly as before.
func routableKeyEntries(data []byte) map[string]bool {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil
	}
	out := map[string]bool{}
	for _, kv := range mappingPairs(mappingChild(mappingChild(&doc, ""), "providers")) {
		if v := mappingChild(kv[1], "routable"); v != nil && !yamlTrue(v) {
			out[kv[0].Value] = true
		}
	}
	return out
}

// yamlTrue reports whether n is the YAML boolean true (not a string).
func yamlTrue(n *yaml.Node) bool {
	if n.Kind != yaml.ScalarNode || n.ShortTag() != "!!bool" {
		return false
	}
	var b bool
	return n.Decode(&b) == nil && b
}

func deref(n *yaml.Node) *yaml.Node {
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

func mappingPairs(n *yaml.Node) [][2]*yaml.Node {
	n = deref(n)
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	out := make([][2]*yaml.Node, 0, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content); i += 2 {
		out = append(out, [2]*yaml.Node{n.Content[i], deref(n.Content[i+1])})
	}
	return out
}

func mappingChild(n *yaml.Node, key string) *yaml.Node {
	if key == "" {
		return deref(n)
	}
	for _, kv := range mappingPairs(n) {
		if kv[0].Value == key {
			if kv[1] == nil {
				return &yaml.Node{}
			}
			return kv[1]
		}
	}
	return nil
}

// skipDroppedEntries tracks, across providers.yaml then
// providers.local.yaml, which entries the engine drops for a routable value
// other than true.
type skipDroppedEntries struct {
	base map[string]bool // dropped from providers.yaml: skipped in both files
	file map[string]bool // dropped from the file being read
}

// next reads the file's data; call it once per file, base first.
func (s *skipDroppedEntries) next(data []byte, isBase bool) {
	s.file = routableKeyEntries(data)
	if isBase {
		s.base = s.file
	}
}

func (s *skipDroppedEntries) skip(name string) bool {
	return s.base[name] || s.file[name]
}
