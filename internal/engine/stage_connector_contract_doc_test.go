package engine

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const stageContractDoc = "../../docs/stage-connector-contract.md"

// contractToolNames is the first column of the contract's table of tools.
func contractToolNames(t *testing.T, doc string) []string {
	t.Helper()
	_, section, ok := strings.Cut(doc, "\n## Tools\n")
	if !ok {
		t.Fatal(`the contract has no "## Tools" section`)
	}
	section, _, _ = strings.Cut(section, "\n## ")
	var names []string
	for _, line := range strings.Split(section, "\n") {
		if cells := strings.Split(line, "|"); len(cells) > 2 {
			for _, m := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(cells[1], -1) {
				names = append(names, m[1])
			}
		}
	}
	return names
}

// TestStageContractDoc_NamesEveryTool: the contract's table is the stage tool
// set, no tool missing and none that does not exist.
func TestStageContractDoc_NamesEveryTool(t *testing.T) {
	raw, err := os.ReadFile(stageContractDoc)
	if err != nil {
		t.Fatal(err)
	}
	got := slices.Sorted(slices.Values(contractToolNames(t, string(raw))))
	want := slices.Sorted(slices.Values(stageToolNames))
	if !slices.Equal(got, want) {
		t.Errorf("the contract's tools differ from stageToolNames:\n doc  %v\n code %v", got, want)
	}
}

// TestStageContractDoc_NamesExist: every snake_case name the contract sets in
// code, a tool, an argument or a field, is still a string in the stage code.
// So a tool or field that is renamed or dropped cannot stay in the prose.
func TestStageContractDoc_NamesExist(t *testing.T) {
	raw, err := os.ReadFile(stageContractDoc)
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("*stage*.go")
	if err != nil {
		t.Fatal(err)
	}
	var code strings.Builder
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		code.Write(b)
	}
	src := code.String()

	snake := regexp.MustCompile(`\b[a-z]+(?:_[a-z]+)+\b`)
	names := map[string]bool{}
	for _, span := range regexp.MustCompile("`([^`\n]+)`").FindAllStringSubmatch(string(raw), -1) {
		if strings.Contains(span[1], ".go") { // a source file
			continue
		}
		for _, n := range snake.FindAllString(span[1], -1) {
			names[n] = true
		}
	}
	if len(names) < len(stageToolNames) {
		t.Fatalf("found only %d names in the contract; the scan is broken", len(names))
	}
	for _, n := range slices.Sorted(maps.Keys(names)) {
		if !strings.Contains(src, `"`+n+`"`) && !strings.Contains(src, `"`+n+`,omitempty"`) {
			t.Errorf("the contract names `%s`, which the stage code does not", n)
		}
	}
}
