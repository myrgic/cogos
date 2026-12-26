package kernelrestart

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/myrgic/cogos/pkg/filelock"
)

// State is where a run is. The states after StateChecking are terminal.
type State string

const (
	StateQueued     State = "queued"
	StateVerifying  State = "verifying"
	StateBuilding   State = "building"
	StateWaiting    State = "waiting"
	StateRestarting State = "restarting"
	StateChecking   State = "checking"

	StateLive           State = "live"            // the wanted build runs and is healthy
	StateRefused        State = "refused"         // not proven reviewed; nothing changed
	StateBuildFailed    State = "build_failed"    // nothing changed
	StateBusy           State = "busy"            // agents kept working; nothing changed
	StateRolledBack     State = "rolled_back"     // unhealthy; the old build runs again
	StateRollbackFailed State = "rollback_failed" // neither build came up healthy
	StateFailed         State = "failed"          // something else went wrong
	StateInterrupted    State = "interrupted"     // the updater died; read, never written
)

// Terminal reports whether a run in s is over.
func (s State) Terminal() bool {
	switch s {
	case StateQueued, StateVerifying, StateBuilding, StateWaiting, StateRestarting, StateChecking:
		return false
	}
	return true
}

// Step is one line of a run's history.
type Step struct {
	At    time.Time `json:"at"`
	State State     `json:"state"`
	Note  string    `json:"note"`
}

// Merge is one reviewed merge a run puts live.
type Merge struct {
	PR     int    `json:"pr"`
	Commit string `json:"commit"`
	// Ledger is set when the review ledger's record is what proves it
	// reviewed; the build then checks what it changes (Checkout.CheckMerges).
	Ledger bool `json:"ledger,omitempty"`
}

// Record is one run: what was asked, and what came of it.
type Record struct {
	ID              string     `json:"id"`
	State           State      `json:"state"`
	Commit          string     `json:"commit,omitempty"` // full sha; empty restarts the live build
	Version         string     `json:"version"`          // the version the kernel must report when healthy
	PreviousVersion string     `json:"previous_version"` // live when it was asked, and the rollback
	RequestedBy     string     `json:"requested_by"`
	RequestedAt     time.Time  `json:"requested_at"`
	FinishedAt      *time.Time `json:"finished_at,omitempty"`
	Merges          []Merge    `json:"merges,omitempty"`
	Steps           []Step     `json:"steps,omitempty"`
	ForDuet         string     `json:"for_duet,omitempty"`  // the result in one sentence, once it is over
	Restarted       bool       `json:"restarted,omitempty"` // the kernel went down for this run

	Target Target `json:"target"`
}

// Target is the installation a run works on, as the kernel found itself.
type Target struct {
	Root      string `json:"root"`       // holds one directory per build, and the "current" link
	Unit      string `json:"unit"`       // the systemd user unit
	HealthURL string `json:"health_url"` // loopback
}

var (
	unitRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9@._:\\-]*\.service$`)
	healthRE = regexp.MustCompile(`^http://127\.0\.0\.1:[0-9]{1,5}/health$`)
)

// valid wants a service and a loopback address: these reach a command line and
// decide what counts as healthy.
func (t Target) valid() bool {
	return filepath.IsAbs(t.Root) && unitRE.MatchString(t.Unit) && healthRE.MatchString(t.HealthURL)
}

var (
	idRe     = regexp.MustCompile(`^[0-9]{8}t[0-9]{6}-[0-9a-f]{8}$`)
	commitRe = regexp.MustCompile(`^[0-9a-f]{40}$`)
	// A deployed version ends in the commit it was built from: dev-main-g5b23e01.
	versionCommitRe = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z._-]*-g([0-9a-f]{7,40})$`)
)

// ValidID reports whether id has the shape NewID gives.
func ValidID(id string) bool { return idRe.MatchString(id) }

// ValidCommit reports whether c is a full lowercase commit id.
func ValidCommit(c string) bool { return commitRe.MatchString(c) }

// VersionFor is the version, and the directory name, of a build of commit.
func VersionFor(commit string) string { return "dev-main-g" + commit[:7] }

// CommitOfVersion is the (short) commit a deployed version was built from.
func CommitOfVersion(version string) (string, bool) {
	m := versionCommitRe.FindStringSubmatch(version)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// NewID names a run by its time, to the nanosecond, so that ids sort in order.
func NewID(now time.Time) string {
	now = now.UTC()
	return now.Format("20060102t150405") + fmt.Sprintf("-%08x", now.Nanosecond())
}

const (
	lockName = "updater.lock"
	// queuedGrace is how long a queued run may wait for its updater to take
	// the lock before it counts as dead.
	queuedGrace = 60 * time.Second
	lockWait    = 500 * time.Millisecond
	// startWait is the updater's: a status call holds the lock for a moment.
	startWait = 2 * time.Second
	maxSteps  = 200
	// restartGap is the least time between two restarts, so that no caller can
	// keep the kernel down: it needs a minute or two to come up.
	restartGap = 10 * time.Minute
)

// ErrRunning is returned by Queue while another run is active.
var ErrRunning = errors.New("a restart is already running")

// ErrNoRecord is returned when there is no such run.
var ErrNoRecord = errors.New("no such restart")

// Store keeps the run records of one installation.
type Store struct{ dir string }

// NewStore is the store of the installation at root (Target.Root). It creates
// nothing. The records lie beside the builds, not in the workspace, where
// agents write: whoever can change them can replace the kernel itself.
func NewStore(root string) *Store { return &Store{dir: filepath.Join(root, ".restarts")} }

func (s *Store) path(id string) string { return filepath.Join(s.dir, "runs", id+".json") }

func (s *Store) lock(wait time.Duration) (*filelock.FileLock, error) {
	if err := os.MkdirAll(filepath.Join(s.dir, "runs"), 0o700); err != nil {
		return nil, err
	}
	return filelock.Acquire(filepath.Join(s.dir, lockName), wait)
}

// Queue writes a new queued record, or returns ErrRunning and the active run.
// before runs under the lock, ahead of the write: an error from it queues
// nothing. A *Refusal says why this run may not follow the ones before it.
func (s *Store) Queue(r Record, now time.Time, before func() error) (*Record, error) {
	l, err := s.lock(lockWait)
	if errors.Is(err, filelock.ErrLockTimeout) {
		last, _ := s.newest()
		return last, ErrRunning
	}
	if err != nil {
		return nil, err
	}
	defer l.Release()
	last, err := s.newest()
	if err != nil {
		return nil, err
	}
	// The lock is free, so the last run is over, or its updater died, or its
	// updater has not started yet. Only the last of these blocks.
	if last != nil && last.starting(now) {
		return last, ErrRunning
	}
	if last != nil && r.ID <= last.ID {
		return nil, refuse("the last restart's record is from a later time than this machine's clock shows")
	}
	if err := s.allowed(r.Commit, now); err != nil {
		return nil, err
	}
	if before != nil {
		if err := before(); err != nil {
			return nil, err
		}
	}
	r.State = StateQueued
	r.RequestedAt = now.UTC()
	if err := s.write(&r); err != nil {
		return nil, err
	}
	return &r, nil
}

// starting reports whether r still waits for its updater to come up.
func (r *Record) starting(now time.Time) bool {
	waited := now.Sub(r.RequestedAt)
	return r.State == StateQueued && waited < queuedGrace && waited > -queuedGrace
}

// allowed holds a restart against the runs before it: not right after another
// one, and no commit that had to be rolled back. Such a commit stays refused
// for good, since main moves on; removing its record by hand lifts that.
func (s *Store) allowed(commit string, now time.Time) error {
	ids, err := s.ids()
	if err != nil {
		return err
	}
	for _, id := range ids {
		r, err := s.load(id)
		if err != nil {
			return err
		}
		// A run that has no result died; at these states the kernel may be down.
		died := r.State == StateRestarting || r.State == StateChecking
		if !r.Restarted && !died {
			continue
		}
		if commit != "" && r.Commit == commit && r.State != StateLive {
			return refuse("this commit was put live before and did not come up healthy (restart %s); fix it on main and use a later commit", id)
		}
		end := r.RequestedAt
		if r.FinishedAt != nil {
			end = *r.FinishedAt
		} else if n := len(r.Steps); n > 0 {
			end = r.Steps[n-1].At
		}
		if since := now.Sub(end); since < restartGap && since > -restartGap {
			return &Refusal{Msg: fmt.Sprintf("the kernel was restarted less than %d minutes ago", int(restartGap.Minutes())), Later: true}
		}
	}
	return nil
}

// MayStart is why Queue would not take a run of commit now, or nil. It is a
// look ahead, for a dry run.
func (s *Store) MayStart(commit string, now time.Time) error {
	if active, err := s.Active(now); err != nil {
		return err
	} else if active != nil {
		return ErrRunning
	}
	return s.allowed(commit, now)
}

// Active is the run that is under way, if one is.
func (s *Store) Active(now time.Time) (*Record, error) {
	r, err := s.Read("", now)
	if errors.Is(err, ErrNoRecord) {
		return nil, nil
	}
	if err != nil || r.State.Terminal() {
		return nil, err
	}
	return r, nil
}

// Read is the record of one run, or of the newest when id is empty. A run whose
// updater is gone without a result reads as StateInterrupted.
func (s *Store) Read(id string, now time.Time) (*Record, error) {
	var r *Record
	var err error
	if id == "" {
		if r, err = s.newest(); err == nil && r == nil {
			err = ErrNoRecord
		}
	} else {
		r, err = s.load(id)
	}
	if err != nil || r.State.Terminal() {
		return r, err
	}
	if r.starting(now) {
		return r, nil
	}
	l, err := s.lock(0)
	if errors.Is(err, filelock.ErrLockTimeout) {
		// An updater is at work, and only the newest run can be its.
		if last, err := s.newest(); err != nil || last == nil || last.ID == r.ID {
			return r, err
		}
		return r.interrupted(), nil
	}
	if err != nil {
		return nil, err
	}
	defer l.Release()
	// It may have ended between the read above and the lock.
	if r, err = s.load(r.ID); err != nil || r.State.Terminal() {
		return r, err
	}
	return r.interrupted(), nil
}

func (r *Record) interrupted() *Record {
	r.ForDuet = fmt.Sprintf("The restart was interrupted while it was %s and has no result. Check which version is running before trying again.", r.State)
	r.State = StateInterrupted
	return r
}

// Drop ends a queued run whose updater could not be started, and reports
// whether it did. It leaves a run alone that an updater has taken after all.
func (s *Store) Drop(id string, now time.Time, sentence string) bool {
	l, err := s.lock(lockWait)
	if err != nil {
		return false
	}
	defer l.Release()
	r, err := s.load(id)
	if err != nil || r.State != StateQueued {
		return false
	}
	at := now.UTC()
	r.State, r.FinishedAt, r.ForDuet = StateFailed, &at, sentence
	return s.write(r) == nil
}

func (s *Store) load(id string) (*Record, error) {
	if !ValidID(id) {
		return nil, ErrNoRecord
	}
	b, err := os.ReadFile(s.path(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoRecord
	}
	if err != nil {
		return nil, err
	}
	var r Record
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("restart record %s is damaged: %w", id, err)
	}
	if r.ID != id {
		return nil, fmt.Errorf("restart record %s names another run", id)
	}
	return &r, nil
}

func (s *Store) newest() (*Record, error) {
	ids, err := s.ids()
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	return s.load(ids[len(ids)-1])
}

// ids are the runs on record, oldest first.
func (s *Store) ids() ([]string, error) {
	ents, err := os.ReadDir(filepath.Join(s.dir, "runs"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range ents {
		if id, ok := strings.CutSuffix(e.Name(), ".json"); ok && ValidID(id) {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

func (s *Store) write(r *Record) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Join(s.dir, "runs")
	f, err := os.CreateTemp(dir, ".run-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // a no-op once renamed
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), s.path(r.ID))
}
