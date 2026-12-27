// serve_runs.go - /v1/runs routes for the kernel run board (W1).
//
// Reads need a live grant (the route family is carved out of the blanket GET
// exemption); writes need runs:write. Opening a run accepts executor manual
// (a run something else drives by hand) or hermes-fork (which the kernel hosts
// through its Hermes executor, run_exec_hermes.go); any other kind is refused
// here. Cancelling a run is the executor's business: the run API only asks.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/coder/websocket"
)

// runsRoutePrefix is the route family guarded by ScopeRunsWrite for writes
// and carved out of the blanket GET exemption (reads need a live grant).
const runsRoutePrefix = "/v1/runs"

func (s *Server) registerRunRoutes(mux *http.ServeMux) {
	s.route(mux, "GET /v1/runs", s.handleRunList)
	s.route(mux, "GET /v1/runs/events", s.handleRunEvents)
	s.route(mux, "GET /v1/runs/{id}", s.handleRunGet)
	s.route(mux, "POST /v1/runs", s.handleRunOpen)
	s.route(mux, "POST /v1/runs/{id}/end", s.handleRunEnd)
	s.route(mux, "POST /v1/runs/{id}/delivered", s.handleRunDelivered)
	s.route(mux, "POST /v1/runs/{id}/cancel", s.handleRunCancel)
	s.route(mux, "POST /v1/runs/{id}/steer", s.handleRunSteer)
}

func (s *Server) runBoardOr503(w http.ResponseWriter) *RunBoardStore {
	if s.runBoard == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "run board not initialised")
		return nil
	}
	return s.runBoard
}

// runActorFromRequest names the writer: the verified grant's actor, else its
// surface. Entries are unsigned in v1 (pre-B1), so this is the attribution.
func runActorFromRequest(r *http.Request) string {
	if g, ok := grantFromContext(r.Context()); ok {
		if g.Actor != "" {
			return g.Actor
		}
		return g.Surface
	}
	return ""
}

func writeRunStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrRunInvalid):
		writeJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, ErrRunNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, ErrRunConflict):
		writeJSONError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, ErrRunLedgerFailed):
		writeJSONError(w, http.StatusServiceUnavailable, "ledger_unavailable", "run ledger append failed; nothing was recorded")
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal", "run board error")
	}
}

func writeRunJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func decodeRunBody(w http.ResponseWriter, r *http.Request, into any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(into); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "body must be a JSON object")
		return false
	}
	return true
}

// runVisible reports whether the caller may see and act on run. A run started
// from a Stage room carries that room's text, so it goes by the room's own
// rule, as /v1/rooms/{id} does; every other run is open to any admitted caller.
func (s *Server) runVisible(r *http.Request, run *Run) bool {
	if run.Stage == nil {
		return true
	}
	caller := s.roomCallerFromRequest(r)
	return caller.Admin || (s.roomBoard != nil && s.roomBoard.Authorize(run.Room, caller))
}

// visibleRunOr404 returns the run the path names. One the caller may not see
// answers as one that does not exist, and nil is returned.
func (s *Server) visibleRunOr404(w http.ResponseWriter, r *http.Request, st *RunBoardStore) *Run {
	run, ok := st.Get(r.PathValue("id"))
	if !ok || !s.runVisible(r, run) {
		writeJSONError(w, http.StatusNotFound, "not_found", "no such run")
		return nil
	}
	return run
}

// handleRunList serves GET /v1/runs?room=&executor=&state=.
func (s *Server) handleRunList(w http.ResponseWriter, r *http.Request) {
	st := s.runBoardOr503(w)
	if st == nil {
		return
	}
	q := r.URL.Query()
	runs := st.List(RunFilter{Room: q.Get("room"), Executor: q.Get("executor"), State: q.Get("state")})
	runs = slices.DeleteFunc(runs, func(run *Run) bool { return !s.runVisible(r, run) })
	writeRunJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

// handleRunGet serves GET /v1/runs/{id}.
func (s *Server) handleRunGet(w http.ResponseWriter, r *http.Request) {
	st := s.runBoardOr503(w)
	if st == nil {
		return
	}
	if run := s.visibleRunOr404(w, r, st); run != nil {
		writeRunJSON(w, http.StatusOK, run)
	}
}

// runOpenRequest is the POST /v1/runs body: the item.create body (RunOpen),
// plus the Hermes session options a hermes-fork open may carry. HermesACPOpts
// derives its actor and class authority from the authenticated grant
// (json:"-"), so a body can supply neither.
type runOpenRequest struct {
	RunOpen
	Hermes *HermesACPOpts `json:"hermes,omitempty"`
	// Stage takes the "stage" key of a body, whatever it holds, and is not
	// used: only delegate_task ties a run to a Stage seat (RunOpen.Stage).
	Stage json.RawMessage `json:"stage,omitempty"`
}

// handleRunOpen serves POST /v1/runs. A manual run is opened and left for its
// caller to end; a hermes-fork run is opened and handed to the kernel's
// executor, which drives it to exactly one run.end. Any other executor kind is
// a 400.
func (s *Server) handleRunOpen(w http.ResponseWriter, r *http.Request) {
	st := s.runBoardOr503(w)
	if st == nil {
		return
	}
	var in runOpenRequest
	if !decodeRunBody(w, r, &in) {
		return
	}
	actor := runActorFromRequest(r)
	if in.Executor.Kind != RunExecutorHermesFork {
		// Open accepts manual and refuses every other kind.
		run, err := st.Open(in.RunOpen, actor)
		if err != nil {
			writeRunStoreError(w, err)
			return
		}
		writeRunJSON(w, http.StatusCreated, run)
		return
	}

	exec, ctx := s.runExecutorFor()
	if exec == nil {
		// Fail before the open: an executor that is off must not leave a run
		// on the board for nothing to drive.
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "run executor not initialised")
		return
	}
	opts := HermesACPOpts{}
	if in.Hermes != nil {
		opts = *in.Hermes // copy: the request body is not retained by the host loop
	}
	opts.Actor = actorFromRequest(r)
	// The session options carry no authority the grant lacks (cog-review on
	// #701). A run is a fresh session: it never attaches to or forks an
	// existing one, and its class goes through the same grant authority the
	// managed-sessions surface applies. Both are checked before the open, so a
	// refusal leaves no run behind.
	if opts.Load != "" || opts.ForkOf != "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "a run starts a new session: hermes.load and hermes.fork_of are not accepted")
		return
	}
	opts.AllowClass = managedSessionClassAuthority(r)
	if opts.AllowClass != nil && !opts.AllowClass(opts.Class) {
		// Create applies the same check (a classless session included), so a
		// run it would refuse is refused here, before anything is opened.
		writeJSONError(w, http.StatusForbidden, "forbidden", "this grant may not start runtime class "+strconv.Quote(opts.Class))
		return
	}
	// A grant without write gets a default-class session in the default
	// shape, as on POST /v1/managed-sessions (managedSessionRestricted);
	// Create holds the session to it, and the same check runs here first so
	// a refusal leaves no run behind.
	opts.Restricted = managedSessionRestricted(r)
	if err := exec.driver.CheckRestrictedRequest(opts); err != nil {
		writeManagedSessionError(w, err)
		return
	}

	run, err := st.OpenKernelRun(in.RunOpen, actor)
	if err != nil {
		writeRunStoreError(w, err)
		return
	}
	// The kernel owns the agent process (ADR-093), so the host loop runs on
	// the server's lifetime context, not this request's: the response returns
	// as soon as the run is open, and the run ends on its turn (or a cancel),
	// not when the caller's connection does. Shutdown cancels that context,
	// which bounds the loop.
	go func(runID string, opts HermesACPOpts) {
		if err := exec.Start(ctx, runID, opts); err != nil {
			// The run's own run.end is the caller-visible outcome; this is
			// the kernel-side record of why the host loop gave up.
			slog.Warn("run api: hermes-fork host loop returned", "run", runID, "err", err)
		}
	}(run.ID, opts)
	writeRunJSON(w, http.StatusCreated, run)
}

// handleRunCancel serves POST /v1/runs/{id}/cancel: it asks the executor to
// stop the run's in-flight turn and returns the run once it has ended (200,
// outcome killed). A run the executor is not hosting — already ended, or
// opened manual — is a 409: the caller must not believe it stopped a turn. A
// run started from a Stage room is always the kernel's to host, so one whose
// session is still being created is stopped too, as stop_work stops it.
func (s *Server) handleRunCancel(w http.ResponseWriter, r *http.Request) {
	st := s.runBoardOr503(w)
	if st == nil {
		return
	}
	var in RunCancel
	if !decodeRunBody(w, r, &in) {
		return
	}
	run := s.visibleRunOr404(w, r, st)
	if run == nil {
		return
	}
	id := run.ID
	exec, _ := s.runExecutorFor()
	if exec == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "run executor not initialised")
		return
	}
	actor := runActorFromRequest(r)
	if work := s.stageWorkFor(); run.Stage != nil && run.End == nil && work != nil {
		reason := in.Reason
		if reason == "" {
			reason = "cancelled"
		}
		if err := work.stop(id, reason, actor); err != nil {
			writeRunStoreError(w, err)
			return
		}
		if run, _ = st.Get(id); run.End.Outcome != RunOutcomeKilled {
			writeJSONError(w, http.StatusConflict, "conflict", "run "+id+" ended "+run.End.Outcome+" before the cancel landed")
			return
		}
		writeRunJSON(w, http.StatusOK, run)
		return
	}
	if err := exec.Cancel(id, in.Reason, actor); err != nil {
		writeRunStoreError(w, err)
		return
	}
	run, _ = st.Get(id)
	writeRunJSON(w, http.StatusOK, run)
}

// handleRunEnd serves POST /v1/runs/{id}/end. A second end is a 409 (I1).
func (s *Server) handleRunEnd(w http.ResponseWriter, r *http.Request) {
	st := s.runBoardOr503(w)
	if st == nil {
		return
	}
	var end RunEnd
	if !decodeRunBody(w, r, &end) {
		return
	}
	run := s.visibleRunOr404(w, r, st)
	if run == nil {
		return
	}
	if run.Stage != nil {
		// The kernel hosts it and ends it with its session. A caller's end would
		// tell the room it was done while it still ran; cancel stops it.
		writeJSONError(w, http.StatusConflict, "conflict", "the kernel ends a run started from a Stage room; use cancel to stop it")
		return
	}
	run, err := st.End(run.ID, end, runActorFromRequest(r))
	if err != nil {
		writeRunStoreError(w, err)
		return
	}
	writeRunJSON(w, http.StatusOK, run)
}

// handleRunDelivered serves POST /v1/runs/{id}/delivered.
func (s *Server) handleRunDelivered(w http.ResponseWriter, r *http.Request) {
	st := s.runBoardOr503(w)
	if st == nil {
		return
	}
	var d RunDelivered
	if !decodeRunBody(w, r, &d) {
		return
	}
	run := s.visibleRunOr404(w, r, st)
	if run == nil {
		return
	}
	if run.Stage != nil {
		// Its delivery says the result line is in the room, which only the
		// kernel's own projector knows (stage_work_projector.go).
		writeJSONError(w, http.StatusConflict, "conflict", "the kernel delivers this run's result to its room itself")
		return
	}
	run, err := st.Delivered(run.ID, d, runActorFromRequest(r))
	if err != nil {
		writeRunStoreError(w, err)
		return
	}
	writeRunJSON(w, http.StatusOK, run)
}

// handleRunEvents serves GET /v1/runs/events (WebSocket, since=): replays
// every event after `since`, then streams new ones. Server to client only.
func (s *Server) handleRunEvents(w http.ResponseWriter, r *http.Request) {
	st := s.runBoardOr503(w)
	if st == nil {
		return
	}
	var since uint64
	if v := r.URL.Query().Get("since"); v != "" {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_request", "since must be an unsigned integer")
			return
		}
		since = n
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return // Accept already wrote the error response
	}
	defer c.CloseNow()
	ctx := c.CloseRead(r.Context())

	for {
		evs, wait := st.eventsAndWait(since)
		for _, ev := range evs {
			if run, ok := st.Get(ev.Run); ok && !s.runVisible(r, run) {
				since = ev.Seq
				continue
			}
			b, err := json.Marshal(ev)
			if err != nil {
				return
			}
			wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err = c.Write(wctx, websocket.MessageText, b)
			cancel()
			if err != nil {
				return
			}
			since = ev.Seq
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return
		}
	}
}
