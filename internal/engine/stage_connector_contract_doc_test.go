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

// contractLoopFields is what a client steers by, by the file that answers
// with it: how it pages, resumes, folds and retries. Most are one word, which
// the snake_case scan above cannot tell from prose.
var contractLoopFields = map[string][]string{
	"mcp_stage_events.go": {"cursor", "events", "more", "gaps", "log", "seq", "kind", "actor", "hlc", "withheld",
		"message", "item", "op", "fields", "superseded", "truncated"},
	"mcp_stage_sync.go": {"cursor", "inbox", "more", "older", "filtered", "board_changed", "board",
		"id", "rev", "from", "text", "ts", "thread", "origin", "truncated", "files", "digest"},
	"mcp_stage_board.go":         {"board_rev", "items", "item", "more", "offset", "item_id", "written", "retryable"},
	"mcp_stage_post.go":          {"error", "retryable", "message_id", "run_id", "state", "cursor"},
	"mcp_stage_work.go":          {"runs", "more", "next_offset", "created", "report_at"},
	"mcp_stage_file_transfer.go": {"next_offset", "more", "encoding", "content"},
	"mcp_stage_files.go":         {"files", "offset", "more"},
	"mcp_stage_rooms.go":         {"rooms", "offset", "more", "total"},
}

// TestStageContractDoc_LoopFields: each field a client loops on is named in
// the contract and is still a key of the answers written in that file
// (`{"more", more}`), not merely a word in it. The names only: what a field
// means is for the two-client test and the tools' own tests.
func TestStageContractDoc_LoopFields(t *testing.T) {
	raw, err := os.ReadFile(stageContractDoc)
	if err != nil {
		t.Fatal(err)
	}
	named := map[string]bool{}
	for _, span := range regexp.MustCompile("`([^`\n]+)`").FindAllStringSubmatch(string(raw), -1) {
		for _, word := range regexp.MustCompile(`[a-z_]+`).FindAllString(span[1], -1) {
			named[word] = true
		}
	}
	for _, file := range slices.Sorted(maps.Keys(contractLoopFields)) {
		code, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range contractLoopFields[file] {
			if !strings.Contains(string(code), `{"`+f+`", `) {
				t.Errorf("%s answers with no field `%s`, which the contract has clients loop on", file, f)
			}
			if !named[f] {
				t.Errorf("the contract does not name `%s` (%s)", f, file)
			}
		}
	}
}
