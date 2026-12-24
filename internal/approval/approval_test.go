package approval

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"
)

var owner = Principal{Kind: PrincipalPerson, ID: "chaz", Role: "owner"}

const sampleRequest = `{"sessionId":"sess-1","toolCall":{"toolCallId":"tc-1","title":"write file"},` +
	`"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"},{"optionId":"deny","name":"Deny","kind":"reject_once"}]}`

type captured struct {
	mu   sync.Mutex
	evs  []Event
	fail bool
}

func (c *captured) RecordApproval(e Event) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fail && e.Outcome == OutcomeSelected {
		return errors.New("disk full")
	}
	c.evs = append(c.evs, e)
	return nil
}

func (c *captured) last() Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.evs[len(c.evs)-1]
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestBroker(t *testing.T) (*Broker, *captured, *clock) {
	t.Helper()
	rec := &captured{}
	clk := &clock{t: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}
	b := NewBroker(Config{Owner: owner, Recorder: rec, Now: clk.now, TTL: time.Hour,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	return b, rec, clk
}

func ownerAnswer(h Hold, opt string) Response {
	return Response{HoldID: h.ID, ContentHash: h.ContentHash, OptionID: acp.PermissionOptionId(opt),
		Principal: owner, Source: SourcePairedDevicePage}
}

func TestCanonicalRequestBindsContentNotLayout(t *testing.T) {
	_, a, err := CanonicalRequest(json.RawMessage(sampleRequest))
	if err != nil {
		t.Fatal(err)
	}
	reordered := `{ "options":[{"kind":"allow_once","name":"Allow","optionId":"allow"},{"name":"Deny","optionId":"deny","kind":"reject_once"}],
		"toolCall":{"title":"write file","toolCallId":"tc-1"}, "sessionId":"sess-1" }`
	_, b, err := CanonicalRequest(json.RawMessage(reordered))
	if err != nil {
		t.Fatal(err)
	}
	if a != b || !strings.HasPrefix(a, "sha256:") || len(a) != len("sha256:")+64 {
		t.Fatalf("hashes %s vs %s", a, b)
	}
	_, c, _ := CanonicalRequest(json.RawMessage(strings.Replace(sampleRequest, "write file", "write file2", 1)))
	if c == a {
		t.Fatal("a different request hashed the same")
	}
	if _, _, err := CanonicalRequest(json.RawMessage(`{"a":1} {"b":2}`)); err == nil {
		t.Fatal("trailing data accepted")
	}
}

func TestAnswerHappyPathResolvesSelected(t *testing.T) {
	b, rec, _ := newTestBroker(t)
	h, err := b.Raise(json.RawMessage(sampleRequest))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(h.ID), "ap-") || len(h.ID) != 9 || h.State != StateHeld || h.Title != "write file" {
		t.Fatalf("hold = %+v", h)
	}
	done := make(chan acp.RequestPermissionResponse, 1)
	go func() { done <- b.Await(context.Background(), h.ID) }()
	got, err := b.Answer(ownerAnswer(h, "allow"))
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateConsumed {
		t.Fatalf("state = %s", got.State)
	}
	resp := <-done
	if resp.Outcome.Selected == nil || resp.Outcome.Selected.OptionId != "allow" || resp.Outcome.Cancelled != nil {
		t.Fatalf("outcome = %+v", resp.Outcome)
	}
	wire, _ := json.Marshal(resp)
	if string(wire) != `{"outcome":{"optionId":"allow","outcome":"selected"}}` {
		t.Fatalf("wire = %s", wire)
	}
	ev := rec.last()
	if ev.Outcome != OutcomeSelected || ev.HoldID != h.ID || ev.ContentHash != h.ContentHash || ev.OptionID != "allow" ||
		ev.Principal != "person:chaz/owner" || ev.Source != string(SourcePairedDevicePage) || ev.SessionID != "sess-1" {
		t.Fatalf("ledger event = %+v", ev)
	}
}

func TestAnswerRefusals(t *testing.T) {
	b, rec, clk := newTestBroker(t)
	h, err := b.Raise(json.RawMessage(sampleRequest))
	if err != nil {
		t.Fatal(err)
	}
	mut := func(f func(*Response)) Response { r := ownerAnswer(h, "allow"); f(&r); return r }
	cases := []struct {
		name string
		r    Response
		want error
	}{
		{"unknown hold", mut(func(r *Response) { r.HoldID = "ap-ffffff" }), ErrUnknownHold},
		{"hash mismatch", mut(func(r *Response) { r.ContentHash = "sha256:" + strings.Repeat("0", 64) }), ErrHashMismatch},
		{"empty hash", mut(func(r *Response) { r.ContentHash = "" }), ErrHashMismatch},
		{"option not offered", mut(func(r *Response) { r.OptionID = "allow_always" }), ErrOptionNotOffered},
		{"agent principal", mut(func(r *Response) { r.Principal = Principal{Kind: PrincipalAgent, ID: "chaz", Role: "owner"} }), ErrNotOwner},
		{"another person", mut(func(r *Response) { r.Principal = Principal{Kind: PrincipalPerson, ID: "vroku", Role: "owner"} }), ErrNotOwner},
		{"owner, lesser role", mut(func(r *Response) { r.Principal = Principal{Kind: PrincipalPerson, ID: "chaz", Role: "guest"} }), ErrNotOwner},
		{"empty principal", mut(func(r *Response) { r.Principal = Principal{} }), ErrNotOwner},
		{"connector text", mut(func(r *Response) { r.Source = SourceConnectorText }), ErrSourceNotAllowed},
		{"mcp tool", mut(func(r *Response) { r.Source = SourceMCPTool }), ErrSourceNotAllowed},
		{"unknown source", mut(func(r *Response) { r.Source = "discord/dm" }), ErrSourceNotAllowed},
		{"empty source", mut(func(r *Response) { r.Source = "" }), ErrSourceNotAllowed},
	}
	for _, c := range cases {
		_, err := b.Answer(c.r)
		var re *RefusalError
		if !errors.Is(err, c.want) || !errors.As(err, &re) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
			continue
		}
		if ev := rec.last(); ev.Outcome != OutcomeRefused || ev.Code != re.Code || ev.HoldID != c.r.HoldID ||
			ev.Source != string(c.r.Source) || ev.Principal != c.r.Principal.String() || ev.OptionID != string(c.r.OptionID) {
			t.Errorf("%s: ledger event = %+v", c.name, ev)
		}
	}
	// None of the refusals touched the hold.
	if g, _ := b.Get(h.ID); g.State != StateHeld {
		t.Fatalf("state after refusals = %s", g.State)
	}

	// Single use: the first answer consumes; the second is refused.
	if _, err := b.Answer(ownerAnswer(h, "deny")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Answer(ownerAnswer(h, "allow")); !errors.Is(err, ErrConsumedHold) {
		t.Fatalf("second answer: %v", err)
	}

	// Expired: past its TTL, an answer is refused and the hold reads expired.
	h2, _ := b.Raise(json.RawMessage(sampleRequest))
	clk.add(2 * time.Hour)
	if _, err := b.Answer(ownerAnswer(h2, "allow")); !errors.Is(err, ErrExpiredHold) {
		t.Fatalf("expired answer: %v", err)
	}
	if g, _ := b.Get(h2.ID); g.State != StateExpired {
		t.Fatalf("state = %s", g.State)
	}
	// Cancelled (the turn went away) refuses as expired too.
	h3, _ := b.Raise(json.RawMessage(sampleRequest))
	b.Cancel(h3.ID)
	if _, err := b.Answer(ownerAnswer(h3, "allow")); !errors.Is(err, ErrExpiredHold) {
		t.Fatalf("cancelled answer: %v", err)
	}
}

func TestAnswerRefusedWhenRecordFails(t *testing.T) {
	b, rec, _ := newTestBroker(t)
	h, _ := b.Raise(json.RawMessage(sampleRequest))
	rec.fail = true
	if _, err := b.Answer(ownerAnswer(h, "allow")); !errors.Is(err, ErrRecordFailed) {
		t.Fatalf("err = %v", err)
	}
	if g, _ := b.Get(h.ID); g.State != StateHeld {
		t.Fatalf("an unrecorded approval changed the hold: %s", g.State)
	}
	rec.fail = false
	if _, err := b.Answer(ownerAnswer(h, "allow")); err != nil {
		t.Fatalf("retry after the record recovers: %v", err)
	}
}

func TestBrokerNeverAllowsTextOrToolSources(t *testing.T) {
	b := NewBroker(Config{Owner: owner, Allowed: []Source{SourceConnectorText, SourceMCPTool, ""}})
	h, _ := b.Raise(json.RawMessage(sampleRequest))
	for _, s := range []Source{SourceConnectorText, SourceMCPTool, "", SourcePairedDevicePage} {
		r := ownerAnswer(h, "allow")
		r.Source = s
		if _, err := b.Answer(r); !errors.Is(err, ErrSourceNotAllowed) {
			t.Errorf("source %q: %v", s, err)
		}
	}
	// No owner configured: nobody approves.
	nb := NewBroker(Config{})
	h2, _ := nb.Raise(json.RawMessage(sampleRequest))
	if _, err := nb.Answer(ownerAnswer(h2, "allow")); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("ownerless broker: %v", err)
	}
}

func TestAwaitExpiresToCancelled(t *testing.T) {
	b := NewBroker(Config{Owner: owner, TTL: 20 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	resp := b.RequestPermission(context.Background(), json.RawMessage(sampleRequest))
	if resp.Outcome.Cancelled == nil || resp.Outcome.Selected != nil {
		t.Fatalf("outcome = %+v", resp.Outcome)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if resp := b.RequestPermission(ctx, json.RawMessage(sampleRequest)); resp.Outcome.Cancelled == nil {
		t.Fatalf("withdrawn: %+v", resp.Outcome)
	}
	if len(b.Pending()) != 0 {
		t.Fatal("a finished hold is still pending")
	}
}

func TestRaiseRefusesMalformedRequests(t *testing.T) {
	b, _, _ := newTestBroker(t)
	for _, raw := range []string{
		`not json`,
		`{"sessionId":"s","toolCall":{"toolCallId":"t"},"options":[]}`,
		`{"sessionId":"s","toolCall":{"toolCallId":"t"},"options":[{"optionId":"","name":"x","kind":"allow_once"}]}`,
		`{"sessionId":"s","toolCall":{"toolCallId":"t"},"options":[{"optionId":"a","name":"x","kind":"allow_once"},{"optionId":"a","name":"y","kind":"reject_once"}]}`,
	} {
		if _, err := b.Raise(json.RawMessage(raw)); err == nil {
			t.Errorf("raised %s", raw)
		}
		if resp := b.RequestPermission(context.Background(), json.RawMessage(raw)); resp.Outcome.Cancelled == nil {
			t.Errorf("malformed %s answered %+v", raw, resp.Outcome)
		}
	}
}

func TestImportPythonHolds(t *testing.T) {
	raw := `{"holds": {
	  "ap-000001": {"id": "ap-000001", "room": "r1", "session": "s1", "class": "relay-ok", "state": "held", "created": 1794180895.5, "expires": 1794267295.5},
	  "ap-000002": {"id": "ap-000002", "room": "r1", "session": null, "class": "confirm", "state": "awaiting_confirm"},
	  "ap-000003": {"id": "ap-000003", "class": "never", "state": "consumed"},
	  "ap-000004": {"id": "ap-000004", "class": "relay-ok", "state": "approved"},
	  "ap-000005": {"id": "ap-000005", "class": "confirm", "state": "superseded"},
	  "ap-000006": {"id": "ap-000006", "class": "relay-ok", "state": "expired"}
	}}`
	hs, err := ImportPythonHolds([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	want := map[HoldID]struct {
		st    State
		died  bool
		class string
	}{
		"ap-000001": {StateExpired, true, ClassRelayOK},
		"ap-000002": {StateExpired, true, ClassConfirm},
		"ap-000003": {StateConsumed, false, ClassNever},
		"ap-000004": {StateGrantExpired, true, ClassRelayOK},
		"ap-000005": {StateSuperseded, false, ClassConfirm},
		"ap-000006": {StateExpired, false, ClassRelayOK},
	}
	if len(hs) != len(want) {
		t.Fatalf("got %d holds", len(hs))
	}
	for i, h := range hs {
		w := want[h.ID]
		if h.State != w.st || h.DiedAtCutover != w.died || h.Class != w.class {
			t.Errorf("%s: %+v", h.ID, h)
		}
		if w.died && h.Line != CutoverLine(h.ID) {
			t.Errorf("%s line = %q", h.ID, h.Line)
		}
		if i > 0 && hs[i-1].ID >= h.ID {
			t.Error("not sorted")
		}
	}
	if !strings.Contains(CutoverLine("ap-000001"), "died at the cutover") || !strings.Contains(CutoverLine("ap-000001"), "Ask again") {
		t.Fatal(CutoverLine("ap-000001"))
	}
	if hs[0].Created.Unix() != 1794180895 || hs[0].Session != "s1" {
		t.Fatalf("first = %+v", hs[0])
	}

	// Loaded into a broker, every imported hold is refused, never accepted,
	// and a died-at-cutover hold says why.
	b, _, _ := newTestBroker(t)
	b.LoadImported(hs)
	for _, h := range hs {
		_, err := b.Answer(Response{HoldID: h.ID, ContentHash: "sha256:x", OptionID: "allow", Principal: owner, Source: SourcePairedDevicePage})
		var re *RefusalError
		if !errors.As(err, &re) || re.Code != CodeExpiredHold {
			t.Errorf("%s: %v", h.ID, err)
			continue
		}
		if h.DiedAtCutover && re.Reason != CutoverLine(h.ID) {
			t.Errorf("%s reason = %q", h.ID, re.Reason)
		}
	}
	if len(b.Pending()) != 0 {
		t.Fatal("an imported hold is pending")
	}
	if _, err := ImportPythonHolds([]byte(`[]`)); err == nil {
		t.Fatal("non-object accepted")
	}
	for _, h := range hs {
		if _, ok := b.Held(h.ID); ok {
			t.Errorf("%s: an imported hold reads as held", h.ID)
		}
	}
}

// Held reports only an answerable hold, and is a pure read: a hold past its
// expiry reads as not held but is not marked expired, and nothing is
// recorded. An answered hold reads as not held.
func TestBrokerHeldIsAPureRead(t *testing.T) {
	b, rec, clk := newTestBroker(t)
	h, err := b.Raise(json.RawMessage(sampleRequest))
	if err != nil {
		t.Fatal(err)
	}
	h2, err := b.Raise(json.RawMessage(strings.Replace(sampleRequest, "tc-1", "tc-2", 1)))
	if err != nil {
		t.Fatal(err)
	}
	evs := func() int { rec.mu.Lock(); defer rec.mu.Unlock(); return len(rec.evs) }
	n := evs()
	if got, ok := b.Held(h.ID); !ok || got.ID != h.ID || got.Title != "write file" || got.State != StateHeld {
		t.Fatalf("Held(%s) = %+v %v", h.ID, got, ok)
	}
	if _, ok := b.Held("ap-ffffff"); ok {
		t.Fatal("an unknown hold reads as held")
	}
	if _, err := b.Answer(ownerAnswer(h2, "deny")); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Held(h2.ID); ok {
		t.Fatal("an answered hold reads as held")
	}
	n = evs()
	clk.add(2 * time.Hour) // past the TTL
	for i := 0; i < 3; i++ {
		if _, ok := b.Held(h.ID); ok {
			t.Fatal("a hold past its expiry reads as held")
		}
	}
	if evs() != n {
		t.Fatalf("Held recorded %d events", evs()-n)
	}
	b.mu.Lock()
	st := b.holds[h.ID].State
	b.mu.Unlock()
	if st != StateHeld {
		t.Fatalf("Held changed the hold's state to %s", st)
	}
}

// L4: a refusal records bounded values, and is recorded without the broker
// lock (a slow ledger does not stall other holds).
func TestRefusalBoundedAndRecordedOutsideTheLock(t *testing.T) {
	gate := make(chan struct{})
	var mu sync.Mutex
	var evs []Event
	rec := RecorderFunc(func(e Event) error {
		if e.Outcome == OutcomeRefused {
			<-gate
		}
		mu.Lock()
		evs = append(evs, e)
		mu.Unlock()
		return nil
	})
	b := NewBroker(Config{Owner: owner, Recorder: rec, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	h, _ := b.Raise(json.RawMessage(sampleRequest))
	huge := strings.Repeat("x", 1<<20)
	done := make(chan error, 1)
	go func() {
		r := ownerAnswer(h, huge)
		r.ContentHash = huge
		_, err := b.Answer(r)
		done <- err
	}()
	// While the refusal's record is blocked, the broker still answers.
	got := make(chan bool, 1)
	go func() { _, ok := b.Get(h.ID); got <- ok }()
	select {
	case ok := <-got:
		if !ok {
			t.Fatal("hold vanished")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the broker lock was held across a refusal's ledger write")
	}
	close(gate)
	err := <-done
	var re *RefusalError
	if !errors.As(err, &re) || re.Code != CodeHashMismatch || len(re.Reason) > 512 {
		t.Fatalf("err = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	last := evs[len(evs)-1]
	if len(last.OptionID) > 200 || len(last.ContentHash) > 200 || !strings.Contains(last.ContentHash, "1048576 bytes, sha256:") {
		t.Fatalf("recorded unbounded values: option %d bytes, hash %d bytes", len(last.OptionID), len(last.ContentHash))
	}
	if bounded("short") != "short" {
		t.Fatal("bounded changed a short value")
	}
	if b := bounded(string([]byte{0xff, 'a'})); !strings.Contains(b, "sha256:") || !utf8.ValidString(b) {
		t.Fatalf("invalid UTF-8 not bounded: %q", b)
	}
}

// N5: an accepted answer that did not reach the agent is recorded once with
// released=false; a hold that was not consumed records nothing.
func TestNoteUnreleased(t *testing.T) {
	b, rec, _ := newTestBroker(t)
	h, _ := b.Raise(json.RawMessage(sampleRequest))
	before := len(rec.evs)
	b.NoteUnreleased(h.ID, "x") // held: nothing
	if len(rec.evs) != before {
		t.Fatal("recorded for a hold that was not consumed")
	}
	if _, err := b.Answer(ownerAnswer(h, "allow")); err != nil {
		t.Fatal(err)
	}
	b.NoteUnreleased(h.ID, "the request was cancelled before the answer reached the agent")
	b.NoteUnreleased(h.ID, "again")
	ev := rec.last()
	if ev.Outcome != OutcomeUnreleased || ev.Released == nil || *ev.Released || ev.HoldID != h.ID {
		t.Fatalf("event = %+v", ev)
	}
	n := 0
	for _, e := range rec.evs {
		if e.Outcome == OutcomeUnreleased {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d unreleased events, want 1", n)
	}
}
