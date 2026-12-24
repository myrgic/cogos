// serve_stage_ui_kernel_routes.go — the Stage UI listener's own kernel routes
// and its reloadable owned-prefix set (phase 0 of the RFC draft
// rfc-stage-into-the-kernel, §5.1).
//
// Two gaps in the strangler seam are closed here.
//
// Kernel routes. Before this file an owned prefix could only ever answer 502:
// the listener had no way to reach a kernel handler, because kernel handlers
// live on the main listener's mux. Now the listener carries a second mux of
// its own (the Stage mux). A request whose cleaned path is under an owned
// prefix is served from the Stage mux when a pattern there matches it, and
// still answers 502 when none does, so a migration gap stays loud. The Stage
// mux is consulted only after the listener's own checks have passed, and is
// served only for a request whose path is already clean, so every check
// sees the same path: the
// guard (host, origin, lockouts, /local rules) and, for the paths they cover,
// key enforcement (keyed /r/ /k/ /h/ paths only), local auth and connector
// auth. It is NOT behind the main listener's grant middleware or CORS.
//
// That leaves a gap the Python Stage fills today: for an API path such as
// /v1/rooms the listener checks nothing beyond the guard, because Python
// authorizes the caller itself. A kernel route that takes over such a path
// takes over that job too. So RegisterStageUIRoute will not accept a route
// without an authorizer, and the authorizer runs before the handler on every
// request. Owning a prefix can then never open a route to the internet by
// accident; a route that really is open says so with an authorizer that
// returns true.
//
// Routes are added with Server.RegisterStageUIRoute. A pattern is reachable
// only while its path is under an owned prefix; until then the listener
// proxies that path to the Python Stage exactly as before, so registering a
// route changes nothing on its own. Owning the prefix is the flip.
//
// Reload without restart. stage_ui is read from kernel.yaml at startup, so a
// flip used to mean a kernel restart, which drops every websocket tunnelled
// through the listener. The owned prefixes now sit behind an atomic pointer,
// and POST /v1/stage-ui/reload (main listener, admin scope) re-reads only
// stage_ui.owned_prefixes from kernel.yaml, validates the list, and swaps it
// in. Requests already in flight finish under the list they started with; no
// connection is dropped. kernel.yaml stays the one source of truth: the
// reload applies what the file declares, it never takes a list from the
// request. A list that fails validation leaves the current list in place.
package engine

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"gopkg.in/yaml.v3"
)

// stageUIReloadPath is the main-listener route that re-reads the owned
// prefixes from kernel.yaml.
const stageUIReloadPath = "/v1/stage-ui/reload"

// stageUIOwnedSet is the listener's owned-prefix list behind an atomic
// pointer. The handler loads it once per request; a reload stores a new,
// validated slice. Slices are never mutated after store.
type stageUIOwnedSet struct {
	p atomic.Pointer[[]string]
}

// newStageUIOwnedSet returns a set holding a copy of prefixes. The caller has
// already validated them (newStageUIHandlerG does).
func newStageUIOwnedSet(prefixes []string) *stageUIOwnedSet {
	o := &stageUIOwnedSet{}
	cp := slices.Clone(prefixes)
	o.p.Store(&cp)
	return o
}

// load returns the current list. Never nil-dereferences: a zero set reads as
// no owned prefixes.
func (o *stageUIOwnedSet) load() []string {
	if o == nil {
		return nil
	}
	if p := o.p.Load(); p != nil {
		return *p
	}
	return nil
}

// store validates and swaps in a copy of prefixes, returning the previous
// list. On a validation error nothing changes.
func (o *stageUIOwnedSet) store(prefixes []string) ([]string, error) {
	if err := validateStageUIOwnedPrefixes(prefixes); err != nil {
		return nil, err
	}
	cp := slices.Clone(prefixes)
	prev := o.p.Swap(&cp)
	if prev == nil {
		return nil, nil
	}
	return *prev, nil
}

// stageUIKernelRoutes returns the Stage mux, creating it on first use. It is
// created independently of the listener so routes can be registered before
// startStageUI runs (or when the listener is off, where they are simply never
// reached).
func (s *Server) stageUIKernelRoutes() *http.ServeMux {
	s.stageUIMu.Lock()
	defer s.stageUIMu.Unlock()
	if s.stageUIKernelMux == nil {
		s.stageUIKernelMux = http.NewServeMux()
	}
	return s.stageUIKernelMux
}

// StageUIRouteAuthorizer decides whether a request may reach a kernel Stage
// route. It runs after the listener's own checks and before the handler. On
// refusal it writes the response itself (status, challenge header, body) and
// returns false.
type StageUIRouteAuthorizer func(w http.ResponseWriter, r *http.Request) bool

// RegisterStageUIRoute adds a kernel handler to the Stage UI listener's own
// mux. pattern uses http.ServeMux syntax ("GET /v1/rooms/{room}/entries").
// The route is served only while its path is under one of
// stage_ui.owned_prefixes; see the file header. authorize is required: a nil
// authorizer panics, because the listener does not authorize API paths on its
// own. Call it from wiring code before the listener serves: registration is
// concurrency-safe, but a route added while requests are in flight could win
// the second of serveStageUIKernelRoute's two mux matches. Like
// ServeMux.Handle, a duplicate or conflicting pattern panics.
func (s *Server) RegisterStageUIRoute(pattern string, authorize StageUIRouteAuthorizer, h http.Handler) {
	if authorize == nil {
		panic("stage-ui: RegisterStageUIRoute " + pattern + " without an authorizer")
	}
	if h == nil {
		panic("stage-ui: RegisterStageUIRoute " + pattern + " without a handler")
	}
	s.stageUIKernelRoutes().Handle(pattern, stageUIAuthedRoute{
		prefix:    stageUIPatternPrefix(pattern),
		authorize: authorize,
		h:         h,
	})
}

// stageUIPatternPrefix is the path a pattern covers, with each one-segment
// wildcard written as "*" ("GET /v1/rooms/{room}/entries" gives
// "/v1/rooms/*/entries"). It stops at a multi-segment wildcard ({rest...}) or
// {$}. A route is served only while this prefix is itself under an owned
// prefix (ownedPrefixMatch), so "GET /v1/{group}/x" ("/v1/*/x") is not served
// just because "/v1/rooms" is owned, while "GET /r/{key}/board.json" is
// served once "/r/*/board.json" (or all of "/r") is owned.
func stageUIPatternPrefix(pattern string) string {
	p := pattern
	if i := strings.IndexByte(p, ' '); i >= 0 {
		p = strings.TrimLeft(p[i+1:], " \t")
	}
	if i := strings.IndexByte(p, '/'); i > 0 {
		p = p[i:] // drop a host
	}
	segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
	var lit []string
	for _, seg := range segs {
		if seg == "" {
			break
		}
		if strings.Contains(seg, "{") {
			if !strings.HasPrefix(seg, "{") || !strings.HasSuffix(seg, "}") ||
				strings.HasSuffix(seg, "...}") || seg == "{$}" {
				break
			}
			seg = "*"
		}
		lit = append(lit, seg)
	}
	return "/" + strings.Join(lit, "/")
}

// stageUIAuthedRoute is every handler RegisterStageUIRoute puts on the Stage
// mux. serveStageUIKernelRoute serves only these, so a redirect or 405 that
// http.ServeMux synthesises itself is never served as a kernel route.
type stageUIAuthedRoute struct {
	prefix    string
	authorize StageUIRouteAuthorizer
	h         http.Handler
}

func (a stageUIAuthedRoute) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !a.authorize(w, r) {
		return
	}
	a.h.ServeHTTP(w, r)
}

// serveStageUIKernelRoute serves r from mux when a route registered with
// RegisterStageUIRoute matches it and reports whether it did. A nil mux, or no
// match, leaves the response untouched so the caller can answer 502 — a wrong
// method included: an owned path the kernel does not serve stays loud.
//
// clean is the cleaned, decoded path the owned-prefix check used. A kernel
// route is served only when the request's decoded path (r.URL.Path) already
// equals clean: the listener's key and connector checks read the uncleaned
// decoded path, so an unclean spelling ("//r/...", "/x/../r/...", "%2E%2E", a
// trailing slash) could slip past them while cleaning to a kernel route. Such
// a request gets the owned 502 instead, and so does a path with an encoded
// slash (%2F), which the main mux and the Python Stage treat as part of one
// segment. Register patterns without a trailing slash ({rest...} covers a
// subtree). The mux is then matched against a copy of r with RawPath dropped,
// so it sees exactly clean.
//
// owned is the list the caller checked; the matched route's own literal
// prefix must also be under it (see stageUIPatternPrefix).
func serveStageUIKernelRoute(mux *http.ServeMux, w http.ResponseWriter, r *http.Request, clean string, owned []string) bool {
	if mux == nil || r.URL.Path != clean {
		return false
	}
	if strings.Contains(strings.ToLower(r.URL.EscapedPath()), "%2f") {
		return false
	}
	u := *r.URL
	u.Path = clean
	u.RawPath = ""
	r2 := r.Clone(r.Context())
	r2.URL = &u
	h, pattern := mux.Handler(r2)
	if pattern == "" {
		return false
	}
	route, ok := h.(stageUIAuthedRoute)
	if !ok || !hasAnyOwnedPrefix(route.prefix, owned) {
		return false
	}
	// Serve through the mux itself (not the handler Handler returned) so
	// r2.PathValue is populated. This matches a second time; routes are
	// registered at wiring time, so the two matches agree in practice.
	mux.ServeHTTP(w, r2)
	return true
}

// stageUIOwnedFromFile reads stage_ui.owned_prefixes from kernel.yaml with the
// same precedence as startup (LoadConfig, applyStageUISection): a non-empty
// v3: list overrides the top level, and an empty one does not. So a reload
// and a later restart always agree. When neither level lists any prefix the
// result is "own nothing": that is how the last group is handed back to the
// Python Stage. present reports whether any stage_ui block was found at all.
func stageUIOwnedFromFile(cogDir string) (owned []string, present bool, err error) {
	kf := filepath.Join(cogDir, "config", "kernel.yaml")
	data, err := os.ReadFile(kf)
	if err != nil {
		return nil, false, fmt.Errorf("read kernel.yaml: %w", err)
	}
	// Decode the whole file into the type LoadConfig uses. LoadConfig ignores
	// the entire file when any field fails to decode, so a reload that read
	// only stage_ui could apply a list a restart would not; refuse instead.
	var doc kernelConfig
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, false, fmt.Errorf("parse kernel.yaml (a restart would ignore this file): %w", err)
	}
	present = doc.StageUI != nil || doc.V3.StageUI != nil
	if doc.V3.StageUI != nil && len(doc.V3.StageUI.OwnedPrefixes) > 0 {
		return doc.V3.StageUI.OwnedPrefixes, present, nil
	}
	if doc.StageUI != nil {
		return doc.StageUI.OwnedPrefixes, present, nil
	}
	return nil, present, nil
}

// stageUIReloadResult is the JSON body of POST /v1/stage-ui/reload.
type stageUIReloadResult struct {
	Before []string `json:"before"`
	After  []string `json:"after"`
	Change bool     `json:"changed"`
}

// reloadStageUIOwnedPrefixes re-reads the owned prefixes from kernel.yaml and
// swaps them into the running listener.
func (s *Server) reloadStageUIOwnedPrefixes() (stageUIReloadResult, error) {
	// One reload at a time, from file read to store, so two overlapping
	// reloads cannot leave an older read of kernel.yaml in place.
	s.stageUIReloadMu.Lock()
	defer s.stageUIReloadMu.Unlock()
	s.stageUIMu.Lock()
	set := s.stageUIOwned
	s.stageUIMu.Unlock()
	if set == nil {
		return stageUIReloadResult{}, fmt.Errorf("stage_ui listener is not running")
	}
	owned, present, err := stageUIOwnedFromFile(s.cfg.CogDir)
	if err != nil {
		return stageUIReloadResult{}, err
	}
	if !present {
		return stageUIReloadResult{}, fmt.Errorf("kernel.yaml has no stage_ui block")
	}
	before, err := set.store(owned)
	if err != nil {
		return stageUIReloadResult{}, err
	}
	after := set.load()
	res := stageUIReloadResult{
		Before: nonNilStrings(before),
		After:  nonNilStrings(after),
		Change: !slices.Equal(before, after),
	}
	slog.Info("stage-ui: owned prefixes reloaded", "before", res.Before, "after", res.After)
	return res, nil
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

// handleStageUIReload serves POST /v1/stage-ui/reload on the main listener.
// The grant middleware requires an admin grant (requiredScopeForRequest).
func (s *Server) handleStageUIReload(w http.ResponseWriter, r *http.Request) {
	res, err := s.reloadStageUIOwnedPrefixes()
	if err != nil {
		writeJSONResp(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	writeJSONResp(w, http.StatusOK, res)
}

func (s *Server) registerStageUIRoutes(mux *http.ServeMux) {
	s.route(mux, "POST "+stageUIReloadPath, s.handleStageUIReload)
}
