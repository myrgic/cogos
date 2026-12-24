package mailrelay

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPasswordComesFromVaultWhenEnvIsEmpty(t *testing.T) {
	p, _, fs := newTestProvider(t, testConfig+"password_item: cog-gmail-app-password\n")
	p.sec.password = ""
	now := time.Unix(1000, 0)
	p.now = func() time.Time { return now }
	var asked []string
	fail := true
	p.vault = func(_ context.Context, item string) (string, error) {
		asked = append(asked, item)
		if fail {
			return "", errors.New("cog-vault: identity-key derivation failed")
		}
		return "fake-password-from-vault", nil
	}
	if _, err := p.Send(context.Background(), SendRequest{To: []string{"dot"}, Subject: "s", Body: "b"}); !errors.Is(err, ErrNoPassword) {
		t.Fatalf("send with the vault down: %v", err)
	}
	if _, err := p.Send(context.Background(), SendRequest{To: []string{"dot"}, Subject: "s", Body: "b"}); !errors.Is(err, ErrNoPassword) {
		t.Fatalf("second send: %v", err)
	}
	if len(asked) != 1 {
		t.Fatalf("vault retried inside the backoff: %v", asked)
	}
	now = now.Add(vaultRetry + time.Second)
	fail = false
	if _, err := p.Send(context.Background(), SendRequest{To: []string{"dot"}, Subject: "s", Body: "b"}); err != nil {
		t.Fatalf("send after recovery: %v", err)
	}
	if len(fs.sent) != 1 || fs.sent[0].password != "fake-password-from-vault" || asked[1] != "cog-gmail-app-password" {
		t.Fatalf("sent %d, asked %v", len(fs.sent), asked)
	}
}

func TestEnvPasswordWinsOverVault(t *testing.T) {
	p, _, _ := newTestProvider(t, testConfig+"password_item: cog-gmail-app-password\n")
	p.vault = func(context.Context, string) (string, error) {
		t.Fatal("vault read although the password was set")
		return "", nil
	}
	if _, err := p.Send(context.Background(), SendRequest{To: []string{"dot"}, Subject: "s", Body: "b"}); err != nil {
		t.Fatal(err)
	}
}

func TestMailConfigCannotNameAnotherPlanesItem(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, ".cog", "config"), 0o755)
	_ = os.WriteFile(configPath(root), []byte(testConfig+"password_item: slack/myrgic/cog-bot\n"), 0o600)
	if _, err := NewProvider().LoadConfig(root); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("config naming a Slack item: %v", err)
	}
}
