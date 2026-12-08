// Package unifi is a read-only client and MCP tool surface for a UniFi OS
// console's local Network Integration API (Cloud Gateway, Dream Machine, …).
//
// # Safety model
//
// UniFi Network API keys carry the full rights of the admin who minted them;
// the console offers no read-only scope. Read-only is therefore enforced here,
// in code we own, at three layers:
//
//  1. The client exposes no method that can send anything other than GET.
//  2. Every request path must match a fixed allowlist of read endpoints.
//  3. Responses are redacted (passphrases, PSKs, secrets, keys) before they
//     leave the process.
//
// The API key never sits in the workspace. It is resolved at call time from
// UNIFI_API_KEY or from an api_key_command (credential_process style, e.g. the
// node's vault bridge) declared in .cog/config/unifi/config.yaml. A literal
// key in that file is refused. The only thing ever reported about the key is
// a short SHA-256 fingerprint.
package unifi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the shape of .cog/config/unifi/config.yaml.
//
//	host: 192.168.1.1            # console address on the LAN (no scheme)
//	site: default                # site internalReference or id; default "default"
//	api_key_command: [bw-get, cog:secret/unifi/holonet]
//	tls_fingerprint_sha256: ab12…  # pin the console's self-signed leaf cert
//	timeout: 10s
type Config struct {
	Host                 string   `yaml:"host"`
	Site                 string   `yaml:"site"`
	APIKeyCommand        []string `yaml:"api_key_command"`
	TLSFingerprintSHA256 string   `yaml:"tls_fingerprint_sha256"`
	Timeout              string   `yaml:"timeout"`

	// APIKey exists only so a literal key in the file can be detected and
	// refused. It is never used.
	APIKey string `yaml:"api_key"`

	root string
}

// ErrNotConfigured is returned when no config file exists.
var ErrNotConfigured = errors.New("unifi: not configured (create .cog/config/unifi/config.yaml)")

// ConfigPath returns the config file path for a workspace root.
func ConfigPath(root string) string {
	return filepath.Join(root, ".cog", "config", "unifi", "config.yaml")
}

// LoadConfig reads and validates the config for a workspace root.
func LoadConfig(root string) (*Config, error) {
	data, err := os.ReadFile(ConfigPath(root))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotConfigured
	}
	if err != nil {
		return nil, fmt.Errorf("unifi: read config: %w", err)
	}
	var c Config
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("unifi: parse config: %w", err)
	}
	c.root = root
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) validate() error {
	if c.APIKey != "" {
		return errors.New("unifi: config holds a literal api_key; remove it and use api_key_command (vault) or UNIFI_API_KEY")
	}
	c.Host = strings.TrimSpace(c.Host)
	if c.Host == "" {
		return errors.New("unifi: config: host is required")
	}
	if strings.Contains(c.Host, "://") || strings.ContainsAny(c.Host, "/?#@") {
		return fmt.Errorf("unifi: config: host must be a bare host[:port], got %q", c.Host)
	}
	if c.Site == "" {
		c.Site = "default"
	}
	if c.TLSFingerprintSHA256 != "" {
		fp := normalizeFingerprint(c.TLSFingerprintSHA256)
		if len(fp) != 64 {
			return errors.New("unifi: config: tls_fingerprint_sha256 must be 32 bytes of hex")
		}
		if _, err := hex.DecodeString(fp); err != nil {
			return errors.New("unifi: config: tls_fingerprint_sha256 is not hex")
		}
		c.TLSFingerprintSHA256 = fp
	}
	if c.Timeout != "" {
		if _, err := time.ParseDuration(c.Timeout); err != nil {
			return fmt.Errorf("unifi: config: timeout: %w", err)
		}
	}
	return nil
}

func (c *Config) timeout() time.Duration {
	if d, err := time.ParseDuration(c.Timeout); err == nil && d > 0 {
		return d
	}
	return 10 * time.Second
}

func normalizeFingerprint(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, ":", "")
	return s
}

// keyCommandTimeout bounds api_key_command so a hung vault cannot wedge the
// kernel. Var so tests can shorten it.
var keyCommandTimeout = 30 * time.Second

// resolveAPIKey returns the key from UNIFI_API_KEY or api_key_command. The
// value is never logged and never placed in an error.
func (c *Config) resolveAPIKey(ctx context.Context) (string, error) {
	if k := strings.TrimSpace(envKey()); k != "" {
		return k, nil
	}
	if len(c.APIKeyCommand) == 0 {
		return "", errors.New("unifi: no API key source (set api_key_command in config, or UNIFI_API_KEY)")
	}
	ctx, cancel := context.WithTimeout(ctx, keyCommandTimeout)
	defer cancel()
	bin := c.APIKeyCommand[0]
	if !filepath.IsAbs(bin) && strings.Contains(bin, string(filepath.Separator)) {
		bin = filepath.Join(c.root, bin)
	}
	cmd := exec.CommandContext(ctx, bin, c.APIKeyCommand[1:]...)
	cmd.Dir = c.root
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("unifi: api_key_command failed: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	k := strings.TrimSpace(string(out))
	if k == "" {
		return "", errors.New("unifi: api_key_command returned an empty key")
	}
	return k, nil
}

// Fingerprint returns a short, non-reversible identifier for a secret value:
// the first 12 hex chars of its SHA-256.
func Fingerprint(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return "sha256:" + hex.EncodeToString(sum[:])[:12]
}

func envKey() string { return os.Getenv("UNIFI_API_KEY") }
