// nodemarker.go — which on-disk node directories hold THIS node's history.
//
// Files are keyed by node directory (<base>/<nodeKey>/<tier>/<metric>/...).
// Before the kernel wired SetNodeKeySource to its node_id, the key was
// os.Hostname(), which on a laptop changes with the network (Darkstar was
// split across Darkstar.local, Darkstar.localdomain, Mac, Mac.localdomain
// and Mac.home.arpa). From now on every directory the recorder writes gets a
// ".node" marker naming its key, and the base gets a ".local-node" file
// naming the key this node writes under (so CLI read paths, which never wire
// a key source, resolve the same node as the daemon).
//
// Reads fold in, as aliases of the current node:
//   - every directory WITHOUT a .node marker (written before markers
//     existed, so by a pre-node_id kernel on this workspace), unless the
//     config says legacy_dirs: ignore;
//   - any directory listed in node_aliases.
//
// A directory whose marker names a different key is another node's and is
// never read here. Nothing is moved or rewritten: aliasing happens at read
// (and compaction) time only, per nodekey.go's "not a migration" rule.
package vitalsretention

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	nodeMarkerFile  = ".node"
	localMarkerFile = ".local-node"
)

var markedDirs sync.Map // base+"\x00"+nodeKey -> true once both markers are written this process

// ensureNodeMarkers writes <base>/<nodeKey>/.node and <base>/.local-node once
// per process per (base, key). Best-effort, like every write in this package.
func ensureNodeMarkers(base, nodeKey string) {
	k := base + "\x00" + nodeKey
	if _, done := markedDirs.Load(k); done {
		return
	}
	dir := filepath.Join(base, nodeKey)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		warnf("vitals-retention: create node dir %s: %v", dir, err)
		return
	}
	if err := os.WriteFile(filepath.Join(dir, nodeMarkerFile), []byte(nodeKey+"\n"), 0o644); err != nil {
		warnf("vitals-retention: write node marker: %v", err)
		return
	}
	if err := os.WriteFile(filepath.Join(base, localMarkerFile), []byte(nodeKey+"\n"), 0o644); err != nil {
		warnf("vitals-retention: write local-node marker: %v", err)
		return
	}
	markedDirs.Store(k, true)
}

func readMarker(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// localNodeKeyFromBase returns the key named by <base>/.local-node, or "".
func localNodeKeyFromBase(base string) string {
	return sanitizeNodeKeyOrEmpty(readMarker(filepath.Join(base, localMarkerFile)))
}

func sanitizeNodeKeyOrEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return sanitizeNodeKey(s)
}

// nodeKeysForRead returns the canonical key first, then its aliases, sorted.
func nodeKeysForRead(base, nodeKey string) []string {
	cfg := Config{}
	if root, err := resolveWorkspaceRoot(); err == nil {
		cfg = loadConfigCached(root)
	}
	keys := []string{nodeKey}
	seen := map[string]bool{nodeKey: true}
	var extra []string
	add := func(k string) {
		k = sanitizeNodeKeyOrEmpty(k)
		if k != "" && !seen[k] {
			seen[k] = true
			extra = append(extra, k)
		}
	}
	for _, a := range cfg.NodeAliases {
		add(a)
	}
	if cfg.adoptLegacyDirs() {
		entries, err := os.ReadDir(base)
		if err == nil {
			for _, e := range entries {
				if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
					continue
				}
				if readMarker(filepath.Join(base, e.Name(), nodeMarkerFile)) == "" {
					add(e.Name())
				}
			}
		}
	}
	sort.Strings(extra)
	return append(keys, extra...)
}
