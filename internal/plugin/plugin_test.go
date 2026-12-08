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
	id, err := ParseID("user/chaz/vault")
	if err != nil || id.Scope != ScopeUser || id.Owner != "chaz" || id.Instance != "vault" {
		t.Fatalf("%v %+v", err, id)
	}
	if k := id.ReconcileKey("secrets"); reconcile.ValidateInstanceName(k) != nil || k != "secrets/user.chaz.vault" {
		t.Fatalf("reconcile key %q", k)
	}
	for _, bad := range []string{"user/chaz", "org/x/y", "user/../vault", "user/Chaz/vault", "user/chaz/a:b", "node//x", "user/a.b/c"} {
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
	write(t, root, "user/chaz/vault.yaml", "plugin: fakeplug\nserved_from: eclipse\n")
	write(t, root, "user/chaz/elsewhere.yaml", "plugin: fakeplug\nserved_from: darkstar\n")
	write(t, root, "node/eclipse/sys.yaml", "plugin: fakeplug\n")
	write(t, root, "constellation/holonet/shared.yaml", "plugin: fakeplug\n") // scope not allowed
	write(t, root, "user/chaz/broken.yaml", "plugin: fakeplug\nconfig: {fail: true}\n")
	write(t, root, "user/chaz/unknown.yaml", "plugin: nosuch\n")
	write(t, root, "user/Bad Owner/x.yaml", "plugin: fakeplug\n")

	h := NewHost("Eclipse")
	errs := h.Load(root)
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "Bad Owner") {
		t.Fatalf("load errors: %v", errs)
	}
	if _, _, err := h.Get("user/chaz/vault", "fakeplug"); err != nil {
		t.Fatalf("served here: %v", err)
	}
	if _, _, err := h.Get("node/eclipse/sys", "fakeplug"); err != nil {
		t.Fatalf("no served_from means any node: %v", err)
	}
	for id, want := range map[string]string{
		"user/chaz/elsewhere":          "served from node darkstar",
		"constellation/holonet/shared": "may not be declared in the constellation scope",
		"user/chaz/broken":             "bad config",
		"user/chaz/missing":            "no provider",
	} {
		if _, _, err := h.Get(id, "fakeplug"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v (want %q)", id, err, want)
		}
	}
	if _, _, err := h.Get("user/chaz/unknown", "nosuch"); err == nil || !strings.Contains(err.Error(), "no plugin") {
		t.Errorf("unknown plugin: %v", err)
	}
	if _, _, err := h.Get("user/chaz/vault", "otherplug"); err == nil {
		t.Error("wrong plugin accepted")
	}
	if !reconcile.HasProvider("testkind/user.chaz.vault") {
		t.Fatalf("not registered with reconcile: %v", reconcile.ListProviders())
	}
	p, _ := reconcile.GetProvider("testkind/user.chaz.elsewhere")
	if p.Health().Health != reconcile.HealthSuspended {
		t.Errorf("remote provider health: %+v", p.Health())
	}
	// Reload without a declaration drops its reconcile entry.
	_ = os.Remove(filepath.Join(DeclarationsDir(root), "user/chaz/vault.yaml"))
	h.Load(root)
	if reconcile.HasProvider("testkind/user.chaz.vault") {
		t.Fatal("stale reconcile entry kept after its declaration was removed")
	}
}
