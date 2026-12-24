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

	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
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
	Schema string `json:"schema"`
	Status string `json:"status"`
	Head   string `json:"head"`
	// PR, Base and BaseRef say which pull request and base the head was
	// judged against (set by the runner).
	PR      int      `json:"pr,omitempty"`
	Base    string   `json:"base,omitempty"`
	BaseRef string   `json:"base_ref,omitempty"`
	Results []Result `json:"results"`
	// Ignored lists records that took no part in the comparison: any record
	// that does not validate, names an unknown source or has no reviewer
	// behind it. They are shown, never counted.
	Ignored []Result `json:"ignored"`
	Agree   bool     `json:"agree"`
	// Reason says why the records could not be compared, when they could not.
	Reason string    `json:"reason,omitempty"`
	At     time.Time `json:"at"`
}

// counts reports whether a record may take part in a comparison: it
// validates, names a known source and a blind reviewer produced it.
func counts(r Record) bool {
	return r.Validate() == nil && sources[r.Source] && r.Provenance == FromReviewer
}

// Compare reports whether every reviewed record on head reaches the same
// pass or fail decision. Only a record that validates, names a known source
// and has reviewer provenance takes part; every other record (mechanical,
// unreviewed, materialized or malformed) is listed under Ignored and plays no
// part in the agreement, however many reviewed records sit beside it. It
// claims agreement only between counted records that are all on head and
// come from at least two distinct sources: one source agreeing with itself,
// or records about different commits, prove nothing.
func Compare(head string, records []Record, maxAge time.Duration, now time.Time) Comparison {
	h := NormalizeHead(head)
	c := Comparison{Schema: Schema, Status: Status, Head: h, Results: []Result{}, Ignored: []Result{}, At: now.UTC()}
	srcs := map[Source]bool{}
	onHead := shaRe.MatchString(h)
	for _, r := range records {
		res := Result{
			Source:     r.Source,
			Verdict:    r.Normalize().Verdict,
			Provenance: r.Provenance,
			Passes:     Passes(r, h, maxAge, now),
			Model:      r.Model,
		}
		if !counts(r) {
			c.Ignored = append(c.Ignored, res)
			continue
		}
		srcs[r.Source] = true
		if NormalizeHead(r.Head) != h {
			onHead = false
		}
		c.Results = append(c.Results, res)
	}
	switch {
	case len(c.Results) < 2:
		c.Reason = "fewer than two valid, reviewed records"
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
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return "", err
	}
	return writeStoreFile(root, r.Head+"."+string(r.Source)+".json", b)
}

// ComparisonFile is the name a comparison takes in the shadow store, next to
// the records it compares: <head>.comparison.json.
func ComparisonFile(head string) string { return NormalizeHead(head) + ".comparison.json" }

// WriteComparison writes a comparison to
// <root>/.cog/reviews-shadow/<head>.comparison.json, under the same rules as
// WriteShadow: no symlinks on the way, atomic, durable. PROTOTYPE. It refuses
// a comparison that is not this prototype's, names no full head, has no time,
// or claims agreement it could not have reached (fewer than two counted
// results, or a reason given alongside agreement).
func WriteComparison(root string, c Comparison) (string, error) {
	var errs []error
	if c.Schema != Schema {
		errs = append(errs, fmt.Errorf("schema %q, want %q", c.Schema, Schema))
	}
	if c.Status != Status {
		errs = append(errs, fmt.Errorf("status %q, want %q", c.Status, Status))
	}
	if !shaRe.MatchString(c.Head) {
		errs = append(errs, fmt.Errorf("head %q is not a full lowercase commit id", c.Head))
	}
	if c.At.IsZero() {
		errs = append(errs, errors.New("at is not set"))
	}
	if c.Results == nil || c.Ignored == nil {
		errs = append(errs, errors.New("results and ignored must be lists"))
	}
	if c.Agree && (len(c.Results) < 2 || c.Reason != "") {
		errs = append(errs, errors.New("agreement claimed without two counted results"))
	}
	if err := errors.Join(errs...); err != nil {
		return "", fmt.Errorf("reviewshadow: refusing to write comparison: %w", err)
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return "", err
	}
	return writeStoreFile(root, ComparisonFile(c.Head), b)
}

// writeStoreFile writes b and a newline to <root>/.cog/reviews-shadow/<name>
// atomically and durably, refusing a symlink or non-directory on the way
// and any name that is not a plain file name.
func writeStoreFile(root, name string, b []byte) (string, error) {
	if name == "" || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
		return "", fmt.Errorf("reviewshadow: refusing to write %q: not a plain file name", name)
	}
	dir := filepath.Join(root, filepath.FromSlash(ShadowDir))
	// MkdirAll follows links, so check before it as well as after.
	if err := refuseLinks(root, ShadowDir); err != nil {
		return "", err
	}
	created := missingDirs(dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := refuseLinks(root, ShadowDir); err != nil {
		return "", err
	}
	// Make each new directory's entry durable in its parent, deepest first.
	for _, d := range created {
		if err := syncDir(filepath.Dir(d)); err != nil {
			return "", err
		}
	}
	path := filepath.Join(dir, name)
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

// refuseLinks refuses a symlink, or anything but a directory, at any step of
// rel below root, so a write cannot leave the shadow store through a link.
// root itself is the caller's to choose. A step that does not exist yet ends
// the check: MkdirAll will create it and everything under it as directories.
func refuseLinks(root, rel string) error {
	p := root
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		p = filepath.Join(p, part)
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("reviewshadow: refusing to write: %s is a symlink", p)
		}
		if !fi.IsDir() {
			return fmt.Errorf("reviewshadow: refusing to write: %s is not a directory", p)
		}
	}
	return nil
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
	src, err := os.ReadFile(path)
	if err != nil {
		return WorkflowDecl{}, err
	}
	return ParseWorkflow(src, path)
}

// ParseWorkflow is LoadWorkflow on source already in hand (the runner reads
// the declaration at the pull request's base commit, not from disk).
// filename is used only in messages.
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
	return w, w.check()
}

// onlyWorkflowBlocks refuses source whose top level holds any attribute, or
// any block that is not a workflow block.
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

var (
	whenRe = regexp.MustCompile(`^([a-z_][a-z0-9_]*)\.([a-z_][a-z0-9_]*)$`)
	// reviewerTokens are the reviewer classes a step may name, joined by |.
	reviewerTokens = map[string]bool{"sonnet": true, "local": true, "opus": true}
	// stepFields are the fields a step produces for another step's when,
	// by what the step uses. Only combine produces one today.
	stepFields = map[string]map[string]bool{"review/combine": {"flagged": true}}
	// events are the triggers a workflow may name in on.
	events = map[string]bool{"pr.opened": true, "pr.updated": true, "worker.branch_done": true}
	// runners are the runners runs_on may prefer.
	runners = map[string]bool{"kernel": true, "github-actions": true}
	// stepReviewers lists every step a workflow may use, with the reviewer
	// tokens it may name; nil means the step takes no reviewer. The blind
	// steps (review/ai) must name one, from sonnet and local only; opus is
	// for escalation alone. No step here posts to GitHub.
	stepReviewers = map[string]map[string]bool{
		"review/mechanical": nil,
		"review/gates":      nil,
		"review/ai":         {"sonnet": true, "local": true},
		"review/combine":    nil,
		"review/escalate":   {"sonnet": true, "local": true, "opus": true},
	}
)

// blindStep is the step a blind reviewer runs; a workflow needs two of them.
const blindStep = "review/ai"

// combineStep joins the checks and blind reviews; combineInputs are the
// steps it must need, every one of them.
const combineStep = "review/combine"

var combineInputs = map[string]bool{mechanicalStep: true, gatesStep: true, blindStep: true}

// The deterministic check steps; a workflow has exactly one of each.
const (
	mechanicalStep = "review/mechanical"
	gatesStep      = "review/gates"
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
	if len(w.On) == 0 {
		errs = append(errs, errors.New("workflow on is empty"))
	}
	for _, in := range w.Inputs {
		if in.Type != "commit" {
			errs = append(errs, fmt.Errorf("input %q type %q: only \"commit\" is allowed", in.Name, in.Type))
		}
	}
	if w.RunsOn == nil {
		errs = append(errs, errors.New("workflow has no runs_on block"))
	} else {
		if len(w.RunsOn.Prefer) == 0 {
			errs = append(errs, errors.New("runs_on prefer is empty"))
		}
		for _, p := range w.RunsOn.Prefer {
			if !runners[p] {
				errs = append(errs, fmt.Errorf("runs_on prefer %q: unknown runner", p))
			}
		}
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
	blind := 0
	for _, s := range w.Steps {
		if seen[s.Name] {
			errs = append(errs, fmt.Errorf("step %q is declared twice", s.Name))
		}
		needs := map[string]bool{}
		for _, n := range s.Needs {
			if !seen[n] {
				errs = append(errs, fmt.Errorf("step %q needs %q, which is not declared before it", s.Name, n))
			}
			if needs[n] {
				errs = append(errs, fmt.Errorf("step %q needs %q twice", s.Name, n))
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
		allowed, known := stepReviewers[s.Uses]
		if !known {
			errs = append(errs, fmt.Errorf("step %q uses %q, which is not a known step", s.Name, s.Uses))
		}
		if s.Uses == blindStep {
			blind++
			if s.Reviewer == "" {
				errs = append(errs, fmt.Errorf("step %q is a blind review with no reviewer", s.Name))
			}
		}
		if s.Reviewer != "" {
			reviewed = true
			if !knownReviewer(s.Reviewer) {
				errs = append(errs, fmt.Errorf("step %q: reviewer %q has an unknown token", s.Name, s.Reviewer))
			} else if known {
				for _, tok := range strings.Split(s.Reviewer, "|") {
					if !allowed[tok] {
						errs = append(errs, fmt.Errorf("step %q (%s) may not name reviewer %q", s.Name, s.Uses, tok))
					}
				}
			}
		}
		seen[s.Name] = true
		uses[s.Name] = s.Uses
	}
	if !reviewed {
		errs = append(errs, errors.New("no step has a reviewer: a blind review needs one"))
	}
	// A combine step that leaves out a check or a blind review could
	// approve on less than the workflow declares, so it must need them all.
	for _, s := range w.Steps {
		if s.Uses != combineStep {
			continue
		}
		needs := map[string]bool{}
		for _, n := range s.Needs {
			needs[n] = true
		}
		for _, o := range w.Steps {
			if combineInputs[o.Uses] && !needs[o.Name] {
				errs = append(errs, fmt.Errorf("step %q (%s) does not need %q (%s); a combine step needs every check and blind review", s.Name, combineStep, o.Name, o.Uses))
			}
		}
	}
	if blind < 2 {
		errs = append(errs, fmt.Errorf("workflow has %d %s steps, want at least two independent blind reviews", blind, blindStep))
	}
	// Without its checks a workflow could approve on the reviewers alone,
	// with no CI at all.
	for _, u := range []string{mechanicalStep, gatesStep, combineStep} {
		n := 0
		for _, st := range w.Steps {
			if st.Uses == u {
				n++
			}
		}
		if n != 1 {
			errs = append(errs, fmt.Errorf("workflow has %d %s steps, want exactly one", n, u))
		}
	}
	if len(w.Outputs) != 1 {
		errs = append(errs, fmt.Errorf("workflow has %d outputs, want exactly one", len(w.Outputs)))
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
