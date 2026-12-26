package kernelrestart

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/myrgic/cogos/pkg/filelock"
)

// Health is what the updater reads from the kernel's /health.
type Health struct {
	Status       string
	Version      string
	Workspace    string
	TurnsRunning *int // nil when the kernel does not say
	IndexBroken  bool // built for full-text search, but without it
}

// UnitInfo is what systemd says of the kernel's unit.
type UnitInfo struct {
	InvocationID string // new with every start
	ActiveState  string
	MainPID      int
}

// Reviewer decides whether a commit may go live (GitHub in production).
type Reviewer interface {
	Verify(ctx context.Context, live, target string) ([]Merge, error)
}

// System is the machine a run works on (Host in production).
type System interface {
	Health(ctx context.Context) (Health, error)
	Unit(ctx context.Context) (UnitInfo, error)
	// Restart starts the unit again, also when systemd gave up on it. An error
	// means that systemd did not take the order.
	Restart(ctx context.Context) error
	// Build puts a build of commit that calls itself version at dir/cogos, and
	// has run it once to see that it says so. dir exists and is empty. It hands
	// the fetched sources to check first, and builds only if check lets it.
	Build(ctx context.Context, commit, version, dir string, check SourceCheck) error
}

// Timing is how long a run waits. The kernel needs one to two minutes to
// answer after a start, so HealthWindow has to stay well above that: a window
// that is too short rolls a good build back.
type Timing struct {
	Verify, Build        time.Duration
	IdleWindow, IdlePoll time.Duration
	HealthWindow         time.Duration
	HealthPoll           time.Duration
	Streak               int // answers in a row that count as idle, or as healthy
}

// DefaultTiming is the production timing.
var DefaultTiming = Timing{
	Verify: 5 * time.Minute, Build: 20 * time.Minute,
	IdleWindow: 15 * time.Minute, IdlePoll: 5 * time.Second,
	HealthWindow: 6 * time.Minute, HealthPoll: 3 * time.Second,
	Streak: 3,
}

// Updater carries out one queued run.
type Updater struct {
	Root   string // the installation that this updater's own program is in
	Store  *Store
	Review Reviewer
	System System
	Timing Timing
	Now    func() time.Time
	Sleep  func(context.Context, time.Duration)
	// Event records a change of state outside the run record (the ledger).
	// It is called when the restart is about to happen, where an error stops
	// the run, and once at the end, where it is only noted.
	Event func(Record) error
}

// Run carries out the queued run id and returns its finished record. It returns
// an error only when it could not start or could not keep the record.
func (u *Updater) Run(ctx context.Context, id string) (*Record, error) {
	l, err := u.Store.lock(startWait)
	if errors.Is(err, filelock.ErrLockTimeout) {
		return nil, ErrRunning
	}
	if err != nil {
		return nil, err
	}
	defer l.Release()
	rec, err := u.Store.load(id)
	if err != nil {
		return nil, err
	}
	newest, err := u.Store.newest()
	if err != nil {
		return nil, err
	}
	if rec.State != StateQueued || newest.ID != id {
		return nil, fmt.Errorf("restart %s is not waiting to run", id)
	}
	r := &run{Updater: u, rec: rec}
	if u.Now().Sub(rec.RequestedAt) > queuedGrace {
		return r.finish(StateFailed, "The restart started too late after it was asked for, so nothing was changed.")
	}
	// The record is a file. Its versions have to follow from its commit, its
	// installation has to be this program's own, and precheck holds the
	// previous version against the live link.
	want := rec.PreviousVersion
	if rec.Commit != "" {
		want = VersionFor(rec.Commit)
	}
	if (rec.Commit != "" && !ValidCommit(rec.Commit)) || rec.Version != want || rec.Target.Root != u.Root || !rec.Target.valid() {
		return r.finish(StateFailed, "The request on record does not add up, so nothing was changed.")
	}
	return r.do(ctx)
}

type run struct {
	*Updater
	rec *Record
	// swapped is set while "current" may name a build not yet found healthy.
	swapped bool
	before  Health
}

func (r *run) do(ctx context.Context) (out *Record, err error) {
	defer func() {
		p := recover()
		if p == nil {
			return
		}
		if r.swapped {
			out, err = r.rollBack(ctx, fmt.Sprintf("the updater failed (%v)", p))
			return
		}
		out, err = r.finish(StateFailed, fmt.Sprintf("The restart stopped on an internal error (%v); the live build was not replaced.", p))
	}()

	if err := r.precheck(ctx); err != nil {
		return r.finish(StateFailed, "Nothing was changed: "+err.Error()+".")
	}
	if r.rec.Commit != "" {
		if done, err := r.prepare(ctx); done != nil || err != nil {
			return done, err
		}
	}
	if err := r.step(StateWaiting, "waiting until no agent is in the middle of a turn"); err != nil {
		return nil, err
	}
	if !r.waitIdle(ctx) {
		return r.finish(StateBusy, "Nothing was changed: agents kept working, so there was no quiet moment to restart. Try again later.")
	}
	if err := r.precheck(ctx); err != nil {
		return r.finish(StateFailed, "Nothing was changed: "+err.Error()+".")
	}
	if err := r.step(StateRestarting, "restarting on "+r.rec.Version); err != nil {
		return nil, err
	}
	if err := r.Event(*r.rec); err != nil {
		return r.finish(StateFailed, "Nothing was changed: the restart could not be written to the ledger first.")
	}
	return r.restart(ctx)
}

// precheck is the state of the machine that a run may start from, looked at
// first thing and again just before the restart.
func (r *run) precheck(ctx context.Context) error {
	live, err := filepath.EvalSymlinks(filepath.Join(r.rec.Target.Root, "current"))
	if err != nil {
		return errors.New("the link to the live build could not be read")
	}
	want, err := filepath.EvalSymlinks(r.dir(r.rec.PreviousVersion))
	if err != nil || live != want {
		return errors.New("the live build changed after this restart was asked for")
	}
	h, err := r.System.Health(ctx)
	if err != nil || h.Status != "ok" {
		return errors.New("the running kernel does not answer healthy, so it is no safe build to go back to")
	}
	if h.Version != r.rec.PreviousVersion {
		return errors.New("the running kernel is not the build that the link names")
	}
	r.before = h
	return nil
}

func (r *run) dir(version string) string { return filepath.Join(r.rec.Target.Root, version) }

// prepare verifies and builds the wanted commit. It returns a record only when
// the run ends here. The review is checked on the sources that are built, once
// they are fetched and before anything in them runs (VerifyCheckout).
func (r *run) prepare(ctx context.Context) (*Record, error) {
	if err := r.step(StateVerifying, "checking that every change in it was reviewed and tested"); err != nil {
		return nil, err
	}
	live, ok := CommitOfVersion(r.rec.PreviousVersion)
	if !ok {
		return r.finish(StateRefused, "Refused, and nothing was changed: the live build does not say which commit it is.")
	}
	var refused, stopped error
	check := func(ctx context.Context, co Checkout) error {
		vctx, cancel := context.WithTimeout(ctx, r.Timing.Verify)
		defer cancel()
		merges, err := VerifyCheckout(vctx, co, r.Review, live, r.rec.Commit)
		if err != nil {
			refused = err
			return err
		}
		r.rec.Merges = merges
		stopped = r.step(StateBuilding, fmt.Sprintf("building %s, %d reviewed merges ahead of the live build", r.rec.Version, len(merges)))
		return stopped
	}
	bctx, cancel := context.WithTimeout(ctx, r.Timing.Verify+r.Timing.Build)
	defer cancel()
	err := r.build(bctx, check)
	switch {
	case stopped != nil:
		return nil, stopped
	case refused != nil:
		return r.finish(StateRefused, "Refused, and nothing was changed: "+refused.Error()+".")
	case errors.Is(err, errNotHandedOver), errors.Is(err, errCheckedTwice):
		return r.finish(StateRefused, "Refused, and nothing was changed: "+err.Error()+".")
	case err != nil:
		return r.finish(StateBuildFailed, "The new build failed, and nothing was changed: "+err.Error()+".")
	}
	return nil, nil
}

// VerifyCheckout is the check of a commit's review on its fetched sources co:
// it names the live build by its full commit, found in co's history from short,
// has review verify every merge since, and checks what the merges that the
// review ledger vouches for change (Checkout.CheckMerges).
func VerifyCheckout(ctx context.Context, co Checkout, review Reviewer, short, target string) ([]Merge, error) {
	live, err := co.FullCommit(ctx, short)
	if err != nil {
		return nil, err
	}
	merges, err := review.Verify(ctx, live, target)
	if err != nil {
		return nil, err
	}
	return merges, co.CheckMerges(ctx, merges)
}

// errNotHandedOver is build's when System.Build never handed its sources to
// check: what it built is not put in place.
var errNotHandedOver = errors.New("the build did not hand over its sources to be checked")

// errCheckedTwice is build's when System.Build asked for its sources to be
// checked more than once: one build has one check, and what it built is not
// put in place.
var errCheckedTwice = errors.New("the build asked for its sources to be checked more than once")

// build makes the wanted build beside the live one. A build that is there
// already is moved aside, never used: only this run knows what it was made from.
func (r *run) build(ctx context.Context, check SourceCheck) error {
	dest := r.dir(r.rec.Version)
	if r.rec.Version == r.rec.PreviousVersion {
		return errors.New("it has the live build's name")
	}
	for _, pattern := range []string{".building-*", ".source-*"} { // of an updater that died
		left, _ := filepath.Glob(filepath.Join(r.rec.Target.Root, pattern))
		for _, p := range left {
			_ = os.RemoveAll(p)
		}
	}
	staging, err := os.MkdirTemp(r.rec.Target.Root, ".building-")
	if err != nil {
		return errors.New("the builds directory cannot be written")
	}
	defer os.RemoveAll(staging) // a no-op once it is renamed
	if err := os.Chmod(staging, 0o755); err != nil {
		return err
	}
	handed, checked := false, error(nil)
	err = r.System.Build(ctx, r.rec.Commit, r.rec.Version, staging, func(ctx context.Context, co Checkout) error {
		if handed {
			// What the first check found stands; a second one is
			// not asked.
			if checked == nil {
				checked = errCheckedTwice
			}
			return checked
		}
		handed = true
		checked = check(ctx, co)
		return checked
	})
	switch {
	case checked != nil:
		// Whatever Build made of the check's answer, what it built stays
		// in staging, which goes.
		return checked
	case err != nil:
		return err
	case !handed:
		return errNotHandedOver
	}
	if fi, err := os.Lstat(filepath.Join(staging, "cogos")); err != nil || !fi.Mode().IsRegular() {
		return errors.New("the build left no kernel")
	}
	live, err := filepath.EvalSymlinks(r.dir("current"))
	if there, terr := filepath.EvalSymlinks(dest); err != nil || (terr == nil && there == live) {
		return errors.New("the link to the live build moved during the build")
	}
	if _, err := os.Lstat(dest); err == nil {
		r.dropReplaced(dest)
		if err := os.Rename(dest, dest+".replaced-"+r.rec.ID); err != nil {
			return errors.New("an earlier copy of this build could not be moved aside")
		}
	}
	return os.Rename(staging, dest)
}

// dropReplaced removes the copies of this build that earlier runs moved aside,
// so that they do not pile up. The names are this package's own.
func (r *run) dropReplaced(dest string) {
	old, _ := filepath.Glob(dest + ".replaced-*")
	for _, p := range old {
		if ValidID(strings.TrimPrefix(p, dest+".replaced-")) {
			_ = os.RemoveAll(p)
		}
	}
}

func (r *run) waitIdle(ctx context.Context) bool {
	deadline := r.Now().Add(r.Timing.IdleWindow)
	for quiet := 0; ; r.Sleep(ctx, r.Timing.IdlePoll) {
		h, err := r.System.Health(ctx)
		if err == nil && h.TurnsRunning != nil && *h.TurnsRunning == 0 {
			if quiet++; quiet >= r.Timing.Streak {
				return true
			}
		} else {
			quiet = 0
		}
		if ctx.Err() != nil || !r.Now().Before(deadline) {
			return false
		}
	}
}

// restart swaps, restarts and checks, and puts the old build back if it must.
func (r *run) restart(ctx context.Context) (*Record, error) {
	same := r.rec.Version == r.rec.PreviousVersion
	was, err := r.System.Unit(ctx)
	if err != nil || was.InvocationID == "" || was.ActiveState != "active" {
		return r.finish(StateFailed, "Nothing was changed: systemd does not say that the kernel is up.")
	}
	if !same {
		r.swapped = true
		if err := r.point(r.rec.Version); err != nil {
			r.swapped = false
			return r.finish(StateFailed, "Nothing was restarted: the link to the live build could not be moved.")
		}
	}
	down := r.Now()
	r.rec.Restarted = true
	if err := r.System.Restart(ctx); err != nil && r.untouched(ctx, was) {
		r.rec.Restarted = false
		if !same {
			if err := r.point(r.rec.PreviousVersion); err != nil {
				return r.finish(StateFailed, "The kernel was not restarted, but the link to the live build could not be moved back: the next start would run "+r.rec.Version+".")
			}
			r.swapped = false
		}
		return r.finish(StateFailed, "Nothing was restarted: systemd refused, and the old build still runs.")
	}
	r.note(StateChecking, "waiting for "+r.rec.Version+" to answer healthy")
	why := r.awaitHealthy(ctx, r.rec.Version, was.InvocationID)
	if why == "" {
		r.swapped = false
		what := "The kernel restarted on the same build, " + r.rec.Version
		if !same {
			what = fmt.Sprintf("The kernel now runs %s, with %d reviewed merges, up from %s", r.rec.Version, len(r.rec.Merges), r.rec.PreviousVersion)
		}
		return r.finish(StateLive, fmt.Sprintf("%s. It was healthy again after about %d seconds.", what, int(r.Now().Sub(down).Seconds())))
	}
	if !same {
		return r.rollBack(ctx, why)
	}
	r.note(StateRestarting, "not healthy ("+why+"), restarting once more")
	if now, err := r.System.Unit(ctx); err == nil && now.InvocationID != "" {
		was = now
	}
	_ = r.System.Restart(ctx) // what counts is whether it answers
	if again := r.awaitHealthy(ctx, r.rec.Version, was.InvocationID); again != "" {
		return r.finish(StateFailed, "The kernel was restarted twice on the same build and is not healthy ("+firstOf(again, why)+"). It needs a person to look.")
	}
	return r.finish(StateLive, "The kernel restarted on the same build, "+r.rec.Version+", and was healthy on the second try.")
}

// rollBack puts the previous build back after the new one failed because of why.
func (r *run) rollBack(ctx context.Context, why string) (*Record, error) {
	r.note(StateRestarting, "not healthy ("+why+"), going back to "+r.rec.PreviousVersion)
	was, _ := r.System.Unit(ctx)
	if err := r.point(r.rec.PreviousVersion); err != nil {
		return r.finish(StateRollbackFailed, "The new build was not healthy ("+why+") and the link could not be moved back to "+r.rec.PreviousVersion+". It needs a person to look.")
	}
	r.swapped = false
	_ = r.System.Restart(ctx) // what counts is whether the old build answers
	if again := r.awaitHealthy(ctx, r.rec.PreviousVersion, was.InvocationID); again != "" {
		return r.finish(StateRollbackFailed, "The new build was not healthy ("+why+"), and after going back "+r.rec.PreviousVersion+" is not healthy either ("+again+"). It needs a person to look.")
	}
	return r.finish(StateRolledBack, "The new build "+r.rec.Version+" was not healthy ("+why+"), so "+r.rec.PreviousVersion+" was put back and is healthy.")
}

// untouched reports whether the kernel that ran before is still running.
func (r *run) untouched(ctx context.Context, was UnitInfo) bool {
	if now, err := r.System.Unit(ctx); err == nil {
		return now.InvocationID == was.InvocationID && now.ActiveState == "active"
	}
	h, err := r.System.Health(ctx)
	return err == nil && h.Status == "ok" && h.Version == r.rec.PreviousVersion
}

// awaitHealthy waits for version to answer healthy from one start of the unit,
// a different one than old, several times in a row. It returns "" or why not.
func (r *run) awaitHealthy(ctx context.Context, version, old string) string {
	deadline := r.Now().Add(r.Timing.HealthWindow)
	why, start, streak := "", "", 0
	for ; ; r.Sleep(ctx, r.Timing.HealthPoll) {
		unit, uerr := r.System.Unit(ctx)
		if uerr == nil && unit.ActiveState == "failed" {
			return "it stopped right after starting"
		}
		h, herr := r.System.Health(ctx)
		switch {
		case uerr != nil:
			why = "systemd does not answer for it"
		case herr != nil:
			why = "it does not answer"
		case unit.InvocationID == "" || unit.InvocationID == old:
			why = "it did not restart"
		case unit.ActiveState != "active":
			why = "systemd says that it is " + clip(unit.ActiveState, 40)
		case h.Version != version:
			why = "the version that answers is " + clip(h.Version, 40)
		case h.Status != "ok":
			why = "its health is " + clip(h.Status, 40)
		case h.Workspace != r.before.Workspace:
			why = "it opened another workspace"
		case h.IndexBroken && !r.before.IndexBroken:
			why = "it was built without its search index"
		case unit.InvocationID != start:
			why, start, streak = "it keeps restarting", unit.InvocationID, 1
			goto next
		default:
			if streak++; streak >= r.Timing.Streak {
				return ""
			}
			goto next
		}
		start, streak = "", 0
	next:
		if ctx.Err() != nil || !r.Now().Before(deadline) {
			return firstOf(why, "it did not stay healthy")
		}
	}
}

// point moves "current" to a build in one rename, so that it always names one.
func (r *run) point(version string) error {
	root := r.rec.Target.Root
	tmp := filepath.Join(root, ".current-"+r.rec.ID)
	_ = os.Remove(tmp)
	if err := os.Symlink(r.dir(version), tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(root, "current")); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (r *run) step(s State, note string) error {
	r.rec.State = s
	if len(r.rec.Steps) < maxSteps {
		r.rec.Steps = append(r.rec.Steps, Step{At: r.Now().UTC(), State: s, Note: note})
	}
	return r.Store.write(r.rec)
}

// note is step once the kernel is being restarted: a record that cannot be
// written must not stop the rollback.
func (r *run) note(s State, note string) { _ = r.step(s, note) }

func (r *run) finish(s State, sentence string) (*Record, error) {
	now := r.Now().UTC()
	r.rec.FinishedAt = &now
	r.rec.ForDuet = sentence
	err := r.step(s, sentence)
	if eerr := r.Event(*r.rec); eerr != nil && err == nil {
		err = r.step(s, "this result is not in the ledger")
	}
	return r.rec, err
}

// Within runs f and gives up on it after d. Whoever can write to the workspace
// can make a write to the ledger hang, and a run must not hang with it. The write
// may still land later: an entry then stands for a run that was not carried out.
func Within(d time.Duration, f func() error) error {
	done := make(chan error, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- fmt.Errorf("it failed (%v)", p)
			}
		}()
		done <- f()
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		return errors.New("it took too long")
	}
}

func firstOf(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// clip keeps s short and on one line.
func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
