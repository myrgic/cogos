package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type logAnswer struct {
	Error      string   `json:"error"`
	Retryable  bool     `json:"retryable"`
	Stored     int      `json:"stored"`
	Duplicates int      `json:"duplicates"`
	Conflicts  []string `json:"conflicts"`
	LastSeq    int64    `json:"last_seq"`
	More       bool     `json:"more"`
	NextAfter  int64    `json:"next_after_seq"`
	Verified   *bool    `json:"verified"`
	Entries    []struct {
		Seq        int64  `json:"seq"`
		EntryID    string `json:"entry_id"`
		Content    string `json:"content"`
		ObservedAt string `json:"observed_at"`
	} `json:"entries"`
}

func logEntries(kv ...string) []map[string]any {
	var out []map[string]any
	for i := 0; i < len(kv); i += 2 {
		out = append(out, map[string]any{"entry_id": kv[i], "content": kv[i+1]})
	}
	return out
}

func newLogFixture(t *testing.T) *syncFixture {
	t.Helper()
	f := newSyncFixture(t)
	t.Cleanup(resetLedgerCacheForTest)
	return f
}

func (f *syncFixture) log(ctx context.Context, tool string, args map[string]any) (a logAnswer) {
	f.t.Helper()
	raw, _ := json.Marshal(args)
	var text string
	if tool == "append_log" {
		in, err := stageStrictArgs[stageAppendLogIn](raw)
		if err != nil {
			f.t.Fatal(err)
		}
		text = f.m.stageAppendLogText(ctx, in)
	} else {
		in, err := stageStrictArgs[stageReadLogIn](raw)
		if err != nil {
			f.t.Fatal(err)
		}
		text = f.m.stageReadLogText(ctx, in)
	}
	if err := json.Unmarshal([]byte(text), &a); err != nil {
		f.t.Fatalf("%s: %v: %s", tool, err, text)
	}
	return a
}

func TestStageLog_AppendIsRepeatableAndPages(t *testing.T) {
	f := newLogFixture(t)
	me := claudeOAuthSeat()
	first := f.log(me, "append_log", map[string]any{"stream": "eigen", "entries": logEntries("1", "a", "2", "b é", "3", "c")})
	if first.Stored != 3 || first.Duplicates != 0 || len(first.Conflicts) != 0 || first.LastSeq != 3 {
		t.Fatalf("first: %+v", first)
	}
	again := f.log(me, "append_log", map[string]any{"stream": "eigen", "entries": logEntries("2", "rewritten", "3", "c", "4", "d", "4", "d")})
	if again.Stored != 1 || again.Duplicates != 2 || fmt.Sprint(again.Conflicts) != "[2]" || again.LastSeq != 4 {
		t.Fatalf("again: %+v", again)
	}

	var got []string
	after, pages := int64(0), 0
	for {
		p := f.log(me, "read_log", map[string]any{"stream": "eigen", "after_seq": after, "limit": 3, "verify": true})
		if p.Verified == nil || !*p.Verified || p.LastSeq != 4 {
			t.Fatalf("page: %+v", p)
		}
		for _, e := range p.Entries {
			got = append(got, e.EntryID+"="+e.Content)
		}
		pages++
		after = p.NextAfter
		if !p.More {
			break
		}
	}
	if want := "[1=a 2=b é 3=c 4=d]"; fmt.Sprint(got) != want || pages != 2 {
		t.Errorf("read back %v in %d pages, want %s in 2", got, pages, want)
	}
	if p := f.log(me, "read_log", map[string]any{"stream": "eigen", "after_seq": after}); len(p.Entries) != 0 || p.NextAfter != after {
		t.Errorf("at the end: %+v", p)
	}
}

func TestStageLog_BelongsToTheSeat(t *testing.T) {
	f := newLogFixture(t)
	add := func(ctx context.Context, content string) {
		t.Helper()
		if a := f.log(ctx, "append_log", map[string]any{"stream": "log", "entries": logEntries("1", content)}); a.Stored != 1 {
			t.Fatalf("append %s: %+v", content, a)
		}
	}
	seats := map[string]context.Context{"claude": claudeOAuthSeat(), "dot": dotSeat(), "link-a": seat("a"), "link-b": seat("b")}
	for name, ctx := range seats {
		add(ctx, name)
	}
	for name, ctx := range seats {
		if p := f.log(ctx, "read_log", map[string]any{"stream": "log"}); len(p.Entries) != 1 || p.Entries[0].Content != name {
			t.Errorf("%s reads %+v", name, p.Entries)
		}
	}
	// An operator call, which no door attributed, has no log and touches none.
	for tool, args := range map[string]map[string]any{
		"append_log": {"stream": "log", "entries": logEntries("1", "x")}, "read_log": {"stream": "log"},
	} {
		if a := f.log(context.Background(), tool, args); a.Error != stageLogNoSeat {
			t.Errorf("%s with no seat: %+v", tool, a)
		}
	}
	guest := withStageAttribution(context.Background(), StageAttribution{Guest: "p1"})
	if a := f.log(guest, "append_log", map[string]any{"stream": "log", "entries": logEntries("1", "x")}); a.Error == "" {
		t.Error("a guest wrote a log")
	}
}

func TestStageLog_Refusals(t *testing.T) {
	f := newLogFixture(t)
	me := claudeOAuthSeat()
	many := make([]string, 0, 2*(stageAppendLogMax+1))
	for i := range stageAppendLogMax + 1 {
		many = append(many, fmt.Sprint(i), "x")
	}
	for name, args := range map[string]map[string]any{
		"bad stream":            {"stream": "../x", "entries": logEntries("1", "x")},
		"no entries":            {"stream": "log", "entries": logEntries()},
		"too many":              {"stream": "log", "entries": logEntries(many...)},
		"too large":             {"stream": "log", "entries": logEntries("1", strings.Repeat("x", stageAppendLogMaxBytes+1))},
		"second has no id":      {"stream": "log", "entries": logEntries("1", "x", "", "y")},
		"second has no content": {"stream": "log", "entries": []map[string]any{{"entry_id": "1", "content": "x"}, {"entry_id": "2"}}},
		"bad time":              {"stream": "log", "entries": []map[string]any{{"entry_id": "1", "content": "x", "observed_at": "noon"}}},
	} {
		if a := f.log(me, "append_log", args); a.Error == "" || a.Retryable {
			t.Errorf("%s: %+v", name, a)
		}
	}
	if p := f.log(me, "read_log", map[string]any{"stream": "log"}); p.LastSeq != 0 {
		t.Errorf("a refused call wrote %d entries", p.LastSeq)
	}
	for _, raw := range []string{`{"stream":"log","entires":[]}`, `{"stream":"log","entries":[{"entry_id":"1","content":"x","note":"y"}]}`, `{"stream":7}`} {
		if _, err := stageStrictArgs[stageAppendLogIn](json.RawMessage(raw)); err == nil {
			t.Errorf("arguments %s were accepted", raw)
		}
	}
	var last logAnswer
	for range stageAppendLogRate + 1 {
		last = f.log(me, "append_log", map[string]any{"stream": "log", "entries": logEntries("1", "x")})
	}
	if !last.Retryable || !strings.Contains(last.Error, "rate limit") {
		t.Errorf("over the rate: %+v", last)
	}
}

// Through the real OAuth door: two sign-ins, two logs, and the content in no
// record of the kernel's but the log itself.
func TestStageLog_ThroughTheOAuthDoor(t *testing.T) {
	e := newOAuthDoorEnv(t, nil)
	t.Cleanup(resetLedgerCacheForTest)
	const secret = "private-tool-result"
	call := func(s *mcp.ClientSession, tool string, args map[string]any) (a logAnswer) {
		t.Helper()
		res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(res.Content[0].(*mcp.TextContent).Text), &a); err != nil || a.Error != "" {
			t.Fatalf("%s: %v %+v", tool, err, a)
		}
		return a
	}
	claude, _ := e.connect(e.signIn(stageOAuthClaudeAIClient, doorClaudeCB, testVerifier).AccessToken)
	duet, _ := e.connect(e.signIn(stageOAuthDuetClient, doorClaudeCB, doorVerifierAlt).AccessToken)

	if a := call(claude, "append_log", map[string]any{"stream": "eigen", "entries": logEntries("1", secret)}); a.Stored != 1 {
		t.Fatalf("append: %+v", a)
	}
	if p := call(claude, "read_log", map[string]any{"stream": "eigen", "verify": true}); len(p.Entries) != 1 || p.Entries[0].Content != secret || !*p.Verified {
		t.Errorf("read back: %+v", p)
	}
	if p := call(duet, "read_log", map[string]any{"stream": "eigen"}); len(p.Entries) != 0 {
		t.Errorf("another seat reads it: %+v", p)
	}

	root := e.s.cfg.WorkspaceRoot
	sessions, err := listLedgerSessions(root, "")
	if err != nil {
		t.Fatal(err)
	}
	logs := 0
	for _, sid := range sessions {
		b, err := os.ReadFile(ledgerBucketFile(root, sid))
		if err != nil {
			t.Fatal(err)
		}
		if isLedgerStreamBucket(sid) {
			logs++
			if !strings.Contains(string(b), `"surface":"stage-connector"`) || strings.Contains(string(b), `"grant_id":""`) {
				t.Errorf("recorded_by is incomplete: %s", b)
			}
		} else if strings.Contains(string(b), secret) {
			t.Errorf("ledger bucket %s holds the content too", sid)
		}
	}
	if logs != 1 {
		t.Errorf("%d log buckets, want 1", logs)
	}
}
