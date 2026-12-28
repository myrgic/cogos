// Package cishadow is a PROTOTYPE, shadow only: it runs the CI workflow
// declared in .cog/workflows/ci.hcl on one commit of the default branch, on
// the node that runs it, and compares each job's result with the GitHub
// Actions check run of the same name on the same commit.
//
// It gates nothing and posts nothing:
//
//   - It reads the declaration from the default branch's tip, never from the
//     commit under test, so a branch cannot rewrite its own checks.
//   - It runs only commits reachable from the default branch, which reached
//     it through review. A pull request head is refused: running a pushed
//     branch's code needs a dedicated unprivileged user on the node, which
//     this prototype does not set up.
//   - Every job runs in a fresh checkout of its own, with an environment
//     built from nothing (no variable of the runner's is passed on), a
//     throwaway HOME, the runner's shared temp directory as TMPDIR (as on
//     GitHub's runners), and its own process group, killed on
//     timeout or cancel. The runner refuses to start when its own
//     environment holds a credential-looking variable, because a job's
//     processes run as the same user and could read the runner's
//     environment from /proc.
//   - Every GitHub call is a GET without a token, through a transport that
//     refuses any other method, host or redirect. Results are written only
//     under <root>/.cog/ci-shadow.
package cishadow

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"time"

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"

	"github.com/myrgic/cogos/internal/nodedecl"
)

// Workflow is the label the declaration's workflow block must carry.
const Workflow = "ci"

// StorePath is the only delivery path the prototype accepts.
const StorePath = ".cog/ci-shadow"

// MaxJobTimeout bounds any one job's declared timeout.
const MaxJobTimeout = 2 * time.Hour

// WorkflowDecl is the decoded body of the `workflow "ci"` block.
type WorkflowDecl struct {
	Name    string        // the block label, set by ParseWorkflow
	Version int           `hcl:"version"`
	Status  string        `hcl:"status"`
	On      []string      `hcl:"on"`
	RunsOn  *RunsOnDecl   `hcl:"runs_on,block"`
	Jobs    []JobDecl     `hcl:"job,block"`
	Deliver []DeliverDecl `hcl:"deliver,block"`
}

// RunsOnDecl says which runners may execute the workflow.
type RunsOnDecl struct {
	Prefer  []string `hcl:"prefer"`
	Require []string `hcl:"require,optional"`
}

// JobDecl is one job: steps run in order in one fresh checkout.
type JobDecl struct {
	Name     string     `hcl:"name,label"`
	Timeout  string     `hcl:"timeout"`
	Needs    []string   `hcl:"needs,optional"`
	Requires []string   `hcl:"requires,optional"`
	Steps    []StepDecl `hcl:"step,block"`

	timeout time.Duration
}

// StepDecl is one shell step of a job.
type StepDecl struct {
	Name string `hcl:"name,label"`
	Run  string `hcl:"run"`
}

// DeliverDecl is where results go.
type DeliverDecl struct {
	Target string `hcl:"target,label"`
	Path   string `hcl:"path,optional"`
}

// TimeoutDuration is the job's parsed timeout.
func (j JobDecl) TimeoutDuration() time.Duration { return j.timeout }

var (
	nameRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)
	// toolRe is what a requires entry may be: a program name looked up in
	// the runner's PATH, never a path.
	toolRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`)
	events  = map[string]bool{"push.main": true}
	runners = map[string]bool{"kernel": true, "github-actions": true}
)

// LoadWorkflow reads a declaration from disk (tests and local runs).
func LoadWorkflow(path string) (WorkflowDecl, error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return WorkflowDecl{}, err
	}
	return ParseWorkflow(src, path)
}

// ParseWorkflow decodes and checks the declaration. filename is used only in
// messages.
func ParseWorkflow(src []byte, filename string) (WorkflowDecl, error) {
	if err := onlyWorkflowBlocks(src, filename); err != nil {
		return WorkflowDecl{}, err
	}
	f, err := nodedecl.Parse(src, filename)
	if err != nil {
		return WorkflowDecl{}, err
	}
	found := f.Root().Blocks("workflow")
	if len(found) != 1 {
		return WorkflowDecl{}, fmt.Errorf("%s: want exactly one workflow block, found %d", filename, len(found))
	}
	if len(found[0].Labels) != 1 || found[0].Labels[0] != Workflow {
		return WorkflowDecl{}, fmt.Errorf("%s: workflow block labels %q, want exactly [%q]", filename, found[0].Labels, Workflow)
	}
	var w WorkflowDecl
	if err := found[0].Decode(&w); err != nil {
		return WorkflowDecl{}, err
	}
	w.Name = Workflow
	if err := w.check(); err != nil {
		return WorkflowDecl{}, err
	}
	return w, nil
}

func onlyWorkflowBlocks(src []byte, path string) error {
	f, diags := hclsyntax.ParseConfig(src, path, hcl.Pos{Line: 1, Column: 1})
	if diags.HasErrors() {
		return fmt.Errorf("parse %s: %s", path, diags.Error())
	}
	body, ok := f.Body.(*hclsyntax.Body)
	if !ok {
		return fmt.Errorf("parse %s: not native HCL syntax", path)
	}
	var errs []error
	for name := range body.Attributes {
		errs = append(errs, fmt.Errorf("%s: top-level attribute %q: only the workflow block is allowed", path, name))
	}
	for _, b := range body.Blocks {
		if b.Type != "workflow" {
			errs = append(errs, fmt.Errorf("%s: top-level %s block: only the workflow block is allowed", path, b.Type))
		}
	}
	return errors.Join(errs...)
}

// check refuses anything but a local-only prototype with well-formed jobs.
func (w *WorkflowDecl) check() error {
	var errs []error
	if w.Version != 1 {
		errs = append(errs, fmt.Errorf("version %d: only 1 is known", w.Version))
	}
	if w.Status != "prototype" {
		errs = append(errs, fmt.Errorf("status %q: this runner only runs a prototype", w.Status))
	}
	if len(w.On) == 0 {
		errs = append(errs, errors.New("on: no trigger"))
	}
	for _, e := range w.On {
		if !events[e] {
			errs = append(errs, fmt.Errorf("on: unknown trigger %q", e))
		}
	}
	if w.RunsOn == nil || len(w.RunsOn.Prefer) == 0 {
		errs = append(errs, errors.New("runs_on: prefer is empty"))
	} else {
		for _, r := range w.RunsOn.Prefer {
			if !runners[r] {
				errs = append(errs, fmt.Errorf("runs_on: unknown runner %q", r))
			}
		}
		for _, t := range w.RunsOn.Require {
			if !toolRe.MatchString(t) {
				errs = append(errs, fmt.Errorf("runs_on: require %q is not a program name", t))
			}
		}
	}
	if len(w.Deliver) != 1 || w.Deliver[0].Target != "local" || w.Deliver[0].Path != StorePath {
		errs = append(errs, fmt.Errorf("deliver: want exactly one local delivery to %q", StorePath))
	}
	if len(w.Jobs) == 0 {
		errs = append(errs, errors.New("no jobs"))
	}
	seen := map[string]bool{}
	for i := range w.Jobs {
		j := &w.Jobs[i]
		where := fmt.Sprintf("job %q", j.Name)
		if !nameRe.MatchString(j.Name) {
			errs = append(errs, fmt.Errorf("%s: bad name", where))
		}
		if seen[j.Name] {
			errs = append(errs, fmt.Errorf("%s: declared twice", where))
		}
		d, err := time.ParseDuration(j.Timeout)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: timeout: %w", where, err))
		case d <= 0 || d > MaxJobTimeout:
			errs = append(errs, fmt.Errorf("%s: timeout %s: want more than 0 and at most %s", where, d, MaxJobTimeout))
		default:
			j.timeout = d
		}
		for _, n := range j.Needs {
			if !seen[n] {
				errs = append(errs, fmt.Errorf("%s: needs %q, which is not a job declared before it", where, n))
			}
		}
		for _, t := range j.Requires {
			if !toolRe.MatchString(t) {
				errs = append(errs, fmt.Errorf("%s: requires %q is not a program name", where, t))
			}
		}
		if len(j.Steps) == 0 {
			errs = append(errs, fmt.Errorf("%s: no steps", where))
		}
		steps := map[string]bool{}
		for _, s := range j.Steps {
			if !nameRe.MatchString(s.Name) {
				errs = append(errs, fmt.Errorf("%s: step %q: bad name", where, s.Name))
			}
			if steps[s.Name] {
				errs = append(errs, fmt.Errorf("%s: step %q declared twice", where, s.Name))
			}
			steps[s.Name] = true
			if s.Run == "" {
				errs = append(errs, fmt.Errorf("%s: step %q: run is empty", where, s.Name))
			}
		}
		seen[j.Name] = true
	}
	return errors.Join(errs...)
}
