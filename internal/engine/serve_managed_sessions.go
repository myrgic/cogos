// serve_managed_sessions.go — ADR-093 §7 HTTP surface + event WebSocket for
// kernel-managed agent sessions (today: the hermes-acp driver).
//
//	GET    /v1/managed-sessions[?room=<r>]         list (optionally one room), with idle time, owner/lease and process cost
//	GET    /v1/managed-sessions/summary            count, by state/owner/class, processes, RSS, reaper settings, recent reaps
//	POST   /v1/managed-sessions                    create / fork / load  {driver, class, profile, cwd, room, fork_of, load, mcp_servers, owner, lease_ttl_secs}
//	GET    /v1/managed-sessions/{id}               one session
//	DELETE /v1/managed-sessions/{id}               detach (idempotent)
//	POST   /v1/managed-sessions/{id}/resume        attach an on-disk session (session/load; idempotent)  {cwd, mcp_servers, owner, lease_ttl_secs}
//	POST   /v1/managed-sessions/{id}/lease         renew / set / clear the client lease  {owner, ttl_secs, clear, active}
//	POST   /v1/managed-sessions/{id}/detach        stop the process, keep the session resumable (record kept; DELETE forgets it)
//	POST   /v1/managed-sessions/{id}/prompt        {prompt: "text" | [ACP content blocks]} -> 202 {turn_id}
//	POST   /v1/managed-sessions/{id}/cancel        session/cancel
//	POST   /v1/managed-sessions/{id}/mode          {mode_id}
//	POST   /v1/managed-sessions/{id}/model         {model_id}  (ACP session/set_model, else set_config_option "model"; re-applied after a crash-restart)
//	POST   /v1/managed-sessions/{id}/permission    {request_id, option_id}  (only "" option_id = cancelled; any option id is
//	                                                  refused 403 typed_approval_required: the owner answers at /v1/approvals/<hold_id>)
//	GET    /v1/managed-sessions/{id}/events?since=N
//	       WebSocket when the request is an upgrade: a "hello" frame, then
//	       every retained event with seq > N, then the live tail. A plain
//	       GET returns the same replay as JSON (no live tail).
//
// Every route, reads and the WS upgrade included, goes through the grant-auth
// gate and requires scope managed-sessions (requiredScopeForRequest): a
// session's events are its prompts and its agent's text. A grant holding only
// managed-sessions:class:<name> reads and drives sessions of that class; the
// summary spans classes and refuses it. GET .../classes needs any live grant
// and shows a grant the classes it may use. A session records the creating
// grant's actor and an optional room.
//
//	curl -H "X-Cogos-Grant: <grant with managed-sessions>" http://localhost:6931/v1/managed-sessions
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

func (s *Server) registerManagedSessionRoutes(mux *http.ServeMux) {
	s.route(mux, "GET /v1/managed-sessions", s.handleManagedSessionList)
	s.route(mux, "GET /v1/managed-sessions/classes", s.handleManagedSessionClasses)
	s.route(mux, "GET /v1/managed-sessions/summary", s.handleManagedSessionSummary)
	s.route(mux, "POST /v1/managed-sessions/{id}/lease", s.handleManagedSessionLease)
	s.route(mux, "POST /v1/managed-sessions/{id}/detach", s.handleManagedSessionDetach)
	s.route(mux, "POST /v1/managed-sessions", s.handleManagedSessionCreate)
	s.route(mux, "GET /v1/managed-sessions/{id}", s.handleManagedSessionGet)
	s.route(mux, "DELETE /v1/managed-sessions/{id}", s.handleManagedSessionDelete)
	s.route(mux, "POST /v1/managed-sessions/{id}/resume", s.handleManagedSessionResume)
	s.route(mux, "POST /v1/managed-sessions/{id}/prompt", s.handleManagedSessionPrompt)
	s.route(mux, "POST /v1/managed-sessions/{id}/cancel", s.handleManagedSessionCancel)
	s.route(mux, "POST /v1/managed-sessions/{id}/mode", s.handleManagedSessionMode)
	s.route(mux, "POST /v1/managed-sessions/{id}/model", s.handleManagedSessionModel)
	s.route(mux, "POST /v1/managed-sessions/{id}/permission", s.handleManagedSessionPermission)
	s.route(mux, "GET /v1/managed-sessions/{id}/events", s.handleManagedSessionEvents)
}

// managedSessionStatus maps driver errors onto HTTP statuses.
func managedSessionStatus(err error) (int, string) {
	switch {
	case errors.Is(err, ErrManagedSessionNotFound), errors.Is(err, ErrPermissionNotFound):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, ErrInvalidManagedSession):
		return http.StatusBadRequest, "invalid_request"
	case errors.Is(err, ErrManagedSessionForbidden):
		return http.StatusForbidden, "forbidden"
	case errors.Is(err, ErrPermissionTypedOnly):
		return http.StatusForbidden, "typed_approval_required"
	case errors.Is(err, ErrModeBypassesApproval):
		return http.StatusForbidden, "mode_bypasses_approval"
	case errors.Is(err, ErrTurnInFlight), errors.Is(err, ErrSessionNotLive):
		return http.StatusConflict, "conflict"
	default:
		return http.StatusBadGateway, "agent_error"
	}
}

func writeManagedSessionError(w http.ResponseWriter, err error) {
	status, kind := managedSessionStatus(err)
	writeJSONError(w, status, kind, err.Error())
}

// managedSessionVisible returns the test for which sessions the caller may see
// or act on. A worker started from a Stage room holds that room's text, so its
// session goes by the room's rule, as its run does (runVisible). Every other
// session is open to any caller the grant gate let through.
func (s *Server) managedSessionVisible(r *http.Request) func(id, owner string) bool {
	workerOf := s.managedSessionWorkers()
	_, known := grantFromContext(r.Context())
	known = known || s.grantAuthDisabled()
	return func(id, owner string) bool {
		run := workerOf(id, owner)
		return run == nil || (known && s.runVisible(r, run))
	}
}

// managedSessionWorkers returns the lookup from a session to the run started
// from a Stage room that it belongs to, nil for every other session.
func (s *Server) managedSessionWorkers() func(id, owner string) *Run {
	runs := map[string]*Run{} // by session id
	if s.runBoard != nil {
		for _, run := range s.runBoard.StageRuns(func(run *Run) bool { return run.Executor.Ref != nil }) {
			runs[*run.Executor.Ref] = run
		}
	}
	return func(id, owner string) *Run {
		run := runs[id]
		if runID, ok := strings.CutPrefix(owner, stageWorkOwnerPrefix); ok && run == nil && s.runBoard != nil {
			run, _ = s.runBoard.Get(runID) // its session was made a moment ago
		}
		if run == nil || run.Stage == nil {
			return nil
		}
		return run
	}
}

// managedSessionOwner is the live session's owner, "" for a cold or unknown id.
func (s *Server) managedSessionOwner(id string) string {
	if s.managedSessions != nil {
		if sess := s.managedSessions.Get(id); sess != nil {
			return sess.Info().Owner
		}
	}
	return ""
}

// managedSessionWorker reports whether the session is a Stage room's worker.
func (s *Server) managedSessionWorker(id string) bool {
	return id != "" && s.managedSessionWorkers()(id, s.managedSessionOwner(id)) != nil
}

// managedSessionHidden answers 404 and reports true for a session the caller
// may not see.
func (s *Server) managedSessionHidden(w http.ResponseWriter, r *http.Request, id string) bool {
	if id == "" || s.managedSessionVisible(r)(id, s.managedSessionOwner(id)) {
		return false
	}
	writeJSONError(w, http.StatusNotFound, "not_found", "no managed session "+id)
	return true
}

func (s *Server) managedSession(w http.ResponseWriter, r *http.Request) *HermesACPSession {
	id := r.PathValue("id")
	sess := s.managedSessions.Get(id)
	if sess == nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "no managed session "+id)
		return nil
	}
	if s.managedSessionHidden(w, r, id) {
		return nil
	}
	if allow := managedSessionClassAuthority(r); allow != nil && !allow(sess.class) {
		writeJSONError(w, http.StatusForbidden, "forbidden", "grant does not permit sessions of this runtime class")
		return nil
	}
	return sess
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(v); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body: "+err.Error())
		return false
	}
	return true
}

func (s *Server) handleManagedSessionList(w http.ResponseWriter, r *http.Request) {
	sessions := s.managedSessions.ListDetailed(r.Context())
	visible := s.managedSessionVisible(r)
	sessions = slices.DeleteFunc(sessions, func(info ManagedSessionInfo) bool { return !visible(info.SessionID, info.Owner) })
	if allow := managedSessionClassAuthority(r); allow != nil {
		kept := sessions[:0:0]
		for _, info := range sessions {
			if allow(info.Class) {
				kept = append(kept, info)
			}
		}
		sessions = kept
	}
	if room := r.URL.Query().Get("room"); room != "" {
		kept := sessions[:0:0]
		for _, info := range sessions {
			if info.Room == room {
				kept = append(kept, info)
			}
		}
		sessions = kept
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (s *Server) handleManagedSessionClasses(w http.ResponseWriter, r *http.Request) {
	if s.managedSessions == nil {
		writeJSONResp(w, http.StatusOK, map[string]any{"classes": []ManagedSessionClassStatus{}})
		return
	}
	allow := managedSessionClassAuthority(r)
	ctx := r.Context()
	names := s.managedSessions.ClassNames()
	out := make([]ManagedSessionClassStatus, 0, len(names))
	for _, name := range names {
		if allow != nil && !allow(name) {
			continue
		}
		out = append(out, s.managedSessions.ClassStatus(ctx, name))
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"classes": out})
}

type managedSessionCreateRequest struct {
	Driver string `json:"driver"`
	HermesACPOpts
}

func (s *Server) handleManagedSessionCreate(w http.ResponseWriter, r *http.Request) {
	var req managedSessionCreateRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Driver != "" && req.Driver != DriverHermesACP {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "unsupported driver "+strconvQuote(req.Driver)+" (supported: hermes-acp)")
		return
	}
	if req.ForkOf != "" && req.Load != "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "fork_of and load are mutually exclusive")
		return
	}
	if s.managedSessionHidden(w, r, req.ForkOf) || s.managedSessionHidden(w, r, req.Load) {
		return
	}
	if s.managedSessionWorker(req.ForkOf) {
		// The fork would hold the room's text and answer to no room.
		writeJSONError(w, http.StatusConflict, "conflict", "a session started from a Stage room cannot be forked")
		return
	}
	req.Actor = actorFromRequest(r)
	req.AllowClass = managedSessionClassAuthority(r)
	req.Restricted = managedSessionRestricted(r)
	// The session outlives this request: only the handshake is bounded by it.
	sess, err := s.managedSessions.Create(r.Context(), req.HermesACPOpts)
	if err != nil {
		writeManagedSessionError(w, err)
		return
	}
	writeJSONResp(w, http.StatusCreated, sess.Info())
}

// managedSessionRestricted reports whether the caller may not choose a
// session's MCP servers, profile or cwd (HermesACPOpts.Restricted): its
// verified grant holds neither write nor node-root. No grant in the context
// means the grant gate is disabled, which is unrestricted as before.
func managedSessionRestricted(r *http.Request) bool {
	g, ok := grantFromContext(r.Context())
	if !ok {
		return false
	}
	return !grantHasScope(g, ScopeWrite)
}

// actorFromRequest is the authenticated grant's actor, "" when the request
// carries no grant (gate disabled) or a legacy surface grant. It is the only
// source of a session's actor; request bodies are never consulted.
func actorFromRequest(r *http.Request) string {
	if g, ok := grantFromContext(r.Context()); ok {
		return g.Actor
	}
	return ""
}

func (s *Server) handleManagedSessionResume(w http.ResponseWriter, r *http.Request) {
	var req HermesACPOpts
	if r.ContentLength != 0 && !decodeBody(w, r, &req) {
		return
	}
	req.Load, req.ForkOf = r.PathValue("id"), ""
	if s.managedSessionHidden(w, r, req.Load) {
		return
	}
	req.Actor = actorFromRequest(r)
	req.AllowClass = managedSessionClassAuthority(r)
	req.Restricted = managedSessionRestricted(r)
	sess, err := s.managedSessions.Create(r.Context(), req)
	if err != nil {
		writeManagedSessionError(w, err)
		return
	}
	writeJSONResp(w, http.StatusOK, sess.Info())
}

func (s *Server) handleManagedSessionGet(w http.ResponseWriter, r *http.Request) {
	if sess := s.managedSession(w, r); sess != nil {
		writeJSONResp(w, http.StatusOK, s.managedSessions.InfoDetailed(r.Context(), sess))
	}
}

// handleManagedSessionSummary reports what the driver holds and costs. The
// counts cover every runtime class, so a grant restricted to some of them is
// refused and may list its sessions instead.
func (s *Server) handleManagedSessionSummary(w http.ResponseWriter, r *http.Request) {
	if s.managedSessions == nil {
		writeJSONResp(w, http.StatusOK, ManagedSessionSummary{ByState: map[string]int{}, ByOwner: map[string]int{}, ByClass: map[string]int{}, RecentReaps: []ReapRecord{}})
		return
	}
	if managedSessionClassAuthority(r) != nil {
		writeJSONError(w, http.StatusForbidden, "forbidden", "the summary covers every runtime class; a class-scoped grant may list its sessions instead")
		return
	}
	sum := s.managedSessions.Summary(r.Context())
	visible := s.managedSessionVisible(r)
	sum.RecentReaps = slices.DeleteFunc(sum.RecentReaps, func(rec ReapRecord) bool { return !visible(rec.SessionID, rec.Owner) })
	writeJSONResp(w, http.StatusOK, sum)
}

// handleManagedSessionLease renews the session's lease (no body or {}), sets
// or moves it ({owner, ttl_secs}), or drops it ({clear: true}). Renewing is
// not activity: it does not reset the idle clock (managed_session_reaper.go).
func (s *Server) handleManagedSessionLease(w http.ResponseWriter, r *http.Request) {
	sess := s.managedSession(w, r)
	if sess == nil {
		return
	}
	var req struct {
		Owner   string `json:"owner"`
		TTLSecs int    `json:"ttl_secs"`
		Clear   bool   `json:"clear"`
		Active  bool   `json:"active"` // the owner reports work in the session (a background delegation): activity
	}
	if r.ContentLength != 0 && !decodeBody(w, r, &req) {
		return
	}
	if err := sess.RenewLease(req.Owner, time.Duration(req.TTLSecs)*time.Second, req.Clear, req.Active); err != nil {
		writeManagedSessionError(w, err)
		return
	}
	writeJSONResp(w, http.StatusOK, sess.Info())
}

// handleManagedSessionDetach is ADR-093 Detach for a client: the process goes,
// the session stays resumable (its record is kept, unlike DELETE).
func (s *Server) handleManagedSessionDetach(w http.ResponseWriter, r *http.Request) {
	if s.managedSessionHidden(w, r, r.PathValue("id")) {
		return
	}
	if err := s.managedSessions.DetachAuthorized(r.PathValue("id"), managedSessionClassAuthority(r)); err != nil {
		writeManagedSessionError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleManagedSessionDelete(w http.ResponseWriter, r *http.Request) {
	if s.managedSessionHidden(w, r, r.PathValue("id")) {
		return
	}
	// Resident or cold, the caller needs authority over the session's class.
	if err := s.managedSessions.DeleteAuthorized(r.PathValue("id"), managedSessionClassAuthority(r)); err != nil {
		writeJSONError(w, http.StatusForbidden, "forbidden", "grant does not permit sessions of this runtime class")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleManagedSessionPrompt(w http.ResponseWriter, r *http.Request) {
	sess := s.managedSession(w, r)
	if sess == nil {
		return
	}
	var req struct {
		Prompt json.RawMessage `json:"prompt"`
		// IfBusy says what to do when a turn is already running: "reject"
		// (default; 409) or "forward" (send the text into the running turn
		// as the agent's own redirect; 202 with forwarded=true and the id of
		// the turn it joined).
		IfBusy string `json:"if_busy"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if len(req.Prompt) == 0 || string(req.Prompt) == "null" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "prompt is required")
		return
	}
	if req.IfBusy != "" && req.IfBusy != "reject" && req.IfBusy != "forward" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", `if_busy must be "reject" or "forward"`)
		return
	}
	turn, err := sess.Prompt(req.Prompt)
	if errors.Is(err, ErrTurnInFlight) && req.IfBusy == "forward" {
		turn, err = sess.Redirect(req.Prompt)
		if errors.Is(err, ErrNoTurnInFlight) { // it ended in between: an ordinary turn
			turn, err = sess.Prompt(req.Prompt)
		} else if err == nil {
			writeJSONResp(w, http.StatusAccepted, map[string]any{"turn_id": turn, "session_id": sess.ID(), "forwarded": true})
			return
		}
	}
	if err != nil {
		writeManagedSessionError(w, err)
		return
	}
	writeJSONResp(w, http.StatusAccepted, map[string]any{"turn_id": turn, "session_id": sess.ID()})
}

func (s *Server) handleManagedSessionCancel(w http.ResponseWriter, r *http.Request) {
	sess := s.managedSession(w, r)
	if sess == nil {
		return
	}
	if err := sess.Cancel(); err != nil {
		writeManagedSessionError(w, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleManagedSessionMode(w http.ResponseWriter, r *http.Request) {
	sess := s.managedSession(w, r)
	if sess == nil {
		return
	}
	var req struct {
		ModeID string `json:"mode_id"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.ModeID == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "mode_id is required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := sess.SetMode(ctx, req.ModeID); err != nil {
		writeManagedSessionError(w, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "mode_id": req.ModeID})
}

func (s *Server) handleManagedSessionModel(w http.ResponseWriter, r *http.Request) {
	sess := s.managedSession(w, r)
	if sess == nil {
		return
	}
	var req struct {
		ModelID string `json:"model_id"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.ModelID == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "model_id is required")
		return
	}
	// set_model rebuilds the agent (Hermes keeps history); allow longer than set_mode.
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if err := sess.SetModel(ctx, req.ModelID); err != nil {
		writeManagedSessionError(w, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "model_id": req.ModelID})
}

func (s *Server) handleManagedSessionPermission(w http.ResponseWriter, r *http.Request) {
	sess := s.managedSession(w, r)
	if sess == nil {
		return
	}
	var req struct {
		RequestID string `json:"request_id"`
		OptionID  string `json:"option_id"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if err := sess.ResolvePermission(req.RequestID, req.OptionID); err != nil {
		writeManagedSessionError(w, err)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
}

// managedEventsHello is the first WS frame (and the plain-GET envelope).
type managedEventsHello struct {
	Kind      string `json:"kind"` // "hello"
	SessionID string `json:"session_id"`
	State     string `json:"state"`
	Since     uint64 `json:"since"`
	OldestSeq uint64 `json:"oldest_seq"`
	LastSeq   uint64 `json:"last_seq"`
	// Gap is true when events after `since` were already evicted from the
	// ring; the client should refetch history from the agent's own store.
	Gap bool `json:"gap"`
}

func (s *Server) handleManagedSessionEvents(w http.ResponseWriter, r *http.Request) {
	sess := s.managedSession(w, r)
	if sess == nil {
		return
	}
	var since uint64
	if v := r.URL.Query().Get("since"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "since must be a non-negative integer")
			return
		}
		since = n
	}

	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		sub := sess.Events().Subscribe(since, 1)
		sess.Events().Unsubscribe(sub)
		writeJSONResp(w, http.StatusOK, map[string]any{
			"hello":  managedEventsHello{Kind: "hello", SessionID: sess.ID(), State: sess.State().String(), Since: since, OldestSeq: sub.OldestSeq, LastSeq: sub.LastSeq, Gap: sub.Gap},
			"events": sub.Replay,
		})
		return
	}

	// A WS stream outlives the server's Read/WriteTimeout; clear them before
	// the hijack (the deadlines would otherwise carry onto the raw conn).
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return // Accept already wrote the error response
	}
	defer c.CloseNow()
	ctx := c.CloseRead(r.Context()) // the stream is server→client only
	// Attaching is activity; holding the stream open afterwards is not
	// (a client keeps one per session for its whole life).
	sess.touch()

	sub := sess.Events().Subscribe(since, 1024)
	defer sess.Events().Unsubscribe(sub)
	send := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return c.Write(wctx, websocket.MessageText, b)
	}
	hello := managedEventsHello{Kind: "hello", SessionID: sess.ID(), State: sess.State().String(), Since: since, OldestSeq: sub.OldestSeq, LastSeq: sub.LastSeq, Gap: sub.Gap}
	if send(hello) != nil {
		return
	}
	for _, ev := range sub.Replay {
		if send(ev) != nil {
			return
		}
	}
	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	for {
		select {
		case ev, ok := <-sub.Live:
			if !ok {
				// Ring closed (session deleted) or this client fell behind;
				// either way the client reconnects with since=<last seq>.
				_ = c.Close(websocket.StatusGoingAway, "event stream ended; reconnect with since")
				return
			}
			if send(ev) != nil {
				return
			}
		case <-ping.C:
			pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := c.Ping(pctx)
			cancel()
			if err != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func strconvQuote(s string) string { return strconv.Quote(s) }
