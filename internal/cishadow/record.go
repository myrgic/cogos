package cishadow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// RecordSchema names the record's shape.
const RecordSchema = "cog.ci-shadow.v1"

// ActionsApp is the GitHub app whose check runs the shadow is compared with.
// Only its runs count: a status any other account posts under the same name
// is not what the shadow is measured against.
const ActionsApp = "github-actions"

// Comparison verdicts.
const (
	VerdictMatch          = "match"
	VerdictMismatch       = "mismatch"
	VerdictActionsMissing = "actions-missing" // no completed Actions run of that name that passed or failed
	VerdictNoResult       = "shadow-no-result"
	VerdictIncomplete     = "incomplete" // some jobs have no verdict of match
)

// Record is one shadow run of one commit.
type Record struct {
	Schema         string      `json:"schema"`
	Repo           string      `json:"repo"`
	Branch         string      `json:"branch"`
	SHA            string      `json:"sha"`
	BranchTip      string      `json:"branch_tip"`
	Workflow       string      `json:"workflow"`
	WorkflowSHA256 string      `json:"workflow_sha256"`
	Isolation      string      `json:"isolation"`
	StartedAt      time.Time   `json:"started_at"`
	FinishedAt     time.Time   `json:"finished_at"`
	RunDir         string      `json:"run_dir,omitempty"`
	Jobs           []JobResult `json:"jobs"`
	Comparison     *Comparison `json:"comparison,omitempty"`
}

// JobResult is one job's outcome on this node.
type JobResult struct {
	Name       string   `json:"name"`
	Status     string   `json:"status"`
	FailedStep string   `json:"failed_step,omitempty"`
	Note       string   `json:"note,omitempty"`
	Missing    []string `json:"missing,omitempty"`
	Seconds    float64  `json:"seconds"`
	Log        string   `json:"log,omitempty"`
	Tail       []string `json:"tail,omitempty"`
}

// Comparison sets each job beside Actions' check run of the same name.
type Comparison struct {
	ReadAt          time.Time    `json:"read_at"`
	ActionsComplete bool         `json:"actions_complete"` // every check-run page was read
	Verdict         string       `json:"verdict"`
	Jobs            []JobVerdict `json:"jobs"`
}

// JobVerdict is one job's comparison.
type JobVerdict struct {
	Name              string `json:"name"`
	Shadow            string `json:"shadow"`
	ActionsConclusion string `json:"actions_conclusion,omitempty"`
	ActionsRunID      int64  `json:"actions_run_id,omitempty"`
	Verdict           string `json:"verdict"`
}

// Compare reads Actions' check runs on rec.SHA and fills rec.Comparison.
func Compare(ctx context.Context, api Getter, rec *Record, now time.Time) error {
	runs, complete, err := FetchCheckRuns(ctx, api, rec.Repo, rec.SHA, 10)
	if err != nil {
		return fmt.Errorf("read Actions check runs on %s: %w", rec.SHA, err)
	}
	rec.Comparison = compare(rec.Jobs, runs, complete, now)
	return nil
}

// compare is Compare without the network.
func compare(jobs []JobResult, runs []CheckRun, complete bool, now time.Time) *Comparison {
	// The latest completed Actions run of each name; a rerun has a larger id.
	latest := map[string]CheckRun{}
	for _, r := range runs {
		if r.App.Slug != ActionsApp || r.Status != "completed" {
			continue
		}
		if cur, ok := latest[r.Name]; !ok || r.ID > cur.ID {
			latest[r.Name] = r
		}
	}
	c := &Comparison{ReadAt: now.UTC(), ActionsComplete: complete, Verdict: VerdictMatch}
	for _, j := range jobs {
		v := JobVerdict{Name: j.Name, Shadow: j.Status}
		r, ok := latest[j.Name]
		if ok {
			v.ActionsConclusion, v.ActionsRunID = r.Conclusion, r.ID
		}
		actionsPassed, actionsDecided := actionsResult(r.Conclusion)
		switch {
		case j.Status != StatusSuccess && j.Status != StatusFailure && j.Status != StatusTimeout:
			v.Verdict = VerdictNoResult
		case !ok || !actionsDecided:
			v.Verdict = VerdictActionsMissing
		case passed(j.Status) == actionsPassed:
			v.Verdict = VerdictMatch
		default:
			v.Verdict = VerdictMismatch
		}
		switch {
		case v.Verdict == VerdictMismatch:
			c.Verdict = VerdictMismatch
		case v.Verdict != VerdictMatch && c.Verdict == VerdictMatch:
			c.Verdict = VerdictIncomplete
		}
		c.Jobs = append(c.Jobs, v)
	}
	if len(jobs) == 0 || (!complete && c.Verdict == VerdictMatch) {
		c.Verdict = VerdictIncomplete
	}
	return c
}

func passed(status string) bool { return status == StatusSuccess }

// actionsResult says whether an Actions conclusion passed, and whether it
// is a result at all: a run that was cancelled, skipped or neutral says
// nothing about the code.
func actionsResult(conclusion string) (passed, decided bool) {
	switch conclusion {
	case "success":
		return true, true
	case "failure", "timed_out":
		return false, true
	}
	return false, false
}

// Passed reports whether every job in the record succeeded.
func (r Record) Passed() bool {
	if len(r.Jobs) == 0 {
		return false
	}
	for _, j := range r.Jobs {
		if j.Status != StatusSuccess {
			return false
		}
	}
	return true
}

// WriteRecord writes rec to <root>/.cog/ci-shadow/<sha>.json, atomically,
// refusing a symlink anywhere on the way. It returns the path written.
func WriteRecord(root string, rec Record) (string, error) {
	if !fullSHA.MatchString(rec.SHA) {
		return "", fmt.Errorf("record has no full commit id")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if err := noSymlinks(root, StorePath); err != nil {
		return "", err
	}
	dir := filepath.Join(root, filepath.FromSlash(StorePath))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := noSymlinks(root, StorePath); err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return "", err
	}
	data = append(data, '\n')
	path := filepath.Join(dir, rec.SHA+".json")
	tmp, err := os.CreateTemp(dir, "."+rec.SHA+".*.tmp")
	if err != nil {
		return "", err
	}
	_, werr := tmp.Write(data)
	serr := tmp.Sync()
	cerr := tmp.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	d, err := os.Open(dir)
	if err != nil {
		return path, err
	}
	return path, errors.Join(d.Sync(), d.Close())
}

// noSymlinks refuses a symlink or non-directory on each existing component
// of rel under root.
func noSymlinks(root, rel string) error {
	p := root
	for _, part := range strings.Split(rel, "/") {
		if part == "" {
			continue
		}
		p = filepath.Join(p, part)
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("refusing to write: %s is a symlink", p)
		}
		if !fi.IsDir() {
			return fmt.Errorf("refusing to write: %s is not a directory", p)
		}
	}
	return nil
}
