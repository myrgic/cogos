package bitwarden

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"time"

	"github.com/myrgic/cogos/internal/plugin"
	"github.com/myrgic/cogos/pkg/substrate/reconcile"
)

// PluginName is the value of "plugin:" in a provider declaration.
const PluginName = "bitwarden"

// Plugin drives Bitwarden-protocol vaults (Vaultwarden or hosted Bitwarden)
// through a cog-vaultd broker per provider.
type Plugin struct{}

// New returns the plugin.
func New() *Plugin { return &Plugin{} }

// Name implements plugin.Plugin.
func (*Plugin) Name() string { return PluginName }

// Kind implements plugin.Plugin.
func (*Plugin) Kind() string { return "secrets" }

// Scopes implements plugin.Plugin. A user vault is the main case; a
// constellation-scoped provider fits a shared (household) Bitwarden
// organisation account; a node-scoped one fits a node's own vault behind a
// broker.
func (*Plugin) Scopes() []plugin.Scope {
	return []plugin.Scope{plugin.ScopeUser, plugin.ScopeNode, plugin.ScopeConstellation}
}

// DeclConfig is the plugin-specific block of a declaration:
//
//	plugin: bitwarden
//	served_from: eclipse
//	config:
//	  socket: /home/vault-chaz/.cog/vaultd/vaultd.sock
type DeclConfig struct {
	Socket string `yaml:"socket"`
	// Literal secrets are refused; these exist only to detect them.
	MasterPassword string `yaml:"master_password"`
	ClientSecret   string `yaml:"client_secret"`
	Password       string `yaml:"password"`
}

// Open implements plugin.Plugin.
func (*Plugin) Open(d *plugin.Declaration) (plugin.Instance, error) {
	var c DeclConfig
	if err := d.DecodeConfig(&c); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if c.MasterPassword != "" || c.ClientSecret != "" || c.Password != "" {
		return nil, errors.New("declaration holds a literal secret; remove it (secrets live in the broker's own config, by command)")
	}
	if c.Socket == "" || !filepath.IsAbs(c.Socket) {
		return nil, errors.New("config.socket must be the absolute path of the provider's cog-vaultd socket")
	}
	return &Client{id: d.ID.String(), socket: c.Socket}, nil
}

// Client talks to one broker.
type Client struct {
	id     string
	socket string
}

// callTimeout bounds one broker call; a little over the broker's own 3 minute budget.
var callTimeout = 200 * time.Second

// Call sends one request and decodes the result into out.
func (c *Client) Call(ctx context.Context, req Request, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return fmt.Errorf("broker for %s is not reachable (is cog-vaultd running?): %v", c.id, err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	b, _ := json.Marshal(req)
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return err
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return fmt.Errorf("broker for %s closed the connection: %v", c.id, err)
	}
	var resp struct {
		OK     bool            `json:"ok"`
		Error  string          `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		return errors.New("broker sent a malformed reply")
	}
	if !resp.OK {
		return errors.New(resp.Error)
	}
	if out != nil && len(resp.Result) > 0 {
		return json.Unmarshal(resp.Result, out)
	}
	return nil
}

// Status implements plugin.Instance.
func (c *Client) Status(ctx context.Context) plugin.Status {
	var st StatusResult
	if err := c.Call(ctx, Request{Op: OpStatus}, &st); err != nil {
		return plugin.Status{Health: reconcile.HealthMissing, Message: err.Error()}
	}
	h := reconcile.HealthHealthy
	switch st.State {
	case StateUnavailable:
		h = reconcile.HealthDegraded
	case StateUnauthenticated:
		h = reconcile.HealthProgressing
	}
	return plugin.Status{Health: h, Message: st.State, Detail: map[string]any{
		"server_kind": st.ServerKind, "server": st.Server, "state": st.State, "unattended": st.Unattended,
	}}
}
