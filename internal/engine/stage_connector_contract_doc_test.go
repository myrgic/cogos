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
	// The irc_ tools answer with the relay's own types.
	relay, err := filepath.Glob("../providers/ircrelay/*.go")
	if err != nil || len(relay) == 0 {
		t.Fatalf("no relay sources: %v", err)
	}
	var code strings.Builder
	for _, f := range append(files, relay...) {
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

// contractLoopFields is what a client steers by, by the tool that answers with
// it: how it pages, resumes, folds and retries. A field inside another has its
// path. The two-client test requires each of them in a real answer. Left out is
// `gaps`, which only a damaged log has (TestStageRoomEvents_SaysWhereALogIsBroken).
var contractLoopFields = map[string][]string{
	"list_rooms":  {"rooms.id", "total", "offset", "more"},
	"attach_room": {"binding_id", "room_id", "error", "retryable", "rooms.id", "callsign"},
	"room_events": {"cursor", "more", "events.log", "events.seq", "events.kind", "events.actor", "events.hlc", "events.withheld",
		"events.message.id", "events.message.rev", "events.message.from", "events.message.origin.actor", "events.message.origin.callsign", "events.message.text",
		"events.message.truncated", "events.message.files.digest",
		"events.item.id", "events.item.op", "events.item.fields", "events.item.superseded"},
	"stage_sync": {"cursor", "more", "older", "filtered", "board_changed", "board",
		"inbox.id", "inbox.rev", "inbox.from", "inbox.origin.actor", "inbox.origin.callsign", "inbox.text", "inbox.ts", "inbox.thread", "inbox.truncated", "inbox.files.digest"},
	"read_board":       {"board_rev", "items.id", "offset", "more", "item.id", "item.author", "item.by.role", "item.origin.actor", "item.stamp.callsign"},
	"write_board":      {"item_id", "board_rev", "written", "error", "retryable"},
	"post_message":     {"message_id", "run_id"},
	"await_run":        {"state", "cursor"},
	"delegate_task":    {"run_id", "card_id", "created"},
	"list_runs":        {"runs.run_id", "runs.state", "runs.mine", "more"},
	"read_work_brief":  {"content", "next_offset", "report_at"},
	"upload_file":      {"digest"},
	"fetch_attachment": {"content", "encoding", "next_offset", "more"},
	"list_files":       {"files.digest", "offset", "more"},
	"fetch_message":    {"text", "rev", "offset", "total", "next_offset"},
}

// TestStageContractDoc_LoopFields: the contract names each field that a client
// loops on. That the tools answer with it is the two-client test's to show.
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
	for _, tool := range slices.Sorted(maps.Keys(contractLoopFields)) {
		for _, path := range contractLoopFields[tool] {
			for f := range strings.SplitSeq(path, ".") {
				if !named[f] {
					t.Errorf("the contract does not name `%s` (%s of %s)", f, path, tool)
				}
			}
		}
	}
}
