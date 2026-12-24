// serve_ui_artifacts.go — workspace-hosted UI artifacts.
//
//	GET /ui/                      → index page listing every artifact
//	GET /ui/{name}/...            → static files from $WORKSPACE/ui/{name}/
//	GET /v1/ui/artifacts          → JSON index of discovered artifacts
//
// Motivation: the kernel already serves two embedded UIs (GET / dashboard,
// GET /canvas). Those are compiled into the binary, so every new operator
// surface — a desk mockup, a sketch variant, a one-off report — either needs a
// kernel release or gets opened as a bare file:// page with no origin, no
// same-origin access to the kernel API, and no discoverability.
//
// This route hosts *workspace* artifacts instead of embedded ones: anything
// under $WORKSPACE/ui/ is served read-only over the same origin as the
// kernel API, so an artifact can `fetch('/v1/...')` without CORS, and the set
// of artifacts is versioned with the workspace rather than with the binary.
//
// Boundaries:
//   - Read-only. There is no upload path; artifacts arrive via git.
//   - Rooted. File resolution goes through os.Root, so a symlink or a
//     "..%2f" escape cannot read outside the artifacts directory (this is the
//     same class of bug as the traversal fix in #504; os.Root enforces it in
//     the kernel rather than in string-munging).
//   - Only files under an artifact directory are reachable; the artifacts root
//     itself is enumerated, never walked as a file tree.
//   - Absent directory is not an error: a workspace with no ui/ serves
//     an empty index. The route exists unconditionally so /v1/manifest
//     advertises a surface that is always really there.
//   - Local by default. An artifact is served only to local requests unless
//     it declares itself public (see "Exposure" below). A "local" request is
//     one that reached the kernel's own listener from a loopback/private/
//     tailnet peer WITHOUT the headers a forwarding proxy or tunnel adds.
//
// Exposure. <root>/<name>/artifact.json may carry {"exposure":"public"}. Any
// other content — no file, unreadable, malformed, unknown value, or a root
// configured local_only — means "local". A non-local request for a local
// artifact gets the same 404 as a name that does not exist, and the artifact
// is left out of /ui/ and /v1/ui/artifacts, so its existence is not disclosed.
// The kernel does not run the tunnel; this is the kernel-side half of "a new
// artifact is not on the public internet unless it says so".
//
// Roots. kernel.yaml `ui.roots` lets one kernel serve artifacts from several
// directories (first root holding a name wins; `only` limits a root to the
// listed names; `local_only` pins every artifact in a root to local). Absent,
// the single root is $WORKSPACE/ui exactly as before.
package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// uiArtifactsDirName is the workspace-relative directory hosting artifacts.
const uiArtifactsDirName = "ui"

// uiArtifactManifestName is the optional per-artifact declaration file.
const uiArtifactManifestName = "artifact.json"

// Exposure values. Anything that is not exactly uiExposurePublic is local.
const (
	uiExposureLocal  = "local"
	uiExposurePublic = "public"
)

// uiArtifactIndexNames are tried, in order, when a directory is requested.
var uiArtifactIndexNames = []string{"index.html", "index.htm"}

// UIArtifact describes one artifact directory under the artifacts root.
type UIArtifact struct {
	Name     string    `json:"name"`
	Path     string    `json:"path"`
	URL      string    `json:"url"`
	Title    string    `json:"title,omitempty"`
	HasIndex bool      `json:"has_index"`
	Files    int       `json:"files"`
	Bytes    int64     `json:"bytes"`
	Modified time.Time `json:"modified"`
	// Exposure is "local" (default) or "public". See the file header.
	Exposure string `json:"exposure"`
	// Root is the directory this artifact was found in. Reported to local
	// requests only; omitted for everyone else.
	Root string `json:"root,omitempty"`
}

// uiArtifactsRoot returns the absolute DEFAULT artifacts directory.
func (s *Server) uiArtifactsRoot() string {
	return filepath.Join(s.WorkspaceRoot(), uiArtifactsDirName)
}

// uiRoots returns the configured artifact roots, in priority order. With no
// `ui.roots` configured it is the single $WORKSPACE/ui root.
func (s *Server) uiRoots() []UIRootConfig {
	if s.cfg != nil && len(s.cfg.UIRoots) > 0 {
		return s.cfg.UIRoots
	}
	return []UIRootConfig{{Path: s.uiArtifactsRoot()}}
}

// allows reports whether the root's `only` list admits name (empty = all).
func (rc UIRootConfig) allows(name string) bool {
	if len(rc.Only) == 0 {
		return true
	}
	for _, n := range rc.Only {
		if n == name {
			return true
		}
	}
	return false
}

// uiForwardingHeaders are request headers a reverse proxy or tunnel adds. A
// request carrying any of them did not come straight to the kernel's own
// listener, whatever its TCP peer address says (cloudflared and tailscale
// serve both dial the kernel from 127.0.0.1).
var uiForwardingHeaders = []string{
	"Cf-Connecting-Ip", "Cf-Ray", "Cf-Visitor", "Cf-Ipcountry", "Cdn-Loop",
	"True-Client-Ip", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto",
	"X-Real-Ip", "Forwarded", "Tailscale-User-Login", "Tailscale-Funnel-Request",
	"Via", "X-Forwarded-Port", "X-Forwarded-Server", "X-Client-Ip", "X-Original-Forwarded-For",
}

// uiCGNAT is 100.64.0.0/10, the carrier-grade NAT range Tailscale assigns from.
var _, uiCGNAT, _ = net.ParseCIDR("100.64.0.0/10")

// uiRequestIsLocal reports whether r reached the kernel's own listener from a
// loopback, private, link-local or tailnet peer with no forwarding headers.
// It fails closed: an unparsable peer address is not local.
//
// Limit: this is a denylist of proxy headers, so a forwarder that dials from
// loopback and adds none of them (a bare TCP relay, `ssh -R`) is
// indistinguishable from a local caller. cloudflared and tailscale serve/funnel
// both add headers and are covered. Anyone exposing the kernel port through a
// header-less relay must not rely on this layer alone.
func uiRequestIsLocal(r *http.Request) bool {
	for _, h := range uiForwardingHeaders {
		if len(r.Header.Values(h)) > 0 {
			return false
		}
	}
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = h
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || uiCGNAT.Contains(ip)
}

// uiArtifactExposure reads <name>/artifact.json through root (so a symlinked
// manifest cannot read outside it) and returns "public" only for an explicit
// {"exposure":"public"}. Every failure mode is "local".
func uiArtifactExposure(root *os.Root, name string, rootLocalOnly bool) string {
	if rootLocalOnly {
		return uiExposureLocal
	}
	// The artifact entry and its manifest must both be what they claim to be.
	// os.Root follows symlinks that stay INSIDE the root, so without these
	// checks "x/artifact.json -> ../pub/artifact.json" would let x inherit
	// pub's declaration. Lstat does not follow.
	if st, err := root.Lstat(name); err != nil || !st.IsDir() {
		return uiExposureLocal
	}
	mp := path.Join(name, uiArtifactManifestName)
	if st, err := root.Lstat(mp); err != nil || !st.Mode().IsRegular() {
		return uiExposureLocal
	}
	f, err := root.Open(mp)
	if err != nil {
		return uiExposureLocal
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, 4096))
	var m struct {
		Exposure string `json:"exposure"`
	}
	if err := dec.Decode(&m); err != nil {
		return uiExposureLocal
	}
	// Exactly one JSON value: trailing data means malformed, hence local.
	if _, err := dec.Token(); err != io.EOF {
		return uiExposureLocal
	}
	if m.Exposure == uiExposurePublic {
		return uiExposurePublic
	}
	return uiExposureLocal
}

// uiNoSymlinks reports whether no component of rel (relative to root) is a
// symlink. Non-local callers are held to this: the exposure rule is decided on
// the first path segment, so a symlink inside a public artifact that points at
// a sibling (local) artifact would otherwise walk around it.
func uiNoSymlinks(root *os.Root, rel string) bool {
	cur := ""
	for _, seg := range strings.Split(rel, "/") {
		cur = path.Join(cur, seg)
		st, err := root.Lstat(cur)
		if err != nil || st.Mode()&fs.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

// uiErrDetail is the error text safe to show this caller. OS errors embed the
// absolute path they failed on, so only local callers get them.
func uiErrDetail(r *http.Request, err error) string {
	if uiRequestIsLocal(r) {
		return err.Error()
	}
	return "internal error"
}

// uiResolve finds the first configured root holding an entry called name.
func (s *Server) uiResolve(name string) (UIRootConfig, bool) {
	for _, rc := range s.uiRoots() {
		if !rc.allows(name) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(rc.Path, name)); err == nil {
			return rc, true
		}
	}
	return UIRootConfig{}, false
}

// listUIArtifacts enumerates artifact directories across every root, first
// root winning on a name. When local is false only public artifacts are
// returned. A missing root yields nothing and no error — an empty desk is a
// valid desk.
func (s *Server) listUIArtifacts(local bool) ([]UIArtifact, error) {
	out := []UIArtifact{}
	seen := map[string]bool{}
	for _, rc := range s.uiRoots() {
		// A missing, unreadable or non-directory root contributes nothing; it
		// must neither fail the whole index (hiding the other roots' public
		// artifacts) nor put its path into an error body.
		entries, err := os.ReadDir(rc.Path)
		if err != nil {
			continue
		}
		oroot, err := os.OpenRoot(rc.Path)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") || seen[e.Name()] || !rc.allows(e.Name()) {
				continue
			}
			// Mirror uiResolve: the first root holding ANY entry of this name
			// owns it, so a later root's copy cannot be listed while serving
			// 404s for it.
			seen[e.Name()] = true
			if !e.IsDir() {
				continue
			}
			a := UIArtifact{
				Name:     e.Name(),
				Path:     filepath.Join(uiArtifactsDirName, e.Name()),
				URL:      "/ui/" + e.Name() + "/",
				Exposure: uiArtifactExposure(oroot, e.Name(), rc.LocalOnly),
			}
			if !local && a.Exposure != uiExposurePublic {
				continue
			}
			if local {
				a.Root = rc.Path
			}
			dir := filepath.Join(rc.Path, e.Name())
			_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return nil //nolint:nilerr // a partially readable artifact still lists
				}
				info, err := d.Info()
				if err != nil {
					return nil //nolint:nilerr
				}
				a.Files++
				a.Bytes += info.Size()
				if info.ModTime().After(a.Modified) {
					a.Modified = info.ModTime()
				}
				return nil
			})
			for _, name := range uiArtifactIndexNames {
				rel := path.Join(e.Name(), name)
				st, err := oroot.Stat(rel)
				if err != nil || st.IsDir() || (!local && !uiNoSymlinks(oroot, rel)) {
					continue
				}
				a.HasIndex = true
				a.Title = uiArtifactTitle(oroot, rel)
				break
			}
			out = append(out, a)
		}
		oroot.Close()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// uiArtifactTitle reads the <title> out of an HTML file, cheaply and without
// parsing: only the first 8KB is scanned. An artifact with no title is listed
// under its directory name.
//
// Case folding is done with asciiLowerInPlace rather than strings.ToLower
// because the offsets found in the folded copy are used to slice the ORIGINAL
// bytes. strings.ToLower is not length-preserving — U+0130 folds 2 bytes to 1
// and U+212A folds 3 to 1 — so a non-ASCII codepoint anywhere before the
// <title> tag shifts every subsequent offset and slices out the wrong range
// (observed: a title reading "le>REAL TI" instead of "REAL TITLE"), or panics
// near the end of the buffer. HTML tag names are ASCII, so folding only ASCII
// is both sufficient and byte-for-byte length-preserving.
func uiArtifactTitle(root *os.Root, rel string) string {
	f, err := root.Open(rel)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, 8192)
	n, _ := io.ReadFull(f, buf)
	buf = buf[:n]
	head := string(asciiLowerInPlace(append([]byte(nil), buf...)))
	i := strings.Index(head, "<title>")
	if i < 0 {
		return ""
	}
	j := strings.Index(head[i:], "</title>")
	if j < 0 {
		return ""
	}
	return strings.TrimSpace(string(buf[i+len("<title>") : i+j]))
}

// asciiLowerInPlace lowercases A-Z in b and returns it. Every other byte —
// including all UTF-8 continuation bytes — is left untouched, so the result
// has exactly the same length and byte offsets as the input.
func asciiLowerInPlace(b []byte) []byte {
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return b
}

// handleUIArtifactIndex serves GET /v1/ui/artifacts as JSON.
func (s *Server) handleUIArtifactIndex(w http.ResponseWriter, r *http.Request) {
	local := uiRequestIsLocal(r)
	arts, err := s.listUIArtifacts(local)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "artifact_index_failed", uiErrDetail(r, err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	body := map[string]any{
		"count":     len(arts),
		"artifacts": arts,
	}
	if local { // filesystem layout is for local callers only
		body["root"] = s.uiArtifactsRoot()
		roots := make([]string, 0, len(s.uiRoots()))
		for _, rc := range s.uiRoots() {
			roots = append(roots, rc.Path)
		}
		body["roots"] = roots
	}
	_ = json.NewEncoder(w).Encode(body)
}

// handleUIArtifacts serves GET /ui/{path...}.
//
// The bare /ui/ path renders an HTML index. Anything deeper resolves inside
// the artifacts root through os.Root, which refuses traversal and symlink
// escapes at the syscall boundary rather than by string inspection.
func (s *Server) handleUIArtifacts(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, "/ui")
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" {
		s.renderUIArtifactIndexHTML(w, r, uiRequestIsLocal(r))
		return
	}

	clean := path.Clean(rel)
	// Reject only genuine traversal: "." or a leading ".." SEGMENT. A plain
	// HasPrefix(clean, "..") would also reject a legitimately named file such
	// as "..foo.txt", which os.Root resolves safely anyway.
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	// The first path segment names the artifact (or a top-level file). Find
	// the root that owns it, then apply the exposure rule BEFORE touching the
	// filesystem further: a refused request is indistinguishable from a miss.
	name, _, _ := strings.Cut(clean, "/")
	rc, ok := s.uiResolve(name)
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	root, err := os.OpenRoot(rc.Path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "artifact_root_failed", uiErrDetail(r, err))
		return
	}
	defer root.Close()
	if !uiRequestIsLocal(r) {
		if uiArtifactExposure(root, name, rc.LocalOnly) != uiExposurePublic || !uiNoSymlinks(root, clean) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
	}

	st, err := root.Stat(clean)
	if err == nil && st.IsDir() {
		// Directory: redirect to a trailing slash so relative asset URLs in the
		// artifact resolve against the directory, then serve its index file.
		// The query string must survive the redirect — an artifact that reads
		// window.location.search would otherwise lose its state on exactly the
		// shareable URL this route exists to provide.
		if !strings.HasSuffix(r.URL.Path, "/") {
			target := r.URL.Path + "/"
			if r.URL.RawQuery != "" {
				target += "?" + r.URL.RawQuery
			}
			http.Redirect(w, r, target, http.StatusMovedPermanently)
			return
		}
		found := false
		for _, name := range uiArtifactIndexNames {
			cand := path.Join(clean, name)
			if s2, err2 := root.Stat(cand); err2 == nil && !s2.IsDir() && (uiRequestIsLocal(r) || uiNoSymlinks(root, cand)) {
				clean, st, found = cand, s2, true
				break
			}
		}
		if !found {
			http.Error(w, "artifact has no index.html", http.StatusNotFound)
			return
		}
	} else if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	f, err := root.Open(clean)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer f.Close()

	if ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(clean))); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	// Artifacts are edited in place during design work; never cache them.
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, path.Base(clean), st.ModTime(), f)
}

// renderUIArtifactIndexHTML renders the human-facing list at GET /ui/.
func (s *Server) renderUIArtifactIndexHTML(w http.ResponseWriter, r *http.Request, local bool) {
	arts, err := s.listUIArtifacts(local)
	if err != nil {
		http.Error(w, uiErrDetail(r, err), http.StatusInternalServerError)
		return
	}
	var b strings.Builder
	b.WriteString(`<!doctype html><html><head><meta charset="utf-8"><title>CogOS — Workspace artifacts</title><style>
*{box-sizing:border-box;margin:0;padding:0}
body{font:14px/1.55 -apple-system,BlinkMacSystemFont,"Segoe UI",sans-serif;background:#0d1117;color:#e6edf3;padding:36px}
h1{font-size:17px;margin-bottom:4px}
.s{color:#8b949e;font-size:12px;margin-bottom:22px}
a.c{display:block;border:1px solid #30363d;background:#161b22;border-radius:10px;padding:14px 16px;margin-bottom:9px;text-decoration:none;color:inherit;max-width:720px}
a.c:hover{border-color:#58a6ff}
.t{font-weight:600;font-size:14px}
.m{color:#8b949e;font-size:11.5px;margin-top:3px}
.e{color:#8b949e}
code{background:#1c2129;padding:1px 5px;border-radius:4px;font-size:12px}
</style></head><body><h1>Workspace artifacts</h1><div class="s">served read-only`)
	if local {
		b.WriteString(` from <code>` + html.EscapeString(s.uiArtifactsRoot()) + `</code>`)
	}
	b.WriteString(` · same origin as the kernel API</div>`)
	if len(arts) == 0 {
		if local {
			b.WriteString(`<div class="e">No artifacts. Create <code>` +
				html.EscapeString(s.uiArtifactsRoot()) +
				`/&lt;name&gt;/index.html</code> and reload — no kernel restart needed.</div>`)
		} else {
			b.WriteString(`<div class="e">No public artifacts.</div>`)
		}
	}
	for _, a := range arts {
		title := a.Title
		if title == "" {
			title = a.Name
		}
		b.WriteString(fmt.Sprintf(
			`<a class="c" href="%s"><div class="t">%s</div><div class="m">%s · %d file(s) · %.1f KB%s</div></a>`,
			html.EscapeString(a.URL), html.EscapeString(title), html.EscapeString(a.Name),
			a.Files, float64(a.Bytes)/1024,
			map[bool]string{true: "", false: " · no index.html"}[a.HasIndex]))
	}
	b.WriteString(`</body></html>`)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write([]byte(b.String()))
}
