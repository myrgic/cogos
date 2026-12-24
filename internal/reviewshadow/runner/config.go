package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"time"
)

// Config is the node-local configuration of the shadow runner. PROTOTYPE.
// It lives outside the repository (by default ~/.cog/etc/review-shadow.json)
// because it names models, commands and endpoints, none of which belong in a
// public tree. It has no field for an API key: the CLI reviewer relies on the
// command's own login and the HTTP reviewer sends no credentials.
type Config struct {
	// Repo is the default owner/name to read.
	Repo string `json:"repo,omitempty"`
	// GateModel is the live cog-review gate's effective reviewer model.
	// Left empty, the live gate's record reads as unreviewed.
	GateModel string `json:"gate_model,omitempty"`
	// AuthorFamily is the model family that wrote the change, if known.
	AuthorFamily string `json:"author_family,omitempty"`
	// MaxAge is how old a verdict may be and still pass (Go duration).
	MaxAge string `json:"max_age,omitempty"`
	// MaxDiffBytes caps the diff a blind reviewer is given; a larger diff
	// is not reviewed at all.
	MaxDiffBytes int `json:"max_diff_bytes,omitempty"`
	// MaxPages caps how many pages of each GitHub list are read.
	MaxPages int `json:"max_pages,omitempty"`
	// Reviewers maps each review/ai step name in the workflow to its
	// reviewer.
	Reviewers map[string]ReviewerConfig `json:"reviewers"`
}

// ReviewerConfig configures one blind reviewer.
type ReviewerConfig struct {
	// Kind is "cli" or "http".
	Kind string `json:"kind"`
	// Class is the workflow reviewer token this reviewer stands for
	// (sonnet or local); the step's reviewer attribute must allow it.
	Class string `json:"class"`
	// Model is the model the reviewer uses, recorded on the verdict.
	Model string `json:"model"`
	// Command (cli) is the program and its arguments; "{model}" is
	// replaced with Model. The prompt arrives on stdin.
	Command []string `json:"command,omitempty"`
	// Envelope (cli) is "" for a bare JSON verdict on stdout, or "result"
	// for a JSON object whose result string holds it.
	Envelope string `json:"envelope,omitempty"`
	// Workdir (cli) is where each review's fresh temporary directory is
	// made (default: the system temp directory). The command runs in a
	// "work" directory inside it, with HOME and TMPDIR pointing at "home"
	// and "tmp" beside it, all removed after the review. It must be
	// absolute, and neither be, hold nor lie inside the operator's home or
	// any reviewer's Home (CheckWorkdir).
	Workdir string `json:"workdir,omitempty"`
	// Home (cli, unix only) is a dedicated login profile for this reviewer,
	// used as HOME in place of the fresh per-review one, for a command
	// that must stay logged in. It must be an existing directory, not a
	// link, owned by this user with mode 0700, not the operator's home or
	// inside it, and not shared with or nested in another reviewer's.
	// The command's own sessions persist there.
	Home string `json:"home,omitempty"`
	// EnvAllow (cli) names extra environment variables the command gets,
	// beyond PATH and locale and terminal settings. Names only. CheckEnvAllow
	// refuses names on a best-effort denylist (credential-looking names,
	// pointers at the operator's config, agents and sessions, and the names
	// the runner sets); it cannot tell what an unremarkable name holds, so
	// list only what the command needs.
	//
	// The command must run with its tools disabled (for the Claude Code
	// CLI, flags that allow no tools); the runner cannot enforce that, and
	// refuses a review only when its tool canary sees a file read.
	EnvAllow []string `json:"env_allow,omitempty"`
	// Endpoint (http) is the full OpenAI-compatible chat completions URL.
	Endpoint string `json:"endpoint,omitempty"`
	// Timeout is how long one review may take (Go duration).
	Timeout string `json:"timeout,omitempty"`
}

// Defaults for unset Config fields. The diff cap matches the live gate's.
const (
	DefaultMaxAge       = 24 * time.Hour
	DefaultMaxDiffBytes = 400000
	DefaultMaxPages     = 20
	defaultTimeout      = 15 * time.Minute
)

// LoadConfig reads a Config strictly: unknown keys (an api_key among them)
// and trailing data are errors. Every config names a command the runner
// runs as the operator (and may name a credential option), so whoever can
// edit it decides what runs and where a credential goes: the file is
// refused if it is a symbolic link or not a regular file, and (unix) if it
// is not owned by this user, is writable by its group or by others, or its
// directory is writable by its group or by others (sticky or not), or a
// directory above that is writable by its group or by others and not
// sticky, or its directory or one above it is owned by anyone but this user
// or root (checkConfigFile, checkConfigDir). Off unix only the link and
// regular-file checks apply.
func LoadConfig(path string) (Config, error) {
	lfi, err := os.Lstat(path)
	if err != nil {
		return Config{}, err
	}
	if lfi.Mode()&fs.ModeSymlink != 0 {
		return Config{}, fmt.Errorf("runner config %s: is a symbolic link; refusing it", path)
	}
	if !lfi.Mode().IsRegular() {
		return Config{}, fmt.Errorf("runner config %s: not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return Config{}, err
	}
	defer f.Close()
	// The file checked is the file read: Stat on the open descriptor, and
	// it must be the file Lstat saw (not swapped for a link in between).
	fi, err := f.Stat()
	if err != nil {
		return Config{}, err
	}
	if !os.SameFile(lfi, fi) {
		return Config{}, fmt.Errorf("runner config %s: changed while it was opened", path)
	}
	if err := checkConfigFile(fi); err != nil {
		return Config{}, fmt.Errorf("runner config %s: %w; it must be owned by this user and writable by no one else", path, err)
	}
	if err := checkConfigDir(filepath.Dir(path)); err != nil {
		return Config{}, fmt.Errorf("runner config %s: %w", path, err)
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return Config{}, err
	}
	return ParseConfig(raw)
}

// ParseConfig decodes and checks a Config.
func ParseConfig(raw []byte) (Config, error) {
	if err := strictKeys(raw, reflect.TypeOf(Config{})); err != nil {
		return Config{}, fmt.Errorf("runner config: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return Config{}, fmt.Errorf("runner config: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return Config{}, errors.New("runner config: trailing data")
	}
	if _, err := c.Durations(); err != nil {
		return Config{}, err
	}
	if _, err := c.BuildReviewers(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// Durations returns MaxAge with its default applied.
func (c Config) Durations() (time.Duration, error) {
	if c.MaxAge == "" {
		return DefaultMaxAge, nil
	}
	d, err := time.ParseDuration(c.MaxAge)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("runner config: max_age %q is not a positive duration", c.MaxAge)
	}
	return d, nil
}

// Limits returns MaxDiffBytes and MaxPages with their defaults applied.
func (c Config) Limits() (maxDiff, maxPages int) {
	maxDiff, maxPages = c.MaxDiffBytes, c.MaxPages
	if maxDiff <= 0 {
		maxDiff = DefaultMaxDiffBytes
	}
	if maxPages <= 0 {
		maxPages = DefaultMaxPages
	}
	return maxDiff, maxPages
}

// BuildReviewers turns the reviewer configs into Reviewers, by step name.
func (c Config) BuildReviewers() (map[string]Reviewer, error) {
	out := map[string]Reviewer{}
	var errs []error
	names := make([]string, 0, len(c.Reviewers))
	for n := range c.Reviewers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		rc := c.Reviewers[name]
		r, err := rc.build()
		if err != nil {
			errs = append(errs, fmt.Errorf("runner config: reviewer %q: %w", name, err))
			continue
		}
		out[name] = r
	}
	// No reviewer's per-review folders may land in the operator's home or
	// in any reviewer's login profile.
	var homes []string
	for _, n := range names {
		homes = append(homes, c.Reviewers[n].Home)
	}
	for _, n := range names {
		if rc := c.Reviewers[n]; rc.Kind == "cli" {
			if err := CheckWorkdir(rc.Workdir, homes...); err != nil {
				errs = append(errs, fmt.Errorf("runner config: reviewer %q: %w", n, err))
			}
		}
	}
	// Two reviewers sharing a login profile could read each other's
	// sessions, which breaks the blind.
	for i, a := range names {
		for _, b := range names[i+1:] {
			ha, hb := c.Reviewers[a].Home, c.Reviewers[b].Home
			if ha == "" || hb == "" {
				continue
			}
			ra, rb := realPath(ha), realPath(hb)
			if within(ra, rb) || within(rb, ra) {
				errs = append(errs, fmt.Errorf("runner config: reviewers %q and %q share a home (one is the other or inside it)", a, b))
			}
		}
	}
	return out, errors.Join(errs...)
}

func (rc ReviewerConfig) build() (Reviewer, error) {
	if strings.TrimSpace(rc.Model) == "" {
		return nil, errors.New("model is empty")
	}
	if rc.Class == "" {
		return nil, errors.New("class is empty")
	}
	timeout := defaultTimeout
	if rc.Timeout != "" {
		d, err := time.ParseDuration(rc.Timeout)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("timeout %q is not a positive duration", rc.Timeout)
		}
		timeout = d
	}
	switch rc.Kind {
	case "cli":
		if len(rc.Command) == 0 || strings.TrimSpace(rc.Command[0]) == "" {
			return nil, errors.New("a cli reviewer needs a command")
		}
		if rc.Endpoint != "" {
			return nil, errors.New("a cli reviewer takes no endpoint")
		}
		if rc.Envelope != "" && rc.Envelope != "result" {
			return nil, fmt.Errorf("envelope %q: want \"\" or \"result\"", rc.Envelope)
		}
		if err := CheckEnvAllow(rc.EnvAllow); err != nil {
			return nil, err
		}
		if rc.Home != "" {
			if err := CheckHome(rc.Home); err != nil {
				return nil, err
			}
		}
		return CLIReviewer{Command: rc.Command, ModelID: rc.Model, ClassTok: rc.Class, Envelope: rc.Envelope, Workdir: rc.Workdir, Home: rc.Home, EnvAllow: rc.EnvAllow, Timeout: timeout}, nil
	case "http":
		if len(rc.Command) != 0 || rc.Envelope != "" || rc.Workdir != "" || rc.Home != "" || len(rc.EnvAllow) != 0 {
			return nil, errors.New("an http reviewer takes only an endpoint")
		}
		if _, err := checkEndpoint(rc.Endpoint); err != nil {
			return nil, err
		}
		return HTTPReviewer{Endpoint: rc.Endpoint, ModelID: rc.Model, ClassTok: rc.Class, Timeout: timeout}, nil
	}
	return nil, fmt.Errorf("kind %q: want cli or http", rc.Kind)
}

// realPath resolves links where it can, for comparing directories.
func realPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}
