// Package stageimportop is the operator entry point of the Stage importer
// (internal/engine/stageimport, stage-export/v1): loopback-only,
// admin-granted routes on the main listener that run an import in-process on
// the live Server (amendment two-tracks §5.6, §5.7, §13).
//
//	POST /v1/stage/import                              start (or resume) an attempt; 202
//	GET  /v1/stage/import                              every run this process knows
//	GET  /v1/stage/import/{id}                         one run's status and report
//	POST /v1/stage/import/{attempt}/publish-room-map   write the attempt's room map
//	POST /v1/stage/import/{attempt}/rollback           retire everything the attempt wrote
//	GET  /v1/stage/import/{attempt}/rollback-report    kernel lines Python cannot show
//
// Rollback and its report resolve the attempt from its journal on disk
// (source_dir names it), so they work after a kernel restart, when the
// in-memory run records are gone.
//
// An import is LoadSource, then the importer's Run, then G2 (Verify) and the
// manifest comparison, with the journal written next to the source as
// "<source_dir>.import-journal.jsonl". The room map is never written by the
// import: it is a separate call that refuses unless that attempt's G2 passed
// in this process, and runs G2 again first (§5.7). A dry run writes nothing:
// it runs every refusal check and, when the source already has a journal,
// G2 read-only against what that attempt imported (it does not import into a
// scratch store).
//
// Authentication is the admin grant, not the address. Loopback is NOT an
// authentication boundary: a tunnel such as cloudflared runs on the node and
// delivers remote requests from 127.0.0.1. The grant gate in front of these
// routes requires ScopeAdmin on every method, and the handlers refuse to run
// at all when the gate is disabled (no "local-admin" fallback here), and
// refuse a request the gate did not attach an admin grant to. The loopback
// and no-Origin/Referer checks are defence in depth only.
//
// The route runs inside `cogos serve` because the stores it writes (the room
// board, the share links, the binding table, the room map) are in-memory
// views of ledger buckets that this Server owns; a second process would hold
// a second view of each. It is registered from cmd/cogos through
// engine.RegisterHTTPExtensions because stageimport imports engine.
package stageimportop

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/myrgic/cogos/internal/engine"
	"github.com/myrgic/cogos/internal/engine/stageimport"
)

// JournalSuffix names the journal beside a source directory.
const JournalSuffix = ".import-journal.jsonl"

// Run states.
const (
	StateRunning = "running"
	StateRefused = "refused" // a check refused before any write
	StateFailed  = "failed"  // an error after the import started
	StateDone    = "done"    // ran to G2; G2OK says whether it passed
)

// Refusal codes, in the status body and the error responses.
const (
	CodeLoopbackOnly      = "loopback_only"
	CodeInvalidRequest    = "invalid_request"
	CodeSourcePermissions = "source_permissions"
	CodeRawKey            = "raw_key"
	CodeClosedList        = "closed_list"
	CodeJournalStale      = "journal_stale"
	CodeStaleGlobalUnits  = "stale_global_units"
	CodeStageWritesKernel = "stage_writes_kernel"
	CodeImportInProgress  = "import_in_progress"
	CodeBindingStore      = "binding_store_unavailable"
	CodeKernelUnavailable = "kernel_unavailable"
	CodeAttemptMismatch   = "attempt_mismatch"
	CodeNotFound          = "not_found"
	CodeG2NotPassed       = "g2_not_passed"
	CodePublishRefused    = "publish_refused"
	CodeImportFailed      = "import_failed"
	CodeAlreadyPublished  = "already_published"
	CodeGrantGateDisabled = "grant_gate_disabled"
	CodeAdminGrant        = "admin_grant_required"
	CodeLinkConflict      = "link_conflict"
	CodeRollbackRefused   = "rollback_refused"
	CodeRollbackFailed    = "rollback_failed"
	CodeRolledBack        = "rolled_back"
)

// Run is one import or dry run, as the status route shows it.
type Run struct {
	ID             string    `json:"id"`
	Attempt        string    `json:"attempt"`
	DryRun         bool      `json:"dry_run"`
	State          string    `json:"state"`
	Phase          string    `json:"phase,omitempty"`
	Code           string    `json:"code,omitempty"`
	Error          string    `json:"error,omitempty"`
	Note           string    `json:"note,omitempty"`
	SourceDir      string    `json:"source_dir"`
	ReferencesPath string    `json:"references_path"`
	ExcludedPath   string    `json:"excluded_path,omitempty"`
	ManifestPath   string    `json:"manifest_path,omitempty"`
	Journal        string    `json:"journal"`
	PriorJournals  []string  `json:"prior_journals,omitempty"`
	StartedBy      string    `json:"started_by"`
	StartedAt      time.Time `json:"started_at"`
	FinishedAt     time.Time `json:"finished_at,omitempty"`

	Report *stageimport.Report `json:"report,omitempty"`
	G2     *stageimport.G2     `json:"g2,omitempty"`
	G2OK   bool                `json:"g2_ok"`

	RoomMapPublished bool      `json:"room_map_published"`
	PublishedAt      time.Time `json:"published_at,omitempty"`
	PublishedBy      string    `json:"published_by,omitempty"`

	RolledBack   bool      `json:"rolled_back"`
	RolledBackAt time.Time `json:"rolled_back_at,omitempty"`
	RolledBackBy string    `json:"rolled_back_by,omitempty"`

	im *stageimport.Importer
}

// Service holds the runs of one Server. One import (or publish) runs at a
// time.
type Service struct {
	srv *engine.Server
	// Bindings returns the server's connector binding table. The default is
	// the Server's ConnectorBindings accessor when the Server has one; nil
	// means no table (no binding-HMAC key loaded) and every import refuses.
	Bindings func() *engine.ConnectorBindingStore
	// StageWritesKernel reports whether group:stage-writes is already owned
	// by the kernel (the import is a pre-flip step and refuses after it).
	StageWritesKernel func() bool
	// UID is the kernel user the source must belong to (default os.Getuid).
	UID int

	run sync.Mutex // held for a whole import, and by a publish

	mu       sync.Mutex
	runs     map[string]*Run
	kernel   *stageimport.Kernel
	kBinding *engine.ConnectorBindingStore
}

// connectorBindingsServer is the Server accessor of the binding table
// (stage_connector_bindings_boot.go, built with the vaulted
// stage/refs-hmac-key). A Server without it has no table to import into.
type connectorBindingsServer interface {
	ConnectorBindings() *engine.ConnectorBindingStore
}

// New returns the service for srv.
func New(srv *engine.Server) *Service {
	return &Service{
		srv: srv,
		Bindings: func() *engine.ConnectorBindingStore {
			if p, ok := any(srv).(connectorBindingsServer); ok {
				return p.ConnectorBindings()
			}
			return nil
		},
		StageWritesKernel: func() bool { return srv.StageKernelMayWrite(engine.StageWritesSubject) },
		UID:               os.Getuid(),
		runs:              map[string]*Run{},
	}
}

// Register chains the routes onto engine.RegisterHTTPExtensions. cmd/cogos
// calls it once from init.
func Register() {
	prev := engine.RegisterHTTPExtensions
	engine.RegisterHTTPExtensions = func(s *engine.Server, mux *http.ServeMux) {
		if prev != nil {
			prev(s, mux)
		}
		New(s).Routes(mux)
	}
}

// Routes registers the four routes on mux.
func (svc *Service) Routes(mux *http.ServeMux) {
	p := engine.StageImportRoutePrefix
	svc.srv.Route(mux, "POST "+p, svc.guard(svc.handleStart))
	svc.srv.Route(mux, "GET "+p, svc.guard(svc.handleList))
	svc.srv.Route(mux, "GET "+p+"/{id}", svc.guard(svc.handleStatus))
	svc.srv.Route(mux, "POST "+p+"/{attempt}/publish-room-map", svc.guard(svc.handlePublish))
	svc.srv.Route(mux, "POST "+p+"/{attempt}/rollback", svc.guard(svc.handleRollback))
	svc.srv.Route(mux, "GET "+p+"/{attempt}/rollback-report", svc.guard(svc.handleRollbackReport))
}

// guard runs before every handler. The admin grant is the authentication:
// with the grant gate disabled the routes refuse outright, and a request the
// gate did not attach an admin grant to is refused. Loopback and the
// browser-header refusal are defence in depth: behind a tunnel such as
// cloudflared every remote request arrives from 127.0.0.1.
func (svc *Service) guard(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if svc.srv.GrantAuthDisabled() {
			writeError(w, http.StatusForbidden, CodeGrantGateDisabled,
				"the stage import routes need the grant gate: this kernel runs with write_route_grant_auth_disabled, and loopback is not authentication")
			return
		}
		if !engine.RequestHasAdminGrant(r) {
			writeError(w, http.StatusForbidden, CodeAdminGrant, "the stage import routes need an admin grant")
			return
		}
		if r.Header.Get("Origin") != "" || r.Header.Get("Referer") != "" {
			writeError(w, http.StatusForbidden, CodeLoopbackOnly, "the stage import routes refuse requests carrying Origin or Referer")
			return
		}
		if !loopbackRemote(r.RemoteAddr) {
			writeError(w, http.StatusForbidden, CodeLoopbackOnly, "the stage import routes are loopback-only")
			return
		}
		h(w, r)
	}
}

func loopbackRemote(addr string) bool {
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type errorBody struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, errorBody{Error: code, Message: msg})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// StartRequest is the POST /v1/stage/import body.
type StartRequest struct {
	SourceDir      string `json:"source_dir"`
	ReferencesPath string `json:"references_path"`
	// ExcludedPath and ManifestPath default to excluded.json and
	// MANIFEST.json beside the source directory, when those exist.
	ExcludedPath string `json:"excluded_path,omitempty"`
	ManifestPath string `json:"manifest_path,omitempty"`
	// Attempt resumes a named attempt; it must match the journal's when the
	// source already has one. Empty: the journal's, or a new id.
	Attempt string `json:"attempt,omitempty"`
	DryRun  bool   `json:"dry_run"`
}

// JournalPath is the journal of a source directory.
func JournalPath(sourceDir string) string {
	return filepath.Join(filepath.Dir(sourceDir), filepath.Base(sourceDir)+JournalSuffix)
}

func (svc *Service) handleStart(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req StartRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest,
			"body must be JSON {source_dir, references_path, excluded_path?, manifest_path?, attempt?, dry_run}")
		return
	}
	if !filepath.IsAbs(req.SourceDir) || !filepath.IsAbs(req.ReferencesPath) {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, "source_dir and references_path must be absolute paths")
		return
	}
	req.SourceDir, req.ReferencesPath = filepath.Clean(req.SourceDir), filepath.Clean(req.ReferencesPath)
	for _, p := range []*string{&req.ExcludedPath, &req.ManifestPath} {
		if *p != "" {
			if !filepath.IsAbs(*p) {
				writeError(w, http.StatusBadRequest, CodeInvalidRequest, "excluded_path and manifest_path must be absolute paths")
				return
			}
			*p = filepath.Clean(*p)
		}
	}
	parent := filepath.Dir(req.SourceDir)
	if req.ExcludedPath == "" {
		if _, err := os.Lstat(filepath.Join(parent, "excluded.json")); err == nil {
			req.ExcludedPath = filepath.Join(parent, "excluded.json")
		}
	}
	if req.ManifestPath == "" {
		if _, err := os.Lstat(filepath.Join(parent, "MANIFEST.json")); err == nil {
			req.ManifestPath = filepath.Join(parent, "MANIFEST.json")
		}
	}
	if err := svc.checkPrivateDir(req.SourceDir); err != nil {
		writeError(w, http.StatusForbidden, CodeSourcePermissions, err.Error())
		return
	}
	if err := svc.checkParentDir(parent); err != nil {
		writeError(w, http.StatusForbidden, CodeSourcePermissions, err.Error())
		return
	}
	for _, p := range []string{req.ReferencesPath, req.ExcludedPath, req.ManifestPath} {
		if p == "" {
			continue
		}
		if err := svc.checkOwnedFile(p); err != nil {
			writeError(w, http.StatusForbidden, CodeSourcePermissions, err.Error())
			return
		}
	}
	journal := JournalPath(req.SourceDir)
	attempt := req.Attempt
	if attempt != "" && !stageimport.ValidAttemptID(attempt) {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, "attempt must be 8 to 64 lowercase hex characters")
		return
	}
	if have, ok := stageimport.JournalAttempt(journal); ok {
		if attempt != "" && attempt != have {
			writeError(w, http.StatusConflict, CodeAttemptMismatch,
				fmt.Sprintf("the journal beside this source is attempt %s, not %s; a new attempt needs a fresh source copy", have, attempt))
			return
		}
		attempt = have
	} else if _, err := os.Lstat(journal); err == nil {
		writeError(w, http.StatusConflict, CodeAttemptMismatch, "the journal beside this source has no readable header")
		return
	}
	if attempt == "" && !req.DryRun {
		// A dry run with no journal names no attempt.
		attempt = stageimport.NewAttemptID()
	}
	if svc.StageWritesKernel() {
		writeError(w, http.StatusConflict, CodeStageWritesKernel,
			"group:stage-writes is already kernel; the import runs only before that flip")
		return
	}
	bindings := svc.Bindings()
	if bindings == nil {
		writeError(w, http.StatusServiceUnavailable, CodeBindingStore,
			"the server has no connector binding table (no binding-HMAC key loaded); nothing was imported")
		return
	}
	// The global-store checks read the Server's stores directly, before any
	// kernel is built (building one opens stores, which may write).
	if n := bindings.StaleUnits(attempt); n > 0 {
		writeError(w, http.StatusConflict, CodeStaleGlobalUnits,
			fmt.Sprintf("%d live connector binding(s) from another attempt or untagged; roll them back first", n))
		return
	}
	if m := svc.srv.StageRoomMap(); m != nil {
		if cur := m.CurrentAttempt(); cur != "" && cur != attempt {
			writeError(w, http.StatusConflict, CodeStaleGlobalUnits,
				fmt.Sprintf("the stage room map of attempt %s is current; roll it back first", cur))
			return
		}
	}
	if !svc.run.TryLock() {
		writeError(w, http.StatusConflict, CodeImportInProgress, "another import or publish is running")
		return
	}
	k, err := svc.kernelFor(bindings, req.DryRun)
	if err != nil {
		svc.run.Unlock()
		writeError(w, http.StatusServiceUnavailable, CodeKernelUnavailable, err.Error())
		return
	}
	id := attempt
	if req.DryRun {
		id = "dry-" + randHex(6)
	}
	run := &Run{ID: id, Attempt: attempt, DryRun: req.DryRun, State: StateRunning, Phase: "loading",
		SourceDir: req.SourceDir, ReferencesPath: req.ReferencesPath, ExcludedPath: req.ExcludedPath,
		ManifestPath: req.ManifestPath, Journal: journal, PriorJournals: priorJournals(parent, journal),
		StartedBy: engine.StageOperatorCaller(r), StartedAt: time.Now().UTC()}
	svc.mu.Lock()
	svc.runs[id] = run
	svc.mu.Unlock()
	slog.Info("stage import: started", "run", id, "attempt", attempt, "dry_run", req.DryRun, "by", run.StartedBy)
	go func() {
		defer svc.run.Unlock()
		defer func() {
			if p := recover(); p != nil {
				svc.finish(run, StateFailed, CodeImportFailed, fmt.Errorf("panic: %v", p))
			}
		}()
		svc.execute(k, run)
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{
		"id": id, "attempt": attempt, "dry_run": req.DryRun, "state": StateRunning, "journal": journal,
		"status_url": engine.StageImportRoutePrefix + "/" + id,
	})
}

// kernelFor returns the production kernel on the server's stores, built once
// per binding table. A dry run reuses that kernel when one exists (reusing it
// writes nothing) and otherwise gets a read-only one, not cached, whose
// opening writes nothing either.
func (svc *Service) kernelFor(bindings *engine.ConnectorBindingStore, dryRun bool) (*stageimport.Kernel, error) {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.kernel != nil && svc.kBinding == bindings {
		return svc.kernel, nil
	}
	if dryRun {
		return stageimport.NewProductionKernelReadOnly(svc.srv, bindings)
	}
	k, err := stageimport.NewProductionKernel(svc.srv, bindings)
	if err != nil {
		return nil, err
	}
	svc.kernel, svc.kBinding = k, bindings
	return k, nil
}

func (svc *Service) setPhase(run *Run, phase string) {
	svc.mu.Lock()
	run.Phase = phase
	svc.mu.Unlock()
}

func (svc *Service) finish(run *Run, state, code string, err error) {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	run.State, run.Code, run.Phase, run.FinishedAt = state, code, "", time.Now().UTC()
	if err != nil {
		run.Error = err.Error()
	}
	slog.Info("stage import: finished", "run", run.ID, "attempt", run.Attempt, "state", state, "code", code, "g2_ok", run.G2OK)
}

// refusalCode maps an importer error to its code.
func refusalCode(err error) (string, bool) {
	switch {
	case errors.Is(err, stageimport.ErrJournalStale):
		return CodeJournalStale, true
	case errors.Is(err, stageimport.ErrStaleGlobalUnits):
		return CodeStaleGlobalUnits, true
	case errors.Is(err, stageimport.ErrClosedList):
		return CodeClosedList, true
	case errors.Is(err, stageimport.ErrRawKey):
		return CodeRawKey, true
	case errors.Is(err, stageimport.ErrLinkConflict):
		return CodeLinkConflict, true
	case errors.Is(err, errSourceTree):
		return CodeSourcePermissions, true
	case errors.Is(err, stageimport.ErrSurrogate):
		return CodeInvalidRequest, true
	}
	return CodeImportFailed, false
}

func (svc *Service) execute(k *stageimport.Kernel, run *Run) {
	refuse := func(err error) {
		code, refusal := refusalCode(err)
		state := StateFailed
		if refusal {
			state = StateRefused
		}
		svc.finish(run, state, code, err)
	}
	// Every entry of the source is the kernel user's own, and none is a
	// symlink, as LoadSource reads it.
	if err := svc.checkTree(run.SourceDir); err != nil {
		refuse(err)
		return
	}
	src, err := stageimport.LoadSource(run.SourceDir, stageimport.LoadOptions{
		ExcludedPath: run.ExcludedPath, ReferencesPath: run.ReferencesPath})
	if err != nil {
		refuse(err)
		return
	}
	if run.DryRun {
		svc.dryRun(k, src, run, refuse)
		return
	}
	// TimeShift 0: a binding's expiry is judged by the real clock (D8).
	// NewImporter decides every refusal before its first write.
	im, err := stageimport.NewImporter(k, src, run.Journal, run.Attempt, svc.options(run))
	if err != nil {
		refuse(err)
		return
	}
	defer im.J.Close() // also on a panic; Run closes it too
	svc.setPhase(run, "importing")
	rep, err := im.Run()
	svc.mu.Lock()
	run.Report = rep
	svc.mu.Unlock()
	if err != nil {
		refuse(err)
		return
	}
	svc.verify(im, src, run, refuse)
}

func (svc *Service) verify(im *stageimport.Importer, src *stageimport.Source, run *Run, refuse func(error)) {
	svc.setPhase(run, "verifying")
	g, err := im.Verify()
	if err != nil {
		refuse(err)
		return
	}
	note := ""
	if run.ManifestPath != "" {
		if g.Manifest, _, err = stageimport.CompareManifest(src, run.ManifestPath); err != nil {
			note = "manifest comparison failed: " + err.Error()
		}
	} else {
		note = "no MANIFEST.json beside the source: the manifest comparison was not run"
	}
	svc.mu.Lock()
	run.G2, run.G2OK, run.Note = g, g.OK(), note
	if run.Report == nil {
		run.Report = im.Report
	}
	if !run.DryRun {
		run.im = im
		// A resume of an attempt whose map is already current.
		run.RoomMapPublished = im.K.RoomMap != nil && im.K.RoomMap.CurrentAttempt() == run.Attempt
	}
	svc.mu.Unlock()
	svc.finish(run, StateDone, "", nil)
}

// dryRun runs every refusal check and, if the source has a journal, G2
// read-only against that attempt. It writes nothing.
func (svc *Service) dryRun(k *stageimport.Kernel, src *stageimport.Source, run *Run, refuse func(error)) {
	// The same refusals the import decides before its first write.
	if err := stageimport.Preflight(k, src, run.Attempt, svc.options(run)); err != nil {
		refuse(err)
		return
	}
	if run.Attempt == "" {
		svc.mu.Lock()
		run.Note = "preflight passed; the source has no journal yet, so there is no attempt to verify (G2 runs after an import)"
		svc.mu.Unlock()
		svc.finish(run, StateDone, "", nil)
		return
	}
	im, err := stageimport.OpenAttemptForVerify(k, src, run.Journal, svc.options(run))
	if err != nil {
		refuse(err)
		return
	}
	svc.verify(im, src, run, refuse)
}

func (svc *Service) snapshot(run *Run) Run {
	svc.mu.Lock()
	defer svc.mu.Unlock()
	c := *run
	c.im = nil
	return c
}

func (svc *Service) handleList(w http.ResponseWriter, r *http.Request) {
	svc.mu.Lock()
	ids := make([]string, 0, len(svc.runs))
	for id := range svc.runs {
		ids = append(ids, id)
	}
	svc.mu.Unlock()
	sort.Strings(ids)
	out := []map[string]any{}
	for _, id := range ids {
		svc.mu.Lock()
		run := svc.runs[id]
		out = append(out, map[string]any{"id": run.ID, "attempt": run.Attempt, "state": run.State, "code": run.Code,
			"dry_run": run.DryRun, "g2_ok": run.G2OK, "room_map_published": run.RoomMapPublished, "started_at": run.StartedAt})
		svc.mu.Unlock()
	}
	busy := !svc.run.TryLock()
	if !busy {
		svc.run.Unlock()
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": out, "busy": busy})
}

func (svc *Service) handleStatus(w http.ResponseWriter, r *http.Request) {
	svc.mu.Lock()
	run, ok := svc.runs[r.PathValue("id")]
	svc.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, CodeNotFound, "no such run in this kernel process")
		return
	}
	writeJSON(w, http.StatusOK, svc.snapshot(run))
}

func (svc *Service) handlePublish(w http.ResponseWriter, r *http.Request) {
	attempt := r.PathValue("attempt")
	if !svc.run.TryLock() {
		writeError(w, http.StatusConflict, CodeImportInProgress, "an import or publish is running")
		return
	}
	defer svc.run.Unlock()
	svc.mu.Lock()
	run, ok := svc.runs[attempt]
	var im *stageimport.Importer
	var state string
	var published bool
	if ok {
		im, state, published = run.im, run.State, run.RoomMapPublished
	}
	svc.mu.Unlock()
	if !ok || run.DryRun {
		writeError(w, http.StatusNotFound, CodeNotFound,
			"no import of this attempt ran in this kernel process; run it again (a resume of the same attempt writes nothing new) and publish after its G2")
		return
	}
	if published {
		writeError(w, http.StatusConflict, CodeAlreadyPublished, "this attempt's room map is already published")
		return
	}
	svc.mu.Lock()
	rolledBack := run.RolledBack
	svc.mu.Unlock()
	if rolledBack {
		writeError(w, http.StatusConflict, CodeRolledBack, "this attempt was rolled back; it can never publish")
		return
	}
	if state != StateDone || im == nil {
		writeError(w, http.StatusConflict, CodeG2NotPassed, "this attempt has not finished G2")
		return
	}
	if svc.StageWritesKernel() {
		writeError(w, http.StatusConflict, CodeStageWritesKernel, "group:stage-writes is already kernel")
		return
	}
	// G2 again, now: the stores may have moved since the import (an expired
	// binding, a rollback). The map is written only on a pass.
	g, err := im.Verify()
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeImportFailed, err.Error())
		return
	}
	svc.mu.Lock()
	run.G2, run.G2OK = g, g.OK()
	svc.mu.Unlock()
	if !g.OK() {
		writeError(w, http.StatusConflict, CodeG2NotPassed, "G2 has not passed for this attempt; the room map is not written")
		return
	}
	if err := stageimport.PublishRoomMap(im.K, im, g); err != nil {
		writeError(w, http.StatusConflict, CodePublishRefused, err.Error())
		return
	}
	by := engine.StageOperatorCaller(r)
	svc.mu.Lock()
	run.RoomMapPublished, run.PublishedAt, run.PublishedBy = true, time.Now().UTC(), by
	svc.mu.Unlock()
	slog.Info("stage import: room map published", "attempt", attempt, "rooms", len(im.Report.RoomMap), "by", by)
	writeJSON(w, http.StatusOK, map[string]any{"attempt": attempt, "room_map_published": true, "rooms": len(im.Report.RoomMap)})
}

// options are the importer options of every production run: Production on
// (links VERIFY only except the guest's, VAULTREF-only key fields in the
// source and its side stores, guest-only issues in G2), TimeShift 0, and the
// journals of earlier attempts beside the source.
func (svc *Service) options(run *Run) stageimport.Options {
	return stageimport.Options{PriorJournals: run.PriorJournals, Production: true}
}

// ---------------------------------------------------------------- source checks

// errSourceTree: an entry inside source_dir is a symlink or another user's.
var errSourceTree = errors.New("stageimportop: source_permissions")

// checkTree refuses any entry under the source that is a symlink, is not a
// regular file or directory, or is not owned by the kernel user. The source
// directory is 0700 and the kernel user's, so nobody else can swap an entry
// between this walk and the read.
func (svc *Service) checkTree(root string) error {
	return filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s is a symlink", errSourceTree, rel)
		}
		if !fi.Mode().IsRegular() && !fi.IsDir() {
			return fmt.Errorf("%w: %s is not a regular file or directory", errSourceTree, rel)
		}
		if uid, ok := ownerUID(fi); !ok || uid != svc.UID {
			return fmt.Errorf("%w: %s is not owned by the kernel user", errSourceTree, rel)
		}
		return nil
	})
}

func (svc *Service) checkPrivateDir(p string) error {
	fi, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("source_dir: %v", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return errors.New("source_dir must be a directory, not a symlink")
	}
	if fi.Mode().Perm() != 0o700 {
		return fmt.Errorf("source_dir mode is %#o, must be 0700", fi.Mode().Perm())
	}
	return svc.checkOwner("source_dir", fi)
}

// checkParentDir: the journal is written beside the source, so its directory
// must not be writable by anyone but the kernel user.
func (svc *Service) checkParentDir(p string) error {
	fi, err := os.Stat(p)
	if err != nil {
		return fmt.Errorf("source_dir's parent: %v", err)
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("source_dir's parent (where the journal goes) mode is %#o: group or world writable", fi.Mode().Perm())
	}
	return svc.checkOwner("source_dir's parent", fi)
}

func (svc *Service) checkOwnedFile(p string) error {
	fi, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("%s: %v", filepath.Base(p), err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s must be a regular file, not a symlink", filepath.Base(p))
	}
	if fi.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s mode is %#o: group or world writable", filepath.Base(p), fi.Mode().Perm())
	}
	return svc.checkOwner(filepath.Base(p), fi)
}

func (svc *Service) checkOwner(what string, fi os.FileInfo) error {
	uid, ok := ownerUID(fi)
	if !ok {
		return fmt.Errorf("%s: the owner cannot be read on this platform", what)
	}
	if svc.UID < 0 || uid != svc.UID {
		return fmt.Errorf("%s is owned by uid %d, not the kernel user (uid %d)", what, uid, svc.UID)
	}
	return nil
}

// priorJournals are the other journals beside the source: earlier attempts
// on earlier copies, whose global units a new attempt must not find live.
func priorJournals(parent, own string) []string {
	m, _ := filepath.Glob(filepath.Join(parent, "*"+JournalSuffix))
	var out []string
	for _, p := range m {
		if p != own && !strings.HasPrefix(filepath.Base(p), ".") {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// ---------------------------------------------------------------- rollback (§5.7)

// ImportedHoldsFile is where the holds importer writes the imported approval
// holds (amendment §5.6 "Approval holds"), relative to the workspace root. A
// rollback renames it to "<file>.retired-<attempt>".
var ImportedHoldsFile = filepath.Join(".cog", "approvals", "imported-holds.json")

type httpErr struct {
	status int
	code   string
	msg    string
}

func (e *httpErr) write(w http.ResponseWriter) { writeError(w, e.status, e.code, e.msg) }

// journalFor finds attempt's journal beside sourceDir and checks it is that
// attempt's, from the header on disk (no run record needed).
func (svc *Service) journalFor(sourceDir, attempt string) (string, *httpErr) {
	if !stageimport.ValidAttemptID(attempt) {
		return "", &httpErr{http.StatusBadRequest, CodeInvalidRequest, "attempt must be 8 to 64 lowercase hex characters"}
	}
	if !filepath.IsAbs(sourceDir) {
		return "", &httpErr{http.StatusBadRequest, CodeInvalidRequest, "source_dir must be an absolute path"}
	}
	sourceDir = filepath.Clean(sourceDir)
	if err := svc.checkPrivateDir(sourceDir); err != nil {
		return "", &httpErr{http.StatusForbidden, CodeSourcePermissions, err.Error()}
	}
	if err := svc.checkParentDir(filepath.Dir(sourceDir)); err != nil {
		return "", &httpErr{http.StatusForbidden, CodeSourcePermissions, err.Error()}
	}
	journal := JournalPath(sourceDir)
	if _, err := os.Lstat(journal); os.IsNotExist(err) {
		return "", &httpErr{http.StatusNotFound, CodeNotFound, "no import journal beside this source"}
	}
	if err := svc.checkOwnedFile(journal); err != nil {
		return "", &httpErr{http.StatusForbidden, CodeSourcePermissions, err.Error()}
	}
	have, ok := stageimport.JournalAttempt(journal)
	if !ok {
		return "", &httpErr{http.StatusConflict, CodeAttemptMismatch, "the journal beside this source has no readable header"}
	}
	if have != attempt {
		return "", &httpErr{http.StatusConflict, CodeAttemptMismatch,
			fmt.Sprintf("the journal beside this source is attempt %s, not %s", have, attempt)}
	}
	return journal, nil
}

// RollbackRequest is the POST /v1/stage/import/{attempt}/rollback body.
type RollbackRequest struct {
	SourceDir string `json:"source_dir"`
}

// handleRollback retires everything attempt wrote into a global store: the
// room map first (Rollback refuses, before touching anything, while another
// attempt's map is current), then its connector bindings and its share links
// by attempt, then the imported holds file. Refused once group:stage-writes
// is kernel: writes may have been admitted, which this rollback does not
// cover (§5.7).
func (svc *Service) handleRollback(w http.ResponseWriter, r *http.Request) {
	attempt := r.PathValue("attempt")
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req RollbackRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, CodeInvalidRequest, "body must be JSON {source_dir}")
		return
	}
	journal, herr := svc.journalFor(req.SourceDir, attempt)
	if herr != nil {
		herr.write(w)
		return
	}
	if svc.StageWritesKernel() {
		writeError(w, http.StatusConflict, CodeStageWritesKernel,
			"group:stage-writes is kernel: writes may have been admitted, and this rollback does not cover them")
		return
	}
	bindings := svc.Bindings()
	if bindings == nil {
		writeError(w, http.StatusServiceUnavailable, CodeBindingStore, "the server has no connector binding table")
		return
	}
	if !svc.run.TryLock() {
		writeError(w, http.StatusConflict, CodeImportInProgress, "an import or publish is running")
		return
	}
	defer svc.run.Unlock()
	k, err := svc.kernelFor(bindings, false)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, CodeKernelUnavailable, err.Error())
		return
	}
	by := engine.StageOperatorCaller(r)
	nb, nl, rerr := stageimport.Rollback(k, journal, attempt)
	out := map[string]any{"attempt": attempt, "bindings_retired": nb, "links_retired": nl}
	holdsRenamed := false
	if rerr == nil {
		var herr error
		holdsRenamed, herr = renameImportedHolds(k.Root, attempt)
		if herr != nil {
			out["holds_error"] = herr.Error()
		}
		svc.mu.Lock()
		if run, ok := svc.runs[attempt]; ok {
			run.RolledBack, run.RolledBackAt, run.RolledBackBy, run.im = true, time.Now().UTC(), by, nil
		}
		svc.mu.Unlock()
	}
	out["holds_renamed"] = holdsRenamed
	out["bindings_live"] = k.Bindings.LiveByAttempt()[attempt]
	out["links_live"] = k.Links.LiveByAttempt(attempt)
	out["room_map_current"] = ""
	if k.RoomMap != nil {
		out["room_map_current"] = k.RoomMap.CurrentAttempt()
	}
	switch {
	case errors.Is(rerr, engine.ErrStageRoomMapNotCurrent):
		out["error"], out["message"] = CodeRollbackRefused, rerr.Error()
		writeJSON(w, http.StatusConflict, out)
		return
	case rerr != nil:
		out["error"], out["message"] = CodeRollbackFailed, rerr.Error()
		writeJSON(w, http.StatusInternalServerError, out)
		return
	}
	slog.Info("stage import: rolled back", "attempt", attempt, "bindings", nb, "links", nl, "holds_renamed", holdsRenamed, "by", by)
	writeJSON(w, http.StatusOK, out)
}

// renameImportedHolds moves the imported holds file aside for attempt. It
// never overwrites an earlier retired copy.
func renameImportedHolds(root, attempt string) (bool, error) {
	src := filepath.Join(root, ImportedHoldsFile)
	if _, err := os.Lstat(src); os.IsNotExist(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	dst := src + ".retired-" + attempt
	if _, err := os.Lstat(dst); err == nil {
		return false, fmt.Errorf("%s already exists; the holds file was left in place", filepath.Base(dst))
	}
	if err := os.Rename(src, dst); err != nil {
		return false, err
	}
	return true, nil
}

// handleRollbackReport serves GET /v1/stage/import/{attempt}/rollback-report
// ?source_dir=...&python_state_dir=...: every kernel line in the attempt's
// rooms that the Python Stage restarted on python_state_dir (default: the
// source copy) cannot show (§5.7, T-l). Read-only.
func (svc *Service) handleRollbackReport(w http.ResponseWriter, r *http.Request) {
	attempt := r.PathValue("attempt")
	q := r.URL.Query()
	journal, herr := svc.journalFor(q.Get("source_dir"), attempt)
	if herr != nil {
		herr.write(w)
		return
	}
	py := filepath.Clean(q.Get("source_dir"))
	if p := q.Get("python_state_dir"); p != "" {
		if !filepath.IsAbs(p) {
			writeError(w, http.StatusBadRequest, CodeInvalidRequest, "python_state_dir must be an absolute path")
			return
		}
		py = filepath.Clean(p)
		if err := svc.checkOwnedDir(py); err != nil {
			writeError(w, http.StatusForbidden, CodeSourcePermissions, err.Error())
			return
		}
	}
	_, rooms, err := stageimport.JournalRoomMap(journal)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeImportFailed, err.Error())
		return
	}
	src, err := stageimport.LoadSource(py, stageimport.LoadOptions{})
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, CodeInvalidRequest, "python_state_dir: "+err.Error())
		return
	}
	root, err := filepath.EvalSymlinks(svc.srv.WorkspaceRoot())
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeKernelUnavailable, err.Error())
		return
	}
	k := &stageimport.Kernel{Root: root, Rooms: svc.srv.RoomBoard()}
	entries, err := stageimport.RollbackReport(k, rooms, src)
	if err != nil {
		writeError(w, http.StatusInternalServerError, CodeImportFailed, err.Error())
		return
	}
	if entries == nil {
		entries = []stageimport.RollbackEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"attempt": attempt, "python_state_dir": py, "rooms": len(rooms),
		"count": len(entries), "entries": entries})
}

// checkOwnedDir: a directory of the kernel user, not a symlink, not world
// writable (the Python STATE a report compares against; read only).
func (svc *Service) checkOwnedDir(p string) error {
	fi, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("python_state_dir: %v", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return errors.New("python_state_dir must be a directory, not a symlink")
	}
	if fi.Mode().Perm()&0o002 != 0 {
		return errors.New("python_state_dir is world writable")
	}
	return svc.checkOwner("python_state_dir", fi)
}
