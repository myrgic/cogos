package plugin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/pkg/substrate/reconcile"
)

func TestParseID(t *testing.T) {
	id, err := ParseID("user/alice/vault")
	if err != nil || id.Scope != ScopeUser || id.Owner != "alice" || id.Instance != "vault" {
		t.Fatalf("%v %+v", err, id)
	}
	if k := id.ReconcileKey("secrets"); reconcile.ValidateInstanceName(k) != nil || k != "secrets/user.alice.vault" {
		t.Fatalf("reconcile key %q", k)
	}
	for _, bad := range []string{"user/alice", "org/x/y", "user/../vault", "user/Alice/vault", "user/alice/a:b", "node//x", "user/a.b/c"} {
		if _, err := ParseID(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

type fakePlugin struct{ opened []string }

type fakeInst struct{}

func (fakeInst) Status(context.Context) Status { return Status{Health: reconcile.HealthHealthy} }

func (*fakePlugin) Name() string    { return "fakeplug" }
func (*fakePlugin) Kind() string    { return "testkind" }
func (*fakePlugin) Scopes() []Scope { return []Scope{ScopeUser, ScopeNode} }
func (f *fakePlugin) Open(d *Declaration) (Instance, error) {
	var c struct{ Fail bool }
	_ = d.DecodeConfig(&c)
	if c.Fail {
		return nil, errors.New("bad config")
	}
	f.opened = append(f.opened, d.ID.String())
	return fakeInst{}, nil
}
func (*fakePlugin) RegisterTools(*mcp.Server, ToolTracker, *Host, int) {}

func write(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(DeclarationsDir(root), rel)
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHostLoadsScopedDeclarations(t *testing.T) {
	fp := &fakePlugin{}
	Register(fp)
	root := t.TempDir()
	write(t, root, "user/alice/vault.yaml", "plugin: fakeplug\nserved_from: node-a\n")
	write(t, root, "user/alice/elsewhere.yaml", "plugin: fakeplug\nserved_from: node-b\n")
	write(t, root, "node/node-a/sys.yaml", "plugin: fakeplug\n")
	write(t, root, "constellation/lan/shared.yaml", "plugin: fakeplug\n") // scope not allowed
	write(t, root, "user/alice/broken.yaml", "plugin: fakeplug\nconfig: {fail: true}\n")
	write(t, root, "user/alice/unknown.yaml", "plugin: nosuch\n")
	write(t, root, "user/Bad Owner/x.yaml", "plugin: fakeplug\n")

	h := NewHost("node-a")
	errs := h.Load(root)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "Bad Owner") {
		t.Fatalf("load errors: %v", errs)
	}
	if _, _, err := h.Get("user/alice/vault", "fakeplug"); err != nil {
		t.Fatalf("served here: %v", err)
	}
	if _, _, err := h.Get("node/node-a/sys", "fakeplug"); err != nil {
		t.Fatalf("no served_from means any node: %v", err)
	}
	for id, want := range map[string]string{
		"user/alice/elsewhere":     "served from node node-b",
		"constellation/lan/shared": "may not be declared in the constellation scope",
		"user/alice/broken":        "bad config",
		"user/alice/missing":       "no provider",
	} {
		if _, _, err := h.Get(id, "fakeplug"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v (want %q)", id, err, want)
		}
	}
	if _, _, err := h.Get("user/alice/unknown", "nosuch"); err == nil || !strings.Contains(err.Error(), "no plugin") {
		t.Errorf("unknown plugin: %v", err)
	}
	if _, _, err := h.Get("user/alice/vault", "otherplug"); err == nil {
		t.Error("wrong plugin accepted")
	}
	if !reconcile.HasProvider("testkind/user.alice.vault") {
		t.Fatalf("not registered with reconcile: %v", reconcile.ListProviders())
	}
	p, _ := reconcile.GetProvider("testkind/user.alice.elsewhere")
	if p.Health().Health != reconcile.HealthSuspended {
		t.Errorf("remote provider health: %+v", p.Health())
	}
	// Reload without a declaration drops its reconcile entry.
	_ = os.Remove(filepath.Join(DeclarationsDir(root), "user/alice/vault.yaml"))
	h.Load(root)
	if reconcile.HasProvider("testkind/user.alice.vault") {
		t.Fatal("stale reconcile entry kept after its declaration was removed")
	}
}
