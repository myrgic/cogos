// serve_ui_artifacts_test.go — conformance probes for the workspace artifact host.
//
// These exercise the public HTTP entrypoints (GET /ui/..., GET
// /v1/ui/artifacts) against a real temp workspace, not internal helpers, so
// the contract survives refactors of the resolution path.
package engine

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newArtifactTestServer builds a Server with only the fields the artifact
// routes touch, plus a temp workspace, and returns it with the workspace root.
func newArtifactTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	ws := t.TempDir()
	s := &Server{cfg: &Config{WorkspaceRoot: ws}}
	if s.WorkspaceRoot() != ws {
		t.Fatalf("WorkspaceRoot() = %q, want %q", s.WorkspaceRoot(), ws)
	}
	return s, ws
}

func writeArtifact(t *testing.T, ws, name, file, body string) string {
	t.Helper()
	p := filepath.Join(ws, uiArtifactsDirName, name, file)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func get(t *testing.T, h http.HandlerFunc, target string) *httptest.ResponseRecorder {
	t.Helper()
	return getFrom(t, h, target, "127.0.0.1:50000", nil)
}

// getFrom issues a GET as an explicit peer, with optional extra headers. The
// httptest default peer (192.0.2.1, TEST-NET-1) is neither loopback nor
// private, so tests of local behaviour must say where they come from.
func getFrom(t *testing.T, h http.HandlerFunc, target, remote string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.RemoteAddr = remote
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	h(rec, req)
	return rec
}

// A workspace with no artifacts directory must still answer — empty, not 500.
func TestUIArtifacts_MissingDirectoryIsEmptyNotError(t *testing.T) {
	s, _ := newArtifactTestServer(t)

	rec := get(t, s.handleUIArtifactIndex, "/v1/ui/artifacts")
	if rec.Code != http.StatusOK {
		t.Fatalf("index status = %d, want 200", rec.Code)
	}
	var got struct {
		Count     int          `json:"count"`
		Artifacts []UIArtifact `json:"artifacts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Count != 0 || len(got.Artifacts) != 0 {
		t.Fatalf("count = %d / len = %d, want 0/0", got.Count, len(got.Artifacts))
	}

	rec = get(t, s.handleUIArtifacts, "/ui/")
	if rec.Code != http.StatusOK {
		t.Fatalf("html index status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "No artifacts") {
		t.Error("empty html index should say so")
	}
}

// An artifact directory is discovered, titled from its HTML, and served.
func TestUIArtifacts_DiscoverAndServe(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	writeArtifact(t, ws, "desk-console", "index.html",
		"<!doctype html><html><head><title>Desk — Console</title></head><body>hi</body></html>")
	writeArtifact(t, ws, "desk-console", "app.js", "console.log(1)")

	rec := get(t, s.handleUIArtifactIndex, "/v1/ui/artifacts")
	var got struct {
		Count     int          `json:"count"`
		Artifacts []UIArtifact `json:"artifacts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Count != 1 {
		t.Fatalf("count = %d, want 1", got.Count)
	}
	a := got.Artifacts[0]
	if a.Name != "desk-console" || a.URL != "/ui/desk-console/" {
		t.Errorf("name/url = %q/%q", a.Name, a.URL)
	}
	if !a.HasIndex {
		t.Error("HasIndex = false, want true")
	}
	if a.Title != "Desk — Console" {
		t.Errorf("Title = %q, want %q", a.Title, "Desk — Console")
	}
	if a.Files != 2 {
		t.Errorf("Files = %d, want 2", a.Files)
	}

	// Directory request serves the index with an HTML content type.
	rec = get(t, s.handleUIArtifacts, "/ui/desk-console/")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Desk — Console") {
		t.Error("index body not served")
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}

	// Nested asset is served with its own content type.
	rec = get(t, s.handleUIArtifacts, "/ui/desk-console/app.js")
	if rec.Code != http.StatusOK {
		t.Fatalf("asset status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("asset Content-Type = %q, want javascript", ct)
	}
}

// Without a trailing slash the handler must redirect, so relative asset URLs
// inside the artifact resolve against the artifact directory.
func TestUIArtifacts_DirectoryRedirectsToTrailingSlash(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	writeArtifact(t, ws, "sketch", "index.html", "<title>S</title>")

	rec := get(t, s.handleUIArtifacts, "/ui/sketch")
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("status = %d, want 301", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/ui/sketch/" {
		t.Errorf("Location = %q, want /ui/sketch/", loc)
	}
}

// Traversal must not escape the artifacts root, in any encoding, and a
// symlink pointing outside must not be followed.
func TestUIArtifacts_TraversalAndSymlinkAreRefused(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	writeArtifact(t, ws, "ok", "index.html", "<title>ok</title>")
	secret := filepath.Join(ws, "SECRET.md")
	if err := os.WriteFile(secret, []byte("do not serve me"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A symlink inside an artifact aimed at the workspace-level secret.
	link := filepath.Join(ws, uiArtifactsDirName, "ok", "escape.md")
	if err := os.Symlink(secret, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	for _, target := range []string{
		"/ui/../SECRET.md",
		"/ui/ok/../../SECRET.md",
		"/ui/%2e%2e/SECRET.md",
		"/ui/ok/escape.md",
	} {
		rec := get(t, s.handleUIArtifacts, target)
		if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "do not serve me") {
			t.Errorf("%s leaked workspace content (status %d)", target, rec.Code)
		}
	}
}

// A directory with no index file is a 404, not a directory listing — the
// artifacts root is enumerated, never walked.
func TestUIArtifacts_NoIndexIsNotAListing(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	writeArtifact(t, ws, "bare", "data.json", `{"a":1}`)

	rec := get(t, s.handleUIArtifacts, "/ui/bare/")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "data.json") {
		t.Error("directory contents leaked into the response")
	}
	// The file itself is still reachable by name.
	if rec = get(t, s.handleUIArtifacts, "/ui/bare/data.json"); rec.Code != http.StatusOK {
		t.Errorf("named file status = %d, want 200", rec.Code)
	}
}

// Artifacts are edited live during design work; responses must not be cached.
func TestUIArtifacts_NoCacheHeader(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	writeArtifact(t, ws, "a", "index.html", "<title>a</title>")
	for _, tc := range []struct {
		h      http.HandlerFunc
		target string
	}{
		{s.handleUIArtifacts, "/ui/"},
		{s.handleUIArtifacts, "/ui/a/"},
		{s.handleUIArtifactIndex, "/v1/ui/artifacts"},
	} {
		if cc := get(t, tc.h, tc.target).Header().Get("Cache-Control"); cc != "no-cache" {
			t.Errorf("%s Cache-Control = %q, want no-cache", tc.target, cc)
		}
	}
}

// Dotfile directories are not artifacts.
func TestUIArtifacts_HiddenDirsExcluded(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	writeArtifact(t, ws, ".git", "config", "x")
	writeArtifact(t, ws, "real", "index.html", "<title>r</title>")

	rec := get(t, s.handleUIArtifactIndex, "/v1/ui/artifacts")
	var got struct {
		Artifacts []UIArtifact `json:"artifacts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Artifacts) != 1 || got.Artifacts[0].Name != "real" {
		t.Fatalf("artifacts = %+v, want only 'real'", got.Artifacts)
	}
}

// A non-ASCII codepoint before <title> must not shift the byte offsets used to
// slice the ORIGINAL buffer. strings.ToLower is not length-preserving (U+0130
// folds 2 bytes to 1, U+212A folds 3 to 1), so folding with it and then slicing
// the unfolded bytes yields a garbled title — or an out-of-range slice near the
// end of the buffer. Regression probe for cog-review's note on #581.
func TestUIArtifacts_TitleWithNonASCIIBeforeTag(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	for name, head := range map[string]string{
		// U+0130 LATIN CAPITAL LETTER I WITH DOT ABOVE: 2 bytes -> 1 when folded.
		"dotted-i": "<meta content=\"\u0130\u0130\u0130\"><title>REAL TITLE</title>",
		// U+212A KELVIN SIGN: 3 bytes -> 1 when folded.
		"kelvin": "<meta content=\"\u212a\u212a\"><title>REAL TITLE</title>",
		// Mixed, plus a codepoint that folds to the same length.
		"mixed": "<meta content=\"\u0130\u00c9\u212a caf\u00e9\"><title>REAL TITLE</title>",
	} {
		writeArtifact(t, ws, name, "index.html",
			"<!doctype html><html><head>"+head+"</head><body>x</body></html>")
	}

	rec := get(t, s.handleUIArtifactIndex, "/v1/ui/artifacts")
	var got struct {
		Artifacts []UIArtifact `json:"artifacts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Artifacts) != 3 {
		t.Fatalf("got %d artifacts, want 3", len(got.Artifacts))
	}
	for _, a := range got.Artifacts {
		if a.Title != "REAL TITLE" {
			t.Errorf("%s: Title = %q, want %q (offset shift from non-ASCII folding)",
				a.Name, a.Title, "REAL TITLE")
		}
	}
}

// A <title> preceded by codepoints whose lowercase form is LONGER in bytes
// must not panic. Exactly two runes in Unicode grow when lowercased —
// U+023A (Ⱥ, 2 bytes -> 3) and U+023E (Ⱦ, 2 bytes -> 3) — and enough of them
// before the tag pushes the offsets found in the folded copy past the end of
// the original buffer: "slice bounds out of range [:129] with capacity 97".
// The shrinking runes (U+0130, U+212A) only garble; these crash.
func TestUIArtifacts_TitleNonASCIIDoesNotPanic(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	writeArtifact(t, ws, "pathological", "index.html",
		strings.Repeat("\u023a", 40)+"<title>OK</title>")
	writeArtifact(t, ws, "pathological2", "index.html",
		strings.Repeat("\u023e", 40)+"<title>OK</title>")

	// Under the buggy implementation this panics inside listUIArtifacts,
	// taking the handler — and this test process — down.
	rec := get(t, s.handleUIArtifactIndex, "/v1/ui/artifacts")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var got struct {
		Artifacts []UIArtifact `json:"artifacts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, a := range got.Artifacts {
		if a.Title != "OK" {
			t.Errorf("%s: Title = %q, want %q", a.Name, a.Title, "OK")
		}
	}
}

// A file whose name legitimately begins with ".." is not traversal. os.Root
// resolves it inside the artifact; a naive HasPrefix(clean, "..") guard would
// 404 it. Note the name must be at the TOP level of the URL path for the naive
// guard to bite — path.Clean("odd/..foo.txt") does not start with "..", so a
// nested file would pass even against the buggy guard and prove nothing.
func TestUIArtifacts_DotDotPrefixedFilenameIsServed(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	// The artifact DIRECTORY itself is named "..odd", so the request path is
	// "/ui/..odd/index.html" and path.Clean leaves a leading "..".
	writeArtifact(t, ws, "..odd", "index.html", "<title>odd</title>legitimate content")

	rec := get(t, s.handleUIArtifacts, "/ui/..odd/index.html")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (name starts with '..' but is not traversal)", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "legitimate content") {
		t.Error("file body not served")
	}
}

// A directory redirect must carry the query string through. Artifacts that
// read window.location.search would otherwise lose their state on exactly the
// shareable URL this route exists to provide. Regression probe for
// cog-review's confirmed finding on #581.
func TestUIArtifacts_RedirectPreservesQueryString(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	writeArtifact(t, ws, "desk", "index.html", "<title>d</title>")

	for _, tc := range []struct{ target, wantLoc string }{
		{"/ui/desk?theme=dark", "/ui/desk/?theme=dark"},
		{"/ui/desk?a=1&b=2", "/ui/desk/?a=1&b=2"},
		{"/ui/desk", "/ui/desk/"}, // no query: no stray "?"
	} {
		rec := get(t, s.handleUIArtifacts, tc.target)
		if rec.Code != http.StatusMovedPermanently {
			t.Fatalf("%s: status = %d, want 301", tc.target, rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != tc.wantLoc {
			t.Errorf("%s: Location = %q, want %q", tc.target, loc, tc.wantLoc)
		}
	}
}

// listUIArtifacts walks artifact directories on the OS filesystem rather than
// through os.Root. A symlink inside an artifact must not contribute its
// TARGET's size to the reported byte count: fs.DirEntry.Info() lstats, so the
// link's own path length is counted instead. This pins that behaviour so a
// future switch to a following-stat would fail loudly rather than silently
// reporting sizes of files outside the artifacts root.
func TestUIArtifacts_SymlinkSizeNotFollowedInIndex(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	writeArtifact(t, ws, "art", "index.html", "<title>a</title>")

	big := filepath.Join(ws, "BIG.bin")
	if err := os.WriteFile(big, make([]byte, 100000), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(big, filepath.Join(ws, uiArtifactsDirName, "art", "link.bin")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}

	rec := get(t, s.handleUIArtifactIndex, "/v1/ui/artifacts")
	var got struct {
		Artifacts []UIArtifact `json:"artifacts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Artifacts) != 1 {
		t.Fatalf("got %d artifacts, want 1", len(got.Artifacts))
	}
	if b := got.Artifacts[0].Bytes; b >= 100000 {
		t.Errorf("Bytes = %d — symlink target size leaked into the index", b)
	}
	// And the symlink is still not servable through os.Root.
	if rec := get(t, s.handleUIArtifacts, "/ui/art/link.bin"); rec.Code == http.StatusOK {
		t.Errorf("symlink served with status %d; want refusal", rec.Code)
	}
}

// ---- exposure: local by default -------------------------------------------

func writeManifest(t *testing.T, ws, name, body string) {
	t.Helper()
	writeArtifact(t, ws, name, uiArtifactManifestName, body)
}

type uiIndex struct {
	Root      string       `json:"root"`
	Roots     []string     `json:"roots"`
	Count     int          `json:"count"`
	Artifacts []UIArtifact `json:"artifacts"`
}

func indexNames(t *testing.T, rec *httptest.ResponseRecorder) (uiIndex, []string) {
	t.Helper()
	var got uiIndex
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, a := range got.Artifacts {
		names = append(names, a.Name)
	}
	return got, names
}

// The hard default: an artifact with no declaration is local. Reached through
// a tunnel (loopback peer + Cf-Connecting-Ip) or from a public address it is a
// 404 identical to a name that does not exist, and it is absent from both
// indexes. Reached locally it is served.
func TestUIArtifacts_UndeclaredIsLocalOnly(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	writeArtifact(t, ws, "private", "index.html", "<title>p</title>SECRET-BODY")
	writeArtifact(t, ws, "shared", "index.html", "<title>s</title>")
	writeManifest(t, ws, "shared", `{"exposure":"public"}`)

	tunnel := map[string]string{"Cf-Connecting-Ip": "203.0.113.9"}
	for _, tc := range []struct {
		name   string
		remote string
		hdr    map[string]string
	}{
		{"cloudflared (loopback peer + CF header)", "127.0.0.1:1", tunnel},
		{"cloudflared via X-Forwarded-For", "127.0.0.1:1", map[string]string{"X-Forwarded-For": "203.0.113.9"}},
		{"tailscale funnel", "127.0.0.1:1", map[string]string{"Tailscale-Funnel-Request": "?1"}},
		{"direct public peer", "203.0.113.9:1", nil},
		{"unparsable peer fails closed", "not-an-addr", nil},
	} {
		rec := getFrom(t, s.handleUIArtifacts, "/ui/private/", tc.remote, tc.hdr)
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "SECRET-BODY") {
			t.Errorf("%s: /ui/private/ = %d, want 404 and no body", tc.name, rec.Code)
		}
		// Same answer as a name that does not exist: nothing to tell them apart.
		miss := getFrom(t, s.handleUIArtifacts, "/ui/nonexistent/", tc.remote, tc.hdr)
		if miss.Code != rec.Code || miss.Body.String() != rec.Body.String() {
			t.Errorf("%s: refused (%d %q) differs from a miss (%d %q)", tc.name,
				rec.Code, rec.Body.String(), miss.Code, miss.Body.String())
		}
		_, names := indexNames(t, getFrom(t, s.handleUIArtifactIndex, "/v1/ui/artifacts", tc.remote, tc.hdr))
		if len(names) != 1 || names[0] != "shared" {
			t.Errorf("%s: index = %v, want only [shared]", tc.name, names)
		}
		html := getFrom(t, s.handleUIArtifacts, "/ui/", tc.remote, tc.hdr).Body.String()
		if strings.Contains(html, "private") {
			t.Errorf("%s: /ui/ lists the local-only artifact", tc.name)
		}
		if rec := getFrom(t, s.handleUIArtifacts, "/ui/shared/", tc.remote, tc.hdr); rec.Code != http.StatusOK {
			t.Errorf("%s: declared-public artifact = %d, want 200", tc.name, rec.Code)
		}
	}

	// Local callers (loopback, LAN, tailnet) see and fetch everything.
	for _, remote := range []string{"127.0.0.1:1", "[::1]:1", "192.168.10.5:1", "100.101.102.103:1"} {
		if rec := getFrom(t, s.handleUIArtifacts, "/ui/private/", remote, nil); rec.Code != http.StatusOK {
			t.Errorf("local peer %s: /ui/private/ = %d, want 200", remote, rec.Code)
		}
		got, names := indexNames(t, getFrom(t, s.handleUIArtifactIndex, "/v1/ui/artifacts", remote, nil))
		if len(names) != 2 || got.Root == "" {
			t.Errorf("local peer %s: index = %v root=%q, want both artifacts + root", remote, names, got.Root)
		}
	}
}

// Every way of failing to declare "public" means local. Only the exact string
// opens an artifact up.
func TestUIArtifacts_OnlyExactPublicOpensAnArtifact(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	cases := map[string]string{ // name -> artifact.json body
		"empty-file": ``, "not-json": `public`, "wrong-type": `{"exposure":true}`,
		"loud-case": `{"exposure":"PUBLIC"}`, "other-word": `{"exposure":"world"}`,
		"explicit-local": `{"exposure":"local"}`, "no-field": `{"public":true}`,
		"array": `["public"]`, "unterminated": `{"exposure":"public"`,
		"trailing-junk": `{"exposure":"public"} garbage`, "two-values": `{"exposure":"public"}{"exposure":"local"}`,
	}
	for name, body := range cases {
		writeArtifact(t, ws, name, "index.html", "<title>x</title>")
		writeManifest(t, ws, name, body)
	}
	writeArtifact(t, ws, "open", "index.html", "<title>o</title>")
	writeManifest(t, ws, "open", `{"exposure":"public","note":"extra fields are fine"}`)
	writeArtifact(t, ws, "no-manifest", "index.html", "<title>n</title>")

	tunnel := map[string]string{"Cf-Connecting-Ip": "203.0.113.9"}
	for name := range cases {
		if rec := getFrom(t, s.handleUIArtifacts, "/ui/"+name+"/", "127.0.0.1:1", tunnel); rec.Code != http.StatusNotFound {
			t.Errorf("%s (%s): status %d, want 404", name, cases[name], rec.Code)
		}
	}
	if rec := getFrom(t, s.handleUIArtifacts, "/ui/no-manifest/", "127.0.0.1:1", tunnel); rec.Code != http.StatusNotFound {
		t.Errorf("no-manifest: status %d, want 404", rec.Code)
	}
	if rec := getFrom(t, s.handleUIArtifacts, "/ui/open/", "127.0.0.1:1", tunnel); rec.Code != http.StatusOK {
		t.Errorf("open: status %d, want 200", rec.Code)
	}
}

// A symlinked artifact.json pointing outside the root must not be followed: it
// cannot be used to read (or forge) a declaration from elsewhere.
func TestUIArtifacts_SymlinkedManifestIsNotFollowed(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	writeArtifact(t, ws, "sneaky", "index.html", "<title>x</title>")
	outside := filepath.Join(ws, "outside.json")
	if err := os.WriteFile(outside, []byte(`{"exposure":"public"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, uiArtifactsDirName, "sneaky", uiArtifactManifestName)); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	rec := getFrom(t, s.handleUIArtifacts, "/ui/sneaky/", "127.0.0.1:1", map[string]string{"Cf-Connecting-Ip": "203.0.113.9"})
	if rec.Code != http.StatusNotFound {
		t.Errorf("status %d, want 404: a symlinked manifest must not declare public", rec.Code)
	}
}

// os.Root follows symlinks that stay inside the root, so a non-local request
// must not be able to borrow another artifact's declaration or contents that
// way. (Reviewer findings 1+2 on #763.)
func TestUIArtifacts_InRootSymlinksCannotCrossArtifacts(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	ui := filepath.Join(ws, uiArtifactsDirName)
	writeArtifact(t, ws, "pub", "index.html", "<title>pub</title>")
	writeManifest(t, ws, "pub", `{"exposure":"public"}`)
	writeArtifact(t, ws, "sec", "index.html", "<title>sec</title>SECRET-BODY")
	writeArtifact(t, ws, "borrower", "index.html", "<title>b</title>SECRET-BORROWER")
	link := func(oldname, newname string) {
		t.Helper()
		if err := os.Symlink(oldname, newname); err != nil {
			t.Skipf("symlink unsupported: %v", err)
		}
	}
	// 1. borrower inherits pub's declaration through a symlinked manifest.
	link("../pub/artifact.json", filepath.Join(ui, "borrower", uiArtifactManifestName))
	// 2. public artifact contains a link into a local sibling.
	link("../sec", filepath.Join(ui, "pub", "sec"))
	// 3. a top-level alias pointing at the public artifact.
	link("sec", filepath.Join(ui, "alias"))

	tunnel := map[string]string{"Cf-Connecting-Ip": "203.0.113.9"}
	for _, target := range []string{"/ui/borrower/", "/ui/pub/sec/", "/ui/pub/sec/index.html", "/ui/pub/sec", "/ui/alias/", "/ui/alias/index.html"} {
		rec := getFrom(t, s.handleUIArtifacts, target, "127.0.0.1:1", tunnel)
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "SECRET") {
			t.Errorf("non-local %s = %d %q, want 404 with no secret", target, rec.Code, rec.Body.String())
		}
	}
	// pub itself is still reachable.
	if rec := getFrom(t, s.handleUIArtifacts, "/ui/pub/", "127.0.0.1:1", tunnel); rec.Code != http.StatusOK {
		t.Errorf("pub = %d, want 200", rec.Code)
	}
}

// A non-local directory request without the trailing slash must be a 404, not
// a 301: the redirect would confirm the artifact exists.
func TestUIArtifacts_NonLocalNoSlashIsNotARedirect(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	writeArtifact(t, ws, "private", "index.html", "<title>p</title>")
	tunnel := map[string]string{"Cf-Connecting-Ip": "203.0.113.9"}
	for _, target := range []string{"/ui/private", "/ui/private/index.html", "/ui/private/%69ndex.html", "/ui/private?x=1", "/ui//private/"} {
		rec := getFrom(t, s.handleUIArtifacts, target, "127.0.0.1:1", tunnel)
		if rec.Code != http.StatusNotFound || rec.Header().Get("Location") != "" {
			t.Errorf("non-local %s = %d Location=%q, want plain 404", target, rec.Code, rec.Header().Get("Location"))
		}
	}
}

// ---- roots ----------------------------------------------------------------

func twoRootServer(t *testing.T) (*Server, string, string) {
	t.Helper()
	ws, other := t.TempDir(), t.TempDir()
	mk := func(dir, name, body string) {
		p := filepath.Join(dir, name, "index.html")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mk(ws, "pub", "<title>pub</title>")
	if err := os.WriteFile(filepath.Join(ws, "pub", uiArtifactManifestName), []byte(`{"exposure":"public"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	mk(other, "pub", "<title>shadowed</title>")      // same name, lower priority
	mk(other, "secret", "<title>secret</title>")     // only in the second root
	mk(other, "unlisted", "<title>unlisted</title>") // excluded by `only`
	s := &Server{cfg: &Config{WorkspaceRoot: ws, UIRoots: []UIRootConfig{
		{Path: filepath.Join(ws)},
		{Path: other, Only: []string{"secret", "pub"}, LocalOnly: true},
	}}}
	return s, ws, other
}

func TestUIArtifacts_MultipleRoots(t *testing.T) {
	s, _, _ := twoRootServer(t)
	tunnel := map[string]string{"Cf-Connecting-Ip": "203.0.113.9"}

	_, names := indexNames(t, getFrom(t, s.handleUIArtifactIndex, "/v1/ui/artifacts", "127.0.0.1:1", nil))
	if strings.Join(names, ",") != "pub,secret" { // "unlisted" is filtered by `only`
		t.Errorf("local index = %v, want [pub secret]", names)
	}
	if rec := getFrom(t, s.handleUIArtifacts, "/ui/pub/", "127.0.0.1:1", nil); !strings.Contains(rec.Body.String(), "<title>pub</title>") {
		t.Error("first root must win a name collision")
	}
	if rec := getFrom(t, s.handleUIArtifacts, "/ui/unlisted/", "127.0.0.1:1", nil); rec.Code != http.StatusNotFound {
		t.Errorf("name outside `only` = %d, want 404", rec.Code)
	}
	// local_only root: pinned local even if its artifact.json said public.
	if rec := getFrom(t, s.handleUIArtifacts, "/ui/secret/", "127.0.0.1:1", nil); rec.Code != http.StatusOK {
		t.Errorf("local fetch of local_only root = %d, want 200", rec.Code)
	}
	if rec := getFrom(t, s.handleUIArtifacts, "/ui/secret/", "127.0.0.1:1", tunnel); rec.Code != http.StatusNotFound {
		t.Errorf("tunnel fetch of local_only root = %d, want 404", rec.Code)
	}
	_, names = indexNames(t, getFrom(t, s.handleUIArtifactIndex, "/v1/ui/artifacts", "127.0.0.1:1", tunnel))
	if strings.Join(names, ",") != "pub" {
		t.Errorf("tunnel index = %v, want [pub]", names)
	}
}

// A name resolves to the FIRST root holding it, and exposure is judged for that
// root's copy: a later root's public copy cannot be reached around a local one.
func TestUIArtifacts_FirstRootShadowsLaterPublicCopy(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	for dir, body := range map[string]string{a: "FIRST-LOCAL", b: "SECOND-PUBLIC"} {
		if err := os.MkdirAll(filepath.Join(dir, "dup"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "dup", "index.html"), []byte("<title>x</title>"+body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(b, "dup", uiArtifactManifestName), []byte(`{"exposure":"public"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &Config{WorkspaceRoot: a, UIRoots: []UIRootConfig{{Path: a}, {Path: b}}}}
	tunnel := map[string]string{"Cf-Connecting-Ip": "203.0.113.9"}
	if rec := getFrom(t, s.handleUIArtifacts, "/ui/dup/", "127.0.0.1:1", tunnel); rec.Code != http.StatusNotFound {
		t.Errorf("non-local dup = %d %q, want 404 (first root's copy is local)", rec.Code, rec.Body.String())
	}
	_, names := indexNames(t, getFrom(t, s.handleUIArtifactIndex, "/v1/ui/artifacts", "127.0.0.1:1", tunnel))
	if len(names) != 0 {
		t.Errorf("non-local index = %v, want none", names)
	}
	if rec := getFrom(t, s.handleUIArtifacts, "/ui/dup/", "127.0.0.1:1", nil); !strings.Contains(rec.Body.String(), "FIRST-LOCAL") {
		t.Error("local caller must get the first root's copy")
	}
}

// Filesystem layout is for local callers only.
func TestUIArtifacts_RootsNotDisclosedToNonLocal(t *testing.T) {
	s, ws, other := twoRootServer(t)
	rec := getFrom(t, s.handleUIArtifactIndex, "/v1/ui/artifacts", "127.0.0.1:1", map[string]string{"Cf-Connecting-Ip": "203.0.113.9"})
	for _, leak := range []string{ws, other, `"root"`, `"roots"`} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Errorf("non-local index leaks %q: %s", leak, rec.Body.String())
		}
	}
	html := getFrom(t, s.handleUIArtifacts, "/ui/", "127.0.0.1:1", map[string]string{"Cf-Connecting-Ip": "203.0.113.9"}).Body.String()
	if strings.Contains(html, ws) || strings.Contains(html, other) {
		t.Error("non-local /ui/ page leaks a filesystem path")
	}
}

func TestLoadConfigUIRoots(t *testing.T) {
	t.Parallel()
	root := makeWorkspace(t)
	yml := "ui:\n  roots:\n    - path: ui\n    - path: /srv/private-ui\n      only: [digi-el]\n      local_only: true\n    - path: ''\n"
	if err := os.WriteFile(filepath.Join(root, ".cog", "config", "kernel.yaml"), []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(root, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.UIRoots) != 2 {
		t.Fatalf("UIRoots = %+v, want 2 (empty path skipped)", cfg.UIRoots)
	}
	if cfg.UIRoots[0].Path != filepath.Join(root, "ui") {
		t.Errorf("relative path resolved to %q", cfg.UIRoots[0].Path)
	}
	if r := cfg.UIRoots[1]; r.Path != "/srv/private-ui" || !r.LocalOnly || len(r.Only) != 1 || r.Only[0] != "digi-el" {
		t.Errorf("second root = %+v", r)
	}
}

func TestLoadConfigNoUIBlockKeepsDefaultRoot(t *testing.T) {
	t.Parallel()
	cfg, err := LoadConfig(makeWorkspace(t), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.UIRoots) != 0 {
		t.Errorf("UIRoots = %+v, want none (default single root)", cfg.UIRoots)
	}
}

// ---- round-2 review findings on #763 ---------------------------------------

// A public artifact whose index.html is a symlink must not put the link
// target's title into the non-local index, nor be reported as having an index.
func TestUIArtifacts_NonLocalIndexIgnoresSymlinkedIndexFile(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	writeArtifact(t, ws, "pub", "real.txt", "x")
	writeManifest(t, ws, "pub", `{"exposure":"public"}`)
	// A LOCAL sibling's index, reachable from pub through an in-root symlink
	// (os.Root permits links that stay inside the root).
	writeArtifact(t, ws, "sec", "index.html", "<title>SIBLING-TITLE</title>")
	if err := os.Symlink("../sec/index.html", filepath.Join(ws, uiArtifactsDirName, "pub", "index.html")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	tunnel := map[string]string{"Cf-Connecting-Ip": "203.0.113.9"}
	for _, h := range []struct {
		name string
		fn   http.HandlerFunc
		url  string
	}{{"json", s.handleUIArtifactIndex, "/v1/ui/artifacts"}, {"html", s.handleUIArtifacts, "/ui/"}} {
		if body := getFrom(t, h.fn, h.url, "127.0.0.1:1", tunnel).Body.String(); strings.Contains(body, "SIBLING-TITLE") {
			t.Errorf("%s: non-local index leaked a local sibling's title via symlink: %s", h.name, body)
		}
	}
}

// Non-local callers never see OS error text (it embeds absolute paths), and an
// unusable root must not take the other roots' public artifacts down with it.
func TestUIArtifacts_BrokenRootDoesNotFailIndexOrLeakPath(t *testing.T) {
	good := t.TempDir()
	if err := os.MkdirAll(filepath.Join(good, "pub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for f, b := range map[string]string{"index.html": "<title>p</title>", uiArtifactManifestName: `{"exposure":"public"}`} {
		if err := os.WriteFile(filepath.Join(good, "pub", f), []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	notADir := filepath.Join(t.TempDir(), "SECRET-ROOT-PATH")
	if err := os.WriteFile(notADir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &Config{WorkspaceRoot: good, UIRoots: []UIRootConfig{{Path: notADir}, {Path: good}}}}
	tunnel := map[string]string{"Cf-Connecting-Ip": "203.0.113.9"}
	rec := getFrom(t, s.handleUIArtifactIndex, "/v1/ui/artifacts", "127.0.0.1:1", tunnel)
	_, names := indexNames(t, rec)
	if rec.Code != http.StatusOK || len(names) != 1 || names[0] != "pub" {
		t.Errorf("index = %d %v, want 200 [pub] despite a broken root", rec.Code, names)
	}
	for _, target := range []string{"/ui/", "/ui/pub/", "/ui/missing/"} {
		if body := getFrom(t, s.handleUIArtifacts, target, "127.0.0.1:1", tunnel).Body.String(); strings.Contains(body, "SECRET-ROOT-PATH") {
			t.Errorf("%s leaked a root path: %s", target, body)
		}
	}
	if uiErrDetail(httptest.NewRequest(http.MethodGet, "/", nil), os.ErrPermission) == os.ErrPermission.Error() {
		t.Error("uiErrDetail returned raw error text to a non-local (default httptest peer) caller")
	}
}

// A name owned by a non-directory entry in an earlier root is not listed from a
// later root either: index and serve must agree.
func TestUIArtifacts_EarlierRootFileShadowsLaterDirectoryInIndexToo(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(a, "dup"), []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(b, "dup"), 0o755); err != nil {
		t.Fatal(err)
	}
	for f, body := range map[string]string{"index.html": "<title>d</title>", uiArtifactManifestName: `{"exposure":"public"}`} {
		if err := os.WriteFile(filepath.Join(b, "dup", f), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{cfg: &Config{WorkspaceRoot: a, UIRoots: []UIRootConfig{{Path: a}, {Path: b}}}}
	tunnel := map[string]string{"Cf-Connecting-Ip": "203.0.113.9"}
	if rec := getFrom(t, s.handleUIArtifacts, "/ui/dup/", "127.0.0.1:1", tunnel); rec.Code != http.StatusNotFound {
		t.Errorf("serve = %d, want 404", rec.Code)
	}
	if _, names := indexNames(t, getFrom(t, s.handleUIArtifactIndex, "/v1/ui/artifacts", "127.0.0.1:1", tunnel)); len(names) != 0 {
		t.Errorf("index lists %v but serving 404s: dead link", names)
	}
}

// Top-level files and ..odd names obey the same rule (previously traced by
// hand only).
func TestUIArtifacts_NonLocalTopLevelFilesAndDotDotNames(t *testing.T) {
	s, ws := newArtifactTestServer(t)
	writeArtifact(t, ws, "..odd", "index.html", "<title>o</title>ODD-SECRET") // creates ui/
	if err := os.WriteFile(filepath.Join(ws, uiArtifactsDirName, "file.txt"), []byte("TOP-SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	tunnel := map[string]string{"Cf-Connecting-Ip": "203.0.113.9"}
	for _, target := range []string{"/ui/file.txt", "/ui/..odd/", "/ui/..odd/index.html"} {
		rec := getFrom(t, s.handleUIArtifacts, target, "127.0.0.1:1", tunnel)
		if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "SECRET") {
			t.Errorf("non-local %s = %d, want 404", target, rec.Code)
		}
		if rec := getFrom(t, s.handleUIArtifacts, target, "127.0.0.1:1", nil); rec.Code != http.StatusOK {
			t.Errorf("local %s = %d, want 200", target, rec.Code)
		}
	}
}
