// Command cog-ci-shadow is a PROTOTYPE: it runs the CI workflow declared in
// .cog/workflows/ci.hcl on one commit of the default branch, on this node,
// and compares each job with the GitHub Actions check run of the same name.
// It posts nothing to GitHub and gates nothing. See internal/cishadow.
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
	"strings"
	"syscall"
	"time"

	"github.com/myrgic/cogos/internal/cishadow"
)

const usage = `cog-ci-shadow — PROTOTYPE CI shadow runner (posts nothing)

run [flags]
  Fetches the default branch, runs every job of the CI workflow (read from
  the branch tip, never from the commit under test) on one commit of it,
  each job in its own fresh checkout with an environment built from
  nothing, then reads GitHub Actions' check runs on that commit (GET only,
  no token) and writes <root>/.cog/ci-shadow/<sha>.json. Prints a summary.

  Flags:
    --sha SHA          commit to test; must be on the default branch (default: its tip)
    --repo OWNER/NAME  repository (default myrgic/cogos)
    --source URL|DIR   where to fetch from (default https://github.com/<repo>.git)
    --branch NAME      default branch (default main)
    --root DIR         where the shadow store is written (default: current directory)
    --cache DIR        git mirror and Go caches (default ~/.cache/cog-ci-shadow)
    --work DIR         per-run checkouts, removed afterwards (default
                       $XDG_RUNTIME_DIR/cog-ci-shadow; keep it outside your
                       home and outside the temp directory: some tests refuse
                       a temp folder inside the user's home, or one holding it)
    --jobs a,b         run only these jobs
    --keep             keep the checkouts and job logs
    --no-compare       do not read GitHub (offline run)
    --dry-run          run, print, write nothing

  The runner refuses to start when its environment holds a variable whose
  name looks like a credential: start it with env -i and only PATH, HOME and
  XDG_RUNTIME_DIR (or give --work).

  Exit status: 0 every job passed; 3 a job did not pass; 1 the run failed.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	switch os.Args[1] {
	case "run":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		code, err := run(ctx, os.Args[2:], os.Stdout, cishadow.GitHubReader{})
		if err != nil {
			fmt.Fprintf(os.Stderr, "cog-ci-shadow run: %v\n", err)
		}
		os.Exit(code)
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
}

func defaultCache() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".cache", "cog-ci-shadow")
}

// summary is what the command prints.
type summary struct {
	SHA     string           `json:"sha"`
	Passed  bool             `json:"passed"`
	Verdict string           `json:"verdict,omitempty"`
	Jobs    []map[string]any `json:"jobs"`
	Record  string           `json:"record,omitempty"`
}

func run(ctx context.Context, args []string, stdout io.Writer, api cishadow.Getter) (int, error) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	sha := fs.String("sha", "", "commit to test")
	repo := fs.String("repo", "myrgic/cogos", "owner/name")
	source := fs.String("source", "", "where to fetch from")
	branch := fs.String("branch", "main", "default branch")
	root := fs.String("root", ".", "where the shadow store is written")
	cache := fs.String("cache", defaultCache(), "git mirror and Go caches")
	work := fs.String("work", "", "per-run checkouts")
	jobs := fs.String("jobs", "", "comma-separated jobs to run")
	keep := fs.Bool("keep", false, "keep checkouts and logs")
	noCompare := fs.Bool("no-compare", false, "do not read GitHub")
	dryRun := fs.Bool("dry-run", false, "write nothing")
	if err := fs.Parse(args); err != nil {
		return 2, err
	}
	if fs.NArg() != 0 {
		return 2, fmt.Errorf("unexpected arguments %q", fs.Args())
	}
	if *cache == "" {
		return 2, errors.New("--cache is required (no home directory)")
	}
	if *work == "" {
		*work = defaultWork()
	}
	if *work == "" {
		return 2, errors.New("--work is required (no XDG_RUNTIME_DIR): name a private folder outside your home and outside the temp directory")
	}
	cfg := cishadow.Config{
		Repo:     *repo,
		Source:   *source,
		Branch:   *branch,
		WorkDir:  *work,
		CacheDir: *cache,
		Keep:     *keep,
	}
	if *jobs != "" {
		for _, j := range strings.Split(*jobs, ",") {
			if j = strings.TrimSpace(j); j != "" {
				cfg.Jobs = append(cfg.Jobs, j)
			}
		}
	}
	rec, err := cishadow.Run(ctx, cfg, *sha)
	if err != nil {
		return 1, err
	}
	if !*noCompare {
		if err := cishadow.Compare(ctx, api, &rec, time.Now()); err != nil {
			// Keep the run: the comparison can be made later.
			fmt.Fprintf(os.Stderr, "cog-ci-shadow run: %v (record kept without a comparison)\n", err)
		}
	}
	out := summary{SHA: rec.SHA, Passed: rec.Passed()}
	if rec.Comparison != nil {
		out.Verdict = rec.Comparison.Verdict
	}
	for i, j := range rec.Jobs {
		m := map[string]any{"name": j.Name, "status": j.Status, "seconds": int(j.Seconds)}
		if j.FailedStep != "" {
			m["failed_step"] = j.FailedStep
		}
		if len(j.Missing) > 0 {
			m["missing"] = j.Missing
		}
		if rec.Comparison != nil && i < len(rec.Comparison.Jobs) {
			m["actions"] = rec.Comparison.Jobs[i].ActionsConclusion
			m["verdict"] = rec.Comparison.Jobs[i].Verdict
		}
		out.Jobs = append(out.Jobs, m)
	}
	if !*dryRun {
		path, err := cishadow.WriteRecord(*root, rec)
		if err != nil {
			return 1, fmt.Errorf("write record: %w", err)
		}
		out.Record = path
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		return 1, err
	}
	if !out.Passed {
		return 3, nil
	}
	return 0, nil
}

// defaultWork puts run folders in the user's runtime directory, which is
// private to the user and lies outside both the home and the temp
// directory jobs get as TMPDIR: some of the repository's tests refuse a
// temp folder inside the user's home, and others refuse one that holds it
// (each job's HOME is in its run folder). With no runtime directory the
// caller must name one with --work. The runner checks the folder is a
// private directory this user owns, outside the temp directory.
func defaultWork() string {
	if d := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(d) {
		return filepath.Join(d, "cog-ci-shadow")
	}
	return ""
}
