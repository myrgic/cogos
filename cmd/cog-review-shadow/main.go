// Command cog-review-shadow is a PROTOTYPE, shadow only: it runs the
// blind-review workflow on one pull request head and writes the local
// verdict, the live cog-review gate's verdict and their comparison to
// <root>/.cog/reviews-shadow. It gates nothing, and it never posts,
// comments, reviews, labels or creates check runs on GitHub: every GitHub
// call it makes is a GET (see internal/reviewshadow/runner).
//
// It is a separate tool, not a cogos subcommand, so the shadow prototype
// stays out of the kernel binary and every live code path.
//
// Usage:
//
//	cog-review-shadow run --pr N [--repo owner/name] [--head SHA]
//	                      [--root DIR] [--config FILE] [--workflow FILE]
//	                      [--ci-workflow FILE] [--gate-model ID] [--author-family NAME] [--dry-run]
//
// Node-local config (default ~/.cog/etc/review-shadow.json) names the
// reviewers; see runner.Config. A GitHub token in GH_TOKEN or GITHUB_TOKEN
// is used for reads if present, and is never passed to a reviewer.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/myrgic/cogos/internal/reviewshadow/runner"
)

const usage = `cog-review-shadow — PROTOTYPE blind-review shadow runner (posts nothing)

run --pr N [flags]
  Reads pull request N read-only, runs the blind-review workflow's steps,
  and writes <head>.local.json, <head>.github.json and
  <head>.comparison.json under <root>/.cog/reviews-shadow. Prints the
  result as JSON.

  Flags:
    --pr N               pull request number (required)
    --repo OWNER/NAME    repository (default: config repo)
    --head SHA           fail unless the pull request is at this head
    --root DIR           workspace root (default: current directory)
    --config FILE        node-local config (default ~/.cog/etc/review-shadow.json)
    --workflow FILE      workflow declaration (default <root>/.cog/workflows/blind-review.hcl)
    --ci-workflow FILE   CI workflow whose jobs must all report on the head
                         (default <root>/.github/workflows/ci.yml)
    --gate-model ID      the live gate's reviewer model (default: config gate_model)
    --author-family NAME model family that wrote the change (default: config)
    --dry-run            fetch and review, write nothing
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "run":
		// Interrupt or SIGTERM cancels the run, which kills any reviewer's
		// process group before exiting.
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := run(ctx, os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "cog-review-shadow run: %v\n", err)
			os.Exit(1)
		}
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
}

func defaultConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".cog", "etc", "review-shadow.json")
}

func run(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	pr := fs.Int("pr", 0, "pull request number")
	repo := fs.String("repo", "", "owner/name")
	head := fs.String("head", "", "expected head commit")
	root := fs.String("root", ".", "workspace root")
	cfgPath := fs.String("config", defaultConfigPath(), "node-local config")
	wfPath := fs.String("workflow", "", "workflow declaration")
	ciPath := fs.String("ci-workflow", "", "CI workflow whose jobs must report on the head")
	gateModel := fs.String("gate-model", "", "the live gate's reviewer model")
	authorFamily := fs.String("author-family", "", "model family that wrote the change")
	dryRun := fs.Bool("dry-run", false, "write nothing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected arguments %q", fs.Args())
	}
	if *pr <= 0 {
		return errors.New("--pr is required")
	}
	if *cfgPath == "" {
		return errors.New("--config is required (no home directory)")
	}
	cfg, err := runner.LoadConfig(*cfgPath)
	if err != nil {
		return err
	}
	absRoot, err := filepath.Abs(*root)
	if err != nil {
		return err
	}
	if *wfPath == "" {
		*wfPath = filepath.Join(absRoot, ".cog", "workflows", "blind-review.hcl")
	}
	wf, err := runner.LoadWorkflow(*wfPath)
	if err != nil {
		return err
	}
	if *ciPath == "" {
		*ciPath = filepath.Join(absRoot, ".github", "workflows", "ci.yml")
	}
	// The required checks come from the local checkout's CI workflow, so
	// run from a checkout of the base branch.
	required, err := runner.CIChecks(*ciPath)
	if err != nil {
		return err
	}
	reviewers, err := cfg.BuildReviewers()
	if err != nil {
		return err
	}
	maxAge, err := cfg.Durations()
	if err != nil {
		return err
	}
	maxDiff, maxPages := cfg.Limits()
	o := runner.Options{
		Root: absRoot, Repo: firstNonEmpty(*repo, cfg.Repo), Number: *pr, Head: *head, DryRun: *dryRun,
		Workflow: wf, Reviewers: reviewers,
		GateModel: firstNonEmpty(*gateModel, cfg.GateModel), AuthorFamily: firstNonEmpty(*authorFamily, cfg.AuthorFamily),
		MaxAge: maxAge, MaxDiffBytes: maxDiff, MaxPages: maxPages, Now: time.Now,
		RequiredChecks: required,
	}
	api := runner.GitHubAPI{Token: firstNonEmpty(os.Getenv("GH_TOKEN"), os.Getenv("GITHUB_TOKEN"))}
	res, err := runner.Run(ctx, api, o)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(res)
}

func firstNonEmpty(xs ...string) string {
	for _, x := range xs {
		if x != "" {
			return x
		}
	}
	return ""
}
