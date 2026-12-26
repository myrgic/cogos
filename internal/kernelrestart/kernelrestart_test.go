package kernelrestart

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/pkg/filelock"
)

const (
	oldCommit = "aaaaaaa000000000000000000000000000000001"
	newCommit = "bbbbbbb000000000000000000000000000000002"
	oldV      = "dev-main-gaaaaaaa"
	newV      = "dev-main-gbbbbbbb"
	workspace = "/ws"
)

// machine is a stand-in for the host: a unit whose kernel answers /health as
// whatever build the "current" link named when it was last started.
type machine struct {
	t         *testing.T
	root      string
	now       time.Time
	running   string // version that answers
	inv       int
	startedAt time.Time
	boot      time.Duration
	turns     func() *int

	sick        map[string]string // version -> how it is broken
	restartErr  error
	restarts    []string
	buildErr    error
	checkout    fakeCheckout
	unchecked   bool   // Build does not hand its sources to check
	deafToCheck bool   // Build goes on past what the check said
	checkAgain  func() // when set, Build checks its sources once more after it
	built       []string
	onRestart   func()
	onBuild     func()
	restartLate error // the order fails, but the kernel went down for it
	deaf        bool  // the order is taken, but nothing restarts
	unitErr     error
	afterHealth func()
}

func num(n int) *int { return &n }

func newMachine(t *testing.T) *machine {
	t.Helper()
	m := &machine{t: t, root: t.TempDir(), now: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC),
		running: oldV, inv: 1, boot: 104 * time.Second, sick: map[string]string{}, turns: func() *int { return num(0) }}
	m.startedAt = m.now.Add(-time.Hour)
	m.install(oldV, "old kernel")
	if err := os.Symlink(filepath.Join(m.root, oldV), filepath.Join(m.root, "current")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	return m
}

func (m *machine) install(version, body string) {
	m.t.Helper()
	d := filepath.Join(m.root, version)
	if err := os.MkdirAll(d, 0o755); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "cogos"), []byte(body), 0o755); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) current() string {
	m.t.Helper()
	p, err := os.Readlink(filepath.Join(m.root, "current"))
	if err != nil {
		m.t.Fatal(err)
	}
	return filepath.Base(p)
}

func (m *machine) Health(context.Context) (Health, error) {
	if m.afterHealth != nil {
		defer m.afterHealth()
	}
	if m.now.Sub(m.startedAt) < m.boot || m.sick[m.running] == "silent" || m.sick[m.running] == "crashes" {
		return Health{}, errors.New("connection refused")
	}
	h := Health{Status: "ok", Version: m.running, Workspace: workspace, TurnsRunning: m.turns()}
	switch m.sick[m.running] {
	case "status":
		h.Status = "nucleus_missing"
	case "version":
		h.Version = "dev-main-gccccccc"
	case "workspace":
		h.Workspace = "/other"
	case "index":
		h.IndexBroken = true
	}
	return h, nil
}

func (m *machine) Unit(context.Context) (UnitInfo, error) {
	if m.unitErr != nil {
		return UnitInfo{}, m.unitErr
	}
	u := UnitInfo{InvocationID: strings.Repeat("i", m.inv), ActiveState: "active"}
	if m.sick[m.running] == "crashes" {
		u.ActiveState = "failed"
	}
	if m.sick[m.running] == "activating" {
		u.ActiveState = "activating"
	}
	if m.sick[m.running] == "loops" {
		m.inv++ // systemd starts it again and again
	}
	return u, nil
}

func (m *machine) Restart(context.Context) error {
	if m.onRestart != nil {
		m.onRestart()
	}
	if m.restartErr != nil {
		return m.restartErr
	}
	if m.deaf {
		return nil
	}
	m.running = m.current()
	m.restarts = append(m.restarts, m.running)
	m.inv++
	m.startedAt = m.now
	return m.restartLate
}

func (m *machine) Build(ctx context.Context, commit, version, dir string, check SourceCheck) error {
	if m.buildErr != nil {
		return m.buildErr
	}
	if m.unchecked {
		check = func(context.Context, Checkout) error { return nil }
	}
	err := check(ctx, &m.checkout)
	if m.checkAgain != nil {
		m.checkAgain()
		err = check(ctx, &m.checkout)
	}
	if err != nil && !m.deafToCheck {
		return err
	}
	m.built = append(m.built, commit+" "+version)
	if m.onBuild != nil {
		m.onBuild()
	}
	return os.WriteFile(filepath.Join(dir, "cogos"), []byte("built from "+commit), 0o755)
}

// fakeCheckout has oldCommit in its history, unless notLive, and its content
// check refuses with err.
type fakeCheckout struct {
	err     error
	notLive bool
	checked []Merge
}

func (f *fakeCheckout) FullCommit(_ context.Context, short string) (string, error) {
	if f.notLive || !strings.HasPrefix(oldCommit, short) {
		return "", refuse("the live build's commit %s is not in the history", short)
	}
	return oldCommit, nil
}

func (f *fakeCheckout) CheckMerges(_ context.Context, ms []Merge) error {
	f.checked = ms
	return f.err
}

type reviewer struct {
	err  error
	live string
}

func (r *reviewer) Verify(_ context.Context, live, target string) ([]Merge, error) {
	r.live = live
	if r.err != nil {
		return nil, r.err
	}
	return []Merge{{PR: 7, Commit: target}}, nil
}

type rig struct {
	*machine
	store  *Store
	review *reviewer
	up     *Updater
	events []Record
	evErr  map[State]error
}

func newRig(t *testing.T) *rig {
	t.Helper()
	g := &rig{machine: newMachine(t), review: &reviewer{}, evErr: map[State]error{}}
	g.store = NewStore(g.root)
	g.up = &Updater{Root: g.root, Store: g.store, Review: g.review, System: g.machine, Timing: DefaultTiming,
		Now:   func() time.Time { return g.now },
		Sleep: func(_ context.Context, d time.Duration) { g.now = g.now.Add(d) },
		Event: func(r Record) error { g.events = append(g.events, r); return g.evErr[r.State] },
	}
	return g
}

func (g *rig) queue(commit string) string {
	g.t.Helper()
	id := NewID(g.now)
	r := Record{ID: id, Commit: commit, Version: oldV, PreviousVersion: oldV, RequestedBy: "seat",
		Target: Target{Root: g.root, Unit: "cogos-kernel.service", HealthURL: "http://127.0.0.1:1/health"}}
	if commit != "" {
		r.Version = VersionFor(commit)
	}
	if _, err := g.store.Queue(r, g.now, nil); err != nil {
		g.t.Fatal(err)
	}
	return id
}

func (g *rig) run(commit string) *Record {
	g.t.Helper()
	id := g.queue(commit)
	if _, err := g.up.Run(context.Background(), id); err != nil {
		g.t.Fatal(err)
	}
	// What a caller that reconnects reads, not what Run returned.
	r, err := g.store.Read(id, g.now)
	if err != nil {
		g.t.Fatal(err)
	}
	if !r.State.Terminal() || r.ForDuet == "" || r.FinishedAt == nil {
		g.t.Fatalf("the run left no result: %+v", r)
	}
	if last := g.events[len(g.events)-1]; last.State != r.State {
		g.t.Errorf("the last event is %s, the result %s", last.State, r.State)
	}
	return r
}

func (g *rig) untouched(r *Record, want State) {
	g.t.Helper()
	if r.State != want {
		g.t.Fatalf("state = %s (%s), want %s", r.State, r.ForDuet, want)
	}
	if g.current() != oldV || g.running != oldV || len(g.restarts) != 0 {
		g.t.Errorf("something changed: link %s, running %s, restarts %v", g.current(), g.running, g.restarts)
	}
}

func TestRun_PutsAReviewedBuildLive(t *testing.T) {
	g := newRig(t)
	r := g.run(newCommit)
	if r.State != StateLive || g.current() != newV || g.running != newV || len(g.restarts) != 1 {
		t.Fatalf("%s %q: link %s, running %s, restarts %v", r.State, r.ForDuet, g.current(), g.running, g.restarts)
	}
	if g.review.live != oldCommit {
		t.Errorf("reviewed against %q, want the live build's full commit", g.review.live)
	}
	if len(g.checkout.checked) != 1 || g.checkout.checked[0].PR != 7 {
		t.Errorf("the content check saw %v", g.checkout.checked)
	}
	if len(r.Merges) != 1 || r.Merges[0].PR != 7 {
		t.Errorf("merges = %v", r.Merges)
	}
	if b, _ := os.ReadFile(filepath.Join(g.root, oldV, "cogos")); string(b) != "old kernel" {
		t.Error("the previous build was not kept")
	}
	ents, _ := os.ReadDir(g.root)
	if len(ents) != 4 { // both builds, the link and the records
		t.Errorf("left behind: %v", ents)
	}
	if len(g.events) != 2 || g.events[0].State != StateRestarting {
		t.Errorf("events = %v", g.events)
	}
}

// The kernel has taken 104 seconds to answer on a good day. A slow good build
// must not be rolled back, which has happened with a 60 second window.
func TestRun_WaitsForASlowStart(t *testing.T) {
	g := newRig(t)
	g.boot = 4 * time.Minute
	if r := g.run(newCommit); r.State != StateLive {
		t.Fatalf("%s: %s", r.State, r.ForDuet)
	}
}

func TestRun_RollsBackAnUnhealthyBuild(t *testing.T) {
	for how, why := range map[string]string{
		"silent": "does not answer", "crashes": "stopped right after starting", "loops": "keeps restarting", "activating": "systemd says that it is activating",
		"status": "nucleus_missing", "version": "gccccccc", "workspace": "another workspace", "index": "search index",
	} {
		t.Run(how, func(t *testing.T) {
			g := newRig(t)
			g.sick[newV] = how
			r := g.run(newCommit)
			if r.State != StateRolledBack || !strings.Contains(r.ForDuet, why) {
				t.Fatalf("%s: %s", r.State, r.ForDuet)
			}
			if g.current() != oldV || g.running != oldV {
				t.Errorf("link %s, running %s; want the old build", g.current(), g.running)
			}
			if got := strings.Join(g.restarts, " "); got != newV+" "+oldV {
				t.Errorf("restarts = %s", got)
			}
		})
	}
}

func TestRun_SaysWhenTheRollbackFailsToo(t *testing.T) {
	g := newRig(t)
	g.sick[newV] = "silent"
	g.onRestart = func() {
		if g.current() == oldV {
			g.sick[oldV] = "silent"
		}
	}
	r := g.run(newCommit)
	if r.State != StateRollbackFailed || !strings.Contains(r.ForDuet, "needs a person") || g.current() != oldV {
		t.Fatalf("%s: %s (link %s)", r.State, r.ForDuet, g.current())
	}
}

// The updater itself failing after the swap must not leave the new build
// linked without anybody having seen it healthy.
func TestRun_RollsBackWhenTheUpdaterPanics(t *testing.T) {
	g := newRig(t)
	first := true
	g.onRestart = func() {
		if first {
			first = false
			panic("boom")
		}
	}
	if r := g.run(newCommit); r.State != StateRolledBack || g.current() != oldV {
		t.Fatalf("%s: %s (link %s)", r.State, r.ForDuet, g.current())
	}
}

func TestRun_RefusesWhatWasNotReviewed(t *testing.T) {
	g := newRig(t)
	g.review.err = refuse("PR 9 has no approval from the review gate on its last commit")
	r := g.run(newCommit)
	g.untouched(r, StateRefused)
	if len(g.built) != 0 {
		t.Errorf("it was built: %v", g.built)
	}
	if !strings.Contains(r.ForDuet, "PR 9") {
		t.Errorf("the reason is missing: %s", r.ForDuet)
	}
}

// What the sources show refuses the run, before anything is built.
func TestRun_RefusesWhatTheSourcesShow(t *testing.T) {
	g := newRig(t)
	g.checkout.err = refuse("PR 9 adds a //go:linkname directive to x.go, so its record does not count here")
	r := g.run(newCommit)
	g.untouched(r, StateRefused)
	if len(g.built) != 0 || !strings.Contains(r.ForDuet, "PR 9 adds a //go:linkname") {
		t.Errorf("built %v: %s", g.built, r.ForDuet)
	}
	// A build that goes on past the check's refusal is not put in place.
	g = newRig(t)
	g.checkout.err = refuse("PR 9 adds a //go:linkname directive to x.go, so its record does not count here")
	g.deafToCheck = true
	r = g.run(newCommit)
	g.untouched(r, StateRefused)
	if _, err := os.Lstat(filepath.Join(g.root, r.Version)); len(g.built) != 1 || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("built %v, and in place: %v", g.built, err)
	}
	// One build has one check: a second, whatever it says, puts nothing in
	// place, and a refusal before it stands.
	g = newRig(t)
	g.checkAgain = func() {}
	r = g.run(newCommit)
	g.untouched(r, StateRefused)
	if _, err := os.Lstat(filepath.Join(g.root, r.Version)); !errors.Is(err, os.ErrNotExist) || !strings.Contains(r.ForDuet, "checked more than once") {
		t.Errorf("checked twice: in place: %v: %s", err, r.ForDuet)
	}
	g = newRig(t)
	g.checkout.err = refuse("PR 9 adds a //go:linkname directive to x.go, so its record does not count here")
	g.checkAgain = func() { g.checkout.err = nil }
	r = g.run(newCommit)
	g.untouched(r, StateRefused)
	if _, err := os.Lstat(filepath.Join(g.root, r.Version)); !errors.Is(err, os.ErrNotExist) || !strings.Contains(r.ForDuet, "PR 9 adds a //go:linkname") {
		t.Errorf("refused, then passed: in place: %v: %s", err, r.ForDuet)
	}
	// A live build that the history of the sources does not hold is refused
	// before the review is asked.
	g = newRig(t)
	g.checkout.notLive = true
	r = g.run(newCommit)
	g.untouched(r, StateRefused)
	if g.review.live != "" || !strings.Contains(r.ForDuet, "is not in the history") {
		t.Errorf("reviewed against %q: %s", g.review.live, r.ForDuet)
	}
	// A build that never checked its sources is not used.
	g = newRig(t)
	g.unchecked = true
	r = g.run(newCommit)
	g.untouched(r, StateRefused)
	if !strings.Contains(r.ForDuet, "did not hand over its sources") {
		t.Errorf("unchecked: %s", r.ForDuet)
	}
	if _, err := os.Lstat(filepath.Join(g.root, r.Version)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the unchecked build was put in place: %v", err)
	}
}

func TestRun_AFailedBuildChangesNothing(t *testing.T) {
	g := newRig(t)
	for _, d := range []string{".source-1", ".building-1"} { // of an updater that died
		if err := os.MkdirAll(filepath.Join(g.root, d, "x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	g.buildErr = errors.New("the compiler stopped")
	g.untouched(g.run(newCommit), StateBuildFailed)
	if ents, _ := os.ReadDir(g.root); len(ents) != 3 {
		t.Errorf("left behind: %v", ents)
	}
}

func TestRun_NeverUsesABuildThatWasThereAlready(t *testing.T) {
	g := newRig(t)
	g.install(newV, "planted")
	g.install(newV+".replaced-"+NewID(g.now.Add(-time.Hour)), "moved aside earlier")
	g.install(newV+".replaced-by-hand", "not ours")
	if r := g.run(newCommit); r.State != StateLive {
		t.Fatalf("%s: %s", r.State, r.ForDuet)
	}
	if b, _ := os.ReadFile(filepath.Join(g.root, newV, "cogos")); string(b) != "built from "+newCommit {
		t.Errorf("live build is %q", b)
	}
	if got, _ := filepath.Glob(filepath.Join(g.root, newV+".replaced-*")); len(got) != 2 {
		t.Errorf("want the build that was there and the one that is not ours: %v", got)
	}
}

func TestRun_WaitsForAgents(t *testing.T) {
	t.Run("busy to the end", func(t *testing.T) {
		g := newRig(t)
		g.turns = func() *int { return num(1) }
		g.untouched(g.run(newCommit), StateBusy)
	})
	t.Run("a kernel that does not say is not idle", func(t *testing.T) {
		g := newRig(t)
		g.turns = func() *int { return nil }
		g.untouched(g.run(newCommit), StateBusy)
	})
	t.Run("busy, then idle", func(t *testing.T) {
		g := newRig(t)
		quiet := g.now.Add(5 * time.Minute)
		g.turns = func() *int {
			if g.now.Before(quiet) {
				return num(2)
			}
			return num(0)
		}
		g.onRestart = func() {
			if g.now.Before(quiet) {
				t.Error("restarted while an agent worked")
			}
		}
		if r := g.run(newCommit); r.State != StateLive {
			t.Fatalf("%s: %s", r.State, r.ForDuet)
		}
	})
}

// Somebody deploying by hand while this waits must not be undone.
func TestRun_StopsWhenTheLiveBuildChangedMeanwhile(t *testing.T) {
	g := newRig(t)
	other := "dev-main-gddddddd"
	g.install(other, "by hand")
	g.turns = func() *int {
		_ = os.Remove(filepath.Join(g.root, "current"))
		_ = os.Symlink(filepath.Join(g.root, other), filepath.Join(g.root, "current"))
		return num(0)
	}
	r := g.run(newCommit)
	if r.State != StateFailed || g.current() != other || len(g.restarts) != 0 {
		t.Fatalf("%s: %s (link %s, restarts %v)", r.State, r.ForDuet, g.current(), g.restarts)
	}
}

func TestRun_SystemdRefusesTheRestart(t *testing.T) {
	g := newRig(t)
	g.restartErr = errors.New("no")
	g.untouched(g.run(newCommit), StateFailed)
}

// systemd can report a failed restart when the old kernel is gone already.
func TestRun_RestartFailsHalfway(t *testing.T) {
	g := newRig(t)
	g.restartLate = errors.New("start failed")
	g.sick[newV] = "crashes"
	if r := g.run(newCommit); r.State != StateRolledBack || g.current() != oldV || g.running != oldV {
		t.Fatalf("%s: %s (link %s, running %s)", r.State, r.ForDuet, g.current(), g.running)
	}
}

// The old kernel answering healthy all along is not a restart.
func TestRun_NothingRestarted(t *testing.T) {
	g := newRig(t)
	g.deaf = true
	if r := g.run(""); r.State != StateFailed || !strings.Contains(r.ForDuet, "did not restart") {
		t.Fatalf("%s: %s", r.State, r.ForDuet)
	}
}

func TestRun_StartsOnlyFromAHealthyKernel(t *testing.T) {
	for _, how := range []string{"silent", "status", "version"} {
		g := newRig(t)
		g.sick[oldV] = how
		g.untouched(g.run(newCommit), StateFailed)
	}
}

// A live build that reports no index is no reason to roll its own restart, or
// a rollback to it, back.
func TestRun_IndexMissingBefore(t *testing.T) {
	g := newRig(t)
	g.sick[oldV] = "index"
	g.sick[newV] = "silent"
	if r := g.run(newCommit); r.State != StateRolledBack {
		t.Fatalf("%s: %s", r.State, r.ForDuet)
	}
}

// One good answer between bad ones is neither idle nor healthy.
func TestRun_NeedsAnswersInARow(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		g := newRig(t)
		n := 0
		g.turns = func() *int { n++; return num(n % 2) }
		g.untouched(g.run(newCommit), StateBusy)
	})
	t.Run("healthy", func(t *testing.T) {
		g := newRig(t)
		g.sick[newV] = "status"
		g.afterHealth = func() {
			if g.running == newV {
				if g.sick[newV] == "" {
					g.sick[newV] = "status"
				} else {
					g.sick[newV] = ""
				}
			}
		}
		if r := g.run(newCommit); r.State != StateRolledBack {
			t.Fatalf("%s: %s", r.State, r.ForDuet)
		}
	})
}

// A record whose fields do not follow from its commit is not carried out.
func TestRun_RecordDoesNotAddUp(t *testing.T) {
	for name, change := range map[string]func(*Record){
		"another build, no commit": func(r *Record) { r.Commit, r.Version = "", "evil" },
		"another version":          func(r *Record) { r.Version = "evil" },
		"a short commit":           func(r *Record) { r.Commit = "bbbbbbb" },
		"another installation":     func(r *Record) { r.Target.Root = "/elsewhere" },
		"an option for a unit":     func(r *Record) { r.Target.Unit = "--root=/x.service" },
		"no service":               func(r *Record) { r.Target.Unit = "default.target" },
		"health of another host":   func(r *Record) { r.Target.HealthURL = "http://127.0.0.1.example.com/health" },
		"health of another page":   func(r *Record) { r.Target.HealthURL = "http://127.0.0.1:1/x/health" },
	} {
		t.Run(name, func(t *testing.T) {
			g := newRig(t)
			g.install("evil", "planted")
			id := g.queue(newCommit)
			rec, err := g.store.load(id)
			if err != nil {
				t.Fatal(err)
			}
			change(rec)
			if err := g.store.write(rec); err != nil {
				t.Fatal(err)
			}
			got, err := g.up.Run(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			g.untouched(got, StateFailed)
			if !strings.Contains(got.ForDuet, "does not add up") || len(g.built) != 0 {
				t.Errorf("%s, built %v", got.ForDuet, g.built)
			}
		})
	}
}

func TestRun_NothingHappensWithoutALedgerEntry(t *testing.T) {
	g := newRig(t)
	g.evErr[StateRestarting] = errors.New("disk full")
	g.untouched(g.run(newCommit), StateFailed)
}

func TestRun_SameBuild(t *testing.T) {
	t.Run("healthy", func(t *testing.T) {
		g := newRig(t)
		r := g.run("")
		if r.State != StateLive || len(g.restarts) != 1 || len(g.built) != 0 || g.current() != oldV {
			t.Fatalf("%s: %s, restarts %v, built %v", r.State, r.ForDuet, g.restarts, g.built)
		}
	})
	t.Run("healthy on the second try", func(t *testing.T) {
		g := newRig(t)
		g.onRestart = func() {
			g.sick[oldV] = map[int]string{0: "silent"}[len(g.restarts)]
		}
		if r := g.run(""); r.State != StateLive || len(g.restarts) != 2 {
			t.Fatalf("%s: %s, restarts %v", r.State, r.ForDuet, g.restarts)
		}
	})
	t.Run("healthy on the second try, which systemd reports late", func(t *testing.T) {
		g := newRig(t)
		g.onRestart = func() {
			g.sick[oldV] = map[int]string{0: "silent"}[len(g.restarts)]
			g.restartLate = map[int]error{1: errors.New("exit status 1")}[len(g.restarts)]
		}
		if r := g.run(""); r.State != StateLive || len(g.restarts) != 2 {
			t.Fatalf("%s: %s, restarts %v", r.State, r.ForDuet, g.restarts)
		}
	})
	t.Run("never healthy", func(t *testing.T) {
		g := newRig(t)
		g.onRestart = func() { g.sick[oldV] = "silent" }
		if r := g.run(""); r.State != StateFailed || len(g.restarts) != 2 || !strings.Contains(r.ForDuet, "needs a person") {
			t.Fatalf("%s: %s, restarts %v", r.State, r.ForDuet, g.restarts)
		}
	})
}

func TestQueue_OneAtATime(t *testing.T) {
	g := newRig(t)
	first := g.queue(newCommit)
	again := func(want string) {
		t.Helper()
		id := NewID(g.now.Add(time.Second))
		r, err := g.store.Queue(Record{ID: id}, g.now, func() error { t.Error("a refused request got past the check"); return nil })
		if !errors.Is(err, ErrRunning) || r == nil || r.ID != first {
			t.Fatalf("%s: a second restart was taken: %v, %v", want, r, err)
		}
	}
	again("queued, its updater not up yet")

	// While the updater is at work, at every stage that waits.
	seen := 0
	g.afterHealth = func() {
		if seen++; seen == 1 || seen == 4 || seen == 9 { // checking, waiting, coming up
			again("running")
			if r, err := g.store.Read("", g.now); err != nil || r.State.Terminal() {
				t.Errorf("a running restart reads as %v, %v", r, err)
			}
			if seen > 1 {
				return
			}
			if _, err := g.up.Run(context.Background(), first); err == nil {
				t.Error("a second updater ran the same restart")
			}
		}
	}
	if _, err := g.up.Run(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	g.afterHealth = nil
	if seen < 9 {
		t.Fatalf("only %d looks at a running restart", seen)
	}
	if len(g.restarts) != 1 {
		t.Errorf("restarts = %v", g.restarts)
	}
	if _, err := g.up.Run(context.Background(), first); err == nil {
		t.Error("a finished restart ran again")
	}
	g.now = g.now.Add(restartGap)
	id := NewID(g.now)
	if _, err := g.store.Queue(Record{ID: id}, g.now, nil); err != nil {
		t.Errorf("a finished restart blocks the next: %v", err)
	}
}

// Restarts keep their distance, whoever asks for them.
func TestQueue_RestartsKeepTheirDistance(t *testing.T) {
	g := newRig(t)
	ask := func(commit string) error {
		err := g.store.MayStart(commit, g.now)
		if _, qerr := g.store.Queue(Record{ID: NewID(g.now), Commit: commit}, g.now, func() error { return errors.New("asked") }); (err == nil) != (qerr.Error() == "asked") {
			t.Errorf("MayStart says %v, Queue %v", err, qerr)
		}
		return err
	}
	g.review.err = refuse("no")
	g.untouched(g.run(newCommit), StateRefused)
	g.now = g.now.Add(time.Second)
	if err := ask(""); err != nil {
		t.Errorf("a run that restarted nothing holds the next one up: %v", err)
	}
	g.review.err = nil
	if r := g.run(""); r.State != StateLive {
		t.Fatal(r.ForDuet)
	}
	g.now = g.now.Add(restartGap - time.Second)
	var ref *Refusal
	if err := ask(""); !errors.As(err, &ref) || !ref.Later {
		t.Errorf("a second restart right after: %v", err)
	}
	g.now = g.now.Add(2 * time.Second)
	if err := ask(newCommit); err != nil {
		t.Errorf("after the gap: %v", err)
	}
}

func TestQueue_ARolledBackCommitIsNotTakenAgain(t *testing.T) {
	g := newRig(t)
	g.sick[newV] = "silent"
	if r := g.run(newCommit); r.State != StateRolledBack {
		t.Fatal(r.ForDuet)
	}
	g.now = g.now.Add(24 * time.Hour)
	var ref *Refusal
	if err := g.store.MayStart(newCommit, g.now); !errors.As(err, &ref) || ref.Later || !strings.Contains(ref.Msg, "did not come up healthy") {
		t.Errorf("again: %v", err)
	}
	for _, c := range []string{"", oldCommit} {
		if err := g.store.MayStart(c, g.now); err != nil {
			t.Errorf("%q: %v", c, err)
		}
	}
}

// An updater that died in the middle counts as a restart.
func TestQueue_AfterAnUpdaterDiedRestarting(t *testing.T) {
	g := newRig(t)
	id := g.queue(newCommit)
	rec, _ := g.store.load(id)
	rec.State, rec.Steps = StateChecking, []Step{{At: g.now, State: StateChecking}}
	if err := g.store.write(rec); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(time.Minute)
	if err := g.store.MayStart("", g.now); err == nil {
		t.Error("a restart was taken a minute later")
	}
	g.now = g.now.Add(restartGap)
	if err := g.store.MayStart("", g.now); err != nil {
		t.Error(err)
	}
	if err := g.store.MayStart(newCommit, g.now); err == nil {
		t.Error("the commit was taken again")
	}
}

// Ids sort by time within a second too, and a record from the future is told,
// not mistaken for a running restart.
func TestQueue_Order(t *testing.T) {
	g := newRig(t)
	g.review.err = refuse("no")
	for i := 0; i < 5; i++ {
		g.untouched(g.run(newCommit), StateRefused)
		g.now = g.now.Add(time.Millisecond)
	}
	g.now = g.now.Add(-time.Hour)
	_, err := g.store.Queue(Record{ID: NewID(g.now)}, g.now, nil)
	var ref *Refusal
	if !errors.As(err, &ref) || !strings.Contains(ref.Msg, "clock") {
		t.Errorf("after the clock went back: %v", err)
	}
	r, err := g.store.newest()
	if err != nil {
		t.Fatal(err)
	}
	r.State = StateQueued
	if err := g.store.write(r); err != nil {
		t.Fatal(err)
	}
	if a, err := g.store.Active(g.now); a != nil || err != nil {
		t.Errorf("active = %v, %v", a, err)
	}
}

func TestQueue_ARefusedCheckQueuesNothing(t *testing.T) {
	g := newRig(t)
	id := NewID(g.now)
	no := errors.New("no")
	if _, err := g.store.Queue(Record{ID: id}, g.now, func() error { return no }); !errors.Is(err, no) {
		t.Fatal(err)
	}
	if _, err := g.store.Read("", g.now); !errors.Is(err, ErrNoRecord) {
		t.Fatalf("something was queued: %v", err)
	}
}

// An updater that died leaves a result that says so, and blocks nothing.
func TestRead_Interrupted(t *testing.T) {
	g := newRig(t)
	id := g.queue(newCommit)
	if r, _ := g.store.Read(id, g.now); r.State != StateQueued {
		t.Fatalf("state = %s", r.State)
	}
	g.now = g.now.Add(2 * time.Minute)
	r, err := g.store.Read(id, g.now)
	if err != nil || r.State != StateInterrupted || !strings.Contains(r.ForDuet, "queued") {
		t.Fatalf("%+v, %v", r, err)
	}
	if a, err := g.store.Active(g.now); a != nil || err != nil {
		t.Errorf("active = %v, %v", a, err)
	}
	// It must not come alive much later either.
	if r, err := g.up.Run(context.Background(), id); err != nil || r.State != StateFailed || len(g.restarts) != 0 {
		t.Errorf("a stale request ran: %+v, %v", r, err)
	}
}

// A dead run stays interrupted while the updater of a later one is at work.
func TestRead_InterruptedWhileAnotherRuns(t *testing.T) {
	g := newRig(t)
	dead := g.queue(newCommit)
	g.now = g.now.Add(2 * time.Minute)
	next, seen := g.queue(newCommit), 0
	g.afterHealth = func() {
		seen++
		if r, err := g.store.Read(dead, g.now); err != nil || r.State != StateInterrupted {
			t.Errorf("the dead run: %+v, %v", r, err)
		}
		if r, err := g.store.Read(next, g.now); err != nil || r.State == StateInterrupted {
			t.Errorf("the run at work: %+v, %v", r, err)
		}
	}
	if r, err := g.up.Run(context.Background(), next); err != nil || r.State != StateLive || seen == 0 {
		t.Fatalf("%+v, %v, looked %d times", r, err, seen)
	}
}

// Someone puts the same commit live by hand while the run builds it. The live
// build's directory stays as it is.
func TestRun_DeployedByHandMeanwhile(t *testing.T) {
	g := newRig(t)
	g.onBuild = func() {
		g.install(newV, "by hand")
		link := filepath.Join(g.root, "current")
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(g.root, newV), link); err != nil {
			t.Fatal(err)
		}
	}
	if r := g.run(newCommit); r.State != StateBuildFailed || len(g.restarts) != 0 {
		t.Errorf("%s: %s", r.State, r.ForDuet)
	}
	if b, _ := os.ReadFile(filepath.Join(g.root, newV, "cogos")); string(b) != "by hand" {
		t.Errorf("the live build is now %q", b)
	}
}

func TestWithin(t *testing.T) {
	no := errors.New("no")
	if err := Within(time.Minute, func() error { return no }); err != no {
		t.Errorf("= %v", err)
	}
	if err := Within(time.Minute, func() error { panic("no") }); err == nil {
		t.Error("a panic was taken for done")
	}
	stop := make(chan struct{})
	defer close(stop)
	if err := Within(time.Millisecond, func() error { <-stop; return nil }); err == nil {
		t.Error("a call that hangs was taken for done")
	}
}

func TestDrop(t *testing.T) {
	g := newRig(t)
	id := g.queue(newCommit)
	if !g.store.Drop(id, g.now, "it could not be started") {
		t.Fatal("not dropped")
	}
	if r, err := g.store.Read(id, g.now); err != nil || r.State != StateFailed || r.ForDuet != "it could not be started" {
		t.Fatalf("%+v, %v", r, err)
	}
	if a, _ := g.store.Active(g.now); a != nil {
		t.Error("a dropped run still blocks")
	}
	// One that ended is left as it is.
	g.now = g.now.Add(time.Second)
	r := g.run(newCommit)
	if g.store.Drop(r.ID, g.now, "no") {
		t.Error("a finished run was dropped")
	}
	if again, _ := g.store.Read(r.ID, g.now); again.State != StateLive {
		t.Errorf("a finished run was changed: %+v", again)
	}
}

func TestStore_IDsAreNotPaths(t *testing.T) {
	s := NewStore(t.TempDir())
	for _, id := range []string{"../../etc/passwd", "20261225t120000-0000000g", "x", "20261225t120000-00000000/.."} {
		if _, err := s.Read(id, time.Now()); !errors.Is(err, ErrNoRecord) {
			t.Errorf("%q: %v", id, err)
		}
	}
}

func TestLockIsHeldForTheWholeRun(t *testing.T) {
	g := newRig(t)
	held := 0
	g.onRestart = func() {
		if _, err := filelock.Acquire(filepath.Join(g.store.dir, lockName), 0); errors.Is(err, filelock.ErrLockTimeout) {
			held++
		}
	}
	g.sick[newV] = "silent"
	g.run(newCommit)
	if held != 2 {
		t.Errorf("the lock was held at %d of 2 restarts", held)
	}
}

func TestCommitOfVersion(t *testing.T) {
	for v, want := range map[string]string{
		"dev-main-g5b23e01": "5b23e01", "v0.16.35-22-g5d844fb": "5d844fb",
		"v0.17.0": "", "dev-main-g5b23e01-dirty": "", "dev": "", "": "", "../x-g5b23e01": "", "dev main-g5b23e01": "",
	} {
		if got, ok := CommitOfVersion(v); got != want || ok != (want != "") {
			t.Errorf("%q = %q, %v", v, got, ok)
		}
	}
}
