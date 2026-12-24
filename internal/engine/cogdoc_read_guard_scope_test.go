package engine

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

// handleBlockGet's own hex check, apart from the store's: an upper-case hash
// passes the store (it lower-cases before checking) and names a different
// path, so only the handler's check refuses it.
func TestBlockGet_HandlerHexCheck(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	root := srv.cfg.WorkspaceRoot
	hash, err := NewBlobStore(root).Store([]byte("ordinary blob"), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	upper := strings.ToUpper(hash)
	// A file at the path the upper-case name joins to, which the store
	// would serve.
	writeProbeFile(t, filepath.Join(root, ".cog", "blobs", upper[:2], upper[2:]), guardBlobMarker)
	tok := mintScopedTestGrant(t, srv, "blocks-hex", ScopeBlocksRead)
	if got, body := doStateRead(t, ts, http.MethodGet, "/v1/blocks/"+upper, tok, "", ""); got != http.StatusBadRequest || strings.Contains(body, guardBlobMarker) {
		t.Errorf("GET /v1/blocks/<UPPER>: %d %.80q, want 400", got, body)
	}
	if got, body := doStateRead(t, ts, http.MethodGet, "/v1/blocks/"+hash, tok, "", ""); got != http.StatusOK || body != "ordinary blob" {
		t.Errorf("GET /v1/blocks/<hash>: %d %.80q, want the blob", got, body)
	}
}
