package unifi

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
)

// Authorizer reports whether a request may read network inventory. The kernel
// passes a check for a verified grant with the network:read scope.
type Authorizer func(*http.Request) bool

// HTTPHandler serves the read-only HTTP surface for periodic observers that
// should not hold an MCP (write-scoped) grant:
//
//	GET /v1/unifi/devices?offset=&limit=&filter=
//	GET /v1/unifi/clients?offset=&limit=&filter=
//
// The body is the console's page, redacted: {"result": {offset, limit,
// count, totalCount, data: [...]}}. 503 with {"error": ...} when the connector
// is not configured or the console can't be read; 403 when auth fails. auth
// must be non-nil; a nil auth refuses everything.
func HTTPHandler(p *Provider, auth Authorizer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if auth == nil || !auth(r) {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "network:read grant required"})
			return
		}
		var suffix string
		switch r.PathValue("kind") {
		case "devices":
			suffix = "/devices"
		case "clients":
			suffix = "/clients"
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "unknown resource; use devices or clients"})
			return
		}
		q := url.Values{}
		for _, k := range []string{"offset", "limit"} {
			if v := r.URL.Query().Get(k); v != "" {
				n, err := strconv.Atoi(v)
				if err != nil || n < 0 {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": k + " must be a non-negative integer"})
					return
				}
				if k == "limit" && n > 200 {
					n = 200
				}
				q.Set(k, strconv.Itoa(n))
			}
		}
		if f := r.URL.Query().Get("filter"); f != "" {
			q.Set("filter", f)
		}
		c, _, err := p.get()
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error(), "configured": false})
			return
		}
		site, err := c.SiteID(r.Context())
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
			return
		}
		v, err := c.Get(r.Context(), "/v1/sites/"+site+suffix, q)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"result": v})
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
