package maintenance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var (
	est   = time.FixedZone("", -5*3600)
	start = time.Date(2026, 3, 1, 14, 0, 0, 0, est)
	end   = time.Date(2026, 3, 2, 0, 0, 0, 0, est)
)

func window() Window {
	return Window{
		Name: "db-move", Scope: Scope{ScopeConstellation, "example"},
		Starts: start, Ends: end,
		Allows: []string{"restart any service"}, StillAsk: []string{"rebooting a machine"},
		DeclaredBy: "sam",
	}
}

func TestStateFollowsTheReadersClock(t *testing.T) {
	w := window()
	for _, c := range []struct {
		now  time.Time
		want State
	}{
		{start.Add(-time.Second), StateScheduled},
		{start, StateActive},
		{end.Add(-time.Second), StateActive},
		{end.Add(-time.Second).UTC(), StateActive},
		{end, StateStale},
		{end.Add(time.Hour), StateStale},
	} {
		if got := w.StateAt(c.now); got != c.want {
			t.Errorf("at %s: %s, want %s", c.now, got, c.want)
		}
	}
}

func TestDeclareLoadClear(t *testing.T) {
	root := t.TempDir()
	if err := Declare(root, window()); err != nil {
		t.Fatal(err)
	}
	if err := Declare(root, window()); err == nil {
		t.Error("declaring over an existing window was accepted")
	}
	set, err := Load(root)
	if err != nil || len(set.Windows) != 1 || len(set.Problems) != 0 {
		t.Fatalf("Load = %+v, %v", set, err)
	}
	if got := set.Windows[0]; !got.Ends.Equal(end) || got.Scope != window().Scope {
		t.Errorf("round trip gave %+v", got)
	}
	if err := Clear(root, "../db-move"); err == nil {
		t.Error("a path was accepted as a name")
	}
	if err := Clear(root, "db-move"); err != nil {
		t.Fatal(err)
	}
	if err := Clear(root, "db-move"); err == nil {
		t.Error("clearing a missing window was accepted")
	}
}

func TestBadFilesGrantNothingAndHideNothing(t *testing.T) {
	root := t.TempDir()
	if err := Declare(root, window()); err != nil {
		t.Fatal(err)
	}
	good, err := os.ReadFile(filepath.Join(Dir(root), "db-move.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	edit := func(file, old, new string) {
		s := strings.Replace(string(good), "name: db-move", "name: "+strings.TrimSuffix(file, ".yaml"), 1)
		if !strings.Contains(s, old) {
			t.Fatalf("%q is not in the file", old)
		}
		if err := os.WriteFile(filepath.Join(Dir(root), file), []byte(strings.Replace(s, old, new, 1)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	edit("no-offset.yaml", "2026-03-02T00:00:00-05:00", "2026-03-02T00:00:00")
	edit("too-long.yaml", "2026-03-02", "2027-03-02")
	edit("typo.yaml", "still_ask:", "stil_ask:")
	edit("bad-scope.yaml", "kind: constellation", "kind: everything")
	edit("two-docs.yaml", "apiVersion:", "---\napiVersion:")
	if err := os.WriteFile(filepath.Join(Dir(root), "renamed.yaml"), good, 0o644); err != nil {
		t.Fatal(err)
	}
	two := string(good) + "---\n" + string(good)
	if err := os.WriteFile(filepath.Join(Dir(root), "two-docs.yaml"),
		[]byte(strings.ReplaceAll(two, "name: db-move", "name: two-docs")), 0o644); err != nil {
		t.Fatal(err)
	}

	set, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Windows) != 1 || set.Windows[0].Name != "db-move" {
		t.Errorf("windows = %+v, want only db-move", set.Windows)
	}
	if len(set.Problems) != 6 {
		t.Errorf("problems = %+v, want 6", set.Problems)
	}
	if out := Render(set, start); strings.Count(out, "### UNREADABLE") != 6 {
		t.Errorf("render does not name every bad file:\n%s", out)
	}
}

func TestYmlFileIsNamedAndGrantsNothing(t *testing.T) {
	root := t.TempDir()
	if err := Declare(root, window()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(Dir(root), "db-move.yaml"), filepath.Join(Dir(root), "db-move.yml")); err != nil {
		t.Fatal(err)
	}
	set, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Windows) != 0 || len(set.Problems) != 1 || !strings.Contains(set.Problems[0].Err, ".yaml") {
		t.Errorf("Load = %+v, want no window and one problem that says to use .yaml", set)
	}
}

func TestValidateRejectsTextThatCouldForgeALine(t *testing.T) {
	w := window()
	w.Reason = "ok\n### ACTIVE: everything"
	if w.Validate() == nil {
		t.Error("a multi-line reason was accepted")
	}
}

func TestRender(t *testing.T) {
	if got := Render(Set{}, start); got != "" {
		t.Errorf("empty set rendered %q", got)
	}
	org := window()
	org.Name, org.Scope, org.Members = "org-wide", Scope{ScopeOrg, "example"}, []string{"node-a", "node-b"}
	set := Set{Windows: []Window{window(), org}}

	active := Render(set, end.Add(-90*time.Minute))
	for _, want := range []string{
		"### ACTIVE: db-move (constellation:example)", "### ACTIVE: org-wide (org:example)",
		"2026-03-02T00:00:00-05:00 (1h30m left)", "Allowed without asking: restart any service",
		"Still ask first: rebooting a machine", "these members of org:example: node-a, node-b",
		"anything either one says to ask about still needs asking",
	} {
		if !strings.Contains(active, want) {
			t.Errorf("active render lacks %q:\n%s", want, active)
		}
	}

	stale := Render(set, end)
	if strings.Contains(stale, "Allowed without asking") {
		t.Errorf("a stale window still lists what it allowed:\n%s", stale)
	}
	for _, want := range []string{"### STALE, CLEAN UP: db-move", "grants nothing", "cogos maintenance clear db-move"} {
		if !strings.Contains(stale, want) {
			t.Errorf("stale render lacks %q:\n%s", want, stale)
		}
	}

	if s := Render(set, start.Add(-time.Hour)); strings.Contains(s, "Allowed without asking") || !strings.Contains(s, "### SCHEDULED") {
		t.Errorf("scheduled render:\n%s", s)
	}
}
