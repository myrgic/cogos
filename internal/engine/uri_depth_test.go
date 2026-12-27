package engine

import (
	"context"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

// depthTestRegistry registers workspaces "w", "loop", "ping" and "pong" in a
// fake node directory, all at one temp workspace, with aliases al → w,
// loop → loop (an alias of itself) and ping ↔ pong (two aliases of each
// other), and swaps it in as URIRegistry for the test.
func depthTestRegistry(t *testing.T) string {
	t.Helper()
	prev := debug.SetMaxStack(8 << 20)
	t.Cleanup(func() { debug.SetMaxStack(prev) })

	ws := makeWorkspace(t)
	t.Setenv("COG_ROOT", ws)
	for _, rel := range []string{"semantic/x.md", "a.md"} {
		if err := os.WriteFile(filepath.Join(ws, ".cog", "mem", filepath.FromSlash(rel)), []byte("# doc\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	nd := filepath.Join(t.TempDir(), "node")
	if err := os.MkdirAll(nd, 0o755); err != nil {
		t.Fatal(err)
	}
	global := "version: \"1.0\"\nworkspaces:\n"
	for _, name := range []string{"w", "loop", "ping", "pong"} {
		global += "  " + name + ":\n    path: " + ws + "\n"
	}
	aliases := "version: \"1.0\"\naliases:\n  al: w\n  loop: loop\n  ping: pong\n  pong: ping\n"
	for name, body := range map[string]string{"global.yaml": global, "aliases.yaml": aliases} {
		if err := os.WriteFile(filepath.Join(nd, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	orig := URIRegistry
	URIRegistry = &uriRegistryImpl{nodeDirFn: func() string { return nd }}
	t.Cleanup(func() { URIRegistry = orig })
	return ws
}

// resolveWithin runs ResolveURI on its own goroutine and fails the test if
// it doesn't return within the timeout.
func resolveWithin(t *testing.T, root, uri string) (*URIResolution, error) {
	t.Helper()
	type result struct {
		res *URIResolution
		err error
	}
	done := make(chan result, 1)
	go func() { r, err := ResolveURI(root, uri); done <- result{r, err} }()
	select {
	case r := <-done:
		return r.res, r.err
	case <-time.After(10 * time.Second):
		t.Fatalf("%.80s: did not return", uri)
		return nil, nil
	}
}

func chainedURI(levels int, names ...string) string {
	var b strings.Builder
	b.WriteString("cog://")
	for i := 0; i < levels; i++ {
		b.WriteString(names[i%len(names)])
		b.WriteByte('/')
	}
	b.WriteString("mem/semantic/x")
	return b.String()
}

// A workspace name after a workspace name was handed back to ResolveURI and
// on to the registry again, once per segment: cog://w/w/…/x recursed until
// the stack overflowed, with memory growing as the square of the URI length.
func TestResolveURI_ChainedWorkspaceAuthorityRefused(t *testing.T) {
	ws := depthTestRegistry(t)

	cases := map[string]string{
		"two levels":                chainedURI(2, "w"),
		"1000 levels, under 4 KB":   chainedURI(1000, "w"),
		"10k levels":                chainedURI(10000, "w"),
		"alias of itself":           chainedURI(1000, "loop"),
		"two aliases of each other": chainedURI(1000, "ping", "pong"),
		"alias then workspace":      chainedURI(2, "al", "w"),
	}
	for name, uri := range cases {
		start := time.Now()
		if _, err := resolveWithin(t, ws, uri); err == nil {
			t.Errorf("%s: resolved, want an error", name)
		}
		if _, err := URIRegistry.Resolve(context.Background(), uri); err == nil {
			t.Errorf("%s: registry resolved it, want an error", name)
		}
		if d := time.Since(start); d > time.Second {
			t.Errorf("%s: took %v, want under a second", name, d)
		}
	}
}

// The legitimate forms keep resolving: a workspace, an alias, the looping
// aliases one level deep, a fragment, and a singleton projection.
func TestResolveURI_LegitimateFormsStillResolve(t *testing.T) {
	ws := depthTestRegistry(t)
	memA := filepath.Join(ws, ".cog", "mem", "a.md")
	for _, c := range []struct{ uri, path, frag string }{
		{"cog://w/mem/a", memA, ""},
		{"cog://w/mem/a#f", memA, "f"},
		{"cog://al/mem/a", memA, ""},
		{"cog://loop/mem/a", memA, ""},
		{"cog://ping/mem/a", memA, ""},
		{"cog://w/mem/semantic/x", filepath.Join(ws, ".cog", "mem", "semantic", "x.md"), ""},
		{"cog://w", ws, ""},
		{"cog://I", "", ""},
		{"cog:mem/a", memA, ""},
	} {
		res, err := resolveWithin(t, ws, c.uri)
		if err != nil {
			t.Errorf("%s: %v", c.uri, err)
			continue
		}
		if c.path != "" && res.Path != c.path {
			t.Errorf("%s: path %q, want %q", c.uri, res.Path, c.path)
		}
		if res.Fragment != c.frag {
			t.Errorf("%s: fragment %q, want %q", c.uri, res.Fragment, c.frag)
		}
	}
}

// cyclingRegistry hands every URI straight back to ResolveURI at the depth
// it was called with, the shape of any cycle the per-form checks miss.
type cyclingRegistry struct {
	root  string
	calls int
}

func (c *cyclingRegistry) Resolve(ctx context.Context, uri string) (*uriContent, error) {
	c.calls++
	res, err := resolveURIAtDepth(c.root, uri, uriResolveDepth(ctx))
	if err != nil {
		return nil, err
	}
	return pathToContent(res.Path, res.Fragment, uri), nil
}

func TestResolveURI_DepthCapStopsACycle(t *testing.T) {
	prev := debug.SetMaxStack(8 << 20)
	t.Cleanup(func() { debug.SetMaxStack(prev) })
	root := makeWorkspace(t)
	reg := &cyclingRegistry{root: root}
	orig := URIRegistry
	URIRegistry = reg
	t.Cleanup(func() { URIRegistry = orig })

	if _, err := resolveWithin(t, root, "cog://nowhere/mem/x"); err == nil {
		t.Fatal("a resolution cycle resolved, want an error")
	}
	// Hops 1 to maxResolveURIDepth run; the next one is refused on entry.
	if reg.calls != maxResolveURIDepth+1 {
		t.Fatalf("registry called %d times, want %d", reg.calls, maxResolveURIDepth+1)
	}
}

func TestResolveURI_LengthCap(t *testing.T) {
	ws := depthTestRegistry(t)
	under := "cog:mem/semantic/" + strings.Repeat("y", maxResolveURILen-len("cog:mem/semantic/"))
	if len(under) != maxResolveURILen {
		t.Fatalf("test URI is %d bytes", len(under))
	}
	if _, err := resolveWithin(t, ws, under); err != nil {
		t.Errorf("%d-byte URI: %v, want it to resolve", len(under), err)
	}
	for _, uri := range []string{under + "y", "cog://w/mem/semantic/" + strings.Repeat("y", maxResolveURILen)} {
		if _, err := resolveWithin(t, ws, uri); err == nil || !strings.Contains(err.Error(), "limit") {
			t.Errorf("%d-byte URI: %v, want the length limit", len(uri), err)
		}
		if _, err := URIRegistry.Resolve(context.Background(), uri); err == nil || !strings.Contains(err.Error(), "limit") {
			t.Errorf("registry, %d-byte URI: %v, want the length limit", len(uri), err)
		}
	}
}

// GET /v1/resolve needs no grant, so both forms reached the crash keyless.
func TestResolveRoute_ChainedAndLongURIsRefusedKeyless(t *testing.T) {
	depthTestRegistry(t)
	_, ts := newStateReadsTestServer(t)
	for name, uri := range map[string]string{
		"10k levels":  chainedURI(10000, "w"),
		"1000 levels": chainedURI(1000, "ping", "pong"),
		"200 KB":      chainedURI(100000, "w"),
	} {
		start := time.Now()
		code, body := doStateRead(t, ts, http.MethodGet, "/v1/resolve?uri="+url.QueryEscape(uri), "", "", "")
		if code < 400 || code >= 500 {
			t.Errorf("%s: %d %.200s, want a 4xx", name, code, body)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%s: took %v", name, d)
		}
	}
}
