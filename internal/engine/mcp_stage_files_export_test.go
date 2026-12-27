// mcp_stage_files_export_test.go — test-only seams for the external test
// package (mcp_stage_files_import_test.go, package engine_test), which can
// import stageimport where this package's own tests cannot (stageimport
// imports engine). Compiled only into this package's test binary.
package engine

import (
	"encoding/json"
	"os"
	"sync"
	"testing"

	"github.com/myrgic/cogos/pkg/substrate/bep"
)

// NewServerForStageFilesTest builds a Server through NewServer on a fresh test
// workspace (makeWorkspace, makeConfig), as `cogos serve` does: the
// binding-HMAC key is in the environment when NewServer reads it, and the
// node certificate the room board signs with is under a fresh HOME.
func NewServerForStageFilesTest(t *testing.T, hmacKey string) *Server {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	if err := os.MkdirAll(bep.CertDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := bep.GenerateBEPCert(bep.CertDir()); err != nil {
		t.Fatal(err)
	}
	// The key is read once per process; reset that once so this Server reads
	// the key set here, and again after the test for whoever reads next.
	reset := func() {
		stageRefsHMACKey = struct {
			once sync.Once
			key  []byte
		}{}
	}
	reset()
	t.Cleanup(reset)
	t.Setenv(StageRefsHMACKeyEnv, hmacKey)
	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	nuc := makeNucleus("Cog", "tester")
	s := NewServer(cfg, nuc, NewProcess(cfg, nuc))
	if s.ConnectorBindings() == nil {
		t.Fatal("NewServer built no connector binding table")
	}
	return s
}

// WireStageNativeBackendForTest wires s's native Stage backend into its MCP
// server, the one call startStageUI makes for a native-doors listener.
func WireStageNativeBackendForTest(s *Server) { s.wireStageNativeBackend() }

// StageListFilesForTest calls list_files on s's wired Stage backend as the
// claude.ai seat on the OAuth door, and returns the tool's text.
func StageListFilesForTest(t *testing.T, s *Server, bindingID string) string {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"binding_id": bindingID})
	in, err := stageListFilesArgs(raw)
	if err != nil {
		t.Fatal(err)
	}
	return s.mcpServer.stageListFilesText(claudeOAuthSeat(), in)
}
