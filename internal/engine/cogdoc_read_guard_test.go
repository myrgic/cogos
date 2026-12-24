package engine

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const guardSecretMarker = "FAKE-SECRET-GUARD-PROBE-7f3a"

// GET /v1/blocks/{hash} checked only the length, so a 64-byte value holding
// "../" named any file blobPath could join onto the store root.
func TestBlockGet_RefusesNonHexHash(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	root := srv.cfg.WorkspaceRoot
	writeProbeFile(t, filepath.Join(root, ".cog", "vault", "node-root-grant"), guardSecretMarker)
	if err := os.MkdirAll(filepath.Join(root, ".cog", "blobs"), 0o755); err != nil {
		t.Fatal(err)
	}
	tail := "/" + strings.Repeat("./", 20) + "vault/node-root-grant"
	hash := ".." + tail
	if len(hash) != 64 {
		t.Fatalf("probe hash is %d bytes", len(hash))
	}
	tok := mintScopedTestGrant(t, srv, "blocks", ScopeBlocksRead)
	got, body := doStateRead(t, ts, http.MethodGet, "/v1/blocks/"+strings.ReplaceAll(hash, "/", "%2F"), tok, "", "")
	if got == http.StatusOK || strings.Contains(body, guardSecretMarker) {
		t.Errorf("GET /v1/blocks/<path-shaped>: %d, secret %v", got, strings.Contains(body, guardSecretMarker))
	}
	// The store itself refuses it, whatever route reaches it.
	if f, err := NewBlobStore(root).Open(hash); err == nil {
		f.Close()
		t.Error("BlobStore.Open accepted a path-shaped hash")
	}
}
