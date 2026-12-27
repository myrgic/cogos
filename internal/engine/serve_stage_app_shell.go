// serve_stage_app_shell.go — the Stage's installable-app shell, served by the
// kernel: GET /app.webmanifest and GET /start (RFC draft
// rfc-stage-into-the-kernel, phase 0: "one test group flips to a kernel
// handler and back with no restart").
//
// These are the first real routes on the Stage listener's kernel seam
// (serve_stage_ui_kernel_routes.go). They were picked because they are the
// smallest group that is genuinely the Stage's: stateless, unkeyed, the same
// bytes for every caller, and nothing private in them. The Python Stage
// serves them from app.py, whose header says so ("/start, /app.webmanifest and
// /app-icons/* are unkeyed and serve nothing private"). /app-icons/* stays
// with Python for now: the icons are binary assets that live in the Stage
// repo, and the listener's static_dir/static_prefixes can take them over
// without kernel code.
//
// Parity. The two bodies under stageappshell/ are the exact bytes the Python
// Stage sends today, rendered from app.py (MANIFEST through Starlette's
// JSONResponse encoding, START as written), and the headers match: the
// manifest is application/manifest+json with cache-control no-cache, the
// start page text/html; charset=utf-8 with cache-control no-store. The test
// pins each body's SHA-256, so a drift on either side has to be made on
// purpose.
//
// Nothing changes until an owned prefix covers these paths. Registering the
// routes is not the flip; adding "/app.webmanifest" and "/start" to
// stage_ui.owned_prefixes and reloading is, and removing them and reloading
// again hands both paths back to Python with no restart.
package engine

import (
	_ "embed"
	"net/http"
	"strconv"
)

//go:embed stageappshell/app.webmanifest
var stageAppManifest []byte

//go:embed stageappshell/start.html
var stageAppStartPage []byte

// Paths of the app shell. Each is also the owned prefix that flips it.
const (
	stageAppManifestPath = "/app.webmanifest"
	stageAppStartPath    = "/start"
)

// stageUIPublicRoute is the authorizer for a kernel Stage route that the
// Python Stage serves to anyone, unkeyed, with nothing private in it. The
// listener's guard (host, origin, lockouts) has already run. Use it only for
// a route that really is public; anything that reads or writes Stage state
// needs a real authorizer.
func stageUIPublicRoute(http.ResponseWriter, *http.Request) bool { return true }

// registerStageAppShellRoutes adds the app shell to the Stage listener's own
// mux. Called once from the server's wiring, before the listener serves.
func (s *Server) registerStageAppShellRoutes() {
	s.RegisterStageUIRoute("GET "+stageAppManifestPath, stageUIPublicRoute,
		stageStaticBody(stageAppManifest, "application/manifest+json", "no-cache"))
	s.RegisterStageUIRoute("GET "+stageAppStartPath, stageUIPublicRoute,
		stageStaticBody(stageAppStartPage, "text/html; charset=utf-8", "no-store"))
}

// stageStaticBody serves one fixed body with the given content type and
// cache-control. GET and HEAD only reach it (the pattern is GET, which
// ServeMux also matches for HEAD; net/http drops the body on HEAD).
func stageStaticBody(body []byte, contentType, cacheControl string) http.Handler {
	length := strconv.Itoa(len(body))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Type", contentType)
		h.Set("Cache-Control", cacheControl)
		h.Set("Content-Length", length)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	})
}
