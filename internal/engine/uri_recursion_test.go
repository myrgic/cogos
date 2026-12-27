package engine

import (
	"net/http"
	"net/url"
	"runtime/debug"
	"testing"
	"time"
)

// TestResolveURI_UnprojectedNamespaceDoesNotRecurse pins the fix for a
// fatal stack overflow: a namespace the registry treats as a local
// projection but ResolveURI has no filesystem projection for was handed
// back and forth between the two until the goroutine stack ran out. The
// route GET /v1/resolve needs no grant, so the crash was reachable keyless.
func TestResolveURI_UnprojectedNamespaceDoesNotRecurse(t *testing.T) {
	// A small stack limit makes a regression fail fast instead of
	// growing toward the default 1 GB limit.
	prev := debug.SetMaxStack(8 << 20)
	t.Cleanup(func() { debug.SetMaxStack(prev) })

	root := makeWorkspace(t)
	// The registry resolves a namespace authority against the process's
	// workspace (COG_ROOT, else the walk-up); a live kernel always has one.
	t.Setenv("COG_ROOT", root)

	for _, ns := range []string{"signals", "context", "thread", "coherence", "identity", "src", "inference", "voices"} {
		for _, uri := range []string{"cog://" + ns + "/x", "cog://" + ns, "cog://" + ns + "/x#frag"} {
			done := make(chan error, 1)
			go func() { _, err := ResolveURI(root, uri); done <- err }()
			select {
			case err := <-done:
				if err == nil {
					t.Errorf("%s: resolved, want an error", uri)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s: did not return", uri)
			}
		}
	}

	_, ts := newStateReadsTestServer(t)
	// No grant: /v1/resolve is exempt from the grant check.
	code, body := doStateRead(t, ts, http.MethodGet, "/v1/resolve?uri="+url.QueryEscape("cog://signals/x"), "", "", "")
	if code < 400 || code >= 500 {
		t.Fatalf("GET /v1/resolve cog://signals/x without a grant: %d %s, want a 4xx", code, body)
	}
}
