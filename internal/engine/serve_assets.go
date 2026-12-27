// serve_assets.go — GET /v1/assets and GET /v1/assets/{hash}: the asset
// observatory's read surface (RFC asset-observatory-and-kernel-managed-stores
// slice A2).
//
// Both routes only read the observatory's snapshot (internal/providers/assets,
// a leaf package). They never serve blob bytes; those stay behind
// /v1/blocks. Because a listing carries every digest in the store, the same
// as GET /v1/blocks/manifest, both routes need ScopeBlocksRead and are
// loopback-only for CORS.
package engine

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/myrgic/cogos/internal/providers/assets"
)

// assetsQuery filters a snapshot. Empty fields match everything.
type assetsQuery struct {
	Drift   string // a drift kind, or "any"
	Verify  string // ok | mismatch | unverified | missing
	Present string // "true" | "false"
	Limit   int
}

func filterAssets(snap *assets.Snapshot, q assetsQuery) []assets.Row {
	out := []assets.Row{}
	for _, r := range snap.Rows {
		if q.Verify != "" && r.Verify != q.Verify {
			continue
		}
		if q.Present == "true" && !r.Present || q.Present == "false" && r.Present {
			continue
		}
		if q.Drift != "" {
			match := false
			for _, d := range r.Drift {
				if q.Drift == "any" || d == q.Drift {
					match = true
				}
			}
			if !match {
				continue
			}
		}
		out = append(out, r)
		if q.Limit > 0 && len(out) >= q.Limit {
			break
		}
	}
	return out
}

// findAsset accepts a bare hex hash or sha256:<hex>.
func findAsset(snap *assets.Snapshot, id string) (assets.Row, bool) {
	h := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(id), "sha256:"))
	for _, r := range snap.Rows {
		if r.Hash == h {
			return r, true
		}
	}
	return assets.Row{}, false
}

func (s *Server) handleAssetsList(w http.ResponseWriter, r *http.Request) {
	snap, err := assets.Global().Latest(s.cfg.WorkspaceRoot)
	if err != nil {
		http.Error(w, "asset observatory has no observation yet", http.StatusServiceUnavailable)
		return
	}
	q := assetsQuery{
		Drift:   r.URL.Query().Get("drift"),
		Verify:  r.URL.Query().Get("verify"),
		Present: r.URL.Query().Get("present"),
	}
	if l := r.URL.Query().Get("limit"); l != "" {
		var n int
		if err := json.Unmarshal([]byte(l), &n); err != nil || n < 0 {
			http.Error(w, "limit must be a non-negative integer", http.StatusBadRequest)
			return
		}
		q.Limit = n
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"observed_at": snap.ObservedAt,
		"summary":     snap.Summary,
		"assets":      filterAssets(snap, q),
	})
}

func (s *Server) handleAssetGet(w http.ResponseWriter, r *http.Request) {
	snap, err := assets.Global().Latest(s.cfg.WorkspaceRoot)
	if err != nil {
		http.Error(w, "asset observatory has no observation yet", http.StatusServiceUnavailable)
		return
	}
	row, ok := findAsset(snap, r.PathValue("hash"))
	if !ok {
		http.Error(w, "asset not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(row)
}
