package reviewshadow

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/myrgic/cogos/internal/nodedecl"
)

// ShadowDir is where shadow records live, relative to a workspace root. The
// live review store (.cog/reviews/) is never written.
const ShadowDir = ".cog/reviews-shadow"

// Result is one source's view of one head in a comparison.
type Result struct {
	Source     Source     `json:"source"`
	Verdict    Verdict    `json:"verdict"`
	Provenance Provenance `json:"provenance"`
	Passes     bool       `json:"passes"`
	Model      string     `json:"model,omitempty"`
}

// Comparison sets the sources' verdicts on one head side by side.
type Comparison struct {
	Schema  string   `json:"schema"`
	Status  string   `json:"status"`
	Head    string   `json:"head"`
	Results []Result `json:"results"`
	Agree   bool     `json:"agree"`
	// Reason says why the records could not be compared, when they could not.
	Reason string    `json:"reason,omitempty"`
	At     time.Time `json:"at"`
}

// Compare reports whether every record on head reaches the same pass or fail
// decision. Records for another head, or malformed ones, are listed as not
// passing. It claims agreement only between records that are all on head and
// come from at least two distinct sources: one source agreeing with itself,
// or records about different commits, prove nothing. Only a record that
// validates, names a known source and has a judgment behind it (provenance
// neither unreviewed nor materialized) counts as a source, so a record that
// judged nothing cannot "agree" with another's denial.
func Compare(head string, records []Record, maxAge time.Duration, now time.Time) Comparison {
	h := NormalizeHead(head)
	c := Comparison{Schema: Schema, Status: Status, Head: h, Results: []Result{}, At: now.UTC()}
	srcs := map[Source]bool{}
	onHead := shaRe.MatchString(h)
	for _, r := range records {
		if r.Validate() == nil && sources[r.Source] && r.Provenance != Unreviewed && r.Provenance != Materialized {
			srcs[r.Source] = true
		}
		if NormalizeHead(r.Head) != h {
			onHead = false
		}
		c.Results = append(c.Results, Result{
			Source:     r.Source,
			Verdict:    r.Normalize().Verdict,
			Provenance: r.Provenance,
			Passes:     Passes(r, h, maxAge, now),
			Model:      r.Model,
		})
	}
	switch {
	case len(c.Results) < 2:
		c.Reason = "fewer than two records"
		return c
	case len(srcs) < 2:
		c.Reason = "fewer than two distinct sources with a valid, reviewed record"
		return c
	case !onHead:
		c.Reason = "not every record is on the compared head"
		return c
	}
	c.Agree = true
	for _, x := range c.Results[1:] {
		if x.Passes != c.Results[0].Passes {
			c.Agree = false
		}
	}
	return c
}

// WriteShadow writes a record to <root>/.cog/reviews-shadow/<head>.<source>.json,
// atomically and durably. It refuses a record that is not a valid prototype
// record as given, before normalizing it, so normalizing cannot repair input
// that Validate would refuse.
func WriteShadow(root string, r Record) (string, error) {
	if err := r.Validate(); err != nil {
		return "", fmt.Errorf("reviewshadow: refusing to write: %w", err)
	}
	r = r.Normalize()
	if err := r.Validate(); err != nil {
		return "", fmt.Errorf("reviewshadow: refusing to write: %w", err)
	}
	dir := filepath.Join(root, filepath.FromSlash(ShadowDir))
	created := missingDirs(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	// Make each new directory's entry durable in its parent, deepest first.
	for _, d := range created {
		if err := syncDir(filepath.Dir(d)); err != nil {
			return "", err
		}
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, r.Head+"."+string(r.Source)+".json")
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", err
	}
	renamed := false
	defer func() {
		if !renamed {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", err
	}
	renamed = true
	if err := syncDir(dir); err != nil {
		return "", fmt.Errorf("reviewshadow: %s written but its directory did not sync: %w", path, err)
	}
	return path, nil
}

// missingDirs lists dir and each of its ancestors that does not exist yet,
// deepest first, stopping at the first one that exists: the directories a
// MkdirAll(dir) would create.
func missingDirs(dir string) []string {
	var out []string
	for d := filepath.Clean(dir); ; d = filepath.Dir(d) {
		if _, err := os.Lstat(d); err == nil || !errors.Is(err, fs.ErrNotExist) {
			return out
		}
		out = append(out, d)
		if filepath.Dir(d) == d {
			return out
		}
	}
}

// syncDir makes a rename in dir durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// WorkflowDecl is the decoded body of a `workflow "<name>"` block.
type WorkflowDecl struct {
	Name    string        // the block label, set by LoadWorkflow
	Version int           `hcl:"version"`
	Status  string        `hcl:"status"`
	On      []string      `hcl:"on"`
	Inputs  []InputDecl   `hcl:"input,block"`
	RunsOn  *RunsOnDecl   `hcl:"runs_on,block"`
	Steps   []StepDecl    `hcl:"step,block"`
	Outputs []OutputDecl  `hcl:"output,block"`
	Deliver []DeliverDecl `hcl:"deliver,block"`
}

type InputDecl struct {
	Name string `hcl:"name,label"`
	Type string `hcl:"type"`
}

type RunsOnDecl struct {
	Prefer  []string `hcl:"prefer"`
	Require []string `hcl:"require,optional"`
}

type StepDecl struct {
	Name     string   `hcl:"name,label"`
	Uses     string   `hcl:"uses"`
	Reviewer string   `hcl:"reviewer,optional"`
	Baseline bool     `hcl:"baseline,optional"`
	Needs    []string `hcl:"needs,optional"`
	When     string   `hcl:"when,optional"`
}

type OutputDecl struct {
	Name   string `hcl:"name,label"`
	Schema string `hcl:"schema"`
}

type DeliverDecl struct {
	Target string `hcl:"target,label"`
	Path   string `hcl:"path,optional"`
}

// LoadWorkflow reads the blind-review declaration and refuses it unless it is
// a prototype that delivers only to the local shadow store, every step's
// needs name a step declared before it, every when names a field of a step
// in that step's needs, every reviewer is made of known tokens, and its
// output is this schema.
func LoadWorkflow(path string) (WorkflowDecl, error) {
	f, err := nodedecl.Load(path)
	if err != nil {
		return WorkflowDecl{}, err
	}
	found := f.Root().Blocks("workflow")
	if len(found) != 1 {
		return WorkflowDecl{}, fmt.Errorf("%s: want exactly one workflow block, found %d", path, len(found))
	}
	if len(found[0].Labels) != 1 || found[0].Labels[0] != Workflow {
		return WorkflowDecl{}, fmt.Errorf("%s: workflow block labels %q, want exactly [%q]", path, found[0].Labels, Workflow)
	}
	var w WorkflowDecl
	if err := found[0].Decode(&w); err != nil {
		return WorkflowDecl{}, err
	}
	w.Name = Workflow
	return w, w.check()
}

var (
	whenRe = regexp.MustCompile(`^([a-z_][a-z0-9_]*)\.([a-z_][a-z0-9_]*)$`)
	// reviewerTokens are the reviewer classes a step may name, joined by |.
	reviewerTokens = map[string]bool{"sonnet": true, "local": true, "opus": true}
	// stepFields are the fields a step produces for another step's when,
	// by what the step uses. Only combine produces one today.
	stepFields = map[string]map[string]bool{"review/combine": {"flagged": true}}
	// events are the triggers a workflow may name in on.
	events = map[string]bool{"pr.opened": true, "pr.updated": true, "worker.branch_done": true}
)

// knownReviewer reports whether v is one or more reviewer tokens joined by |.
func knownReviewer(v string) bool {
	for _, tok := range strings.Split(v, "|") {
		if !reviewerTokens[tok] {
			return false
		}
	}
	return true
}

// knownRequirement reports whether a runs_on require entry is one this
// prototype knows: git, or reviewer:<reviewer tokens>.
func knownRequirement(v string) bool {
	if v == "git" {
		return true
	}
	rest, ok := strings.CutPrefix(v, "reviewer:")
	return ok && knownReviewer(rest)
}

func (w WorkflowDecl) check() error {
	var errs []error
	if w.Status != Status {
		errs = append(errs, fmt.Errorf("workflow status %q: only %q is allowed while this gates nothing", w.Status, Status))
	}
	if w.Version != 1 {
		errs = append(errs, fmt.Errorf("workflow version %d: only 1 is known", w.Version))
	}
	for _, e := range w.On {
		if !events[e] {
			errs = append(errs, fmt.Errorf("workflow on %q: unknown event", e))
		}
	}
	if w.RunsOn != nil {
		for _, req := range w.RunsOn.Require {
			if !knownRequirement(req) {
				errs = append(errs, fmt.Errorf("runs_on require %q: unknown requirement", req))
			}
		}
	}
	if len(w.Deliver) == 0 {
		errs = append(errs, errors.New("workflow delivers nowhere"))
	}
	for _, d := range w.Deliver {
		if d.Target != "local" || d.Path != ShadowDir {
			errs = append(errs, fmt.Errorf("deliver %q path %q: a prototype delivers only to local %q", d.Target, d.Path, ShadowDir))
		}
	}
	seen := map[string]bool{}
	uses := map[string]string{}
	reviewed := false
	for _, s := range w.Steps {
		if seen[s.Name] {
			errs = append(errs, fmt.Errorf("step %q is declared twice", s.Name))
		}
		needs := map[string]bool{}
		for _, n := range s.Needs {
			if !seen[n] {
				errs = append(errs, fmt.Errorf("step %q needs %q, which is not declared before it", s.Name, n))
			}
			needs[n] = true
		}
		if s.When != "" {
			m := whenRe.FindStringSubmatch(s.When)
			switch {
			case m == nil:
				errs = append(errs, fmt.Errorf("step %q: when %q is not of the form <step>.<field>", s.Name, s.When))
			case !needs[m[1]]:
				errs = append(errs, fmt.Errorf("step %q: when %q names step %q, which is not in its needs", s.Name, s.When, m[1]))
			case !stepFields[uses[m[1]]][m[2]]:
				errs = append(errs, fmt.Errorf("step %q: when %q: step %q (%s) produces no field %q", s.Name, s.When, m[1], uses[m[1]], m[2]))
			}
		}
		if s.Reviewer != "" {
			reviewed = true
			if !knownReviewer(s.Reviewer) {
				errs = append(errs, fmt.Errorf("step %q: reviewer %q has an unknown token", s.Name, s.Reviewer))
			}
		}
		seen[s.Name] = true
		uses[s.Name] = s.Uses
	}
	if !reviewed {
		errs = append(errs, errors.New("no step has a reviewer: a blind review needs one"))
	}
	ok := false
	for _, o := range w.Outputs {
		if o.Schema == Schema {
			ok = true
		}
	}
	if !ok {
		errs = append(errs, fmt.Errorf("workflow has no output with schema %q", Schema))
	}
	return errors.Join(errs...)
}
