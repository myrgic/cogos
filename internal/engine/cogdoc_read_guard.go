// cogdoc_read_guard.go — refuse secret-bearing paths on the raw cogdoc reads.
//
// GET /v1/cogdoc/read and the cog_read_cogdoc MCP tool resolve a cog: URI and
// return the file's bytes. cog:kernel/... and cog:canonical/... map onto the
// whole of the workspace's .cog/ directory (uri.go), so a grant that may read
// memory could also read whatever else sits there. Two layouts put secrets
// in reach:
//
//   - a workspace whose root is the home directory (`cogos init` run in ~,
//     or a daemon started there once ~/.cog/config/ exists). Its .cog/ IS the
//     node's ~/.cog/, so cog:kernel/vault/node-root-grant was the node-root
//     grant (boot_node_root_grant.go), cog:kernel/etc/... the transport keys
//     (bep.CertDir) and cog:kernel/node/... the node identity cache;
//   - any workspace: .cog/keys/private.pem (the node signing key, ADR-062),
//     .cog/config/*.env, secrets.* and *.local.yaml (provider API keys).
//
// The URI resolver already refuses ".." and absolute paths, but follows
// symlinks: a link inside .cog/ pointing at ~/.cog/vault/ read the vault.
//
// cogdocReadRefused is the one check the three raw readers share (the HTTP
// route, the MCP tool and GET /memory/read). It is deliberately a deny list
// of secret locations plus one structural rule (a symlink may not leave the
// workspace), not an allow list of projections: every cog: projection that
// reads documents today keeps working.
package engine

import (
	"os"
	"path/filepath"
	"strings"
)

// cogdocReadRefusedMessage is what a refused read answers. It names the rule,
// not the path, so a caller learns nothing about what is there.
const cogdocReadRefusedMessage = "this path holds secrets or leaves the workspace; cogdoc reads refuse it"

// cogdocReadRefused reports whether a raw read of path, resolved from a cog:
// URI against workspaceRoot, must be refused. Both the path as resolved and,
// when it exists, the path with every symlink followed are checked: the
// lexical form for the names a caller asked for, the real form for where the
// bytes actually live.
func cogdocReadRefused(workspaceRoot, path string) bool {
	if path == "" {
		return true
	}
	root := filepath.Clean(workspaceRoot)
	p := filepath.Clean(path)
	if cogdocSecretPath(cogdocAnchoredRel(root, p)) {
		return true
	}
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		// Nothing to read (the reader reports it missing), or a link that
		// cannot be followed: no bytes would come back through it either way
		// except by a path this check has not seen, so refuse the latter.
		return !os.IsNotExist(err)
	}
	if real == p {
		return false
	}
	// Followed a link. Where the bytes live must still be inside the root the
	// lexical path was anchored at, and must not be a secret location there.
	anchor := cogdocAnchor(root, p)
	realAnchor, err := filepath.EvalSymlinks(anchor)
	if err != nil {
		return true
	}
	rel, ok := cogdocRelWithin(realAnchor, real)
	if !ok {
		return true
	}
	return cogdocSecretPath(rel)
}

// cogdocAnchor returns the directory a resolved path is judged relative to:
// the serving workspace root when the path is inside it, otherwise (a
// cross-workspace URI resolved through the registry) the parent of the path's
// last ".cog" segment, otherwise the path's own directory.
func cogdocAnchor(root, p string) string {
	if _, ok := cogdocRelWithin(root, p); ok {
		return root
	}
	parts := strings.Split(filepath.ToSlash(p), "/")
	for i := len(parts) - 2; i >= 0; i-- {
		if strings.EqualFold(parts[i], ".cog") {
			return filepath.FromSlash(strings.Join(parts[:i], "/"))
		}
	}
	return filepath.Dir(p)
}

// cogdocAnchoredRel returns p relative to its anchor (see cogdocAnchor).
func cogdocAnchoredRel(root, p string) string {
	rel, ok := cogdocRelWithin(cogdocAnchor(root, p), p)
	if !ok {
		return filepath.Base(p)
	}
	return rel
}

// cogdocRelWithin returns p relative to dir, and false when p is not dir or
// below it.
func cogdocRelWithin(dir, p string) (string, bool) {
	rel, err := filepath.Rel(dir, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

// cogdocSecretDirs are directory names that hold secrets wherever they sit.
// The same names memory_read refuses (stageCogdocPrivate), plus the usual
// key-material homes.
var cogdocSecretDirs = map[string]bool{
	"vault": true, "secrets": true, "credentials": true, ".ssh": true, ".gnupg": true,
}

// cogdocSecretCogDirs are directory names that hold secrets when they sit
// directly under .cog/: the node signing key (.cog/keys), and, for a workspace
// whose .cog/ is the node's own ~/.cog/, the transport keys (etc) and the
// node identity cache (node).
var cogdocSecretCogDirs = map[string]bool{"keys": true, "etc": true, "node": true}

// cogdocSecretPath reports whether rel (relative to an anchor) names a
// secret-bearing location. Case-insensitive, so a case-insensitive filesystem
// cannot be used to step round it.
func cogdocSecretPath(rel string) bool {
	parts := strings.Split(strings.ToLower(filepath.ToSlash(rel)), "/")
	if len(parts) == 0 {
		return false
	}
	underCogConfig := false
	for i, part := range parts[:len(parts)-1] {
		if cogdocSecretDirs[part] {
			return true
		}
		if i > 0 && parts[i-1] == ".cog" {
			if cogdocSecretCogDirs[part] {
				return true
			}
			if part == "config" {
				underCogConfig = true
			}
		}
	}
	return cogdocSecretFileName(parts[len(parts)-1], underCogConfig)
}

// cogdocSecretFileName reports whether a file name is one that carries a
// secret: the node-root grant, key and certificate-bundle files, env files,
// credential files, and, under .cog/config/, secrets.* and the node-local
// *.local.yaml overrides that hold provider API keys.
func cogdocSecretFileName(name string, underCogConfig bool) bool {
	switch name {
	case nodeRootVaultFileName, ".env", ".netrc", ".credentials.json", "credentials.json",
		"id_rsa", "id_ecdsa", "id_ed25519", "id_dsa":
		return true
	}
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx", ".env"} {
		if strings.HasSuffix(name, ext) {
			return true
		}
	}
	if strings.HasPrefix(name, ".env.") {
		return true
	}
	if underCogConfig {
		if strings.HasPrefix(name, "secrets.") || strings.HasSuffix(name, ".local.yaml") || strings.HasSuffix(name, ".local.yml") {
			return true
		}
	}
	return false
}
