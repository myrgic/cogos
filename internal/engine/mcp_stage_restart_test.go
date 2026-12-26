package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/myrgic/cogos/internal/kernelrestart"
)

const (
	restartLive = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	restartNew  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type fakeReviewer struct {
	calls  int
	err    error
	ledger bool // the merge is the ledger's
}

func (f *fakeReviewer) Verify(_ context.Context, live, target string) ([]kernelrestart.Merge, error) {
	f.calls++
	if live != restartLive || target != restartNew {
		return nil, fmt.Errorf("asked about %s...%s", live, target)
	}
	return []kernelrestart.Merge{{PR: 7, Commit: restartNew, Ledger: f.ledger}}, f.err
}

// fakeCheckout is the fetched sources of restartNew.
type fakeCheckout struct {
	err     error // of the content check
	checked []kernelrestart.Merge
}

func (c *fakeCheckout) FullCommit(_ context.Context, short string) (string, error) {
	if !strings.HasPrefix(restartLive, short) {
		return "", &kernelrestart.Refusal{Msg: "not in the history"}
	}
	return restartLive, nil
}

func (c *fakeCheckout) CheckMerges(_ context.Context, ms []kernelrestart.Merge) error {
	c.checked = ms
	return c.err
}

type restartFixture struct {
	t         *testing.T
	m         *MCPServer
	root      string // of the workspace
	install   string
	now       time.Time
	review    fakeReviewer
	builds    int // preflights
	checkout  fakeCheckout
	unchecked bool   // preflight does not hand its sources to check
	deaf      bool   // preflight goes on past what the check said
	again     func() // preflight checks a second time, after this
	buildErr  error
	launched  []string
	launchErr error
	locateErr error
}

func newRestartFixture(t *testing.T) *restartFixture {
	t.Helper()
	m, root := newToolSetTestServer(t)
	f := &restartFixture{t: t, m: m, root: root, install: t.TempDir(), now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
	m.cfg.KernelRestartClients = []string{stageOAuthDuetClient}
	m.kernelRestart = &kernelRestartHost{
		version: kernelrestart.VersionFor(restartLive),
		locate: func(context.Context) (kernelrestart.Target, string, error) {
			return kernelrestart.Target{Root: f.install, Unit: "kernel.service", HealthURL: "http://127.0.0.1:1/health"}, "/srv/kernel/v/cogos", f.locateErr
		},
		root:   func() (string, error) { return f.install, f.locateErr },
		review: &f.review,
		ledger: kernelrestart.NewReviewLedger(f.install),
		preflight: func(ctx context.Context, target kernelrestart.Target, commit string, check kernelrestart.SourceCheck) (string, error) {
			if f.builds++; target.Root != f.install || commit != restartNew {
				t.Errorf("preflight(%q, %q)", target.Root, commit)
			}
			var r *kernelrestart.Refusal
			if errors.As(f.buildErr, &r) && r.Later {
				return "", f.buildErr // the fetch
			}
			if f.unchecked {
				return "go1.25.0", nil
			}
			err := check(ctx, &f.checkout)
			if f.again != nil {
				f.again()
				err = check(ctx, &f.checkout)
			}
			if err != nil && !f.deaf {
				return "", err
			}
			return "go1.25.0", f.buildErr
		},
		launch: func(ctx context.Context, exe, workspace, id string) error {
			if ctx.Err() != nil || exe != "/srv/kernel/v/cogos" || workspace != root {
				t.Errorf("launch(%v, %q, %q)", ctx.Err(), exe, workspace)
			}
			f.launched = append(f.launched, id)
			return f.launchErr
		},
		now: func() time.Time { return f.now },
	}
	return f
}

func (f *restartFixture) store() *kernelrestart.Store { return kernelrestart.NewStore(f.install) }

// call runs restart_kernel as the listed seat.
func (f *restartFixture) call(args string) map[string]any {
	f.t.Helper()
	return f.callAs(keyOwnerSeat(stageOAuthDuetClient), args)
}

func (f *restartFixture) callAs(ctx context.Context, args string) map[string]any {
	f.t.Helper()
	in, err := stageRestartKernelArgs(json.RawMessage(args))
	if err != nil {
		f.t.Fatal(err)
	}
	return f.decode(f.m.stageRestartKernelText(ctx, in))
}

func (f *restartFixture) status(id string) map[string]any {
	f.t.Helper()
	return f.decode(f.m.stageRestartStatusText(keyOwnerSeat(stageOAuthDuetClient), id))
}

func (f *restartFixture) decode(s string) map[string]any {
	f.t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		f.t.Fatalf("not JSON: %v\n%s", err, s)
	}
	return v
}

// untouched fails if anything was recorded or started.
func (f *restartFixture) untouched() {
	f.t.Helper()
	if _, err := f.store().Read("", f.now); !errors.Is(err, kernelrestart.ErrNoRecord) || len(f.launched) != 0 {
		f.t.Errorf("a refused call left a record (%v) or started an updater (%v)", err, f.launched)
	}
}

func restartReal(commit string) string {
	return fmt.Sprintf(`{"commit": %q, "dry_run": false}`, commit)
}

// Nobody but a listed seat of the owner may use either tool, dry run or not.
// Every other caller is refused even when its own id is on the list.
func TestRestartKernel_WhoMayCall(t *testing.T) {
	bg := context.Background()
	duet := stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthDuetClient, GrantID: "grant-duet"}
	attr := stageOAuthAttribution(duet)
	onDoor := func(a StageAttribution, p stageOAuthPrincipal) context.Context {
		return withStageOAuthGrant(withStageAttribution(bg, a), p)
	}
	otherPrincipal, guest, legacy, who := attr, attr, attr, attr
	otherPrincipal.Origin = map[string]any{"kind": "oauth-client", "client_id": stageOAuthDuetClient, "actor": "cog-duet", "principal": "someone"}
	guest.Guest = "someone"
	legacy.Legacy = true
	who.Who = "someone"
	unregistered := attr
	unregistered.ClientID = "https://evil.example/client.json"
	claude := stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthClaudeAIClient, GrantID: "g"}
	for name, tc := range map[string]struct {
		ctx  context.Context
		want string
	}{
		"operator on the main listener": {bg, stageRestartNotOwner},
		"share key":                     {seat("link-web"), stageRestartNotOwner},
		"claude.ai":                     {onDoor(stageOAuthAttribution(claude), claude), stageRestartNotOwner},
		"guest":                         {onDoor(guest, duet), stageRestartNotOwner},
		"legacy":                        {onDoor(legacy, duet), stageRestartNotOwner},
		"named who":                     {onDoor(who, duet), stageRestartNotOwner},
		"another person's sign-in":      {onDoor(otherPrincipal, duet), stageRestartNotOwner},
		"no door grant":                 {ownerSeat(stageOAuthDuetClient), stageRestartNotOwner},
		"grant of another client":       {onDoor(attr, stageOAuthPrincipal{Actor: oauthActor, ClientID: stageOAuthDotClient, GrantID: "g"}), stageRestartNotOwner},
		"unregistered client":           {onDoor(unregistered, stageOAuthPrincipal{Actor: oauthActor, ClientID: unregistered.ClientID, GrantID: "g"}), stageRestartNotOwner},
		"owner seat, not listed":        {keyOwnerSeat(stageOAuthDotClient), stageRestartNotSeat},
		"Stage page, not listed":        {keyOwnerSeat(stageOAuthStageWebClient), stageRestartNotSeat},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRestartFixture(t)
			f.m.cfg.KernelRestartClients = append(f.m.cfg.KernelRestartClients, stageOAuthClaudeAIClient, unregistered.ClientID, "")
			for _, args := range []string{`{}`, restartReal(""), restartReal(restartNew), restartReal("junk")} {
				if got := f.callAs(tc.ctx, args)["error"]; got != tc.want {
					t.Errorf("restart_kernel %s = %v, want %q", args, got, tc.want)
				}
			}
			if got := f.decode(f.m.stageRestartStatusText(tc.ctx, ""))["error"]; got != tc.want {
				t.Errorf("kernel_restart_status = %v, want %q", got, tc.want)
			}
			if f.review.calls != 0 {
				t.Error("GitHub was asked for a refused caller")
			}
			f.untouched()
		})
	}
}

// With nothing configured even the owner's own seats are refused.
func TestRestartKernel_OffByDefault(t *testing.T) {
	f := newRestartFixture(t)
	f.m.cfg.KernelRestartClients = nil
	for id := range stageOAuthSeats {
		if got := f.callAs(keyOwnerSeat(id), restartReal(""))["error"]; got != stageRestartNotSeat {
			t.Errorf("%s: %v", id, got)
		}
	}
	f.untouched()
}

// kernel_restart.clients keeps exact registered agent seats, each once.
func TestRestartKernel_Config(t *testing.T) {
	load := func(body string) []string {
		t.Helper()
		root := t.TempDir()
		dir := filepath.Join(root, ".cog", "config")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "kernel.yaml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(root, 0)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.KernelRestartClients
	}
	for _, body := range []string{"approval:\n  wait: 10m\n", "kernel_restart: {}\n", "kernel_restart:\n  clients: []\n"} {
		if got := load(body); len(got) != 0 {
			t.Errorf("%q = %v, want none", body, got)
		}
	}
	logs := captureSlog(t)
	got := load(fmt.Sprintf("kernel_restart:\n  clients: [%q, %q, %q, %q, %q, %q, %q, %q]\n", stageOAuthDuetClient, stageOAuthDuetClient,
		stageOAuthStageWebClient, stageOAuthAndroidClient, stageOAuthClaudeAIClient, stageOAuthDuetClient+"/", strings.ToUpper(stageOAuthDuetClient), "*"))
	if !slices.Equal(got, []string{stageOAuthDuetClient}) {
		t.Errorf("clients = %v, want Duet once", got)
	}
	if n := strings.Count(logs.String(), "kernel_restart: clients names"); n != 6 {
		t.Errorf("%d ignored ids were logged, want 6: %s", n, logs)
	}
	if got := load(fmt.Sprintf("v3:\n  kernel_restart:\n    clients: [%q]\n", stageOAuthDuetClient)); !slices.Equal(got, []string{stageOAuthDuetClient}) {
		t.Errorf("under v3: %v", got)
	}
}

// What a dry run keeps does not hide a change to the review ledger, and what
// only the ledger vouched for is not kept.
func TestRestartKernel_DryRunKeepsNoLedgerChange(t *testing.T) {
	f := newRestartFixture(t)
	dry := func(want int) {
		t.Helper()
		if got := f.call(fmt.Sprintf(`{"commit": %q}`, restartNew)); got["dry_run"] != true || f.review.calls != want {
			t.Errorf("dry run = %v after %d reads, want %d", got, f.review.calls, want)
		}
	}
	dry(1)
	dry(1)
	if err := kernelrestart.NewReviewLedger(f.install).SetProof(kernelrestart.ProofGitHub); err != nil {
		t.Fatal(err)
	}
	dry(2)
	dry(2)
	f.review.ledger = true
	f.now = f.now.Add(kernelRestartDryRunKept)
	dry(3)
	dry(4)
}

// A dry run, the default, checks the commit and leaves nothing behind.
func TestRestartKernel_DryRun(t *testing.T) {
	f := newRestartFixture(t)
	got := f.call(fmt.Sprintf(`{"commit": %q}`, restartNew))
	if got["dry_run"] != true || got["version"] != "dev-main-gbbbbbbb" || got["live_version"] != "dev-main-gaaaaaaa" || len(got["merges"].([]any)) != 1 || got["go"] != "go1.25.0" {
		t.Errorf("dry run = %v", got)
	}
	if got := f.call(`{}`); got["dry_run"] != true || got["version"] != "dev-main-gaaaaaaa" || f.review.calls != 1 || f.builds != 1 {
		t.Errorf("dry run of the same build = %v after %d reads", got, f.review.calls)
	}
	// The same question again costs GitHub nothing, for five minutes.
	if got := f.call(fmt.Sprintf(`{"commit": %q}`, restartNew)); len(got["merges"].([]any)) != 1 || f.review.calls != 1 {
		t.Errorf("asked again = %v after %d reads", got, f.review.calls)
	}
	// What the machine lacks is looked at each time, and not kept.
	f.buildErr = errors.New("it needs go1.25.0, and the newest Go on this machine is go1.22.2")
	if got := f.call(fmt.Sprintf(`{"commit": %q}`, restartNew)); got["error"] != "refused: the build would fail: "+f.buildErr.Error() || got["retryable"] != false || f.review.calls != 1 {
		t.Errorf("no Go for it = %v after %d reads", got, f.review.calls)
	}
	f.buildErr = &kernelrestart.Refusal{Msg: "the commit could not be fetched", Later: true}
	if got := f.call(fmt.Sprintf(`{"commit": %q}`, restartNew)); got["error"] != "refused: the commit could not be fetched" || got["retryable"] != true {
		t.Errorf("sources out of reach = %v", got)
	}
	f.buildErr = nil
	if got := f.call(fmt.Sprintf(`{"commit": %q}`, restartNew)); got["go"] != "go1.25.0" || f.builds != 5 || f.review.calls != 1 {
		t.Errorf("with a Go for it = %v after %d preflights, %d reads", got, f.builds, f.review.calls)
	}
	f.now = f.now.Add(kernelRestartDryRunKept)
	f.review.err = &kernelrestart.Refusal{Msg: "PR 7 has no approval"}
	if got := f.call(fmt.Sprintf(`{"commit": %q}`, restartNew)); got["error"] != "refused: PR 7 has no approval" || got["retryable"] != false || f.builds != 6 {
		t.Errorf("refused dry run = %v", got)
	}
	f.review.err = &kernelrestart.Refusal{Msg: "tests still run", Later: true}
	if got := f.call(fmt.Sprintf(`{"commit": %q}`, restartNew)); got["retryable"] != true || f.review.calls != 3 {
		t.Errorf("refused for now = %v after %d reads", got, f.review.calls)
	}
	f.m.kernelRestartDryRuns.mu.Lock()
	if got := f.call(fmt.Sprintf(`{"commit": %q}`, restartNew)); got["retryable"] != true || f.review.calls != 3 {
		t.Errorf("two checks at once: %v after %d reads", got, f.review.calls)
	}
	f.m.kernelRestartDryRuns.mu.Unlock()
	f.untouched()
}

func TestRestartKernel_RefusedCommits(t *testing.T) {
	f := newRestartFixture(t)
	for _, c := range []string{"main", "bbbbbbb", strings.ToUpper(restartNew), restartNew + "b", " " + restartNew, "--upload-pack=x", restartLive} {
		if got := f.call(restartReal(c)); got["error"] == nil {
			t.Errorf("%q was taken: %v", c, got)
		}
	}
	for _, c := range []string{"f0889986d6893c1f93c9b2820a95b2448f0e1cd7", "2fe3f1eb0fd5068337e1e456a810346c2566bfef", "3d49c5c9f724484f3b51abfc79151a687ac5b5f0"} {
		if got := f.call(restartReal(c)); !strings.Contains(fmt.Sprint(got["error"]), "never-deploy") {
			t.Errorf("%s: %v", c, got)
		}
	}
	f.locateErr = errors.New("this kernel cannot be restarted from here: test")
	if got := f.call(restartReal(restartNew)); !strings.Contains(fmt.Sprint(got["error"]), "cannot be restarted from here") {
		t.Errorf("elsewhere: %v", got)
	}
	if got := f.status(""); !strings.Contains(fmt.Sprint(got["error"]), "cannot be restarted from here") {
		t.Errorf("status elsewhere: %v", got)
	}
	f.untouched()
}

// The arguments are strict, so that a misspelled dry_run restarts nothing.
func TestRestartKernel_Arguments(t *testing.T) {
	for _, bad := range []string{`{"dryrun": false}`, `{"dry_run": "false"}`, `{"dry_run": null}`, `{"dry_run": 0}`, `{"commit": 7}`,
		`{"commit": null}`, `{"ref": "main"}`, `{"force": true}`, `[]`} {
		if in, err := stageRestartKernelArgs(json.RawMessage(bad)); err == nil {
			t.Errorf("%s was taken: %+v", bad, in)
		}
	}
	for _, ok := range []string{``, `null`, `{}`, `{"dry_run": true}`} {
		if in, err := stageRestartKernelArgs(json.RawMessage(ok)); err != nil || !in.DryRun || in.Commit != "" {
			t.Errorf("%q = %+v, %v", ok, in, err)
		}
	}
	for _, bad := range []string{`{"id": "x"}`, `{"restart_id": 1}`} {
		if _, err := stageRestartStatusArgs(json.RawMessage(bad)); err == nil {
			t.Errorf("%s was taken", bad)
		}
	}
}

// A real call records who asked for what, in the ledger too, starts one
// updater, and refuses a second one until the first is over.
func TestRestartKernel_QueuesOnce(t *testing.T) {
	f := newRestartFixture(t)
	got := f.call(restartReal(restartNew))
	id, _ := got["restart_id"].(string)
	if !kernelrestart.ValidID(id) || got["state"] != "queued" || !slices.Equal(f.launched, []string{id}) {
		t.Fatalf("restart_kernel = %v, launched %v", got, f.launched)
	}
	rec, err := f.store().Read(id, f.now)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Commit != restartNew || rec.Version != "dev-main-gbbbbbbb" || rec.PreviousVersion != "dev-main-gaaaaaaa" ||
		rec.RequestedBy != stageOAuthDuetClient || rec.Target.Root != f.install || rec.Target.Unit != "kernel.service" {
		t.Errorf("record = %+v", rec)
	}
	if n := f.ledger("kernel.restart.requested"); n != 1 {
		t.Errorf("%d request entries in the ledger, want 1", n)
	}
	for _, args := range []string{restartReal(restartNew), restartReal(""), `{}`} {
		if got := f.call(args); got["error"] != stageRestartRunning || got["retryable"] != true {
			t.Errorf("second call %s = %v", args, got)
		}
	}
	if len(f.launched) != 1 || f.ledger("kernel.restart.requested") != 1 {
		t.Errorf("a refused second call left a trace: %v", f.launched)
	}
	// One that never came up does not block for good.
	f.now = f.now.Add(time.Hour)
	if got := f.call(restartReal("")); got["restart_id"] == nil {
		t.Errorf("after a dead updater: %v", got)
	}
}

// ledger counts the workspace's ledger lines that hold s.
func (f *restartFixture) ledger(s string) (n int) {
	f.t.Helper()
	err := filepath.WalkDir(filepath.Join(f.root, ".cog", "ledger"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		n += bytes.Count(b, []byte(s))
		return err
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return n
}

// Without its ledger entry a request is not carried out.
func TestRestartKernel_NoLedgerNoRestart(t *testing.T) {
	f := newRestartFixture(t)
	dir := filepath.Join(f.root, ".cog", "ledger")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("in the way"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := f.call(restartReal(restartNew)); !strings.Contains(fmt.Sprint(got["error"]), "could not be read or written; nothing was changed") {
		t.Errorf("= %v", got)
	}
	f.untouched()
}

// An updater that cannot be started does not block the next call, and its
// record says that nothing happened.
func TestRestartKernel_LaunchFails(t *testing.T) {
	f := newRestartFixture(t)
	f.launchErr = errors.New("no systemd")
	if got := f.call(restartReal(restartNew)); got["error"] == nil {
		t.Fatalf("= %v", got)
	}
	if got := f.status(""); got["state"] != "failed" || got["finished"] != true || got["for_duet"] == "" {
		t.Errorf("status = %v", got)
	}
	f.launchErr = nil
	f.now = f.now.Add(time.Second)
	if got := f.call(restartReal(restartNew)); got["restart_id"] == nil {
		t.Errorf("next call = %v", got)
	}
}

// systemd can report an error for an updater that did start. The caller then
// gets the id to follow, not word that nothing started, and the record keeps
// what the updater itself wrote. This one stops at its first look, because the
// fixture has no live link.
func TestRestartKernel_LaunchFailsButRuns(t *testing.T) {
	f := newRestartFixture(t)
	f.launchErr = errors.New("timed out")
	inner := f.m.kernelRestart.launch
	f.m.kernelRestart.launch = func(ctx context.Context, exe, workspace, id string) error {
		up := &kernelrestart.Updater{Root: f.install, Store: f.store(), Review: &f.review,
			Now: func() time.Time { return f.now }, Event: func(kernelrestart.Record) error { return nil }}
		if _, err := up.Run(ctx, id); err != nil {
			t.Error(err)
		}
		return inner(ctx, exe, workspace, id)
	}
	got := f.call(restartReal(restartNew))
	if got["restart_id"] == nil {
		t.Fatalf("= %v", got)
	}
	if got := f.status(""); got["state"] != "failed" || !strings.Contains(fmt.Sprint(got["for_duet"]), "the link to the live build could not be read") {
		t.Errorf("status = %v", got)
	}
}

// Right after a restart the tool refuses the next one, a dry run too.
func TestRestartKernel_TooSoon(t *testing.T) {
	f := newRestartFixture(t)
	id := kernelrestart.NewID(f.now)
	dir := filepath.Join(f.install, ".restarts", "runs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(kernelrestart.Record{ID: id, State: kernelrestart.StateRolledBack, Commit: restartNew, Restarted: true,
		RequestedAt: f.now, FinishedAt: &f.now})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Minute)
	for _, args := range []string{restartReal(""), `{}`} {
		if got := f.call(args); got["retryable"] != true || !strings.Contains(fmt.Sprint(got["error"]), "less than 10 minutes ago") {
			t.Errorf("%s = %v", args, got)
		}
	}
	f.now = f.now.Add(time.Hour)
	if got := f.call(restartReal(restartNew)); got["retryable"] != false || !strings.Contains(fmt.Sprint(got["error"]), "did not come up healthy") {
		t.Errorf("the commit that was rolled back = %v", got)
	}
	if len(f.launched) != 0 {
		t.Errorf("launched %v", f.launched)
	}
}

// A caller that hangs up does not stop the updater from being started (the
// fixture's launch checks its context).
func TestRestartKernel_CallerGone(t *testing.T) {
	f := newRestartFixture(t)
	ctx, cancel := context.WithCancel(keyOwnerSeat(stageOAuthDuetClient))
	cancel()
	if got := f.callAs(ctx, restartReal(restartNew)); got["restart_id"] == nil {
		t.Errorf("= %v", got)
	}
}

// The result outlives the kernel that took the request: another server on the
// same workspace, as after the restart, reads it, by id or as the newest.
func TestKernelRestartStatus_AfterReconnect(t *testing.T) {
	f := newRestartFixture(t)
	if got := f.status(""); got["error"] != "no such restart" {
		t.Errorf("before any: %v", got)
	}
	id := f.call(restartReal(restartNew))["restart_id"].(string)
	if got := f.status(id); got["state"] != "queued" || got["finished"] != false || got["finished_at"] != nil {
		t.Errorf("while it waits: %v", got)
	}
	// What the updater does meanwhile, without the kernel.
	if !f.store().Drop(id, f.now, "The kernel runs dev-main-gbbbbbbb.") {
		t.Fatal("not dropped")
	}

	cfg := makeConfig(t, f.root)
	cfg.KernelRestartClients = []string{stageOAuthDuetClient}
	nucleus := makeNucleus("Cog", "tester")
	after := &restartFixture{t: t, m: NewMCPServer(cfg, nucleus, NewProcess(cfg, nucleus)), root: f.root, now: f.now}
	host := *f.m.kernelRestart
	host.version = "dev-main-gbbbbbbb"
	after.m.kernelRestart = &host
	for _, q := range []string{"", id} {
		got := after.status(q)
		if got["restart_id"] != id || got["finished"] != true || got["for_duet"] != "The kernel runs dev-main-gbbbbbbb." ||
			got["live_version"] != "dev-main-gbbbbbbb" || got["previous_version"] != "dev-main-gaaaaaaa" || got["commit"] != restartNew {
			t.Errorf("after the restart, %q = %v", q, got)
		}
	}
	for _, q := range []string{"nope", "../../etc/passwd", id + "/../x"} {
		if got := after.status(q); got["error"] != "no such restart" {
			t.Errorf("%q = %v", q, got)
		}
	}
}

// tools/list shows the restart as destructive with a dry run by default, and
// the status tool as read-only.
func TestRestartKernel_ToolsList(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	tools := map[string]*mcp.Tool{}
	for _, tl := range listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))) {
		tools[tl.Name] = tl
	}
	r, s := tools["restart_kernel"], tools["kernel_restart_status"]
	if r == nil || s == nil {
		t.Fatal("not listed for the stage set")
	}
	if a := r.Annotations; a == nil || a.ReadOnlyHint || a.DestructiveHint == nil || !*a.DestructiveHint {
		t.Errorf("restart_kernel annotations = %+v", r.Annotations)
	}
	if a := s.Annotations; a == nil || !a.ReadOnlyHint {
		t.Errorf("kernel_restart_status annotations = %+v", s.Annotations)
	}
	b, _ := json.Marshal(asJSONValue(t, r).(map[string]any)["inputSchema"])
	if !strings.Contains(string(b), `"dry_run":{"default":true`) {
		t.Errorf("inputSchema = %s", b)
	}
}

func TestKernelInstallRoot(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"v1", "v2"} {
		if err := os.Mkdir(filepath.Join(root, v), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(root, "v1", "cogos")
	if got, ok := installRootOf(exe, "v1"); !ok || got != root {
		t.Errorf("= %q, %v", got, ok)
	}
	for _, tc := range [][2]string{{exe, "v2"}, {filepath.Join(root, "v1", "cog"), "v1"}} {
		if _, ok := installRootOf(tc[0], tc[1]); ok {
			t.Errorf("%v was taken", tc)
		}
	}
	if currentIs(root, filepath.Dir(exe)) {
		t.Error("live without a current link")
	}
	if err := os.Symlink("v1", filepath.Join(root, "current")); err != nil {
		t.Skip("no symlinks here:", err)
	}
	if !currentIs(root, filepath.Dir(exe)) || currentIs(root, filepath.Join(root, "v2")) {
		t.Error("the current link was misread")
	}
}

// The updater takes one id and nothing else, and only a queued one.
func TestKernelRestartCmd_Refuses(t *testing.T) {
	root := makeWorkspace(t)
	id := kernelrestart.NewID(time.Now())
	for name, args := range map[string][]string{
		"nothing": nil, "no id": {"run"}, "a path": {"run", "--id", "../x"}, "more": {"run", "--id", id, "--force"},
		"unknown id": {"run", "--id", id}, "a commit": {"run", "--commit", restartNew},
	} {
		var out, errOut bytes.Buffer
		if code := runKernelRestartCmd(args, root, &out, &errOut); code == 0 || errOut.Len() == 0 {
			t.Errorf("%s: exit %d, %q", name, code, errOut.String())
		}
	}
	if code := runKernelRestartCmd([]string{"run", "--id", id}, "", new(bytes.Buffer), new(bytes.Buffer)); code == 0 {
		t.Error("ran without a workspace")
	}
}

// The dry run runs the content check on its checkout, as the restart does,
// and says what it refused as a refusal, not as a failed build.
func TestRestartKernel_DryRunChecksTheSources(t *testing.T) {
	f := newRestartFixture(t)
	f.call(fmt.Sprintf(`{"commit": %q}`, restartNew))
	if len(f.checkout.checked) != 1 || f.checkout.checked[0].PR != 7 {
		t.Errorf("checked %v", f.checkout.checked)
	}
	f.checkout.err = &kernelrestart.Refusal{Msg: "PR 7 adds a //go:linkname directive to x.go"}
	if got := f.call(fmt.Sprintf(`{"commit": %q}`, restartNew)); got["error"] != "refused: PR 7 adds a //go:linkname directive to x.go" || got["retryable"] != false {
		t.Errorf("content refused = %v", got)
	}
	f.deaf = true
	if got := f.call(fmt.Sprintf(`{"commit": %q}`, restartNew)); got["error"] != "refused: PR 7 adds a //go:linkname directive to x.go" {
		t.Errorf("a preflight past the refusal = %v", got)
	}
	f.checkout.err, f.unchecked, f.deaf = nil, true, false
	if got := f.call(fmt.Sprintf(`{"commit": %q}`, restartNew)); got["error"] != "refused: the sources were not checked" {
		t.Errorf("unchecked = %v", got)
	}
	// A second check does not take the first one's answer back.
	f.unchecked = false
	f.checkout.err = &kernelrestart.Refusal{Msg: "PR 7 adds a //go:linkname directive to x.go"}
	f.again = func() { f.checkout.err = nil }
	if got := f.call(fmt.Sprintf(`{"commit": %q}`, restartNew)); got["error"] != "refused: PR 7 adds a //go:linkname directive to x.go" {
		t.Errorf("refused, then passed = %v", got)
	}
	f.again = func() {}
	if got := f.call(fmt.Sprintf(`{"commit": %q}`, restartNew)); got["error"] != "refused: the build asked for its sources to be checked more than once" {
		t.Errorf("checked twice = %v", got)
	}
	f.deaf = true
	if got := f.call(fmt.Sprintf(`{"commit": %q}`, restartNew)); got["error"] != "refused: the build asked for its sources to be checked more than once" {
		t.Errorf("checked twice, past the answer = %v", got)
	}
	f.again, f.deaf = nil, false
	f.untouched()
}
