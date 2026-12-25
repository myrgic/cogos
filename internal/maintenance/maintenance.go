// Package maintenance reads and writes maintenance windows: time-bound
// declarations that say what agents may do without asking while the window is
// open, for one org or one constellation.
//
// A window is one YAML file, .cog/config/maintenance/<name>.yaml. Its state is
// never stored: it is worked out from the reader's clock on every read, so a
// file nobody cleaned up reads as stale and grants nothing.
//
// A window is guidance to agents, not an access control. Nothing here answers
// an approval or widens a capability, and declared_by is a claim, as
// trustworthy as write access to the workspace's .cog/config.
package maintenance

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	APIVersion = "cog.os/v1"
	Kind       = "MaintenanceWindow"

	// MaxLength bounds a window. A longer one is more likely a mistyped end
	// than a real window, and the mistake would leave a grant standing.
	MaxLength = 7 * 24 * time.Hour

	maxText = 300
)

// ScopeKind is the level a window is declared at.
type ScopeKind string

const (
	ScopeOrg           ScopeKind = "org"
	ScopeConstellation ScopeKind = "constellation"
)

// Scope names one org or one constellation. There is no "all constellations":
// every window says which one it covers.
type Scope struct {
	Kind ScopeKind `yaml:"kind" json:"kind"`
	Name string    `yaml:"name" json:"name"`
}

func (s Scope) String() string { return string(s.Kind) + ":" + s.Name }

// ParseScope reads "org:<name>" or "constellation:<name>".
func ParseScope(v string) (Scope, error) {
	kind, name, ok := strings.Cut(v, ":")
	s := Scope{Kind: ScopeKind(kind), Name: name}
	if !ok {
		return s, fmt.Errorf("scope %q: want org:<name> or constellation:<name>", v)
	}
	return s, s.validate()
}

func (s Scope) validate() error {
	if s.Kind != ScopeOrg && s.Kind != ScopeConstellation {
		return fmt.Errorf("scope kind %q: want org or constellation", s.Kind)
	}
	if !nameRe.MatchString(s.Name) {
		return fmt.Errorf("scope name %q: want lowercase letters, digits and dashes", s.Name)
	}
	return nil
}

// Window is one declared maintenance window.
type Window struct {
	Name  string `json:"name"`
	Scope Scope  `json:"scope"`
	// Members lists the nodes or resources the window covers. Empty means
	// everything that belongs to the scope.
	Members []string  `json:"members,omitempty"`
	Starts  time.Time `json:"starts"`
	Ends    time.Time `json:"ends"`
	// Allows is what agents may do without asking while the window is open.
	Allows []string `json:"allows"`
	// StillAsk is what needs a person's go-ahead even then.
	StillAsk   []string `json:"still_ask,omitempty"`
	Conduct    string   `json:"conduct,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	DeclaredBy string   `json:"declared_by"`
}

// State is where a window stands against a clock.
type State string

const (
	StateScheduled State = "scheduled"
	StateActive    State = "active"
	StateStale     State = "stale"
)

// StateAt works out the window's state. The end is exclusive.
func (w Window) StateAt(now time.Time) State {
	switch {
	case now.Before(w.Starts):
		return StateScheduled
	case now.Before(w.Ends):
		return StateActive
	}
	return StateStale
}

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// Validate reports the first thing wrong with the window.
func (w Window) Validate() error {
	if !nameRe.MatchString(w.Name) {
		return fmt.Errorf("name %q: want lowercase letters, digits and dashes", w.Name)
	}
	if err := w.Scope.validate(); err != nil {
		return err
	}
	if w.Starts.IsZero() || w.Ends.IsZero() {
		return errors.New("starts and ends are both required")
	}
	if !w.Ends.After(w.Starts) {
		return errors.New("ends must be after starts")
	}
	if w.Ends.Sub(w.Starts) > MaxLength {
		return fmt.Errorf("window is longer than %d days", int(MaxLength.Hours()/24))
	}
	if len(w.Allows) == 0 {
		return errors.New("allows is empty: say what the window permits")
	}
	if w.DeclaredBy == "" {
		return errors.New("declared_by is required")
	}
	texts := append([]string{w.Conduct, w.Reason, w.DeclaredBy}, w.Allows...)
	texts = append(append(texts, w.StillAsk...), w.Members...)
	for _, t := range texts {
		// These lines go into agents' context, one per line.
		if len(t) > maxText || strings.ContainsAny(t, "\r\n") {
			return fmt.Errorf("text must be one line of at most %d bytes: %.40q", maxText, t)
		}
	}
	for _, list := range [][]string{w.Allows, w.StillAsk, w.Members} {
		for _, t := range list {
			if strings.TrimSpace(t) == "" {
				return errors.New("allows, still_ask and members cannot hold an empty entry")
			}
		}
	}
	return nil
}

// Problem is a declaration that could not be read. It grants nothing.
type Problem struct {
	File string `json:"file"`
	Err  string `json:"error"`
}

// Set is every declaration found in a workspace.
type Set struct {
	Windows  []Window  `json:"windows"`
	Problems []Problem `json:"problems,omitempty"`
}

// Dir is where a workspace keeps its windows.
func Dir(workspaceRoot string) string {
	return filepath.Join(workspaceRoot, ".cog", "config", "maintenance")
}

func path(workspaceRoot, name string) string {
	return filepath.Join(Dir(workspaceRoot), name+".yaml")
}

// Load reads every window in the workspace, ordered by end time. A bad file
// becomes a Problem and does not hide the others.
func Load(workspaceRoot string) (Set, error) {
	var set Set
	entries, err := os.ReadDir(Dir(workspaceRoot))
	if errors.Is(err, os.ErrNotExist) {
		return set, nil
	}
	if err != nil {
		return set, err
	}
	for _, e := range entries {
		ext := filepath.Ext(e.Name())
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") || (ext != ".yaml" && ext != ".yml") {
			continue
		}
		if ext == ".yml" {
			// Declare and Clear address <name>.yaml only, so a window kept here
			// could be neither replaced nor cleared. Say so, don't skip it.
			set.Problems = append(set.Problems, Problem{File: e.Name(), Err: "rename it to end in .yaml"})
			continue
		}
		w, err := read(filepath.Join(Dir(workspaceRoot), e.Name()))
		if err != nil {
			set.Problems = append(set.Problems, Problem{File: e.Name(), Err: err.Error()})
			continue
		}
		set.Windows = append(set.Windows, w)
	}
	sort.SliceStable(set.Windows, func(i, j int) bool {
		return set.Windows[i].Ends.Before(set.Windows[j].Ends)
	})
	return set, nil
}

// document is the file's shape. Times stay strings so that only RFC 3339 with
// an offset is accepted: YAML would read a bare date-time as UTC and move the
// window by the declarer's offset.
type document struct {
	APIVersion string   `yaml:"apiVersion"`
	Kind       string   `yaml:"kind"`
	Name       string   `yaml:"name"`
	Scope      Scope    `yaml:"scope"`
	Members    []string `yaml:"members,omitempty"`
	Starts     string   `yaml:"starts"`
	Ends       string   `yaml:"ends"`
	Allows     []string `yaml:"allows"`
	StillAsk   []string `yaml:"still_ask,omitempty"`
	Conduct    string   `yaml:"conduct,omitempty"`
	Reason     string   `yaml:"reason,omitempty"`
	DeclaredBy string   `yaml:"declared_by"`
}

func read(file string) (Window, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return Window{}, err
	}
	var d document
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&d); err != nil {
		return Window{}, err
	}
	if err := dec.Decode(new(document)); !errors.Is(err, io.EOF) {
		return Window{}, errors.New("want one window per file")
	}
	if d.APIVersion != APIVersion || d.Kind != Kind {
		return Window{}, fmt.Errorf("want apiVersion %s and kind %s", APIVersion, Kind)
	}
	if d.Name+filepath.Ext(file) != filepath.Base(file) {
		return Window{}, fmt.Errorf("name %q does not match the file name", d.Name)
	}
	starts, err := time.Parse(time.RFC3339, d.Starts)
	if err != nil {
		return Window{}, fmt.Errorf("starts: %w", err)
	}
	ends, err := time.Parse(time.RFC3339, d.Ends)
	if err != nil {
		return Window{}, fmt.Errorf("ends: %w", err)
	}
	w := Window{
		Name: d.Name, Scope: d.Scope, Members: d.Members, Starts: starts, Ends: ends,
		Allows: d.Allows, StillAsk: d.StillAsk, Conduct: d.Conduct, Reason: d.Reason,
		DeclaredBy: d.DeclaredBy,
	}
	return w, w.Validate()
}

// Declare writes a new window. It refuses to replace one: an open window is
// extended by clearing it and declaring again, which leaves both on record.
func Declare(workspaceRoot string, w Window) error {
	if err := w.Validate(); err != nil {
		return err
	}
	data, err := yaml.Marshal(document{
		APIVersion: APIVersion, Kind: Kind, Name: w.Name, Scope: w.Scope, Members: w.Members,
		Starts: w.Starts.Format(time.RFC3339), Ends: w.Ends.Format(time.RFC3339),
		Allows: w.Allows, StillAsk: w.StillAsk, Conduct: w.Conduct, Reason: w.Reason,
		DeclaredBy: w.DeclaredBy,
	})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(Dir(workspaceRoot), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path(workspaceRoot, w.Name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("window %q already exists; clear it first", w.Name)
	}
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return errors.Join(err, f.Close())
}

// Clear removes a window, whatever its state, and even if it cannot be read.
func Clear(workspaceRoot, name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("name %q: want lowercase letters, digits and dashes", name)
	}
	err := os.Remove(path(workspaceRoot, name))
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("no window named %q", name)
	}
	return err
}
