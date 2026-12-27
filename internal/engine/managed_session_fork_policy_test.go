package engine

// A fork or resume of a classed session is held to the class's policy the way
// a create is, and a caller without write forks or resumes only its own
// actor's sessions. Everything here is in-process and synthetic: grants
// minted on the test server's own registry, a fake ACP agent (the test
// binary), loopback only.

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/myrgic/cogos/internal/acprpc/acpfake"
)

// msPolicyServer is a grant-gated server whose driver declares a class
// "fixed" (cwdPolicy fixed, cwd pinned) and a class "open" (cwdPolicy
// request), and keeps session records, so a detached session resumes cold.
func msPolicyServer(t *testing.T) (srv *Server, ts *httptest.Server, d *HermesACPDriver, root, pinned string) {
	t.Helper()
	root, pinned = t.TempDir(), t.TempDir()
	mk := func(policy string) RuntimeClass {
		var c RuntimeClass
		c.Argv = []string{os.Args[0], "-test.run=^$"}
		c.Env.Inherit = []string{"PATH", acpfake.EnvVar}
		c.CwdPolicy = policy
		c.Cwd = pinned
		return c
	}
	reg, err := NewRuntimeClassRegistry(&ManagedSessionsConfig{RuntimeClasses: map[string]RuntimeClass{
		"fixed": mk("fixed"),
		"open":  mk("request"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	srv = newGrantAuthTestServer(t)
	d = fakeHermesDriver(t, func(c *HermesACPDriverConfig) {
		c.CwdRoots = []string{root}
		c.Classes = reg
		c.RecordDir = t.TempDir()
	})
	srv.managedSessions = d
	ts = httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts, d, root, pinned
}

func TestManagedSessionFork_ClassCwdPolicyHolds(t *testing.T) {
	srv, ts, _, _, pinned := msPolicyServer(t)
	fixedTok := mintScopedTestGrant(t, srv, "fixed-fake", ScopeManagedSessionsClassPrefix+"fixed")
	openTok := mintScopedTestGrant(t, srv, "open-fake", ScopeManagedSessionsClassPrefix+"open")
	write := mintScopedTestGrant(t, srv, "studio-fake", ScopeWrite)
	elsewhere := t.TempDir()

	var parent ManagedSessionInfo
	if got := g0Do(t, ts, fixedTok, "POST", "/v1/managed-sessions", map[string]any{"class": "fixed"}, &parent); got != http.StatusCreated || parent.Cwd != pinned {
		t.Fatalf("fixed-class create = %d cwd %q, want 201 in %q", got, parent.Cwd, pinned)
	}
	// The pinned cwd, or none, forks; any other cwd or a profile is refused,
	// whoever the caller, as a create would be.
	for name, tok := range map[string]string{"class-scoped": fixedTok, "write": write} {
		for _, body := range []map[string]any{
			{"fork_of": parent.SessionID, "cwd": elsewhere},
			{"fork_of": parent.SessionID, "cwd": "/"},
			{"fork_of": parent.SessionID, "profile": "cog"},
			{"fork_of": parent.SessionID, "profile": "cog", "cwd": pinned},
		} {
			var info ManagedSessionInfo
			if got := g0Do(t, ts, tok, "POST", "/v1/managed-sessions", body, &info); got != http.StatusBadRequest {
				t.Errorf("%s: fork of a fixed-class session %v = %d cwd %q, want 400", name, body, got, info.Cwd)
			}
		}
		for _, body := range []map[string]any{
			{"fork_of": parent.SessionID},
			{"fork_of": parent.SessionID, "cwd": pinned},
		} {
			var info ManagedSessionInfo
			if got := g0Do(t, ts, tok, "POST", "/v1/managed-sessions", body, &info); got != http.StatusCreated || info.Cwd != pinned || info.Class != "fixed" {
				t.Errorf("%s: fork of a fixed-class session %v = %d %+v, want 201 in %q", name, body, got, info, pinned)
			}
		}
	}

	// A class whose cwdPolicy is request lets a fork choose its cwd, as it
	// lets a create.
	var openParent ManagedSessionInfo
	if got := g0Do(t, ts, openTok, "POST", "/v1/managed-sessions", map[string]any{"class": "open"}, &openParent); got != http.StatusCreated {
		t.Fatalf("open-class create = %d", got)
	}
	var forked ManagedSessionInfo
	if got := g0Do(t, ts, openTok, "POST", "/v1/managed-sessions", map[string]any{"fork_of": openParent.SessionID, "cwd": elsewhere}, &forked); got != http.StatusCreated || forked.Cwd != elsewhere {
		t.Errorf("fork of an open-class session into another cwd = %d cwd %q, want 201 in %q", got, forked.Cwd, elsewhere)
	}
	// Still no mcp_servers on any fork.
	if got := g0Do(t, ts, openTok, "POST", "/v1/managed-sessions", map[string]any{"fork_of": openParent.SessionID, "mcp_servers": fakeMcpServers}, nil); got != http.StatusBadRequest {
		t.Errorf("fork with mcp_servers = %d, want 400", got)
	}
	// The fixed class's grant has no authority over the open class's session.
	if got := g0Do(t, ts, fixedTok, "POST", "/v1/managed-sessions", map[string]any{"fork_of": openParent.SessionID}, nil); got != http.StatusForbidden {
		t.Errorf("fixed-class grant forking an open-class session = %d, want 403", got)
	}
}

// A resume of a classed session goes back through the class: a fixed class
// refuses another cwd on a cold resume too.
func TestManagedSessionResume_ClassCwdPolicyHolds(t *testing.T) {
	srv, ts, d, _, pinned := msPolicyServer(t)
	fixedTok := mintScopedTestGrant(t, srv, "fixed-fake", ScopeManagedSessionsClassPrefix+"fixed")
	var s ManagedSessionInfo
	if got := g0Do(t, ts, fixedTok, "POST", "/v1/managed-sessions", map[string]any{"class": "fixed"}, &s); got != http.StatusCreated {
		t.Fatalf("fixed-class create = %d", got)
	}
	if err := d.DetachAuthorized(s.SessionID, nil); err != nil {
		t.Fatalf("detach: %v", err)
	}
	path := "/v1/managed-sessions/" + s.SessionID + "/resume"
	if got := g0Do(t, ts, fixedTok, "POST", path, map[string]any{"cwd": t.TempDir()}, nil); got != http.StatusBadRequest {
		t.Errorf("cold resume of a fixed-class session into another cwd = %d, want 400", got)
	}
	if got := g0Do(t, ts, fixedTok, "POST", path, map[string]any{"profile": "cog"}, nil); got != http.StatusBadRequest {
		t.Errorf("cold resume of a fixed-class session with a profile = %d, want 400", got)
	}
	var back ManagedSessionInfo
	if got := g0Do(t, ts, fixedTok, "POST", path, map[string]any{}, &back); got != http.StatusOK || back.Cwd != pinned || back.Class != "fixed" {
		t.Errorf("cold resume of a fixed-class session = %d %+v, want 200 in %q", got, back, pinned)
	}
}

func TestManagedSessionForkResume_OwnActorWithoutWrite(t *testing.T) {
	srv, ts, d, root, _ := msPolicyServer(t)
	alice := mintActorTestGrant(t, srv, "ms-alice-fake", "p-alice-fake", ScopeManagedSessions)
	bob := mintActorTestGrant(t, srv, "ms-bob-fake", "p-bob-fake", ScopeManagedSessions)
	writer := mintActorTestGrant(t, srv, "studio-carol-fake", "p-carol-fake", ScopeManagedSessions, ScopeWrite)

	var own ManagedSessionInfo
	if got := g0Do(t, ts, alice, "POST", "/v1/managed-sessions", map[string]any{"cwd": root}, &own); got != http.StatusCreated || own.Actor != "p-alice-fake" {
		t.Fatalf("create = %d actor %q", got, own.Actor)
	}
	resume := "/v1/managed-sessions/" + own.SessionID + "/resume"

	// Another actor without write may neither fork nor attach it.
	if got := g0Do(t, ts, bob, "POST", "/v1/managed-sessions", map[string]any{"fork_of": own.SessionID}, nil); got != http.StatusForbidden {
		t.Errorf("another actor's fork = %d, want 403", got)
	}
	if got := g0Do(t, ts, bob, "POST", resume, map[string]any{}, nil); got != http.StatusForbidden {
		t.Errorf("another actor's resume of a live session = %d, want 403", got)
	}
	// Its own actor may, and so may a write grant; a fork keeps the
	// parent's actor.
	for name, tok := range map[string]string{"own actor": alice, "write": writer} {
		var f ManagedSessionInfo
		if got := g0Do(t, ts, tok, "POST", "/v1/managed-sessions", map[string]any{"fork_of": own.SessionID}, &f); got != http.StatusCreated || f.Actor != "p-alice-fake" {
			t.Errorf("%s fork = %d actor %q, want 201 keeping p-alice-fake", name, got, f.Actor)
		}
		if got := g0Do(t, ts, tok, "POST", resume, map[string]any{}, nil); got != http.StatusOK {
			t.Errorf("%s resume of a live session = %d, want 200", name, got)
		}
	}

	// Cold: the record keeps the actor, so the rule holds after a detach,
	// and a resume by a write grant keeps the creator's actor.
	if err := d.DetachAuthorized(own.SessionID, nil); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if got := g0Do(t, ts, bob, "POST", resume, map[string]any{}, nil); got != http.StatusForbidden {
		t.Errorf("another actor's cold resume = %d, want 403", got)
	}
	var back ManagedSessionInfo
	if got := g0Do(t, ts, writer, "POST", resume, map[string]any{}, &back); got != http.StatusOK || back.Actor != "p-alice-fake" {
		t.Errorf("write grant cold resume = %d actor %q, want 200 keeping p-alice-fake", got, back.Actor)
	}
	if err := d.DetachAuthorized(own.SessionID, nil); err != nil {
		t.Fatalf("detach: %v", err)
	}
	if got := g0Do(t, ts, alice, "POST", resume, map[string]any{}, &back); got != http.StatusOK || back.Actor != "p-alice-fake" {
		t.Errorf("own actor cold resume = %d actor %q, want 200", got, back.Actor)
	}

	// A session with no actor (a legacy surface grant) stays open to any
	// caller with authority over its class.
	legacy := mintScopedTestGrant(t, srv, "ms-legacy-fake", ScopeManagedSessions)
	var unowned ManagedSessionInfo
	if got := g0Do(t, ts, legacy, "POST", "/v1/managed-sessions", map[string]any{"cwd": root}, &unowned); got != http.StatusCreated || unowned.Actor != "" {
		t.Fatalf("legacy create = %d actor %q", got, unowned.Actor)
	}
	if got := g0Do(t, ts, bob, "POST", "/v1/managed-sessions", map[string]any{"fork_of": unowned.SessionID}, nil); got != http.StatusCreated {
		t.Errorf("fork of a session with no actor = %d, want 201", got)
	}
}

func TestActorMayTake(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		restricted   bool
		actor, owner string
		want         bool
	}{
		{false, "a", "b", true},
		{false, "", "b", true},
		{true, "a", "a", true},
		{true, "a", "", true},
		{true, "", "", true},
		{true, "a", "b", false},
		{true, "", "b", false},
	} {
		if got := actorMayTake(HermesACPOpts{Restricted: c.restricted, Actor: c.actor}, c.owner); got != c.want {
			t.Errorf("actorMayTake(restricted=%v actor=%q, owner=%q) = %v, want %v", c.restricted, c.actor, c.owner, got, c.want)
		}
	}
}
