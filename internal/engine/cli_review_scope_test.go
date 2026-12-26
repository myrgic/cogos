package engine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/kernelrestart"
)

// scopeFixture is a restart fixture with one live OAuth grant of an agent seat
// in a temporary workspace's store.
type scopeFixture struct {
	*restartFixture
	grant  string
	ledger string // the OAuth store's ledger file
}

func newScopeFixture(t *testing.T) *scopeFixture {
	t.Helper()
	f := newRestartFixture(t)
	st := NewOAuthStoreWithLedger(f.root)
	g, err := st.CreateGrant(OAuthGrantInput{ClientID: stageOAuthDuetClient, Resource: doorResource, Scope: []string{OAuthScopeMCPConnector},
		Actor: oauthActor, Delegate: oauthDelegate, Consent: OAuthConsent{RequestID: "req-scope", ApprovedVia: OAuthApprovedViaPairedDevice}})
	if err != nil {
		t.Fatal(err)
	}
	return &scopeFixture{restartFixture: f, grant: g.GrantID,
		ledger: filepath.Join(f.root, ".cog", "ledger", oauthLedgerSession, "events.jsonl")}
}

func (f *scopeFixture) run(args ...string) (code int, out, errOut string) {
	var o, e bytes.Buffer
	code = reviewScopeCmd(args, "", f.install, func() (string, error) { return f.root, nil }, f.now, &o, &e)
	return code, o.String(), e.String()
}

func TestReviewScopeCmd_GrantThenUse(t *testing.T) {
	f := newScopeFixture(t)
	before, err := os.ReadFile(f.ledger)
	if err != nil {
		t.Fatal(err)
	}
	ctx := reviewSeat(stageOAuthDuetClient, f.grant)
	if got := f.record(ctx, reviewArgs); got["error"] == nil {
		t.Fatalf("recorded before the scope was given: %v", got)
	}
	code, out, errOut := f.run("grant", "--grant", f.grant, "--for", "7d")
	want := "grant " + f.grant + " is client " + stageOAuthDuetClient + ", seat cog-duet, in the kernel's workspace " + f.root + ": every session of that grant can now record reviews\n" +
		"granted review:record to grant " + f.grant + " until " + f.now.Add(7*24*time.Hour).Format(time.RFC3339) + "\n"
	if code != 0 || out != want || errOut != "" {
		t.Fatalf("grant = %d %q %q, want %q", code, out, errOut, want)
	}
	if got := f.record(ctx, reviewArgs); got["error"] != nil {
		t.Fatalf("not recorded with the scope: %v", got)
	}
	// The grant itself, and the OAuth store, are untouched: the door still sees
	// mcp:connector alone.
	after, _ := os.ReadFile(f.ledger)
	st, err := RebuildOAuthStoreFromLedger(f.root)
	if err != nil {
		t.Fatal(err)
	}
	g, ok := st.Grant(f.grant)
	if !bytes.Equal(before, after) || !ok || len(g.Scope) != 1 || !g.HasScope(OAuthScopeMCPConnector) || g.HasScope(OAuthScopeReviewRecord) {
		t.Errorf("the OAuth store changed: %+v", g)
	}
}

// The scope lapses at its expiry, and a revoke ends it at once.
func TestReviewScopeCmd_LapsesAndRevokes(t *testing.T) {
	f := newScopeFixture(t)
	ctx := reviewSeat(stageOAuthDuetClient, f.grant)
	if code, _, errOut := f.run("grant", "--grant", f.grant, "--for", "72h"); code != 0 {
		t.Fatal(errOut)
	}
	start := f.now
	f.now = start.Add(72*time.Hour - time.Second)
	if got := f.record(ctx, reviewArgs); got["error"] != nil {
		t.Fatalf("refused before the expiry: %v", got)
	}
	f.now = start.Add(72 * time.Hour)
	if got := f.record(ctx, reviewArgs); got["error"] == nil {
		t.Errorf("recorded at the expiry: %v", got)
	}
	f.now = start
	if code, out, _ := f.run("revoke", "--grant", f.grant); code != 0 || out != "revoked review:record from grant "+f.grant+"\n" {
		t.Fatalf("revoke = %d %q", code, out)
	}
	if got := f.record(ctx, reviewArgs); got["error"] == nil {
		t.Errorf("recorded after the revoke: %v", got)
	}
	if code, out, _ := f.run("revoke", "--grant", f.grant); code != 0 || !strings.Contains(out, "held no review:record") {
		t.Errorf("second revoke = %d %q", code, out)
	}
}

func TestReviewScopeCmd_Refuses(t *testing.T) {
	f := newScopeFixture(t)
	for name, args := range map[string][]string{
		"over 30 days":       {"grant", "--grant", f.grant, "--for", "31d"},
		"over 30 days, in h": {"grant", "--grant", f.grant, "--for", "720h1s"},
		"no expiry":          {"grant", "--grant", f.grant},
		"no time":            {"grant", "--grant", f.grant, "--for", "0h"},
		"negative":           {"grant", "--grant", f.grant, "--for", "-1d"},
		"wraps around":       {"grant", "--grant", f.grant, "--for", "213504d"}, // 213504*24h overflows to some 25 minutes
		"not a duration":     {"grant", "--grant", f.grant, "--for", "soon"},
		"unknown grant":      {"grant", "--grant", "oag-0000000000000000", "--for", "1d"},
		"malformed grant":    {"grant", "--grant", "../x", "--for", "1d"},
		"no grant":           {"grant", "--for", "1d"},
		"revoke with --for":  {"revoke", "--grant", f.grant, "--for", "1d"},
		"another verb":       {"list"},
		"extra argument":     {"grant", "--grant", f.grant, "--for", "1d", "more"},
	} {
		code, out, _ := f.run(args...)
		if code == 0 || out != "" {
			t.Errorf("%s: %d %q", name, code, out)
		}
	}
	if got := f.record(reviewSeat(stageOAuthDuetClient, f.grant), reviewArgs); got["error"] == nil {
		t.Errorf("a refused grant recorded: %v", got)
	}
	// Exactly 30 days is allowed.
	if code, _, errOut := f.run("grant", "--grant", f.grant, "--for", "30d"); code != 0 {
		t.Errorf("30d: %s", errOut)
	}
}

// A grant of the Stage page, or one revoked in the OAuth store, gets no scope.
func TestReviewScopeCmd_OnlyLiveSeatGrants(t *testing.T) {
	f := newScopeFixture(t)
	st, err := RebuildOAuthStoreFromLedger(f.root)
	if err != nil {
		t.Fatal(err)
	}
	web, err := st.CreateGrant(OAuthGrantInput{ClientID: stageOAuthStageWebClient, Resource: doorResource, Scope: []string{OAuthScopeMCPConnector},
		Actor: oauthActor, Delegate: oauthDelegate, Consent: OAuthConsent{RequestID: "req-web", ApprovedVia: OAuthApprovedViaPairedDevice}})
	if err != nil {
		t.Fatal(err)
	}
	// Another actor's grant of the same seat is not the owner's.
	other, err := st.CreateGrant(OAuthGrantInput{ClientID: stageOAuthDuetClient, Resource: doorResource, Scope: []string{OAuthScopeMCPConnector},
		Actor: "someone-else", Delegate: oauthDelegate, Consent: OAuthConsent{RequestID: "req-other", ApprovedVia: OAuthApprovedViaPairedDevice}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Revoke(f.grant, "test", "test"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{web.GrantID, other.GrantID, f.grant} {
		if code, out, _ := f.run("grant", "--grant", id, "--for", "1d"); code == 0 {
			t.Errorf("%s: %q", id, out)
		}
	}
}

func TestReviewLedgerCmd_Withdraw(t *testing.T) {
	f := newScopeFixture(t)
	f.giveScope(f.grant)
	rec := f.record(reviewSeat(stageOAuthDuetClient, f.grant), reviewArgs)
	id, _ := rec["id"].(string)
	run := func(args ...string) (int, string, string) {
		var o, e bytes.Buffer
		code := reviewLedgerCmd(args, f.install, f.now, &o, &e)
		return code, o.String(), e.String()
	}
	if code, out, errOut := run("withdraw", "--id", id); code != 0 || out != "withdrew review "+id+"\n" || errOut != "" {
		t.Fatalf("withdraw = %d %q %q", code, out, errOut)
	}
	if recs := f.reviews(); len(recs) != 2 || recs[1].Withdraws != id || recs[1].GrantID != "" || recs[1].RecordedBy != "owner-host" {
		t.Errorf("ledger = %+v", recs)
	}
	for _, args := range [][]string{{"withdraw", "--id", "evt_01MAPH4ZG0NBAC83VC4MFWV1FG"}, {"withdraw", "--id", "x"}, {"withdraw"}} {
		if code, _, _ := run(args...); code != 1 {
			t.Errorf("%v: %d", args, code)
		}
	}
	for _, args := range [][]string{{}, {"delete", "--id", id}, {"withdraw", "--id", id, "extra"}} {
		if code, _, _ := run(args...); code != 2 {
			t.Errorf("%v: %d", args, code)
		}
	}
}

func TestReviewProofCmd(t *testing.T) {
	root := t.TempDir()
	run := func(args ...string) (int, string, string) {
		var o, e bytes.Buffer
		code := reviewProofCmd(args, root, &o, &e)
		return code, o.String(), e.String()
	}
	// With no directory beside the builds yet, there is no setting to read.
	if code, out, _ := run("show"); code != 1 || out != "" {
		t.Errorf("show with no directory = %d %q", code, out)
	}
	if err := os.Mkdir(filepath.Join(root, ".restarts"), 0o700); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := run("show"); code != 0 || out != "both\n" {
		t.Errorf("show with none set = %d %q", code, out)
	}
	if code, out, errOut := run("set", "ledger"); code != 0 || out != "a restart now takes the proof: ledger\n" || errOut != "" {
		t.Fatalf("set = %d %q %q", code, out, errOut)
	}
	if p, err := kernelrestart.NewReviewLedger(root).Proof(); p != kernelrestart.ProofLedger || err != nil {
		t.Errorf("proof = %q, %v", p, err)
	}
	if code, out, _ := run("show"); code != 0 || out != "ledger\n" {
		t.Errorf("show = %d %q", code, out)
	}
	for _, args := range [][]string{{}, {"set"}, {"set", "all"}, {"set", "Ledger"}, {"set", "ledger", "github"}, {"show", "x"}, {"unset"}} {
		if code, _, _ := run(args...); code != 2 {
			t.Errorf("%v: %d", args, code)
		}
	}
	if p, _ := kernelrestart.NewReviewLedger(root).Proof(); p != kernelrestart.ProofLedger {
		t.Errorf("a refused set changed it: %q", p)
	}
	// A file that does not read is shown as an error, and set mends it.
	if err := os.WriteFile(filepath.Join(root, ".restarts", "review-proof"), []byte("ledger\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, ".restarts", "review-proof"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := run("show"); code != 1 || out != "" {
		t.Errorf("show of an open file = %d %q", code, out)
	}
	if code, _, _ := run("set", "github"); code != 0 {
		t.Errorf("set over an open file = %d", code)
	}
	if code, out, _ := run("show"); code != 0 || out != "github\n" {
		t.Errorf("show = %d %q", code, out)
	}
}

// The kernel's workspace is what the kernel of this installation says on its
// own listening socket, whichever directory the command runs in.
func TestKernelWorkspace(t *testing.T) {
	root := t.TempDir()
	type proc struct {
		exe    string
		inodes []string
		tcp    string // lines after the header
		owner  int    // 0: this user
	}
	listen := func(addr, inode string) string {
		return "   0: " + addr + " 00000000:0000 0A 00000000:00000000 00:00000000 00000000  1000        0 " + inode + " 1 0000000000000000 100 0 0 10 0\n"
	}
	build := func(procs map[string]proc) string {
		dir := t.TempDir()
		for pid, p := range procs {
			pd := filepath.Join(dir, pid)
			for _, d := range []string{pd, filepath.Join(pd, "fd"), filepath.Join(pd, "net")} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(p.exe, filepath.Join(pd, "exe")); err != nil {
				t.Fatal(err)
			}
			for i, in := range p.inodes {
				if err := os.Symlink("socket:["+in+"]", filepath.Join(pd, "fd", strconv.Itoa(3+i))); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(pd, "net", "tcp"), []byte("  sl  local_address rem_address   st\n"+p.tcp), 0o644); err != nil {
				t.Fatal(err)
			}
			if p.owner != 0 {
				if err := os.Chown(pd, p.owner, p.owner); err != nil {
					t.Fatal(err)
				}
			}
		}
		return dir
	}
	kernel := proc{exe: filepath.Join(root, "dev-main-gabc", "cogos"), inodes: []string{"111"}, tcp: listen("0100007F:1F90", "111")}
	health := func(ws map[string]string) func(string) (string, error) {
		return func(addr string) (string, error) {
			if w, ok := ws[addr]; ok {
				return w, nil
			}
			return "", errors.New("nothing there")
		}
	}
	answers := health(map[string]string{"127.0.0.1:8080": "/srv/ws", "127.0.0.1:8081": "/elsewhere"})
	if ws, err := kernelWorkspace(build(map[string]proc{"100": kernel}), root, answers); err != nil || ws != "/srv/ws" {
		t.Errorf("one kernel: %q, %v", ws, err)
	}
	other := kernel
	other.tcp = listen("0100007F:1F91", "111")
	notListening := kernel
	notListening.tcp = strings.Replace(kernel.tcp, " 0A ", " 01 ", 1)
	elsewhere := kernel
	elsewhere.exe = filepath.Join(t.TempDir(), "v", "cogos")
	notCogos := kernel
	notCogos.exe = filepath.Join(root, "dev-main-gabc", "helper")
	notMine := kernel
	notMine.owner = 65534
	lan := kernel
	lan.tcp = listen("0A00000A:1F90", "111")
	foreignSocket := kernel
	foreignSocket.inodes = []string{"222"}
	for name, procs := range map[string]map[string]proc{
		"no kernel":               {},
		"two workspaces":          {"100": kernel, "101": other},
		"a socket not listening":  {"100": notListening},
		"another installation":    {"100": elsewhere},
		"another program":         {"100": notCogos},
		"another address":         {"100": lan},
		"a socket of another one": {"100": foreignSocket},
	} {
		if ws, err := kernelWorkspace(build(procs), root, answers); err == nil {
			t.Errorf("%s: %q", name, ws)
		}
	}
	if _, err := kernelWorkspace(build(map[string]proc{"100": kernel, "101": other}), root, answers); err == nil || !strings.Contains(err.Error(), "more than one workspace") {
		t.Errorf("two workspaces: %v", err)
	}
	if os.Geteuid() == 0 {
		if ws, err := kernelWorkspace(build(map[string]proc{"100": notMine}), root, answers); err == nil {
			t.Errorf("another user's: %q", ws)
		}
	}
	if ws, err := kernelWorkspace(build(map[string]proc{"100": kernel, "101": kernel}), root, answers); err != nil || ws != "/srv/ws" {
		t.Errorf("two of the same: %q, %v", ws, err)
	}
	if ws, err := kernelWorkspace(filepath.Join(t.TempDir(), "none"), root, answers); err == nil {
		t.Errorf("no proc: %q", ws)
	}

	// Either side reached through a link, or written uncleaned, is the same
	// installation; one that cannot be resolved matches nothing.
	link := filepath.Join(t.TempDir(), "root")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	viaLink := kernel
	viaLink.exe = filepath.Join(link, "dev-main-gabc", "cogos")
	for name, c := range map[string]struct {
		root string
		p    proc
	}{
		"root through a link":    {link, kernel},
		"program through a link": {root, viaLink},
		"root uncleaned":         {root + "/./", kernel},
	} {
		if ws, err := kernelWorkspace(build(map[string]proc{"100": c.p}), c.root, answers); err != nil || ws != "/srv/ws" {
			t.Errorf("%s: %q, %v", name, ws, err)
		}
	}
	gone := kernel
	gone.exe = filepath.Join(root, "gone", "dev-main-gabc", "cogos")
	if ws, err := kernelWorkspace(build(map[string]proc{"100": gone}), filepath.Join(root, "gone"), answers); err == nil || !strings.Contains(err.Error(), "cannot be resolved") {
		t.Errorf("a root that is not there: %q, %v", ws, err)
	}
	if ws, err := kernelWorkspace(build(map[string]proc{"100": gone}), root, answers); err == nil {
		t.Errorf("a program whose installation is not there: %q", ws)
	}
}

// grant reads only the kernel's own OAuth store: told another workspace, or
// with no kernel to ask, it gives nothing.
func TestReviewScopeCmd_KernelsOwnStore(t *testing.T) {
	f := newScopeFixture(t)
	run := func(kernel func() (string, error), args ...string) (int, string) {
		var o, e bytes.Buffer
		return reviewScopeCmd(args, "", f.install, kernel, f.now, &o, &e), e.String()
	}
	if code, errOut := run(func() (string, error) { return f.root, nil }, "grant", "--grant", f.grant, "--for", "7d", "--workspace", t.TempDir()); code != 1 ||
		!strings.Contains(errOut, "the kernel runs with the workspace") {
		t.Errorf("another workspace = %d %q", code, errOut)
	}
	if code, errOut := run(func() (string, error) { return "", errors.New("no running kernel") }, "grant", "--grant", f.grant, "--for", "7d"); code != 1 ||
		!strings.Contains(errOut, "no running kernel") {
		t.Errorf("no kernel = %d %q", code, errOut)
	}
	// A workspace whose store holds a copy of the grant is not the kernel's.
	if code, _ := run(func() (string, error) { return t.TempDir(), nil }, "grant", "--grant", f.grant, "--for", "7d"); code != 1 {
		t.Errorf("a store without the grant = %d", code)
	}
	if held, err := kernelrestart.NewReviewScopes(f.install).Holds(f.grant, f.now); held {
		t.Errorf("given: %v", err)
	}
	if code, _ := run(func() (string, error) { return f.root, nil }, "grant", "--grant", f.grant, "--for", "7d", "--workspace", f.root+"/"); code != 0 {
		t.Errorf("the kernel's own, named = %d", code)
	}
}

// A restart takes a record only while its grant is live in the OAuth store.
func TestKernelRestartReview_LiveGrant(t *testing.T) {
	f := newScopeFixture(t)
	live := kernelRestartReview(f.install, f.root).LiveGrant
	if !live(f.grant) {
		t.Fatal("a live grant is not live")
	}
	// A kernel that does not run from an installation has no review ledger to
	// say which proofs count, so its dry run takes none.
	h := (&MCPServer{cfg: &Config{WorkspaceRoot: f.root}}).kernelRestartHost()
	if _, err := h.review.Verify(context.Background(), strings.Repeat("a", 40), strings.Repeat("b", 40)); err == nil ||
		!strings.Contains(err.Error(), "this kernel cannot be restarted from here") || h.ledger != nil {
		t.Errorf("no installation: %v, ledger %v", err, h.ledger)
	}
	st, err := RebuildOAuthStoreFromLedger(f.root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Revoke(f.grant, "test", "test"); err != nil {
		t.Fatal(err)
	}
	if live(f.grant) {
		t.Error("a revoked grant is live")
	}
}

// The updater checks with the same review as the dry run: the installation's
// ledger and the workspace's OAuth store.
func TestKernelRestartUpdater_Review(t *testing.T) {
	f := newScopeFixture(t)
	up := kernelRestartUpdater(f.install, f.root, kernelrestart.NewStore(f.install), kernelrestart.Target{})
	g, ok := up.Review.(*kernelrestart.GitHub)
	if !ok || g.Ledger == nil || g.LiveGrant == nil || !g.LiveGrant(f.grant) {
		t.Fatalf("%+v", up.Review)
	}
	if err := kernelrestart.NewReviewLedger(f.install).SetProof(kernelrestart.ProofGitHub); err != nil {
		t.Fatal(err)
	}
	if p, err := g.Ledger.Proof(); p != kernelrestart.ProofGitHub || err != nil {
		t.Errorf("the ledger is not the installation's: %q, %v", p, err)
	}
}
