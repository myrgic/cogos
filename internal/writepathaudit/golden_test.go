package writepathaudit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeFixtureModule creates a one-file module whose single write site sits
// after `pad` leading lines of padding.
func writeFixtureModule(t *testing.T, pad string, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module fixture\n\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := "package fixture\n\nimport \"os\"\n\n" + pad + body
	if err := os.WriteFile(filepath.Join(dir, "w.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

const fixtureWrite = `func saveState() error {
	return os.WriteFile(".cog/state/a.json", nil, 0o644)
}
`

func scanFixture(t *testing.T, dir string) *Report {
	t.Helper()
	r, err := Scan(dir)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if r.Summary.Total == 0 {
		t.Fatalf("fixture scan found no write sites")
	}
	return r
}

func goldenOf(t *testing.T, r *Report) (string, string) {
	return string(marshalReport(t, r)), NormalizeMarkdown(RenderMarkdown(r))
}

// A pure line shift (blank lines and comments inserted above the write
// site) must not change what the gate compares.
func TestGoldenView_IgnoresLineShifts(t *testing.T) {
	base := scanFixture(t, writeFixtureModule(t, "", fixtureWrite))
	shifted := scanFixture(t, writeFixtureModule(t, "// c1\n// c2\n\n\n\n// c3\nvar _ = 1\n\n", fixtureWrite))
	if base.Sites[0].Line == shifted.Sites[0].Line {
		t.Fatalf("fixture did not shift the line (both %d)", base.Sites[0].Line)
	}
	bj, bm := goldenOf(t, base)
	sj, sm := goldenOf(t, shifted)
	if bj != sj {
		t.Errorf("JSON golden view changed on a pure line shift:\n%s\n---\n%s", bj, sj)
	}
	if bm != sm {
		t.Errorf("normalized markdown changed on a pure line shift")
	}
	if strings.Contains(bj, `"line"`) {
		t.Errorf("golden JSON still carries line numbers")
	}
	if !strings.Contains(RenderMarkdown(shifted), "w.go:") {
		t.Errorf("markdown report lost its human-readable file:line")
	}
}

// Anything that is a real change in WHAT or WHERE must still differ.
func TestGoldenView_StillDetectsRealChanges(t *testing.T) {
	base := scanFixture(t, writeFixtureModule(t, "", fixtureWrite))
	bj, bm := goldenOf(t, base)

	cases := map[string]string{
		"changed pattern": strings.Replace(fixtureWrite, "a.json", "b.json", 1),
		"moved function":  strings.Replace(fixtureWrite, "saveState", "persistState", 1),
		"added site":      fixtureWrite + "\nfunc other() error {\n\treturn os.WriteFile(\".cog/state/c.json\", nil, 0o644)\n}\n",
		"removed site":    "func saveState() error { return nil }\nvar _ = os.Getenv\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			mod := scanFixtureAllowEmpty(t, writeFixtureModule(t, "", body))
			mj, mm := goldenOf(t, mod)
			if mj == bj {
				t.Errorf("JSON golden view did not change")
			}
			if mm == bm {
				t.Errorf("normalized markdown did not change")
			}
		})
	}
}

func scanFixtureAllowEmpty(t *testing.T, dir string) *Report {
	t.Helper()
	r, err := Scan(dir)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	return r
}

// A write inside an anonymous function is labelled with the literal's source
// line ("func literal (line N)"); a line shift above it must not change the
// golden either (cog-review on #740).
const fixtureLiteralWrite = `func run() error {
	save := func() error {
		return os.WriteFile(".cog/state/a.json", nil, 0o644)
	}
	return save()
}
`

func TestGoldenView_IgnoresLineShiftsInFuncLiterals(t *testing.T) {
	base := scanFixture(t, writeFixtureModule(t, "", fixtureLiteralWrite))
	shifted := scanFixture(t, writeFixtureModule(t, "// c1\n// c2\n\n\nvar _ = 1\n\n", fixtureLiteralWrite))
	if !strings.Contains(base.Sites[0].Func, "func literal (line") {
		t.Fatalf("fixture site is not labelled as a func literal: %q", base.Sites[0].Func)
	}
	if base.Sites[0].Func == shifted.Sites[0].Func {
		t.Fatalf("fixture did not shift the literal's line (both %q)", base.Sites[0].Func)
	}
	bj, bm := goldenOf(t, base)
	sj, sm := goldenOf(t, shifted)
	if bj != sj {
		t.Errorf("JSON golden view changed on a pure line shift above a func literal:\n%s\n---\n%s", bj, sj)
	}
	if bm != sm {
		t.Errorf("normalized markdown changed on a pure line shift above a func literal")
	}
	if strings.Contains(bj, "(line ") {
		t.Errorf("golden JSON still carries a func-literal line number")
	}
	// A real change inside the literal still shows.
	moved := scanFixture(t, writeFixtureModule(t, "", strings.Replace(fixtureLiteralWrite, "a.json", "b.json", 1)))
	if mj, _ := goldenOf(t, moved); mj == bj {
		t.Errorf("JSON golden view did not change when the literal's write path changed")
	}
}
