package slackrelay

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const vaultConfig = testConfig + "bot_token_item: slack/myrgic/cog-bot\napp_token_item: slack/myrgic/cog-socket\n"

func vaultProvider(t *testing.T, cfg string, bot string) (*Provider, *[]string, *Config) {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".cog", "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath(root), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(BotTokenEnv, bot)
	t.Setenv(AppTokenEnv, "")
	p := NewProvider()
	c, err := p.LoadConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	var asked []string
	p.vault = func(_ context.Context, item string) (string, error) {
		asked = append(asked, item)
		if item == "slack/myrgic/cog-socket" {
			return "fake-app-from-vault", nil
		}
		return "fake-bot-from-vault", nil
	}
	return p, &asked, c.(*Config)
}

func TestTokensComeFromVaultWhenEnvIsEmpty(t *testing.T) {
	p, asked, cfg := vaultProvider(t, vaultConfig, "")
	p.fillFromVault(context.Background(), cfg)
	if p.sec.bot() != "fake-bot-from-vault" || p.sec.app() != "fake-app-from-vault" {
		t.Fatal("tokens not read from the vault")
	}
	p.fillFromVault(context.Background(), cfg)
	if len(*asked) != 2 {
		t.Fatalf("vault asked %v, want each item once", *asked)
	}
}

func TestEnvTokenWinsOverVault(t *testing.T) {
	p, asked, cfg := vaultProvider(t, vaultConfig, "fake-bot-from-env")
	p.fillFromVault(context.Background(), cfg)
	if p.sec.bot() != "fake-bot-from-env" {
		t.Fatal("vault replaced the env token")
	}
	if strings.Join(*asked, ",") != "slack/myrgic/cog-socket" {
		t.Fatalf("vault asked %v", *asked)
	}
}

func TestVaultFailureFailsClosedAndRetriesLater(t *testing.T) {
	p, _, cfg := vaultProvider(t, vaultConfig, "")
	now := time.Unix(1000, 0)
	p.now = func() time.Time { return now }
	calls := 0
	p.vault = func(context.Context, string) (string, error) {
		calls++
		return "", errors.New("cog-vault: identity-key derivation failed")
	}
	p.fillFromVault(context.Background(), cfg)
	if p.sec.bot() != "" || calls != 2 {
		t.Fatalf("bot %q calls %d", p.sec.bot(), calls)
	}
	if _, err := p.Post(context.Background(), PostRequest{Channel: "relay", Text: "x"}); !errors.Is(err, ErrNoBotToken) {
		t.Fatalf("post without a token: %v", err)
	}
	if calls != 2 {
		t.Fatalf("retried inside the backoff: %d calls", calls)
	}
	now = now.Add(vaultRetry + time.Second)
	p.vault = func(context.Context, string) (string, error) { calls++; return "fake-bot-from-vault", nil }
	p.fillFromVault(context.Background(), cfg)
	if p.sec.bot() != "fake-bot-from-vault" {
		t.Fatal("did not recover after the backoff")
	}
}

func TestConfigCannotNameAnotherPlanesItem(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, ".cog", "config"), 0o755)
	_ = os.WriteFile(configPath(root), []byte(testConfig+"bot_token_item: github/cog-token\n"), 0o600)
	if _, err := NewProvider().LoadConfig(root); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("config naming github/cog-token: %v", err)
	}
}
