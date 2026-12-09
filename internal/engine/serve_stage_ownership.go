// serve_stage_ownership.go — /v1/stage/ownership routes over the ownership
// record (stage_ownership.go; RFC draft stage-into-the-kernel, section 8).
//
//	GET  /v1/stage/ownership            every subject that has been written
//	GET  /v1/stage/ownership/{subject}  one subject, python by default
//	POST /v1/stage/ownership/{subject}  flip: {owner, expected_fence, reason}
//
// The family is carved out of the blanket GET exemption, so a read needs a
// live grant (any scope) and a flip needs ScopeAdmin (serve_grant_auth.go).
// A flip decides which side may write a room's or a group's state, so it sits
// with the credential-issuing authority rather than with ordinary writes.
// Python reads the record through the GET routes and refuses a write to
// anything the kernel owns; the kernel asks Server.StageKernelMayWrite.
package engine

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// stageOwnershipRoutePrefix is gated on every method by isGrantExemptRequest
// and requiredScopeForRequest.
const stageOwnershipRoutePrefix = "/v1/stage/ownership"

// isStageOwnershipRoutePath reports whether path is in the ownership family,
// matched on a path-segment boundary so "/v1/stage/ownershipx" is not swept in.
func isStageOwnershipRoutePath(path string) bool {
	return path == stageOwnershipRoutePrefix || strings.HasPrefix(path, stageOwnershipRoutePrefix+"/")
}

func (s *Server) registerStageOwnershipRoutes(mux *http.ServeMux) {
	s.route(mux, "GET "+stageOwnershipRoutePrefix, s.handleStageOwnershipList)
	s.route(mux, "GET "+stageOwnershipRoutePrefix+"/{subject}", s.handleStageOwnershipGet)
	s.route(mux, "POST "+stageOwnershipRoutePrefix+"/{subject}", s.handleStageOwnershipSet)
}

// StageKernelMayWrite reports whether the kernel may write subject
// ("room:<id>" or "group:<name>"): true only when the ownership record names
// the kernel as its owner. With no record loaded (a log that failed to
// replay), or after a write failed (the change may have been recorded, and
// only a restart re-reads the log), the answer is always false and the GET
// routes answer 503.
func (s *Server) StageKernelMayWrite(subject string) bool {
	return s.stageOwnership.KernelMayWrite(subject)
}

func (s *Server) stageOwnershipOr503(w http.ResponseWriter) *StageOwnershipStore {
	if s.stageOwnership == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable",
			"the stage ownership record is not loaded; see the kernel log")
		return nil
	}
	return s.stageOwnership
}

func writeStageOwnershipError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrStageOwnershipInvalid):
		writeJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, ErrStageOwnershipConflict):
		writeJSONError(w, http.StatusConflict, "fence_conflict", err.Error())
	case errors.Is(err, ErrStageOwnershipUnavailable):
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal", "stage ownership error")
	}
}

// handleStageOwnershipList serves GET /v1/stage/ownership.
func (s *Server) handleStageOwnershipList(w http.ResponseWriter, r *http.Request) {
	st := s.stageOwnershipOr503(w)
	if st == nil {
		return
	}
	subjects, err := st.List()
	if err != nil {
		writeStageOwnershipError(w, err)
		return
	}
	writeRoomJSON(w, http.StatusOK, map[string]any{
		"subjects":      subjects,
		"default_owner": StageOwnerPython,
	})
}

// handleStageOwnershipGet serves GET /v1/stage/ownership/{subject}.
func (s *Server) handleStageOwnershipGet(w http.ResponseWriter, r *http.Request) {
	st := s.stageOwnershipOr503(w)
	if st == nil {
		return
	}
	rec, err := st.Get(r.PathValue("subject"))
	if err != nil {
		writeStageOwnershipError(w, err)
		return
	}
	writeRoomJSON(w, http.StatusOK, rec)
}

// stageOwnershipSetBody is the POST /v1/stage/ownership/{subject} request.
// expected_fence is a pointer so a missing field is refused rather than read
// as 0, which would silently pass for any subject never written.
type stageOwnershipSetBody struct {
	Owner         string  `json:"owner"`
	ExpectedFence *uint64 `json:"expected_fence"`
	Reason        string  `json:"reason"`
}

// handleStageOwnershipSet serves POST /v1/stage/ownership/{subject}. 200 with
// the record after the change; 400 on a bad subject, owner, fence or reason;
// 409 with the current record's fence named when expected_fence is stale;
// 503 once a write has failed, on this and every other ownership route.
func (s *Server) handleStageOwnershipSet(w http.ResponseWriter, r *http.Request) {
	st := s.stageOwnershipOr503(w)
	if st == nil {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var body stageOwnershipSetBody
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "body must be JSON {owner, expected_fence, reason}")
		return
	}
	if body.ExpectedFence == nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "expected_fence is required")
		return
	}
	rec, err := st.Set(r.PathValue("subject"), body.Owner, *body.ExpectedFence, stageOwnershipCaller(r), body.Reason)
	if err != nil {
		writeStageOwnershipError(w, err)
		return
	}
	writeRoomJSON(w, http.StatusOK, rec)
}

// stageOwnershipCaller names who made a change: the verified grant's surface,
// with its actor when it acts for one. With the grant gate disabled no grant
// is attached and the caller is the local node admin.
func stageOwnershipCaller(r *http.Request) string {
	g, ok := grantFromContext(r.Context())
	if !ok || g == nil {
		return "local-admin"
	}
	if g.Actor != "" {
		return g.Surface + "/" + g.Actor
	}
	return g.Surface
}
