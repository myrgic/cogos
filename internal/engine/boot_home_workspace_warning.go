// boot_home_workspace_warning.go — warn when the workspace root is the home
// directory.
//
// LoadConfig, given no workspace, walks up from the working directory to the
// first directory with a usable .cog/config/ (findWorkspaceRoot). Once
// ~/.cog/config/ exists, a daemon started anywhere under the home directory
// that is not inside a workspace lands on the home directory itself. Its .cog/
// is then the node's own ~/.cog/: cog:kernel/vault/... names the node vault
// and cog_read_file reaches the whole home. The content-read guard
// (cogdoc_read_guard.go) refuses the vault, key, credential and ledger-class
// paths whatever the root is, but the operator should know the kernel is
// serving the home directory as a workspace.
package engine

import (
	"log/slog"
	"os"
	"path/filepath"
)

// workspaceRootIsHome reports whether root is the user's home directory
// (compared after following symlinks on both sides).
func workspaceRootIsHome(root, home string) bool {
	if root == "" || home == "" {
		return false
	}
	norm := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if real, err := filepath.EvalSymlinks(p); err == nil {
			p = real
		}
		return filepath.Clean(p)
	}
	return norm(root) == norm(home)
}

// warnIfWorkspaceIsHome logs a startup warning when cfg's workspace root is
// the home directory. It never blocks the boot.
func warnIfWorkspaceIsHome(cfg *Config) {
	if cfg == nil {
		return
	}
	home, err := os.UserHomeDir()
	if err != nil || !workspaceRootIsHome(cfg.WorkspaceRoot, home) {
		return
	}
	slog.Warn("workspace root is the home directory: its .cog/ is the node's own ~/.cog/ (vault, keys, identity); "+
		"content reads refuse those paths, but start the kernel with --workspace <dir> to serve a real workspace",
		"workspace", cfg.WorkspaceRoot)
}
