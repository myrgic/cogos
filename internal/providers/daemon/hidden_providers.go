package daemon

import (
	"gopkg.in/yaml.v3"
)

// routableKeyEntries returns the providers entries of data (a parsed
// providers.yaml or providers.local.yaml) that carry a routable key. The
// engine honours routable only in providers.hidden.yaml, which these
// readers never read, and drops such an entry at load (and, for one in
// providers.yaml, the overlay entry of the same name too), so the readers
// skip it as well: a dropped entry is neither kept loaded nor reported in
// kernel health. Only a real mapping key counts; comments, values and
// model names never do. Data that does not parse gives nothing, and the
// readers handle it exactly as before.
func routableKeyEntries(data []byte) map[string]bool {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil
	}
	out := map[string]bool{}
	for _, kv := range mappingPairs(mappingChild(mappingChild(&doc, ""), "providers")) {
		if mappingChild(kv[1], "routable") != nil {
			out[kv[0].Value] = true
		}
	}
	return out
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
// providers.local.yaml, which entries the engine drops for carrying a
// routable key.
type skipDroppedEntries struct {
	base map[string]bool // dropped from providers.yaml: skipped in both files
	file map[string]bool // carrying the key in the file being read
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
