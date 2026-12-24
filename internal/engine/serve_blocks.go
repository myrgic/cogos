// serve_blocks.go — HTTP endpoints for block sync protocol
//
// Phase 3 of the block sync protocol: remote blob exchange.
//
//	GET  /v1/blocks/{hash}     — retrieve a blob by hash
//	PUT  /v1/blocks/{hash}     — store a blob by hash
//	GET  /v1/blocks/manifest   — list all stored blobs (manifest exchange)
//	POST /v1/blocks/verify     — verify a list of hashes, return missing ones
//
// These endpoints enable workspace-to-workspace blob sync:
//  1. Workspace A gets B's manifest
//  2. Diffs against local manifest
//  3. GETs missing blobs by hash
//  4. Stores them locally
//
// Content is verified by hash on both read and write — the hash IS the address.
//
// ADR-084 Phase 2 digest resolution:
//
//	GET /v1/blobs/{digest}     — resolve a `sha256:<hex>` content digest to
//	                              raw blob bytes. Uses the BlobStore wired
//	                              into Process by G10; preserves manifest
//	                              Content-Type when available.
package engine

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
)

// registerBlockRoutes wires the block sync endpoints into the mux.
func (s *Server) registerBlockRoutes(mux *http.ServeMux) {
	s.route(mux, "GET /v1/blocks/manifest", s.handleBlocksManifest)
	s.route(mux, "POST /v1/blocks/verify", s.handleBlocksVerify)
	s.route(mux, "GET /v1/blocks/{hash}", s.handleBlockGet)
	s.route(mux, "PUT /v1/blocks/{hash}", s.handleBlockPut)
	s.route(mux, "GET /v1/blobs/{digest}", s.handleBlobGet)
}

// handleBlockGet returns blob content by hash, streaming the file to the
// response writer without buffering the full content in memory. This is
// required for multi-GB model shards that would otherwise OOM the server.
//
//	GET /v1/blocks/{hash}
//	200 → raw blob content (application/octet-stream)
//	404 → blob not found
func (s *Server) handleBlockGet(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	// 64 hex digits, not just 64 bytes: PathValue is the unescaped segment,
	// so "..%2F.." reaches here as "../..", and blobPath joins hash[:2] and
	// hash[2:] onto the store root. A 64-byte "../../vault/..." value used to
	// read any file the kernel can open.
	if !isBlobHashHex(hash) {
		http.Error(w, "invalid hash", http.StatusBadRequest)
		return
	}

	bs := NewBlobStore(s.cfg.WorkspaceRoot)
	f, err := bs.Open(hash)
	if err != nil {
		http.Error(w, "blob not found", http.StatusNotFound)
		return
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		http.Error(w, "stat failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Blob-Hash", hash)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", info.Size()))
	if _, err := io.Copy(w, f); err != nil {
		// Response headers already sent; log and move on. Client will see
		// a truncated body and can retry.
		slog.Warn("blocks: stream copy error", "hash", hash[:12], "err", err)
	}
}

// handleBlobGet resolves an ADR-084 content digest to raw blob bytes via
// the BlobStore wired into Process at startup (G10).
//
//	GET /v1/blobs/{digest}
//	   where digest = "sha256:<64-hex>"
//	200 → raw blob bytes; Content-Type from manifest if known, else
//	      application/octet-stream
//	400 → malformed digest (wrong prefix, wrong hex length, non-hex chars)
//	404 → digest is well-formed but no blob is stored for it
//	500 → BlobStore unavailable or read failure unrelated to not-found
//
// BlobStore stores raw hex per G10, so the `sha256:` prefix is stripped
// before delegating to Get(). The prefix is still required on the wire
// because that is the canonical ADR-084 digest form and lets us extend to
// other hash algorithms later without a route change.
func (s *Server) handleBlobGet(w http.ResponseWriter, r *http.Request) {
	digest := r.PathValue("digest")

	hexPart, ok := parseSHA256Digest(digest)
	if !ok {
		http.Error(w, "malformed digest: want sha256:<64-hex>", http.StatusBadRequest)
		return
	}

	bs := s.process.BlobStore()
	if bs == nil {
		http.Error(w, "blob store not initialized", http.StatusInternalServerError)
		return
	}

	content, err := bs.Get(hexPart)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			http.Error(w, "blob not found", http.StatusNotFound)
			return
		}
		slog.Warn("blobs: get failed", "digest", digest, "err", err)
		http.Error(w, "blob read failed", http.StatusInternalServerError)
		return
	}

	// Recover Content-Type from the manifest if available. List() is O(N)
	// in the number of stored blobs; acceptable for the current deployment
	// scale and matches the pattern used by handleBlocksManifest. A future
	// optimization (G-series) could add a direct lookup helper.
	contentType := "application/octet-stream"
	if entries, listErr := bs.List(); listErr == nil {
		for _, e := range entries {
			if e.Hash == hexPart && e.ContentType != "" {
				contentType = e.ContentType
				break
			}
		}
	}

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Blob-Digest", digest)
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(content)))
	_, _ = w.Write(content)
}

// parseSHA256Digest validates a `sha256:<64-hex>` digest string and returns
// the hex portion. Returns (hex, true) on success; ("", false) otherwise.
// The hex portion is normalized to lowercase because BlobStore stores hex in
// lowercase (hex.EncodeToString output).
func parseSHA256Digest(digest string) (string, bool) {
	const prefix = "sha256:"
	if !strings.HasPrefix(digest, prefix) {
		return "", false
	}
	hexPart := strings.ToLower(digest[len(prefix):])
	if len(hexPart) != 64 {
		return "", false
	}
	if _, err := hex.DecodeString(hexPart); err != nil {
		return "", false
	}
	return hexPart, true
}

// isBlobHashHex reports whether hash is a SHA-256 in lower-case hex, the only
// form the block store keys blobs by.
func isBlobHashHex(hash string) bool {
	if len(hash) != 64 {
		return false
	}
	for i := 0; i < len(hash); i++ {
		c := hash[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// openBlobFile opens a stored blob. Only a hex digest names a blob: anything
// else would be joined onto the store root as a path (see handleBlockGet).
func openBlobFile(hash, blobPath string) (*os.File, error) {
	if !isBlobHashHex(strings.ToLower(hash)) {
		return nil, errors.New("invalid blob hash")
	}
	return os.Open(blobPath)
}

// handleBlockPut stores a blob, verifying the hash matches the content.
// The body is streamed through a rolling SHA-256 hasher via io.TeeReader
// so multi-GB model shards never need to be buffered in memory.
//
//	PUT /v1/blocks/{hash}
//	Body: raw blob content
//	201 → stored successfully
//	400 → invalid hash or the request body could not be read
//	409 → hash mismatch
//	413 → the body is larger than the cap (Config.BlockPutMax, or
//	      Config.BlockPutLargeMax with blocks:write)
//	500 → the store failed
//	507 → the store's disk lacks room for the body plus blockPutDiskReserve
func (s *Server) handleBlockPut(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	if hash == "" || len(hash) != 64 {
		http.Error(w, "invalid hash", http.StatusBadRequest)
		return
	}

	// Per-request body cap: BlockPutMax for any live grant, BlockPutLargeMax
	// for a caller with block-write authority (blockPutLargeAllowed). A
	// declared length over it is refused before anything is written; a
	// chunked body is cut off by MaxBytesReader, and the store removes its
	// partial temp file, as it does on every other failure.
	limit := s.cfg.BlockPutMax()
	if s.blockPutLargeAllowed(r) {
		limit = s.cfg.BlockPutLargeMax()
	}
	if r.ContentLength > limit {
		writeBlockTooLarge(w, limit)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)

	ct := r.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/octet-stream"
	}

	bs := NewBlobStore(s.cfg.WorkspaceRoot)
	if err := bs.Init(); err != nil {
		http.Error(w, "init blob store: "+err.Error(), http.StatusInternalServerError)
		return
	}
	// Disk headroom: the declared body plus blockPutDiskReserve must fit in
	// the store's free space. A chunked body declares no length, so only the
	// reserve is checked for it. Where free space cannot be read the check
	// is skipped.
	if free, err := diskFreeBytes(bs.root); err == nil {
		need := blockPutDiskReserve + max(r.ContentLength, 0)
		if free < uint64(need) {
			writeJSONError(w, http.StatusInsufficientStorage, "insufficient_storage",
				fmt.Sprintf("the block store has %d bytes free; this PUT needs %d (body plus a %d-byte reserve)", free, need, blockPutDiskReserve))
			return
		}
	}

	// Storage is content-addressed; the URL-provided hash is the expected
	// hash. StoreReaderVerified streams the body to a temp file under the
	// store while hashing, and renames it into place only on a hash match,
	// so memory use does not grow with the blob size. Concurrent PUTs of the
	// same hash are serialised at the final rename by the store's ingest
	// lock, so the blob is stored and listed once.
	actual, size, err := bs.StoreReaderVerified(r.Body, hash, ct)
	if errors.Is(err, ErrBlobHashMismatch) {
		slog.Warn("blocks: hash mismatch on PUT", "expected", hash[:12], "actual", actual[:12])
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error":    "hash mismatch",
			"expected": hash,
			"actual":   actual,
		})
		return
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeBlockTooLarge(w, limit)
		return
	}
	if errors.Is(err, ErrBlobRead) {
		http.Error(w, "write error: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, "store failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	slog.Info("blocks: stored", "hash", hash[:12], "size", size)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"stored": true,
		"hash":   hash,
		"size":   size,
	})
}

// writeBlockTooLarge answers a PUT whose body is over the cap.
func writeBlockTooLarge(w http.ResponseWriter, limit int64) {
	writeJSONError(w, http.StatusRequestEntityTooLarge, "body_too_large",
		fmt.Sprintf("block body exceeds the %d-byte cap (block_put_max_bytes; a grant with blocks:write gets block_put_large_max_bytes)", limit))
}

// blockPutDiskReserve is the free space a block PUT must leave on the store's
// disk beyond its declared body.
const blockPutDiskReserve int64 = 256 << 20

// blockPutLargeAllowed reports whether r may PUT a body up to
// Config.BlockPutLargeMax: its grant holds blocks:write (or write, or
// node-root), or the grant gate is off.
func (s *Server) blockPutLargeAllowed(r *http.Request) bool {
	if s.grantAuthDisabled() {
		return true
	}
	g, ok := grantFromContext(r.Context())
	if !ok {
		return true // no grant in the context: the gate did not run
	}
	return grantSatisfiesScope(g, ScopeBlocksWrite)
}

// handleBlocksManifest returns the full blob manifest.
//
//	GET /v1/blocks/manifest
//	200 → { blobs: [...], total_size: N, count: N }
func (s *Server) handleBlocksManifest(w http.ResponseWriter, r *http.Request) {
	bs := NewBlobStore(s.cfg.WorkspaceRoot)
	entries, err := bs.List()
	if err != nil {
		http.Error(w, "list blobs: "+err.Error(), http.StatusInternalServerError)
		return
	}

	var totalSize int64
	for _, e := range entries {
		totalSize += e.Size
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"blobs":      entries,
		"count":      len(entries),
		"total_size": totalSize,
	})
}

// handleBlocksVerify accepts a list of hashes and returns which ones are missing locally.
//
//	POST /v1/blocks/verify
//	Body: { "hashes": ["abc123...", "def456..."] }
//	200 → { "missing": ["def456..."], "present": ["abc123..."] }
func (s *Server) handleBlocksVerify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Hashes []string `json:"hashes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "parse body: "+err.Error(), http.StatusBadRequest)
		return
	}

	bs := NewBlobStore(s.cfg.WorkspaceRoot)
	var missing, present []string
	for _, h := range req.Hashes {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if bs.Exists(h) {
			present = append(present, h)
		} else {
			missing = append(missing, h)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"missing": missing,
		"present": present,
	})
}
