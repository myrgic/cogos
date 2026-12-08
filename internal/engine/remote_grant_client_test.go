package engine

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The grant goes only to the node it was given for, and never across a redirect.
func TestGrantClient_OnlyToItsHostAndNoRedirects(t *testing.T) {
	var otherSaw string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherSaw = r.Header.Get(GrantHeaderName)
	}))
	defer other.Close()
	var nodeSaw string
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, other.URL+"/x", http.StatusFound)
			return
		}
		nodeSaw = r.Header.Get(GrantHeaderName)
	}))
	defer node.Close()

	c := grantClient("tok-1", node.URL, 5*time.Second)
	resp, err := c.Get(node.URL + "/v1/blocks/manifest")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if nodeSaw != "tok-1" {
		t.Fatalf("node did not get the grant (got %q)", nodeSaw)
	}
	if resp, err := c.Get(other.URL + "/x"); err == nil {
		resp.Body.Close()
	}
	if otherSaw != "" {
		t.Fatal("grant sent to a host it was not given for")
	}
	if _, err := c.Get(node.URL + "/redirect"); err == nil {
		t.Fatal("a redirect was followed with a grant-carrying client")
	}
	if otherSaw != "" {
		t.Fatal("grant leaked across a redirect")
	}
	if c := grantClient("", node.URL, time.Second); c.Transport != nil || c.CheckRedirect != nil {
		t.Fatal("no token should give a plain client")
	}
}

// The grant never comes from the environment: an ambient variable would ride
// along to whatever host --from names.
func TestRemoteGrantToken_NoAmbientEnv(t *testing.T) {
	t.Setenv("COGOS_REMOTE_GRANT", "ambient-token")
	got, err := remoteGrantToken("")
	if err != nil || got != "" {
		t.Fatalf("remoteGrantToken(\"\") = %q, %v; want empty, nil", got, err)
	}
}

func TestGrantOverCleartext(t *testing.T) {
	for u, want := range map[string]bool{
		"http://127.0.0.1:6931":    false,
		"http://localhost:6931":    false,
		"http://[::1]:6931":        false,
		"https://node-a.example":   false,
		"http://node-a:6931":       true,
		"http://192.168.10.191:80": true,
	} {
		if got := grantOverCleartext(u); got != want {
			t.Errorf("grantOverCleartext(%q) = %v, want %v", u, got, want)
		}
	}
}
