package engine

import (
	"fmt"
	"os"
	"testing"
)

// hermeticNodeDir is the node directory the package URI registry reads for
// every test that doesn't swap in its own: an empty temporary directory, so
// no test reads the host's ~/.cog/node/global.yaml. A workspace registered
// there would change what the content guard judges against
// (registeredWorkspaceRoots) and what a cog://<workspace>/ URI resolves to.
var hermeticNodeDir string

// runWithHermeticNodeDir runs the package's tests with URIRegistry pointed
// at hermeticNodeDir. Tests that need registered workspaces swap URIRegistry
// for their own and restore this one in t.Cleanup.
func runWithHermeticNodeDir(m *testing.M) int {
	dir, err := os.MkdirTemp("", "cogos-engine-test-node-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "hermetic node dir:", err)
		return 1
	}
	defer os.RemoveAll(dir)
	hermeticNodeDir = dir
	URIRegistry = &uriRegistryImpl{nodeDirFn: func() string { return dir }}
	return m.Run()
}

// The registry the guard reads during tests is the hermetic one, never the
// host's node directory. Not parallel: other sequential tests swap
// URIRegistry and restore it, and this checks the restored value.
func TestGuardTests_NodeDirIsHermetic(t *testing.T) {
	impl, ok := URIRegistry.(*uriRegistryImpl)
	if !ok || impl.nodeDirFn == nil {
		t.Fatalf("URIRegistry is %T, want the hermetic *uriRegistryImpl", URIRegistry)
	}
	got := impl.nodeDirFn()
	if hermeticNodeDir == "" || got != hermeticNodeDir {
		t.Fatalf("node dir %q, want the hermetic %q", got, hermeticNodeDir)
	}
	if got == defaultNodeDir() {
		t.Fatalf("node dir is the host's %q", got)
	}
	if roots := registeredWorkspaceRoots(); len(roots) != 0 {
		t.Fatalf("registered roots %v, want none", roots)
	}
}
