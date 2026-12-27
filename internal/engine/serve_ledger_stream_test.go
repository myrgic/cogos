package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type streamClient struct {
	t     *testing.T
	url   string
	grant string
}

func newStreamTest(t *testing.T) (*Server, func(surface string, scopes ...string) streamClient) {
	t.Helper()
	srv := newGrantAuthTestServer(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(resetLedgerCacheForTest)
	return srv, func(surface string, scopes ...string) streamClient {
		return streamClient{t, ts.URL, mintScopedTestGrant(t, srv, surface, scopes...)}
	}
}

func (c streamClient) do(method, path string, body any, out any) int {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			c.t.Fatal(err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, c.url+path, rd)
	if err != nil {
		c.t.Fatal(err)
	}
	if c.grant != "" {
		req.Header.Set(GrantHeaderName, c.grant)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, out); err != nil {
			c.t.Fatalf("%s %s: %v: %s", method, path, err, raw)
		}
	}
	return resp.StatusCode
}

func (c streamClient) append(stream, id, content string) (LedgerAppendResult, int) {
	c.t.Helper()
	var res LedgerAppendResult
	code := c.do(http.MethodPost, "/v1/ledger/append", map[string]any{"stream": stream, "entry_id": id, "content": content}, &res)
	return res, code
}

func (c streamClient) page(query string) LedgerStreamPage {
	c.t.Helper()
	var p LedgerStreamPage
	if code := c.do(http.MethodGet, "/v1/ledger/entries?"+query, nil, &p); code != http.StatusOK {
		c.t.Fatalf("GET entries?%s: status %d", query, code)
	}
	return p
}

func TestLedgerStreamAppendAndPage(t *testing.T) {
	_, client := newStreamTest(t)
	c := client("harness", ScopeLedgerAppend)

	if p := c.page("stream=log"); len(p.Entries) != 0 || p.LastSeq != 0 {
		t.Fatalf("empty stream: %+v", p)
	}
	for _, id := range []string{"a", "b", "c"} {
		if _, code := c.append("log", id, "content "+id); code != http.StatusOK {
			t.Fatalf("append %s: %d", id, code)
		}
	}
	first := c.page("stream=log&limit=2&verify_chain=true")
	if len(first.Entries) != 2 || first.NextAfterSeq != 2 || first.LastSeq != 3 {
		t.Fatalf("first page: %+v", first)
	}
	if !first.Verification.Valid || first.Verification.TotalChecked != 3 {
		t.Errorf("verification: %+v", first.Verification)
	}
	rest := c.page("stream=log&after_seq=2")
	if len(rest.Entries) != 1 || rest.NextAfterSeq != 0 || rest.Entries[0].EntryID != "c" || *rest.Entries[0].Content != "content c" {
		t.Fatalf("second page: %+v", rest)
	}
	if by := rest.Entries[0].RecordedBy; by["surface"] != "harness" || by["grant_id"] == "" {
		t.Errorf("recorded_by = %v", by)
	}
}

func TestLedgerStreamResendIsIdempotent(t *testing.T) {
	srv, client := newStreamTest(t)
	c := client("harness", ScopeLedgerAppend)

	first, _ := c.append("log", "a", "one")
	check := func(when string) {
		t.Helper()
		again, code := c.append("log", "a", "one")
		if code != http.StatusOK || !again.Duplicate || again.Seq != first.Seq || again.EventHash != first.EventHash {
			t.Errorf("%s: resend = %+v (%d), first = %+v", when, again, code, first)
		}
		if _, code := c.append("log", "a", "two"); code != http.StatusConflict {
			t.Errorf("%s: other content under a used id: status %d, want 409", when, code)
		}
	}
	check("same process")
	srv.ledgerStreams = ledgerStreamStore{} // what a restart leaves
	resetLedgerCacheForTest()
	check("after restart")

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = srv.ledgerStreams.append(srv.cfg.WorkspaceRoot, ledgerStreamWriter{Surface: "harness"},
				LedgerAppendRequest{Stream: "log", EntryID: "b", ContentHash: "abc"})
		}()
	}
	wg.Wait()
	if p := c.page("stream=log&verify_chain=true"); p.LastSeq != 2 || !p.Verification.Valid {
		t.Errorf("after concurrent resends: last_seq %d, %+v", p.LastSeq, p.Verification)
	}
}

func TestLedgerStreamRetryAfterFailedSync(t *testing.T) {
	_, client := newStreamTest(t)
	c := client("harness", ScopeLedgerAppend)
	real := fsyncFile
	t.Cleanup(func() { fsyncFile = real })

	fsyncFile = func(*os.File) error { return errors.New("disk") }
	if _, code := c.append("log", "a", "one"); code != http.StatusInternalServerError {
		t.Fatalf("append with failing sync: status %d, want 500", code)
	}
	if _, code := c.append("log", "a", "one"); code != http.StatusInternalServerError {
		t.Fatalf("resend with failing sync: status %d, want 500", code)
	}
	fsyncFile = real
	if _, code := c.append("log", "a", "one"); code != http.StatusOK {
		t.Fatalf("retry: status %d", code)
	}
	if p := c.page("stream=log"); p.LastSeq != 1 {
		t.Errorf("entry written %d times", p.LastSeq)
	}
}

// One writer's stream is out of another's reach, whatever the request claims.
func TestLedgerStreamBelongsToItsWriter(t *testing.T) {
	srv, client := newStreamTest(t)
	a, b := client("harness-a", ScopeLedgerAppend), client("harness-b", ScopeLedgerAppend)

	res, _ := a.append("log", "1", "a's secret")
	if p := b.page("stream=log"); len(p.Entries) != 0 {
		t.Errorf("b reads a's stream: %+v", p.Entries)
	}
	var claimed LedgerAppendResult
	b.do(http.MethodPost, "/v1/ledger/append", map[string]any{
		"stream": "log", "entry_id": "2", "content": "x", "recorded_by": map[string]any{"surface": "harness-a"},
	}, &claimed)
	if claimed.Bucket == res.Bucket {
		t.Fatal("b wrote into a's stream")
	}
	if by := b.page("stream=log").Entries[0].RecordedBy; by["surface"] != "harness-b" {
		t.Errorf("recorded_by = %v, want harness-b", by)
	}
	if code := b.do(http.MethodPost, "/v1/ledger/append", map[string]any{"bucket": res.Bucket, "room_id": "r", "content": "x"}, nil); code != http.StatusBadRequest {
		t.Errorf("append by bucket name: status %d, want 400", code)
	}
	if code := b.do(http.MethodGet, "/v1/ledger/entry?bucket="+res.Bucket+"&hash="+res.EventHash, nil, nil); code != http.StatusBadRequest {
		t.Errorf("read-back by bucket name: status %d, want 400", code)
	}
	for _, name := range []string{res.Bucket, strings.ToUpper(res.Bucket)} {
		err := AppendEvent(srv.cfg.WorkspaceRoot, name, &EventEnvelope{HashedPayload: EventPayload{Type: "x", Timestamp: nowISO(), SessionID: name}})
		if !errors.Is(err, ErrLedgerBucketReserved) {
			t.Errorf("AppendEvent(%q) = %v, want reserved", name, err)
		}
	}

	// A renewed grant of the same surface keeps the log.
	grant, _ := srv.identityGrants.VerifyAny(a.grant)
	if _, err := srv.identityGrants.Revoke(grant.GrantID); err != nil {
		t.Fatal(err)
	}
	if p := client("harness-a", ScopeLedgerAppend).page("stream=log"); len(p.Entries) != 1 {
		t.Errorf("after grant renewal: %d entries, want 1", len(p.Entries))
	}
}

func TestLedgerStreamRequiresScope(t *testing.T) {
	_, client := newStreamTest(t)
	c := client("writer", ScopeWrite, ScopeLedgerRead)
	if code := c.do(http.MethodGet, "/v1/ledger/entries?stream=log", nil, nil); code != http.StatusForbidden {
		t.Errorf("GET with other scopes: %d, want 403", code)
	}
	c.grant = ""
	if code := c.do(http.MethodGet, "/v1/ledger/entries?stream=log", nil, nil); code != http.StatusUnauthorized {
		t.Errorf("GET with no grant: %d, want 401", code)
	}
}

// Readers a write grant reaches see that an entry exists, not what it says.
func TestLedgerStreamContentWithheldFromEventReaders(t *testing.T) {
	srv, client := newStreamTest(t)
	root := srv.cfg.WorkspaceRoot
	broker := NewEventBroker(EventBrokerOptions{})
	RegisterBroker(broker)
	t.Cleanup(func() { UnregisterBroker(broker) })
	sub, err := broker.Subscribe(t.Context(), EventFilter{})
	if err != nil {
		t.Fatal(err)
	}

	const secret = "private-tool-result"
	res, _ := client("harness", ScopeLedgerAppend).append("log", "a", secret)

	select {
	case env := <-sub.Events:
		if b, _ := json.Marshal(env); bytes.Contains(b, []byte(secret)) {
			t.Error("live stream carries the content")
		}
	case <-time.After(5 * time.Second):
		t.Error("entry was not published")
	}
	ledger, err := QueryLedger(root, LedgerQuery{SessionID: res.Bucket, VerifyChain: true})
	if err != nil {
		t.Fatal(err)
	}
	events, err := QueryEvents(root, EventQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for name, evs := range map[string][]LedgerEvent{"QueryLedger": ledger.Events, "QueryEvents": events.Events} {
		b, _ := json.Marshal(evs)
		if bytes.Contains(b, []byte(secret)) || !bytes.Contains(b, []byte(`"content_withheld":true`)) {
			t.Errorf("%s: %s", name, b)
		}
	}
	if !ledger.Verification.Valid {
		t.Errorf("withholding broke verification: %+v", ledger.Verification)
	}
	consolidated, _, err := readLedgerEvents(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range consolidated {
		if e.env.HashedPayload.Type == LedgerStreamEventType {
			t.Error("consolidation reads the stream")
		}
	}

	var full LedgerQueryResult
	reader := client("observatory", ScopeLedgerRead)
	if code := reader.do(http.MethodGet, "/v1/ledger?session_id="+url.QueryEscape(res.Bucket), nil, &full); code != http.StatusOK {
		t.Fatalf("GET /v1/ledger: %d", code)
	}
	if full.Count != 1 || full.Events[0].Data["content"] != secret {
		t.Errorf("ledger:read must return the content: %+v", full.Events)
	}
}

// The raw file tools read a stream's file only with ledger:read
// (cogdoc_read_guard.go).
func TestLedgerStreamRawFileNeedsLedgerRead(t *testing.T) {
	srv, client := newStreamTest(t)
	const secret = "private-tool-result"
	res, code := client("harness", ScopeLedgerAppend).append("log", "a", secret)
	if code != http.StatusOK {
		t.Fatalf("append: %d", code)
	}
	path := ledgerBucketFile(srv.cfg.WorkspaceRoot, res.Bucket)
	m := guardTestServer(t, srv.cfg.WorkspaceRoot)
	call := func(name string, scopes ...string) string {
		h := http.Header{}
		h.Set(mcpCallerScopesHeader, encodeMCPCallerScopes(scopes))
		req := &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: h}}
		var out *mcp.CallToolResult
		var err error
		if name == "cog_read_file" {
			out, _, err = m.toolReadFile(t.Context(), req, readFileInput{Path: path, Res: "full"})
		} else {
			out, _, err = m.toolGrepFiles(t.Context(), req, grepFilesInput{Pattern: secret, Path: path, Res: "full"})
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return extractTextContent(out)
	}
	for _, tool := range []string{"cog_read_file", "cog_grep_files"} {
		if text := call(tool, ScopeWrite); strings.Contains(text, res.EventHash) {
			t.Errorf("%s returned a stream line to a write grant: %.300q", tool, text)
		}
		if text := call(tool, ScopeWrite, ScopeLedgerRead); !strings.Contains(text, res.EventHash) {
			t.Errorf("%s with ledger:read: %.300q", tool, text)
		}
	}
}

func TestLedgerStreamVerifyFindsTampering(t *testing.T) {
	for name, tamper := range map[string]func([]string) []string{
		"edited":   func(l []string) []string { l[1] = strings.Replace(l[1], "content b", "content x", 1); return l },
		"removed":  func(l []string) []string { return append(l[:1], l[2:]...) },
		"beheaded": func(l []string) []string { return l[1:] },
	} {
		t.Run(name, func(t *testing.T) {
			srv, client := newStreamTest(t)
			c := client("harness", ScopeLedgerAppend)
			var res LedgerAppendResult
			for _, id := range []string{"a", "b", "c"} {
				res, _ = c.append("log", id, "content "+id)
			}
			path := ledgerBucketFile(srv.cfg.WorkspaceRoot, res.Bucket)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			lines := tamper(strings.SplitAfter(strings.TrimSpace(string(raw))+"\n", "\n"))
			if err := os.WriteFile(path, []byte(strings.Join(lines, "")), 0o644); err != nil {
				t.Fatal(err)
			}
			if p := c.page("stream=log&verify_chain=true"); p.Verification.Valid || p.Verification.FirstBrokenSeq == 0 {
				t.Errorf("not detected: %+v", p.Verification)
			}
		})
	}
}

func TestLedgerStreamRejectsBadRequests(t *testing.T) {
	_, client := newStreamTest(t)
	c := client("harness", ScopeLedgerAppend)
	for name, body := range map[string]map[string]any{
		"no entry_id":        {"stream": "log", "content": "x"},
		"long entry_id":      {"stream": "log", "entry_id": strings.Repeat("a", maxLedgerEntryIDLen+1), "content": "x"},
		"no content":         {"stream": "log", "entry_id": "a"},
		"stream and bucket":  {"stream": "log", "entry_id": "a", "content": "x", "bucket": DefaultLedgerAppendBucket},
		"traversal":          {"stream": "../x", "entry_id": "a", "content": "x"},
		"uppercase":          {"stream": "Log", "entry_id": "a", "content": "x"},
		"trailing dot":       {"stream": "log.", "entry_id": "a", "content": "x"},
		"entry_id no stream": {"entry_id": "a", "content": "x", "room_id": "r"},
	} {
		if code := c.do(http.MethodPost, "/v1/ledger/append", body, nil); code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, code)
		}
	}
	for _, q := range []string{"", "stream=log&after_seq=-1", "stream=log&limit=x", "stream=log&verify_chain=maybe"} {
		if code := c.do(http.MethodGet, "/v1/ledger/entries?"+q, nil, nil); code != http.StatusBadRequest {
			t.Errorf("GET ?%s: status %d, want 400", q, code)
		}
	}
}

// The first event of a session links to another session's last one, so
// verifying a session on its own must accept that link (and only that one).
func TestQueryLedgerVerifyChainAcrossSessions(t *testing.T) {
	root := makeWorkspace(t)
	t.Cleanup(resetLedgerCacheForTest)
	for _, sid := range []string{"one", "two"} {
		for range 2 {
			if err := AppendEvent(root, sid, &EventEnvelope{HashedPayload: EventPayload{Type: "x", Timestamp: nowISO(), SessionID: sid}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	res, err := QueryLedger(root, LedgerQuery{VerifyChain: true})
	if err != nil || !res.Verification.Valid || res.Verification.TotalChecked != 4 {
		t.Fatalf("err=%v verification=%+v", err, res.Verification)
	}
	if two, _ := QueryLedger(root, LedgerQuery{SessionID: "two"}); two.Events[0].PriorHash == "" {
		t.Fatal("fixture: session two does not link to session one")
	}
}
