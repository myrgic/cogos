package bitwarden_test

// End-to-end: MCP tools → plugin host → broker socket → broker. Without
// COGVAULT_IT_* set it drives a scripted fake bw; with them set it drives the
// real bw CLI against a throwaway Vaultwarden (see internal/plugins/bitwarden/README.md).

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/plugin"
	"github.com/myrgic/cogos/internal/plugins/bitwarden"
	"github.com/myrgic/cogos/internal/plugins/bitwarden/broker"
)

// fakeBWScript is a tiny bw stand-in: enough of status, login, unlock, list,
// lock, sync and get totp for the tools path. Values it holds start with
// TESTSECRET so the test can prove none leave the broker.
const fakeBWScript = `#!/bin/sh
st="$BITWARDENCLI_APPDATA_DIR/state"
case "$1" in
status) if [ -f "$st" ]; then echo '{"serverUrl":"https://vault.test","status":"locked"}'; else echo '{"serverUrl":"","status":"unauthenticated"}'; fi ;;
config) exit 0 ;;
login) [ "$BW_CLIENTSECRET" = "apikey-secret" ] && touch "$st" ;;
unlock) [ "$COGVAULTD_PW" = "TESTSECRET-master" ] && echo "TESTSECRET-session" || exit 1 ;;
lock|sync) exit 0 ;;
generate) echo "TESTSECRET-generated-pw" | cut -c1-$4 ;;
create) [ "$BW_SESSION" = "TESTSECRET-session" ] || exit 1; d=$(base64 -d); echo "$d" > "$BITWARDENCLI_APPDATA_DIR/created"; echo "$d" | sed 's/^{/{"id":"new1","revisionDate":"2026-12-08T00:00:00Z",/' ;;
list) [ "$BW_SESSION" = "TESTSECRET-session" ] || exit 1
  if [ "$2" = folders ]; then echo '[{"id":"f1","name":"Cog"}]'; elif [ -f "$BITWARDENCLI_APPDATA_DIR/created" ]; then
  printf '[%s]' "$(sed 's/^{/{"id":"new1","revisionDate":"2026-12-08T00:00:00Z",/' "$BITWARDENCLI_APPDATA_DIR/created")"; else
  echo '[{"id":"i1","type":1,"name":"github/deploy-token","folderId":"f1","login":{"username":"TESTSECRET-user","password":"TESTSECRET-pass","uris":[{"uri":"https://github.com"}]},"fields":[{"name":"api_token","value":"TESTSECRET-field","type":1}],"revisionDate":"2026-12-01T00:00:00Z"}]'; fi ;;
*) exit 2 ;;
esac
`

type env struct {
	server, ca, bwPath, apikeyFile, password, item string
	secrets                                        []string
}

func setup(t *testing.T) env {
	if s := os.Getenv("COGVAULT_IT_SERVER"); s != "" {
		return env{
			server: s, ca: os.Getenv("COGVAULT_IT_CA"), bwPath: os.Getenv("COGVAULT_IT_BW"),
			apikeyFile: os.Getenv("COGVAULT_IT_APIKEY_FILE"), password: os.Getenv("COGVAULT_IT_PASSWORD"),
			item:    os.Getenv("COGVAULT_IT_ITEM"),
			secrets: append(strings.Split(os.Getenv("COGVAULT_IT_SECRETS"), ","), os.Getenv("COGVAULT_IT_PASSWORD")),
		}
	}
	dir := t.TempDir()
	bw := filepath.Join(dir, "bw")
	if err := os.WriteFile(bw, []byte(fakeBWScript), 0o700); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "apikey.json")
	_ = os.WriteFile(key, []byte(`{"client_id":"user.x","client_secret":"apikey-secret"}`), 0o600)
	return env{server: "https://vault.test", bwPath: bw, apikeyFile: key, password: "TESTSECRET-master",
		item: "github/deploy-token", secrets: []string{"TESTSECRET", "apikey-secret"}}
}

func TestToolsEndToEnd(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	dir := t.TempDir()
	sock := filepath.Join(dir, "vaultd.sock")
	cat := filepath.Join(dir, "apikey.sh")
	_ = os.WriteFile(cat, []byte("#!/bin/sh\ncat '"+e.apikeyFile+"'\n"), 0o700)
	sinkScript := filepath.Join(dir, "sink.sh")
	_ = os.WriteFile(sinkScript, []byte("#!/bin/sh\n[ -n \"$TOKEN\" ] && echo \"$TOKEN\" && echo \"$TOKEN\" >&2\n"), 0o700)

	cfg := &broker.Config{
		Vault: "vault", Owner: "tester", Server: e.server, CAFile: e.ca, BWPath: e.bwPath,
		AppDataDir: filepath.Join(dir, "bw"), Socket: sock, UnlockAddr: "127.0.0.1:0",
		APIKeyCmd: []string{cat}, Folder: "Cog", DefaultPol: broker.PolicyAllow,
		Sinks: []broker.Sink{{Name: "env-check", Kind: "env", Command: []string{sinkScript}, EnvVar: "TOKEN"}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	_ = os.MkdirAll(cfg.AppDataDir, 0o700)
	b := broker.New(cfg, broker.NewCLI(cfg), nil)
	go func() { _ = b.ServeSocket(ctx, sock, "0600") }()
	for i := 0; i < 50; i++ {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Declare the provider in the user's namespace and load it like the kernel does.
	root := t.TempDir()
	decl := filepath.Join(plugin.DeclarationsDir(root), "user", "tester", "vault.yaml")
	_ = os.MkdirAll(filepath.Dir(decl), 0o755)
	_ = os.WriteFile(decl, []byte("plugin: bitwarden\nserved_from: testnode\nconfig:\n  socket: "+sock+"\n"), 0o644)
	plugin.Register(bitwarden.New())
	host := plugin.NewHost("testnode")
	if errs := host.Load(root); len(errs) > 0 {
		t.Fatal(errs)
	}

	srv := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "1"}, nil)
	bitwarden.New().RegisterTools(srv, nil, host, 0)
	st, ct := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	call := func(name string, args map[string]any) (map[string]any, bool) {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		for _, s := range e.secrets {
			if s != "" && strings.Contains(text, s) {
				t.Fatalf("%s leaked a secret value", name)
			}
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(text), &m)
		if res.IsError {
			t.Logf("%s error: %s", name, text)
		}
		return m, !res.IsError
	}
	p := map[string]any{"provider": "user/tester/vault"}

	if m, ok := call("cog_vault_providers", map[string]any{}); !ok || !strings.Contains(mustJSON(m), "user/tester/vault") {
		t.Fatalf("providers: %v", m)
	}
	if _, ok := call("cog_vault_search", p); ok {
		t.Fatal("search worked on a locked vault")
	}
	m, ok := call("cog_vault_request_unlock", p)
	if !ok || m["state"] != "pending" {
		t.Fatalf("request_unlock: %v", m)
	}
	tok := regexp.MustCompile(`/unlock/([0-9a-f]{64})$`).FindStringSubmatch(m["url"].(string))[1]
	// The person types the password on the unlock page; here we call what the page calls.
	if err := b.UnlockWithToken(ctx, tok, e.password); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if m, ok = call("cog_vault_status", p); !ok || m["state"] != "unlocked" {
		t.Fatalf("status: %v", m)
	}
	m, ok = call("cog_vault_search", map[string]any{"provider": "user/tester/vault", "query": e.item})
	if !ok {
		t.Fatalf("search: %v", m)
	}
	items := m["items"].([]any)
	if len(items) == 0 {
		t.Fatal("search found nothing")
	}
	idh := items[0].(map[string]any)["id_hash"].(string)
	if m, ok = call("cog_vault_describe", map[string]any{"provider": "user/tester/vault", "item": idh}); !ok || m["value_hash"] == "" {
		t.Fatalf("describe: %v", m)
	}
	m, ok = call("cog_vault_inject", map[string]any{"provider": "user/tester/vault", "item": idh, "sink": "env-check"})
	if !ok || m["status"] != "delivered" || m["value_hash"] == nil {
		t.Fatalf("inject: %v", m)
	}
	if m, ok = call("cog_vault_sync", p); !ok {
		t.Fatalf("sync: %v", m)
	}
	name := "e2e/created-" + time.Now().Format("150405.000")
	m, ok = call("cog_vault_ensure", map[string]any{"provider": "user/tester/vault", "name": name, "length": 20})
	if !ok || m["status"] != "created" {
		t.Fatalf("ensure: %v", m)
	}
	if it := m["item"].(map[string]any); m["length"].(float64) != 20 || it["value_hash"] == "" {
		t.Fatalf("ensure item: %v", m)
	}
	if m, ok = call("cog_vault_ensure", map[string]any{"provider": "user/tester/vault", "name": name}); !ok || m["status"] != "already_present" {
		t.Fatalf("ensure again: %v", m)
	}
	if _, ok = call("cog_vault_inject", map[string]any{"provider": "user/tester/vault", "item": idh, "sink": "/bin/cat"}); ok {
		t.Fatal("undeclared sink accepted")
	}
	if _, ok = call("cog_vault_status", map[string]any{"provider": "user/someone/else"}); ok {
		t.Fatal("undeclared provider answered")
	}
	if m, ok = call("cog_vault_lock", p); !ok || m["state"] != "locked" {
		t.Fatalf("lock: %v", m)
	}
	if _, ok = call("cog_vault_search", p); ok {
		t.Fatal("search worked after lock")
	}
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
