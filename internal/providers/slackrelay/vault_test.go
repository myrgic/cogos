package slackrelay

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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
	if p.replay != nil {
		t.Cleanup(p.replay.flush)
	}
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

// The vault path end to end through Post: no token in the environment, the
// bot token comes from the vault and is the one Slack sees.
func TestPostUsesTokenFromVault(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_, _ = io.WriteString(w, `{"ok":true,"ts":"1.2"}`)
	}))
	defer srv.Close()
	p, _, _ := vaultProvider(t, vaultConfig, "")
	p.api.base = srv.URL
	p.SetEventSink(&mockSink{})
	if _, err := p.Post(context.Background(), PostRequest{Channel: "relay", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if auth != "Bearer fake-bot-from-vault" {
		t.Fatalf("Slack saw %q", auth)
	}
}

// A slow vault read must not hold the secrets lock: Health and token reads
// go on while it runs, and a second fill does not start a second read.
func TestSlowVaultReadDoesNotBlock(t *testing.T) {
	p, _, cfg := vaultProvider(t, vaultConfig, "")
	started, finish := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	p.vault = func(context.Context, string) (string, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-finish
		return "fake-bot-from-vault", nil
	}
	done := make(chan struct{})
	go func() { p.fillFromVault(context.Background(), cfg); close(done) }()
	<-started

	quick := make(chan struct{})
	go func() {
		_ = p.Health()
		_ = p.sec.bot()
		p.fillFromVault(context.Background(), cfg) // finds a fill running, returns
		close(quick)
	}()
	select {
	case <-quick:
	case <-time.After(2 * time.Second):
		t.Fatal("Health or a token read waited on the vault subprocess")
	}
	close(finish)
	<-done
	if calls.Load() != 2 { // bot and app items, once each
		t.Fatalf("vault read %d times", calls.Load())
	}
}

// A caller that hangs up mid-read is not a vault failure and sets no backoff.
func TestCancelledCallerSetsNoBackoff(t *testing.T) {
	p, _, cfg := vaultProvider(t, vaultConfig, "")
	p.vault = func(ctx context.Context, _ string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		return "fake-bot-from-vault", nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p.fillFromVault(ctx, cfg)
	if p.sec.bot() != "fake-bot-from-vault" || !p.sec.nextTry.IsZero() {
		t.Fatalf("bot %q nextTry %v", p.sec.bot(), p.sec.nextTry)
	}
}

func TestRateReleaseGivesBackOwnSlot(t *testing.T) {
	var w rateWindow
	now := time.Unix(100, 0)
	a, _ := w.allow(now, 2)
	b, _ := w.allow(now.Add(time.Second), 2)
	w.release(a)
	if len(w.slots) != 1 || w.slots[0].id != b {
		t.Fatalf("slots %+v after releasing the first", w.slots)
	}
	if _, ok := w.allow(now.Add(2*time.Second), 2); !ok {
		t.Fatal("released slot not usable")
	}
	if _, ok := w.allow(now.Add(3*time.Second), 2); ok {
		t.Fatal("window allowed past the limit")
	}
}
