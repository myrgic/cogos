// mcp_stage_tools.go — Stage connector tools served natively by the kernel
// on the scoped "stage" tool set (mcp_tool_sets.go).
//
// Each tool here keeps the exact name, title, annotations, arguments and
// result text (memory_search: the result's original fields) of its twin on the Python Stage connector (stage-python
// mcp_connector.py, frozen at 611027f), so an existing seat sees no
// difference when the door moves to the kernel
// (docs/rfc-drafts/stage-into-the-kernel.md §9, tool-contract continuity).
// Names are the Python names, not cog_* aliases (Chaz, 2026-12-13 00:44Z,
// relayed via Cog on Duet: gap tools keep their names; tool scoping stays a
// separate server per tool set behind /mcp).
//
// Result shape. The Python tools return a str. FastMCP (mcp 1.30.0) wraps a
// str return as one TextContent holding the string, plus structuredContent
// {"result": <the string>} and an outputSchema with one required string
// property "result". stageTextResult reproduces both. The string itself is
// Python json.dumps output, written by pyJSON (mcp_stage_pyjson.go). The
// input and output schemas are set by hand to FastMCP's, so tools/list
// matches too.
//
// Arguments. FastMCP validates with pydantic in lax mode, which accepts
// more than the schema it advertises ("limit": "5", true, 10**30). The SDK
// would refuse those against the same schema before the handler ran, so
// memory_search is registered raw (addScopedRawTool) and its arguments are
// checked here, the way pydantic checks them (stageMemorySearchArgs).
//
// Registration goes through addScopedTool or addScopedRawTool only, so the
// tool is on the operator server and on every set whose allow-list names
// it, and nowhere else. The only non-test caller of WithMCPToolSet is the
// native key door of a stage_ui listener with native_doors on and upstream:
// none (serve_stage_ui_native_doors.go), so on every other listener no
// external caller can reach these.
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stageToolNames is every tool registerStageTools adds. The stage set's
// allow-list is built from it, so a tool is offered to external seats
// exactly when it has a native implementation here. open_desktop is not in it:
// it exists only when stage_ui.app is configured (mcp_stage_app.go).
var stageToolNames = []string{
	"memory_search",
	"read_cogdoc",
	"research_search",
	"observatory_read",
	"post_message",
	"await_run",
	"delegate_task",
	"list_runs",
	"read_work_brief",
	"stop_work",
	"attach_room",
	"stage_sync",
	"fetch_message",
	"room_events",
	"read_presence",
	"list_rooms",
	"create_room",
	"list_pending",
	"read_board",
	"write_board",
	"list_files",
	"fetch_attachment",
	"upload_file",
	"review_sign_ins",
	"irc_status",
	"irc_channels",
	"irc_members",
	"irc_whois",
	"irc_sync",
	"irc_send",
	"irc_join",
	"irc_part",
	"irc_topic",
	"irc_away",
	"discord_channels",
	"discord_read",
	"discord_send",
	"repo_list",
	"repo_read",
	"repo_pull",
	"repo_open_pull",
	"repo_review",
	"revoke_keys",
	"restart_kernel",
	"kernel_restart_status",
	"record_review",
	"withdraw_review",
	"list_review_records",
	"append_log",
	"read_log",
}

// stageTextOut is the structured twin of a Python str-returning tool.
type stageTextOut struct {
	Result string `json:"result"`
}

// stageTextResult returns text the way FastMCP returns a str: one text
// block, and the same string under structuredContent.result.
func stageTextResult(text string) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}, stageTextOut{Result: text}, nil
}

// stageTextOutputSchema is FastMCP's outputSchema for a tool returning str,
// key for key (title "<tool>Output", one required string "result").
func stageTextOutputSchema(tool string) *jsonschema.Schema {
	return &jsonschema.Schema{
		Type:  "object",
		Title: tool + "Output",
		Properties: map[string]*jsonschema.Schema{
			"result": {Type: "string", Title: "Result"},
		},
		Required: []string{"result"},
	}
}

func stageBool(b bool) *bool { return &b }

// registerStageTools adds the native Stage connector tools. Called from
// registerTools.
func (m *MCPServer) registerStageTools() {
	addScopedRawTool(m, &mcp.Tool{
		Name:  "memory_search",
		Title: "Search node memory",
		Description: "Search this node's memory: CogDocs, and conversation turns. Ask in plain words, or put \"a phrase\" in quotes, or join terms with OR. " +
			"Best match first; `match` is all when a document has every meaningful word and partial when it has only some. " +
			"Open a result with read_cogdoc when `readable` is true. Returns JSON:\n" +
			"    {query, count, results: [{path, score, title, uri, kind, match, readable, excerpt?}, ...], note?} capped at `limit` (default 5, at most 50). `note` says when conversation turns were not all searched.",
		Annotations: &mcp.ToolAnnotations{Title: "Search node memory", ReadOnlyHint: true, DestructiveHint: stageBool(false)},
		// FastMCP's schema for memory_search(query: str, limit: int = 5).
		InputSchema: &jsonschema.Schema{
			Type:  "object",
			Title: "memory_searchArguments",
			Properties: map[string]*jsonschema.Schema{
				"query": {Type: "string", Title: "Query"},
				"limit": {Type: "integer", Title: "Limit", Default: json.RawMessage("5")},
			},
			Required: []string{"query"},
		},
		OutputSchema: stageTextOutputSchema("memory_search"),
	}, m.stageMemorySearchRaw(withToolObserver(m, "memory_search", m.toolStageMemorySearch)))
	m.registerStageCogdocTools()
	m.registerStageResearchSearch()
	m.registerStageObservatoryTools()
	m.registerStagePostTools()
	m.registerStageWorkTools()
	m.registerStageSyncTools()
	m.registerStageMessageTools()
	m.registerStageEventsTools()
	m.registerStagePresenceTools()
	m.registerStageRoomTools()
	m.registerStageCreateRoomTool()
	m.registerStagePendingTools()
	m.registerStageBoardTools()
	m.registerStageFilesTools()
	m.registerStageFileTransferTools()
	m.registerStageSignInTools()
	m.registerStageIRCTools()
	m.registerStageDiscordTools()
	m.registerStageRepoTools()
	m.registerStageKeysTools()
	m.registerStageRestartTools()
	m.registerStageReviewTools()
	m.registerStageLogTools()
}

// stageMemorySearchIn is the call's arguments after FastMCP-style
// validation (stageMemorySearchArgs).
type stageMemorySearchIn struct {
	Query string `json:"query"`
	Limit int    `json:"limit"`
}

// stageMemorySearchRaw validates and decodes the arguments the way FastMCP
// did, then calls the typed handler. The tool is registered raw because the
// advertised schema (FastMCP's, "limit": integer) is stricter than what
// FastMCP accepts: pydantic coerces "5", true and 10**30, which the SDK's
// JSON Schema check would refuse before the handler ran.
func (m *MCPServer) stageMemorySearchRaw(h func(context.Context, *mcp.CallToolRequest, stageMemorySearchIn) (*mcp.CallToolResult, any, error)) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		var raw json.RawMessage
		if req != nil && req.Params != nil {
			raw = req.Params.Arguments
		}
		in, err := stageMemorySearchArgs(raw)
		if err != nil {
			var res mcp.CallToolResult
			res.SetError(fmt.Errorf("validating \"arguments\": %v", err))
			return &res, nil
		}
		res, out, err := h(ctx, req, in)
		if err != nil {
			var errRes mcp.CallToolResult
			errRes.SetError(err)
			return &errRes, nil
		}
		if res == nil {
			res = &mcp.CallToolResult{}
		}
		if out != nil {
			res.StructuredContent = out
		}
		return res, nil
	}
}

// stageMemorySearchArgs is FastMCP's argument handling for
// memory_search(query: str, limit: int = 5): pre_parse_json, then pydantic's
// lax validation. query must be a JSON string. limit is missing (5), a bool
// (True is 1), an integral JSON number, or a string pydantic reads as an int;
// the tool clamps it to 1..50 afterwards. null, arrays, objects, fractional
// numbers and other strings are errors. Unknown keys are ignored.
func stageMemorySearchArgs(raw json.RawMessage) (stageMemorySearchIn, error) {
	in := stageMemorySearchIn{Limit: 5}
	args := map[string]json.RawMessage{}
	if t := strings.TrimSpace(string(raw)); t != "" && t != "null" {
		if err := json.Unmarshal(raw, &args); err != nil {
			return in, fmt.Errorf("arguments must be an object")
		}
	}
	q, ok := args["query"]
	if !ok {
		return in, fmt.Errorf("query: Field required")
	}
	if len(q) == 0 || q[0] != '"' || json.Unmarshal(q, &in.Query) != nil {
		return in, fmt.Errorf("query: Input should be a valid string")
	}
	if l, ok := args["limit"]; ok {
		n, err := pyLaxInt(l)
		if err != nil {
			return in, fmt.Errorf("limit: %v", err)
		}
		in.Limit = n
	}
	return in, nil
}

// pyIntMaxDigits is CPython's int/str conversion limit
// (sys.get_int_max_str_digits). A longer integer is refused: by the JSON-RPC
// parser for a JSON number, by pydantic for a string. A negative number gets
// one digit fewer, as measured against pydantic-core 2.50 and mcp 1.30.
const pyIntMaxDigits = 4300

// pyLaxIntString matches the string forms pydantic's lax int accepts: an
// optional sign, digits with single underscores between them, and an
// optional fraction of zeros only ("5", "+5", "1_0", "5.00").
var pyLaxIntString = regexp.MustCompile(`^([+-]?)([0-9](?:_?[0-9])*)(?:\.0+)?$`)

// pyLaxInt reads one JSON value as pydantic's lax int and returns it already
// clamped to 1..50, the only range the tool uses, so arbitrarily large
// integers need no big-number arithmetic.
func pyLaxInt(v json.RawMessage) (int, error) {
	s := strings.TrimSpace(string(v))
	invalid := fmt.Errorf("Input should be a valid integer")
	switch {
	case s == "true":
		return 1, nil
	case s == "false":
		return 1, nil // False is 0, clamped to 1
	case s == "":
		return 0, invalid
	case s[0] == '"':
		var str string
		if err := json.Unmarshal(v, &str); err != nil {
			return 0, invalid
		}
		// pydantic trims Unicode White_Space, which is unicode.IsSpace
		// (not str.strip(): 0x1c-0x1f are not trimmed here).
		mm := pyLaxIntString.FindStringSubmatch(strings.TrimFunc(str, unicode.IsSpace))
		if mm == nil {
			return 0, fmt.Errorf("Input should be a valid integer, unable to parse string as an integer")
		}
		return pyClampDigits(mm[1] == "-", strings.ReplaceAll(mm[2], "_", ""))
	case s[0] == '-' || (s[0] >= '0' && s[0] <= '9'):
		if !strings.ContainsAny(s, ".eE") {
			neg := s[0] == '-'
			return pyClampDigits(neg, strings.TrimPrefix(s, "-"))
		}
		// A JSON float: Python reads it as a float, and pydantic takes it
		// only when it is finite, integral and inside int64.
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return 0, invalid
		}
		if f != math.Trunc(f) {
			return 0, fmt.Errorf("Input should be a valid integer, got a number with a fractional part")
		}
		if f >= 1<<63 || f <= -(1<<63) {
			return 0, fmt.Errorf("Unable to parse input string as an integer, exceeded maximum size")
		}
		return max(1, min(int(f), 50)), nil
	}
	return 0, invalid // null, array, object
}

// pyClampDigits clamps a decimal integer given as sign and digits to 1..50,
// refusing one longer than Python will convert.
func pyClampDigits(neg bool, digits string) (int, error) {
	digits = strings.TrimLeft(digits, "0")
	limit := pyIntMaxDigits
	if neg {
		limit--
	}
	if len(digits) > limit {
		return 0, fmt.Errorf("Unable to parse input string as an integer, exceeded maximum size")
	}
	if digits == "" || neg {
		return 1, nil
	}
	if len(digits) > 2 {
		return 50, nil
	}
	n, _ := strconv.Atoi(digits)
	return max(1, min(n, 50)), nil
}

// stageMemorySearchWindow is the least the search looks at before it is cut
// to the caller's limit. Transcript hits get a share of the window
// (transcriptReserve).
const stageMemorySearchWindow = 20

// stageExcerptRunes caps a hit's excerpt.
const stageExcerptRunes = 400

func (m *MCPServer) toolStageMemorySearch(ctx context.Context, _ *mcp.CallToolRequest, in stageMemorySearchIn) (*mcp.CallToolResult, any, error) {
	return stageTextResult(stageMemorySearchText(ctx, m.cfg.WorkspaceRoot, in, stageCallerIsOwner(ctx)))
}

// stageMemorySearchText is the tool's result text: the fused
// cogdoc+transcript search, cut to limit (default 5, clamped to 1..50), in
// Python's json.dumps form. path, score, title and uri are the Python tool's
// fields; kind, match, readable, excerpt, role and timestamp are the kernel's
// own, added after them.
//
// An excerpt is document text, so a hit has one only when this caller could
// open the document with read_cogdoc (stageLocateCogdoc is asked, the rule is
// not repeated here). Transcripts are the owner's.
func stageMemorySearchText(ctx context.Context, workspaceRoot string, in stageMemorySearchIn, owner bool) string {
	if strings.TrimFunc(in.Query, pyIsSpace) == "" {
		return "error: query required"
	}
	limit := max(1, min(in.Limit, 50))

	// The owner can use a transcript hit, so transcripts get their share of
	// what is returned: the window is the limit (of at least 4, or the share
	// would be the whole answer). For anyone else they only fill up a short
	// answer.
	window := max(limit, stageMemorySearchWindow)
	if owner {
		window = max(limit, transcriptReserveDivisor)
	}
	out, err := searchMemoryResults(workspaceRoot, in.Query, memorySearchOpts{Limit: window, Excerpts: true})
	if err != nil {
		// Python reported a failed daemon call as a non-JSON CLI answer; the
		// kernel has the real error, and keeps the same envelope.
		return pyJSON(pyObj{{"query", in.Query}, {"count", 0}, {"results", []any{}},
			{"error", fmt.Sprintf("memory search failed: %v", err)}})
	}
	fused := fuseMemorySearch(ctx, in.Query, out, window, true)
	hits, _ := fused["results"].([]map[string]any)

	results := make([]pyObj, 0, limit)
	for _, h := range hits {
		if len(results) >= limit {
			break
		}
		if stageHitString(h, "kind") == memSearchKindTranscript {
			results = append(results, stageTranscriptHit(h, owner))
			continue
		}
		path := stageHitString(h, "path")
		_, refusal := stageFindCogdoc(workspaceRoot, path, owner)
		r := pyObj{
			{"path", clipRunes(path, 300)},
			{"score", stageScore(h["score"])},
			{"title", stageHitTitle(h, "title")},
			{"uri", clipRunes(stageHitString(h, "uri"), 300)},
			{"kind", memSearchKindCogdoc},
			{"match", stageHitString(h, "match")},
			{"readable", refusal == ""},
		}
		if x := stageHitString(h, "excerpt"); x != "" && refusal == "" {
			r = append(r, pyObj{{"excerpt", clipRunes(x, stageExcerptRunes)}}...)
		}
		results = append(results, r)
	}
	res := pyObj{{"query", in.Query}, {"count", len(results)}, {"results", results}}
	if note := stageTranscriptNote(fused); note != "" {
		res = append(res, pyObj{{"note", note}}...)
	}
	return pyJSON(res)
}

// stageTranscriptNote says when conversation turns were not all searched, so
// that a turn missing from the results is not taken for one that was never
// said. "" when they were.
func stageTranscriptNote(fused map[string]any) string {
	sources, _ := fused["sources"].(map[string]any)
	unread, _ := sources["transcripts_unread"].(int)
	cut, _ := sources["transcripts_cut"].(bool)
	var said []string
	switch since := stageHitString(sources, "transcripts_since"); {
	case stageHitString(sources, "transcripts") == "unavailable":
		said = append(said, "Conversation turns could not be searched.")
	case since != "":
		said = append(said, "Ran out of time: conversation turns from about "+since+" and before were not all searched.")
	case cut:
		said = append(said, "Ran out of time: not every conversation was searched.")
	}
	if unread > 0 {
		said = append(said, fmt.Sprintf("Conversations whose recorded turns could not be read: %d.", unread))
	}
	if len(said) == 0 {
		return ""
	}
	return strings.Join(append(said, "CogDocs were searched."), " ")
}

// stageTranscriptHit is one conversation turn as a memory_search result. It is
// no document: path is empty and read_cogdoc does not open it, so what the
// caller may know of it is here.
func stageTranscriptHit(h map[string]any, owner bool) pyObj {
	title := "Conversation turn"
	if owner {
		if t := stageHitTitle(h, "session_title"); t != "" {
			title = t
		}
	}
	r := pyObj{
		{"path", ""}, {"score", nil}, {"title", title},
		{"uri", clipRunes(stageHitString(h, "uri"), 300)},
		{"kind", memSearchKindTranscript}, {"match", memoryMatchAll}, {"readable", false},
		{"role", stageHitString(h, "role")}, {"timestamp", stageHitString(h, "timestamp")},
	}
	if x := strings.Join(strings.Fields(stageHitString(h, "excerpt")), " "); x != "" && owner {
		r = append(r, pyObj{{"excerpt", clipRunes(x, stageExcerptRunes)}}...)
	}
	return r
}

// stageHitTitle is a hit's title on one line. Some indexed titles are the
// first lines of the document.
func stageHitTitle(h map[string]any, key string) string {
	return clipRunes(strings.Join(strings.Fields(stageHitString(h, key)), " "), 200)
}

// stageScore is the score as the Python tool printed it. The score crossed
// the kernel's encoding/json (which writes an integral float as 1 or 0) and
// then Python's json.loads (which reads that as an int), so an integral
// score prints with no ".0". A missing score (transcript hits) is null.
func stageScore(v any) any {
	switch s := v.(type) {
	case float64:
		if math.IsInf(s, 0) || math.IsNaN(s) {
			return nil
		}
		if s == math.Trunc(s) && math.Abs(s) < 1<<53 {
			return int64(s)
		}
		return s
	case int:
		return s
	}
	return nil
}

// stageHitString is Python's str(h.get(k, "")) for the string fields a memory
// hit carries; a missing or non-string value reads as "".
func stageHitString(h map[string]any, k string) string {
	if s, ok := h[k].(string); ok {
		return s
	}
	return ""
}

// pyIsSpace is Python's str.isspace for one code point, the set str.strip()
// trims: unicode.IsSpace plus the separators 0x1c-0x1f.
func pyIsSpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

// clipRunes is Python's s[:n]: n code points, not bytes.
func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
