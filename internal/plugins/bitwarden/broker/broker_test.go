package broker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	uservault "github.com/myrgic/cogos/internal/plugins/bitwarden"
)

const (
	masterPW   = "correct horse battery staple"
	secretGH   = "TESTSECRET-gh-0123456789"
	secretTOTP = "TESTSECRET-totp-code"
	secretFld  = "TESTSECRET-field"
	secretOut  = "TESTSECRET-outside-folder"
	secretUser = "TESTSECRET-username"
)

// secrets lists every value the fake vault holds; none may ever appear in a
// protocol response.
var secrets = []string{masterPW, secretGH, secretTOTP, secretFld, secretOut, secretUser, "fake-session-key"}

type fakeBW struct {
	mu       sync.Mutex
	loggedIn bool
	session  string
	items    []Item
	created  []Item
	locks    int
}

func newFake() *fakeBW {
	return &fakeBW{items: []Item{
		{ID: "id-gh", Type: 1, Name: "github/deploy-token", FolderID: "f-cog",
			Login:  &Login{Username: secretUser, Password: secretGH, URIs: []LoginURI{{URI: "https://github.com"}}},
			Fields: []Field{{Name: "api_token", Value: secretFld}}},
		{ID: "id-unifi", Type: 1, Name: "unifi/holonet", FolderID: "f-cog",
			Login: &Login{Password: "TESTSECRET-unifi", TOTP: "JBSWY3DPEHPK3PXP"}},
		{ID: "id-bank", Type: 1, Name: "bank/personal", FolderID: "f-other",
			Login: &Login{Password: secretOut}},
	}}
}

func (f *fakeBW) Status(context.Context) (BWStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.loggedIn {
		return BWStatus{Status: "unauthenticated", ServerURL: ""}, nil
	}
	return BWStatus{Status: "locked", ServerURL: "https://vault.test"}, nil
}
func (f *fakeBW) ConfigServer(context.Context, string) error { return nil }
func (f *fakeBW) LoginAPIKey(_ context.Context, id, secret string) error {
	if id != "user.x" || secret != "apikey-secret" {
		return errors.New("bad key")
	}
	f.loggedIn = true
	return nil
}
func (f *fakeBW) Unlock(_ context.Context, pw string) (string, error) {
	if pw != masterPW {
		return "", errors.New("unlock failed")
	}
	f.session = "fake-session-key"
	return f.session, nil
}
func (f *fakeBW) Lock(context.Context) error { f.locks++; return nil }
func (f *fakeBW) check(s string) error {
	if s != f.session || s == "" {
		return errors.New("bad session")
	}
	return nil
}
func (f *fakeBW) Sync(_ context.Context, s string) error { return f.check(s) }
func (f *fakeBW) ListFolders(_ context.Context, s string) ([]Folder, error) {
	return []Folder{{ID: "f-cog", Name: "Cog"}, {ID: "f-other", Name: "Personal"}}, f.check(s)
}
func (f *fakeBW) ListItems(_ context.Context, s, folder string) ([]Item, error) {
	if err := f.check(s); err != nil {
		return nil, err
	}
	// Return everything, ignoring the folder filter, to prove the broker
	// filters again on its own.
	return append(append([]Item{}, f.items...), f.created...), nil
}
func (f *fakeBW) TOTP(_ context.Context, s, id string) (string, error) { return secretTOTP, f.check(s) }
func (f *fakeBW) Generate(_ context.Context, n int) (string, error) {
	return "TESTSECRET-" + strings.Repeat("g", n-11), nil
}
func (f *fakeBW) CreateItem(_ context.Context, s string, it Item) (Item, error) {
	if err := f.check(s); err != nil {
		return Item{}, err
	}
	it.ID = "id-new-" + it.Name
	f.created = append(f.created, it)
	return it, nil
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

type rig struct {
	b     *Broker
	bw    *fakeBW
	clk   *clock
	dir   string
	audit []map[string]any
}

func newRig(t *testing.T, mutate func(*Config)) *rig {
	t.Helper()
	dir := t.TempDir()
	apikey := writeScript(t, dir, "apikey", `echo '{"client_id":"user.x","client_secret":"apikey-secret"}'`)
	envSink := writeScript(t, dir, "envsink", `[ "$TOKEN" = "`+secretGH+`" ] || exit 3; echo "$TOKEN"; echo "$TOKEN" >&2; echo ok > "`+dir+`/envsink.ran"`)
	stdinSink := writeScript(t, dir, "stdinsink", `cat > "`+dir+`/deposited"`)
	cfg := &Config{
		Vault: "vault-test", Owner: "tester", Server: "https://vault.test", AppDataDir: dir + "/bw",
		Socket: dir + "/s.sock", UnlockAddr: "127.0.0.1:0", Folder: "Cog", APIKeyCmd: []string{apikey},
		Sinks: []Sink{
			{Name: "env-sink", Kind: "env", Command: []string{envSink}, EnvVar: "TOKEN"},
			{Name: "file-sink", Kind: "file", Path: dir + "/out/token"},
			{Name: "deposit", Kind: "stdin", Command: []string{stdinSink, "{item}"}},
		},
		DepositSink: "deposit",
		Policies:    map[string]string{"github/deploy-token": PolicyAllow},
	}
	_ = os.MkdirAll(dir+"/out", 0o700)
	if mutate != nil {
		mutate(cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	r := &rig{bw: newFake(), clk: &clock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}, dir: dir}
	r.b = New(cfg, r.bw, func(ev map[string]any) { r.audit = append(r.audit, ev) })
	r.b.now = r.clk.now
	return r
}

func (r *rig) unlock(t *testing.T) {
	t.Helper()
	res, err := r.b.RequestUnlock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	tok := res.URL[strings.LastIndex(res.URL, "/")+1:]
	if err := r.b.UnlockWithToken(context.Background(), tok, masterPW); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) do(t *testing.T, req uservault.Request) uservault.Response {
	t.Helper()
	resp := r.b.Handle(context.Background(), req)
	raw, _ := json.Marshal(resp)
	for _, s := range secrets {
		if strings.Contains(string(raw), s) {
			t.Fatalf("response to %s leaked a secret value: %s", req.Op, raw)
		}
	}
	return resp
}

func TestLockedVaultRefusesAndNeverLeaks(t *testing.T) {
	r := newRig(t, nil)
	for _, op := range []string{uservault.OpSearch, uservault.OpDescribe, uservault.OpInject, uservault.OpSync, uservault.OpEnsure} {
		resp := r.do(t, uservault.Request{Op: op, Item: "github/deploy-token", Sink: "file-sink", Name: "x"})
		if resp.OK || !strings.Contains(resp.Error, "locked") {
			t.Fatalf("%s on a locked vault: %+v", op, resp)
		}
	}
	st := r.do(t, uservault.Request{Op: uservault.OpStatus})
	if !st.OK {
		t.Fatalf("status: %+v", st)
	}
}

func TestEveryOpNeverReturnsAValue(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Policies["unifi/holonet"] = PolicyAllow })
	r.unlock(t)
	reqs := []uservault.Request{
		{Op: uservault.OpStatus},
		{Op: uservault.OpSearch},
		{Op: uservault.OpSearch, Query: "github"},
		{Op: uservault.OpDescribe, Item: "github/deploy-token"},
		{Op: uservault.OpInject, Item: "github/deploy-token", Sink: "env-sink"},
		{Op: uservault.OpInject, Item: "github/deploy-token", Field: "field:api_token", Sink: "file-sink"},
		{Op: uservault.OpInject, Item: "github/deploy-token", Field: "username", Sink: "file-sink"},
		{Op: uservault.OpInject, Item: "unifi/holonet", Field: "totp", Sink: "file-sink"},
		{Op: uservault.OpDeposit, Item: "github/deploy-token"},
		{Op: uservault.OpSync},
		{Op: uservault.OpLock},
	}
	for _, q := range reqs {
		resp := r.do(t, q)
		if !resp.OK {
			t.Fatalf("%+v: %s", q, resp.Error)
		}
	}
	for _, ev := range r.audit {
		raw, _ := json.Marshal(ev)
		for _, s := range secrets {
			if strings.Contains(string(raw), s) {
				t.Fatalf("audit leaked a value: %s", raw)
			}
		}
	}
}

func TestOutsideFolderIsInvisible(t *testing.T) {
	r := newRig(t, nil)
	r.unlock(t)
	resp := r.do(t, uservault.Request{Op: uservault.OpSearch})
	raw, _ := json.Marshal(resp.Result)
	if strings.Contains(string(raw), "bank/personal") {
		t.Fatalf("item outside the exposed folder appeared: %s", raw)
	}
	resp = r.do(t, uservault.Request{Op: uservault.OpInject, Item: "bank/personal", Sink: "file-sink"})
	if resp.OK {
		t.Fatal("inject of an item outside the exposed folder succeeded")
	}
}

func TestSearchMetadata(t *testing.T) {
	r := newRig(t, nil)
	r.unlock(t)
	res, err := r.b.Search(context.Background(), "github.com")
	if err != nil || len(res.Items) != 1 {
		t.Fatalf("search: %v %+v", err, res)
	}
	m := res.Items[0]
	if m.Name != "github/deploy-token" || !m.HasUsername || !m.HasPassword ||
		m.ValueHash != r.b.Fingerprint(secretGH) || m.Policy != PolicyAllow || len(m.FieldNames) != 1 {
		t.Fatalf("meta: %+v", m)
	}
	if d, err := r.b.Describe(context.Background(), m.IDHash); err != nil || d.Name != m.Name {
		t.Fatalf("describe by id_hash: %v %+v", err, d)
	}
}

func TestEnvSinkGetsValueAndOutputIsDiscarded(t *testing.T) {
	r := newRig(t, nil)
	r.unlock(t)
	res, err := r.b.Inject(context.Background(), uservault.Request{Item: "github/deploy-token", Sink: "env-sink"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "delivered" || res.ExitCode == nil || *res.ExitCode != 0 || res.ValueHash != r.b.Fingerprint(secretGH) {
		t.Fatalf("%+v", res)
	}
	if _, err := os.Stat(r.dir + "/envsink.ran"); err != nil {
		t.Fatal("env sink did not run with the right value")
	}
}

func TestFileSinkMode0600AndRefusesSymlink(t *testing.T) {
	r := newRig(t, nil)
	r.unlock(t)
	if _, err := r.b.Inject(context.Background(), uservault.Request{Item: "github/deploy-token", Sink: "file-sink"}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(r.dir + "/out/token")
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file sink: %v %v", err, fi)
	}
	b, _ := os.ReadFile(r.dir + "/out/token")
	if string(b) != secretGH {
		t.Fatal("file sink content wrong")
	}
	_ = os.Remove(r.dir + "/out/token")
	_ = os.Symlink(r.dir+"/elsewhere", r.dir+"/out/token")
	if _, err := r.b.Inject(context.Background(), uservault.Request{Item: "github/deploy-token", Sink: "file-sink"}); err == nil {
		t.Fatal("file sink followed a symlink")
	}
}

func TestUndeclaredSinkRefused(t *testing.T) {
	r := newRig(t, nil)
	r.unlock(t)
	resp := r.do(t, uservault.Request{Op: uservault.OpInject, Item: "github/deploy-token", Sink: "/bin/cat"})
	if resp.OK || !strings.Contains(resp.Error, "not declared") {
		t.Fatalf("%+v", resp)
	}
}

func TestAskPolicyNeedsSingleUseApproval(t *testing.T) {
	r := newRig(t, nil) // unifi/holonet falls to default policy ask
	r.unlock(t)
	ctx := context.Background()
	req := uservault.Request{Op: uservault.OpInject, Item: "unifi/holonet", Sink: "file-sink", Caller: "cog@test: rotate"}
	res, err := r.b.Inject(ctx, req)
	if err != nil || res.Status != "approval_required" || res.Approval == nil {
		t.Fatalf("first call: %v %+v", err, res)
	}
	if _, err := os.Stat(r.dir + "/out/token"); err == nil {
		t.Fatal("value delivered before approval")
	}
	id := res.Approval.ID
	// Still pending.
	req.ApprovalID = id
	if res, err = r.b.Inject(ctx, req); err != nil || res.Status != "approval_required" {
		t.Fatalf("pending: %v %+v", err, res)
	}
	// An approval for this item does not cover another sink.
	secret := res.Approval.URL[strings.LastIndex(res.Approval.URL, "/")+1:]
	if secret == id {
		t.Fatal("the approve-page secret equals the caller-facing approval id")
	}
	if err := r.b.Decide(context.Background(), id, true, masterPW); err == nil {
		t.Fatal("approved with the caller-facing id")
	}
	if err := r.b.Decide(context.Background(), secret, true, "wrong"); err == nil {
		t.Fatal("approved without the master password")
	}
	r.clk.t = r.clk.t.Add(maxUnlockDelay) // past the wrong-password backoff
	if err := r.b.Decide(context.Background(), secret, true, masterPW); err != nil {
		t.Fatal(err)
	}
	other := req
	other.Sink = "env-sink"
	if _, err := r.b.Inject(ctx, other); err == nil {
		t.Fatal("approval reused for a different sink")
	}
	if res, err = r.b.Inject(ctx, req); err != nil || res.Status != "delivered" {
		t.Fatalf("approved: %v %+v", err, res)
	}
	if _, err = r.b.Inject(ctx, req); err == nil {
		t.Fatal("approval was reusable")
	}
}

func TestDeniedApproval(t *testing.T) {
	r := newRig(t, nil)
	r.unlock(t)
	ctx := context.Background()
	req := uservault.Request{Item: "unifi/holonet", Sink: "file-sink"}
	res, _ := r.b.Inject(ctx, req)
	_ = r.b.Decide(ctx, res.Approval.URL[strings.LastIndex(res.Approval.URL, "/")+1:], false, "")
	req.ApprovalID = res.Approval.ID
	if _, err := r.b.Inject(ctx, req); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("denied approval: %v", err)
	}
}

func TestDenyPolicy(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Policies["github/deploy-token"] = PolicyDeny })
	r.unlock(t)
	if _, err := r.b.Inject(context.Background(), uservault.Request{Item: "github/deploy-token", Sink: "file-sink"}); err == nil {
		t.Fatal("deny policy delivered")
	}
}

func TestUnlockTokenSingleUseAndExpiry(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	res, _ := r.b.RequestUnlock(ctx)
	tok := res.URL[strings.LastIndex(res.URL, "/")+1:]
	if err := r.b.UnlockWithToken(ctx, tok, "wrong"); err == nil {
		t.Fatal("wrong password unlocked")
	}
	if err := r.b.UnlockWithToken(ctx, tok, masterPW); err == nil {
		t.Fatal("token reused after a failed attempt")
	}
	if _, err := r.b.RequestUnlock(ctx); err == nil {
		t.Fatal("no backoff after a failed unlock")
	}
	r.clk.t = r.clk.t.Add(maxUnlockDelay)
	res, _ = r.b.RequestUnlock(ctx)
	res2, _ := r.b.RequestUnlock(ctx)
	if res2.URL != res.URL {
		t.Fatal("a second request_unlock minted a second token")
	}
	tok = res.URL[strings.LastIndex(res.URL, "/")+1:]
	r.clk.t = r.clk.t.Add(unlockTokenTTL + time.Second)
	if err := r.b.UnlockWithToken(ctx, tok, masterPW); err == nil {
		t.Fatal("expired token unlocked")
	}
}

func TestIdleAndHardLock(t *testing.T) {
	r := newRig(t, nil)
	r.unlock(t)
	ctx := context.Background()
	r.clk.t = r.clk.t.Add(14 * time.Minute)
	if _, err := r.b.Search(ctx, ""); err != nil {
		t.Fatalf("locked too early: %v", err)
	}
	r.clk.t = r.clk.t.Add(16 * time.Minute)
	r.b.Tick(ctx)
	if _, err := r.b.Search(ctx, ""); err == nil {
		t.Fatal("idle lock did not fire")
	}
	r.unlock(t)
	for i := 0; i < 40; i++ { // stay active, but past the 8h hard limit
		r.clk.t = r.clk.t.Add(14 * time.Minute)
		_, _ = r.b.Search(ctx, "")
	}
	if _, err := r.b.Search(ctx, ""); err == nil {
		t.Fatal("hard lock did not fire")
	}
}

func TestEnsureCreatesOnceInFolder(t *testing.T) {
	r := newRig(t, func(c *Config) { c.DefaultPol = PolicyAllow })
	r.unlock(t)
	ctx := context.Background()
	res, err := r.b.Ensure(ctx, uservault.Request{Name: "new/login", URI: "https://x.test", Length: 24})
	if err != nil || res.Status != "created" || res.Length != 24 || res.Item.ValueHash == "" {
		t.Fatalf("%v %+v", err, res)
	}
	if r.bw.created[0].FolderID != "f-cog" {
		t.Fatal("created outside the exposed folder")
	}
	res, err = r.b.Ensure(ctx, uservault.Request{Name: "new/login"})
	if err != nil || res.Status != "already_present" {
		t.Fatalf("%v %+v", err, res)
	}
}

func TestTOTPHasNoFingerprintOrLength(t *testing.T) {
	r := newRig(t, func(c *Config) { c.Policies["unifi/holonet"] = PolicyAllow })
	r.unlock(t)
	res, err := r.b.Inject(context.Background(), uservault.Request{Item: "unifi/holonet", Field: "totp", Sink: "file-sink"})
	if err != nil || res.ValueHash != "" || res.Length != 0 {
		t.Fatalf("totp: %v %+v", err, res)
	}
}

func TestFingerprintIsKeyed(t *testing.T) {
	r := newRig(t, nil)
	sum := sha256.Sum256([]byte(secretGH))
	h := hex.EncodeToString(sum[:])
	if r.b.Fingerprint(secretGH) == h[:6]+"..."+h[len(h)-4:] {
		t.Fatal("fingerprint is a plain SHA-256")
	}
	again := New(r.b.cfg, r.bw, nil) // same appdata dir, same key
	if again.Fingerprint(secretGH) != r.b.Fingerprint(secretGH) {
		t.Fatal("fingerprint not stable across restarts")
	}
}

func TestStatusDoesNotKeepVaultUnlocked(t *testing.T) {
	r := newRig(t, nil)
	r.unlock(t)
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		r.clk.t = r.clk.t.Add(5 * time.Minute)
		_ = r.b.Status(ctx)
		_, _ = r.b.Search(ctx, "")
	}
	if st := r.b.Status(ctx); st.State == uservault.StateUnlocked {
		t.Fatal("status and search polling kept the vault unlocked past idle_lock")
	}
}

func TestInjectCannotUseDepositSink(t *testing.T) {
	r := newRig(t, nil)
	r.unlock(t)
	if _, err := r.b.Inject(context.Background(), uservault.Request{Op: uservault.OpInject, Item: "github/deploy-token", Sink: "deposit"}); err == nil {
		t.Fatal("inject reached the deposit sink")
	}
}

func TestURIsLoseCredentials(t *testing.T) {
	for in, want := range map[string]string{
		"https://user:tok@host.test/p?api_key=x#a": "https://host.test/p",
		"androidapp://com.example":                 "androidapp://com.example",
	} {
		if got := safeURI(in); got != want {
			t.Errorf("safeURI(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDepositUsesDeclaredSink(t *testing.T) {
	r := newRig(t, nil)
	r.unlock(t)
	resp := r.do(t, uservault.Request{Op: uservault.OpDeposit, Item: "github/deploy-token", Sink: "file-sink"})
	if !resp.OK {
		t.Fatal(resp.Error)
	}
	b, _ := os.ReadFile(r.dir + "/deposited")
	if string(b) != secretGH {
		t.Fatal("deposit did not reach the declared deposit sink")
	}
	if _, err := os.Stat(r.dir + "/out/token"); err == nil {
		t.Fatal("deposit honoured a caller-chosen sink")
	}
}

func TestUnlockPage(t *testing.T) {
	r := newRig(t, nil)
	srv := httptest.NewServer(r.b.UnlockHandler())
	defer srv.Close()
	res, _ := r.b.RequestUnlock(context.Background())
	path := res.URL[strings.Index(res.URL, "/unlock/"):]
	g, err := http.Get(srv.URL + path)
	if err != nil || g.StatusCode != 200 || g.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("GET: %v %v", err, g)
	}
	p, err := http.PostForm(srv.URL+path, url.Values{"password": {masterPW}})
	if err != nil || p.StatusCode != 200 {
		t.Fatalf("POST: %v %v", err, p)
	}
	if st := r.b.Status(context.Background()); st.State != uservault.StateUnlocked {
		t.Fatalf("state after unlock page: %s", st.State)
	}
	again, _ := http.Get(srv.URL + path)
	if again.StatusCode != http.StatusGone {
		t.Fatalf("used link still served: %d", again.StatusCode)
	}
}

func TestConfigValidation(t *testing.T) {
	base := func() *Config {
		return &Config{Vault: "v", Server: "https://v.test", AppDataDir: "/a", Socket: "/s", Folder: "Cog"}
	}
	cases := map[string]func(*Config){
		"literal master":       func(c *Config) { c.MasterPassword = "x" },
		"http server":          func(c *Config) { c.Server = "http://v.test" },
		"lan unlock no tls":    func(c *Config) { c.UnlockAddr = "192.168.1.5:8225" },
		"no folder":            func(c *Config) { c.Folder = "" },
		"relative sink cmd":    func(c *Config) { c.Sinks = []Sink{{Name: "a", Kind: "stdin", Command: []string{"cat"}}} },
		"bad policy":           func(c *Config) { c.Policies = map[string]string{"x": "yes"} },
		"undeclared deposit":   func(c *Config) { c.DepositSink = "nope" },
		"relative appdata dir": func(c *Config) { c.AppDataDir = "bw" },
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("base config: %v", err)
	}
	for name, mut := range cases {
		c := base()
		mut(c)
		if c.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	h := base()
	h.Server = "https://vault.bitwarden.eu"
	if h.ServerKind() != "hosted" || base().ServerKind() != "self-hosted" {
		t.Fatal("server kind")
	}
}
