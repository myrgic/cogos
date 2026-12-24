// serve_stage_import_access.go — what the Stage importer's operator route
// (internal/engine/stageimportop) needs from the live Server, and the auth
// classification of that route on the main listener.
//
// The importer (internal/engine/stageimport) imports this package, so its
// route cannot be registered here; stageimportop registers it through
// RegisterHTTPExtensions from cmd/cogos. It runs in-process on this Server's
// own stores: the room board signed with the node's own device key, the share
// link store, the blob store and the Stage room map (StageRoomMap). A second
// process opening the same ledger buckets would keep a second in-memory view
// of each store, so the import is never run from one.
package engine

import (
	"net/http"
	"strings"
)

// StageImportRoutePrefix is the operator route family of the Stage import
// (stageimportop). Every method needs a grant with ScopeAdmin
// (requiredScopeForRequest), GET included (isGrantExemptRequest), and the
// handlers themselves refuse a non-loopback caller.
const StageImportRoutePrefix = "/v1/stage/import"

// isStageImportRoutePath matches the family on a path-segment boundary.
func isStageImportRoutePath(path string) bool {
	return path == StageImportRoutePrefix || strings.HasPrefix(path, StageImportRoutePrefix+"/")
}

// RoomBoard returns the server's room board store (nil only on a Server that
// was not built by NewServer).
func (s *Server) RoomBoard() *RoomBoardStore {
	if s == nil {
		return nil
	}
	return s.roomBoard
}

// ShareLinks returns the server's share-link store.
func (s *Server) ShareLinks() *ShareLinkStore {
	if s == nil {
		return nil
	}
	return s.shareLinks
}

// BlobStore returns the process's shared blob store, nil when there is none.
func (s *Server) BlobStore() *BlobStore {
	if s == nil || s.process == nil {
		return nil
	}
	return s.process.BlobStore()
}

// StageOperatorCaller names who made an operator request: the verified
// grant's surface (with its actor), or "local-admin" when the grant gate is
// disabled. It is the same attribution the ownership flip records.
func StageOperatorCaller(r *http.Request) string {
	return stageOwnershipCaller(r)
}

// GrantAuthDisabled reports whether this Server runs with the write-route
// grant gate off (write_route_grant_auth_disabled). The Stage import routes
// refuse to run then: loopback is not an authentication boundary (a tunnel
// such as cloudflared delivers remote requests from 127.0.0.1), the admin
// grant is.
func (s *Server) GrantAuthDisabled() bool {
	return s != nil && s.grantAuthDisabled()
}

// RequestHasAdminGrant reports whether the grant gate verified a grant
// carrying ScopeAdmin for r. A request that never passed the gate has none.
func RequestHasAdminGrant(r *http.Request) bool {
	g, ok := grantFromContext(r.Context())
	return ok && grantHasScope(g, ScopeAdmin)
}
