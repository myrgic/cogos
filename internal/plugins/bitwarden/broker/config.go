// Package broker is cog-vaultd: the process that owns one user vault's
// unlocked session. See internal/uservault for the protocol and the
// no-values invariant. It runs without the kernel (OOB-independence, per
// ADR-node-secret-provider): it needs only `bw`, its config file, and the
// vault's server.
package broker

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the broker's own config file, owned by the vault's OS user.
//
//	vault: vault-alice
//	owner: alice
//	server: https://localhost:8224          # or https://vault.bitwarden.com
//	ca_file: /home/vault-alice/vaultwarden/tls/cert.pem
//	appdata_dir: /home/vault-alice/.cog/vaultd/bw   # BITWARDENCLI_APPDATA_DIR
//	socket: /home/vault-alice/.cog/vaultd/vaultd.sock
//	socket_mode: "0660"
//	unlock_listen: 192.168.1.20:8225        # LAN only; TLS unless loopback
//	unlock_url_base: https://vault-host.lan:8225
//	tls_cert: …   tls_key: …
//	apikey_command: [/opt/cog-node/bin/vault-get, --json, user-vault/alice-apikey]
//	exposed_folder: Cog
//	default_policy: ask                     # allow | ask | deny
//	policies: { "github/deploy-token": allow }
//	idle_lock: 15m
//	hard_lock: 8h
//	unattended_command: []                  # opt-in: prints the master password
//	notify_command: [/opt/cog-node/bin/ntfy-send, vault]
//	sinks:
//	  - name: gh-env
//	    kind: env
//	    command: [/usr/bin/gh, auth, status]
//	    env_var: GH_TOKEN
//	  - name: system-vault
//	    kind: stdin
//	    command: [/opt/cog-node/bin/vault-drop, --name, "{item}"]
//	  - name: unifi-key-file
//	    kind: file
//	    path: /home/vault-alice/.cog/run/unifi.key
//	deposit_sink: system-vault
type Config struct {
	Vault       string            `yaml:"vault"`
	Owner       string            `yaml:"owner"`
	Server      string            `yaml:"server"`
	CAFile      string            `yaml:"ca_file"`
	BWPath      string            `yaml:"bw_path"`
	AppDataDir  string            `yaml:"appdata_dir"`
	Socket      string            `yaml:"socket"`
	SocketMode  string            `yaml:"socket_mode"`
	UnlockAddr  string            `yaml:"unlock_listen"`
	UnlockBase  string            `yaml:"unlock_url_base"`
	TLSCert     string            `yaml:"tls_cert"`
	TLSKey      string            `yaml:"tls_key"`
	APIKeyCmd   []string          `yaml:"apikey_command"`
	Folder      string            `yaml:"exposed_folder"`
	DefaultPol  string            `yaml:"default_policy"`
	Policies    map[string]string `yaml:"policies"`
	IdleLock    string            `yaml:"idle_lock"`
	HardLock    string            `yaml:"hard_lock"`
	Unattended  []string          `yaml:"unattended_command"`
	NotifyCmd   []string          `yaml:"notify_command"`
	Sinks       []Sink            `yaml:"sinks"`
	DepositSink string            `yaml:"deposit_sink"`

	// Literal secrets are refused; these exist only to detect them.
	MasterPassword string `yaml:"master_password"`
	ClientSecret   string `yaml:"client_secret"`

	idle, hard time.Duration
}

// Sink is a destination the owner declared. Callers choose one by name.
type Sink struct {
	Name    string   `yaml:"name"`
	Kind    string   `yaml:"kind"` // env | stdin | file
	Command []string `yaml:"command"`
	EnvVar  string   `yaml:"env_var"`
	Path    string   `yaml:"path"`
	Timeout string   `yaml:"timeout"`
}

// Policies.
const (
	PolicyAllow = "allow"
	PolicyAsk   = "ask"
	PolicyDeny  = "deny"
)

// LoadConfig reads and validates a broker config file.
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("vaultd: read config: %w", err)
	}
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("vaultd: parse config: %w", err)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Validate checks the config and fills defaults.
func (c *Config) Validate() error {
	if c.MasterPassword != "" || c.ClientSecret != "" {
		return errors.New("vaultd: config holds a literal secret; remove it (use apikey_command, and unlock through the unlock page)")
	}
	if c.Vault == "" {
		return errors.New("vaultd: config: vault (name) is required")
	}
	u, err := url.Parse(c.Server)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("vaultd: config: server must be an https URL, got %q", c.Server)
	}
	if c.AppDataDir == "" || !filepath.IsAbs(c.AppDataDir) {
		return errors.New("vaultd: config: appdata_dir must be an absolute path (its own, never the system vault's)")
	}
	if c.Socket == "" || !filepath.IsAbs(c.Socket) {
		return errors.New("vaultd: config: socket must be an absolute path")
	}
	if c.SocketMode == "" {
		c.SocketMode = "0600"
	}
	if c.Folder == "" {
		return errors.New("vaultd: config: exposed_folder is required (Cog sees only that folder)")
	}
	if c.DefaultPol == "" {
		c.DefaultPol = PolicyAsk
	}
	if !validPolicy(c.DefaultPol) {
		return fmt.Errorf("vaultd: config: default_policy %q is not allow, ask or deny", c.DefaultPol)
	}
	for k, v := range c.Policies {
		if !validPolicy(v) {
			return fmt.Errorf("vaultd: config: policy for %q is %q, not allow, ask or deny", k, v)
		}
	}
	if c.idle, err = durOr(c.IdleLock, 15*time.Minute); err != nil {
		return fmt.Errorf("vaultd: config: idle_lock: %w", err)
	}
	if c.hard, err = durOr(c.HardLock, 8*time.Hour); err != nil {
		return fmt.Errorf("vaultd: config: hard_lock: %w", err)
	}
	if c.UnlockAddr != "" {
		host, _, err := net.SplitHostPort(c.UnlockAddr)
		if err != nil {
			return fmt.Errorf("vaultd: config: unlock_listen: %w", err)
		}
		if !isLoopback(host) && (c.TLSCert == "" || c.TLSKey == "") {
			return errors.New("vaultd: config: unlock_listen is not loopback, so tls_cert and tls_key are required (the master password crosses it)")
		}
		if c.UnlockBase == "" {
			scheme := "https"
			if c.TLSCert == "" {
				scheme = "http"
			}
			c.UnlockBase = scheme + "://" + c.UnlockAddr
		}
	}
	for name, argv := range map[string][]string{"apikey_command": c.APIKeyCmd, "unattended_command": c.Unattended, "notify_command": c.NotifyCmd} {
		if len(argv) > 0 && !filepath.IsAbs(argv[0]) {
			return fmt.Errorf("vaultd: config: %s must start with an absolute path", name)
		}
	}
	if c.BWPath != "" && !filepath.IsAbs(c.BWPath) {
		return errors.New("vaultd: config: bw_path must be absolute")
	}
	seen := map[string]bool{}
	for i := range c.Sinks {
		s := &c.Sinks[i]
		if s.Name == "" || seen[s.Name] {
			return fmt.Errorf("vaultd: config: sink %d needs a unique name", i)
		}
		seen[s.Name] = true
		switch s.Kind {
		case "env":
			if len(s.Command) == 0 || s.EnvVar == "" {
				return fmt.Errorf("vaultd: config: env sink %q needs command and env_var", s.Name)
			}
		case "stdin":
			if len(s.Command) == 0 {
				return fmt.Errorf("vaultd: config: stdin sink %q needs command", s.Name)
			}
		case "file":
			if s.Path == "" || !filepath.IsAbs(s.Path) {
				return fmt.Errorf("vaultd: config: file sink %q needs an absolute path", s.Name)
			}
		default:
			return fmt.Errorf("vaultd: config: sink %q kind %q is not env, stdin or file", s.Name, s.Kind)
		}
		if len(s.Command) > 0 && !filepath.IsAbs(s.Command[0]) {
			return fmt.Errorf("vaultd: config: sink %q command must start with an absolute path", s.Name)
		}
		if s.Timeout != "" {
			if _, err := time.ParseDuration(s.Timeout); err != nil {
				return fmt.Errorf("vaultd: config: sink %q timeout: %w", s.Name, err)
			}
		}
	}
	if c.DepositSink != "" && !seen[c.DepositSink] {
		return fmt.Errorf("vaultd: config: deposit_sink %q is not a declared sink", c.DepositSink)
	}
	return nil
}

func (c *Config) sink(name string) (*Sink, bool) {
	for i := range c.Sinks {
		if c.Sinks[i].Name == name {
			return &c.Sinks[i], true
		}
	}
	return nil, false
}

func (c *Config) policyFor(item string) string {
	if p, ok := c.Policies[item]; ok {
		return p
	}
	return c.DefaultPol
}

// ServerKind is "hosted" for Bitwarden's own cloud and "self-hosted"
// otherwise.
func (c *Config) ServerKind() string {
	u, _ := url.Parse(c.Server)
	h := strings.ToLower(u.Hostname())
	if h == "bitwarden.com" || h == "bitwarden.eu" || strings.HasSuffix(h, ".bitwarden.com") || strings.HasSuffix(h, ".bitwarden.eu") {
		return "hosted"
	}
	return "self-hosted"
}

func validPolicy(p string) bool { return p == PolicyAllow || p == PolicyAsk || p == PolicyDeny }

func durOr(s string, d time.Duration) (time.Duration, error) {
	if s == "" {
		return d, nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if v <= 0 {
		return 0, errors.New("must be positive")
	}
	return v, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
