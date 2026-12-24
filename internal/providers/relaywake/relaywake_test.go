package relaywake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testToken   = "sk-ant-oat01-fake-token-for-tests"
	testRoutine = "trig_0123456789abcdef"
	testRoom    = "e354e6"
	testEntry   = "m-0123abcd"
)

const goodDecl = `
seat "duet" {
  routine      = "trig_0123456789abcdef"
  token_item   = "relay-wake/duet"
  rooms        = ["e354e6"]
  max_per_hour = 2
}
`

type event struct {
	typ  string
	data map[string]any
}

type fixture struct {
	t    *testing.T
	root string
	w    *Waker

	mu     sync.Mutex
	events []event
	calls  []*http.Request
	bodies []string
	reads  []string

	recordErr error
	vault     func() (string, error)
	answer    http.HandlerFunc
	now       time.Time
}

// newFixture is a Waker with a fake vault, a fake service and a list in place
// of the ledger. decl "" writes no declaration file.
func newFixture(t *testing.T, decl string) *fixture {
	t.Helper()
	f := &fixture{t: t, root: t.TempDir(), now: time.Date(2026, 12, 22, 5, 0, 0, 0, time.UTC)}
	f.vault = func() (string, error) { return testToken, nil }
	f.answer = func(rw http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(rw, `{"type":"routine_fire","claude_code_session_id":"session_01ABC","claude_code_session_url":"https://example.invalid/x"}`)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.calls = append(f.calls, r)
		f.bodies = append(f.bodies, string(b))
		f.mu.Unlock()
		f.answer(rw, r)
	}))
	t.Cleanup(srv.Close)
	f.declare(decl)
	f.w = New(f.root, func(typ string, data map[string]any) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.recordErr != nil {
			return f.recordErr
		}
		f.events = append(f.events, event{typ, data})
		return nil
	})
	f.w.base = srv.URL
	f.w.now = func() time.Time { f.mu.Lock(); defer f.mu.Unlock(); return f.now }
	f.w.vault = func(_ context.Context, item string) (string, error) {
		f.mu.Lock()
		f.reads = append(f.reads, item)
		f.mu.Unlock()
		return f.vault()
	}
	return f
}

func (f *fixture) declare(decl string) {
	f.t.Helper()
	path := filepath.Join(f.root, filepath.FromSlash(DeclPath))
	if decl == "" {
		_ = os.Remove(path)
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(decl), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) advance(d time.Duration) { f.mu.Lock(); f.now = f.now.Add(d); f.mu.Unlock() }

// wake wakes "duet" and waits for the call to end.
func (f *fixture) wake() string {
	f.t.Helper()
	d := f.w.Wake(testRoom, testEntry, []string{"duet"})
	f.w.wait()
	if len(d) != 1 || d[0].Seat != "duet" {
		f.t.Fatalf("decisions = %+v", d)
	}
	return d[0].State
}

func (f *fixture) last() event {
	f.t.Helper()
	if len(f.events) == 0 {
		f.t.Fatal("no events")
	}
	return f.events[len(f.events)-1]
}

func TestNudgeCarriesOnlyTheIDs(t *testing.T) {
	f := newFixture(t, goodDecl)
	if got := f.wake(); got != StateQueued {
		t.Fatalf("state = %q", got)
	}
	if len(f.calls) != 1 {
		t.Fatalf("calls = %d", len(f.calls))
	}
	r := f.calls[0]
	if r.Method != http.MethodPost || r.URL.Path != "/v1/claude_code/routines/"+testRoutine+"/fire" || r.URL.RawQuery != "" {
		t.Errorf("request = %s %s", r.Method, r.URL)
	}
	for h, want := range map[string]string{"Authorization": "Bearer " + testToken,
		"anthropic-version": "2023-06-01", "Content-Type": "application/json"} {
		if got := r.Header.Get(h); got != want {
			t.Errorf("%s = %q, want %q", h, got, want)
		}
	}
	if want := `{"text":"e354e6 m-0123abcd"}`; f.bodies[0] != want {
		t.Errorf("body = %s, want %s", f.bodies[0], want)
	}
	if !reflect.DeepEqual(f.reads, []string{"relay-wake/duet"}) {
		t.Errorf("vault reads = %v", f.reads)
	}
	base := map[string]any{"seat": "duet", "routine": testRoutine, "room": testRoom, "entry": testEntry}
	done := map[string]any{"seat": "duet", "routine": testRoutine, "room": testRoom, "entry": testEntry,
		"outcome": OutcomeAccepted, "status": 200, "session": "session_01ABC"}
	if want := []event{{EventSending, base}, {EventResult, done}}; !reflect.DeepEqual(f.events, want) {
		t.Errorf("events = %+v\nwant %+v", f.events, want)
	}
}

// Off by default: no file, or a file with no seats, reads no secret, makes no
// call and records nothing.
func TestOffWithoutADeclaration(t *testing.T) {
	for _, decl := range []string{"", "# nobody yet\n"} {
		f := newFixture(t, decl)
		if got := f.wake(); got != StateOff {
			t.Errorf("%q: state = %q", decl, got)
		}
		if len(f.calls)+len(f.reads)+len(f.events) != 0 {
			t.Errorf("%q: calls %d reads %v events %v", decl, len(f.calls), f.reads, f.events)
		}
	}
}

func TestTheDeclarationIsReadForEveryWake(t *testing.T) {
	f := newFixture(t, "")
	f.wake()
	f.declare(goodDecl)
	if got := f.wake(); got != StateQueued {
		t.Fatalf("after declaring: %q", got)
	}
	f.declare("")
	if got := f.wake(); got != StateOff {
		t.Fatalf("after removing: %q", got)
	}
	if len(f.calls) != 1 {
		t.Fatalf("calls = %d", len(f.calls))
	}
}

func TestLoadRefusesTheWholeFile(t *testing.T) {
	seat := func(name, body string) string { return fmt.Sprintf("seat %q {\n%s\n}\n", name, body) }
	const routine, item, rooms = `routine = "trig_0123456789abcdef"`, `token_item = "relay-wake/duet"`, `rooms = ["e354e6"]`
	join := func(l ...string) string { return strings.Join(l, "\n") }
	for name, decl := range map[string]string{
		"syntax":            `seat "duet" {`,
		"seat name":         seat("Duet", join(routine, item, rooms)),
		"routine":           seat("duet", join(`routine = "https://example.invalid/x"`, item, rooms)),
		"routine path":      seat("duet", join(`routine = "trig_01234567/../x"`, item, rooms)),
		"item prefix":       seat("duet", join(routine, `token_item = "slack/myrgic/cog-bot"`, rooms)),
		"item dots":         seat("duet", join(routine, `token_item = "relay-wake/../slack"`, rooms)),
		"no rooms":          seat("duet", join(routine, item, `rooms = []`)),
		"rooms unset":       seat("duet", join(routine, item)),
		"room id":           seat("duet", join(routine, item, `rooms = ["*"]`)),
		"cap zero":          seat("duet", join(routine, item, rooms, `max_per_hour = 0`)),
		"cap high":          seat("duet", join(routine, item, rooms, `max_per_hour = 31`)),
		"cap string":        seat("duet", join(routine, item, rooms, `max_per_hour = "5"`)),
		"token in the file": seat("duet", join(routine, item, rooms, `token = "x"`)),
		"twice":             seat("duet", join(routine, item, rooms)) + seat("duet", join(`routine = "trig_fedcba9876543210"`, item, rooms)),
		"shared routine":    seat("duet", join(routine, item, rooms)) + seat("other", join(routine, item, rooms)),
		"one bad of two":    goodDecl + seat("other", join(`routine = "trig_fedcba9876543210"`, item, `rooms = []`)),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, decl)
			if seats, err := Load(f.root); err == nil {
				t.Fatalf("accepted: %+v", seats)
			}
			if got := f.wake(); got != StateInvalid || len(f.calls)+len(f.reads) != 0 {
				t.Errorf("state = %q, calls %d, vault reads %v", got, len(f.calls), f.reads)
			}
		})
	}
}

func TestLoadDefaultCap(t *testing.T) {
	f := newFixture(t, strings.Replace(goodDecl, "max_per_hour = 2", "", 1))
	seats, err := Load(f.root)
	if err != nil {
		t.Fatal(err)
	}
	want := Seat{Name: "duet", Routine: testRoutine, TokenItem: "relay-wake/duet", Rooms: []string{testRoom}, MaxPerHour: 10}
	if !reflect.DeepEqual(seats["duet"], want) {
		t.Errorf("seat = %+v, want %+v", seats["duet"], want)
	}
}

func TestOnlyDeclaredSeatsAndRooms(t *testing.T) {
	f := newFixture(t, goodDecl)
	for _, c := range []struct{ room, entry, seat, want string }{
		{testRoom, testEntry, "dot", StateNotDeclared},
		{"5ee305", testEntry, "duet", StateRoomNotAllowed},
		{"", testEntry, "duet", StateRoomNotAllowed},
		{testRoom, "m-0123abcd and more", "duet", StateRoomNotAllowed},
		{testRoom, "", "duet", StateRoomNotAllowed},
	} {
		d := f.w.Wake(c.room, c.entry, []string{c.seat})
		f.w.wait()
		if want := []Decision{{c.seat, c.want}}; !reflect.DeepEqual(d, want) {
			t.Errorf("Wake(%q, %q, %q) = %+v, want %+v", c.room, c.entry, c.seat, d, want)
		}
	}
	if len(f.calls)+len(f.reads) != 0 {
		t.Errorf("calls %d, vault reads %v", len(f.calls), f.reads)
	}
}

func TestHourlyCap(t *testing.T) {
	f := newFixture(t, goodDecl) // 2 an hour
	f.wake()
	f.advance(30 * time.Minute)
	f.wake()
	if got := f.wake(); got != StateCapped {
		t.Fatalf("third = %q", got)
	}
	if e := f.last(); e.typ != EventResult || e.data["outcome"] != OutcomeNotSent || e.data["reason"] != StateCapped {
		t.Errorf("last event = %+v", e)
	}
	f.advance(30 * time.Minute) // the first one is an hour old, the second is not
	if got := f.wake(); got != StateQueued {
		t.Fatalf("after an hour = %q", got)
	}
	if got := f.wake(); got != StateCapped {
		t.Fatalf("again = %q", got)
	}
	if len(f.calls) != 3 {
		t.Errorf("calls = %d", len(f.calls))
	}
}

func TestCapHoldsUnderConcurrentWakes(t *testing.T) {
	f := newFixture(t, goodDecl)
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() { defer wg.Done(); f.w.Wake(testRoom, testEntry, []string{"duet"}) }()
	}
	wg.Wait()
	f.w.wait()
	if len(f.calls) != 2 {
		t.Errorf("calls = %d, want 2", len(f.calls))
	}
}

// Every answer is one of three outcomes, none is retried, and nothing the
// service says reaches a record.
func TestOutcomes(t *testing.T) {
	status := func(code int, body string) http.HandlerFunc {
		return func(rw http.ResponseWriter, _ *http.Request) { rw.WriteHeader(code); fmt.Fprint(rw, body) }
	}
	const leak = "text-from-the-service"
	for name, c := range map[string]struct {
		answer          http.HandlerFunc
		outcome, reason string
		status          any
	}{
		"400":             {status(400, leak), OutcomeRefused, "status", 400},
		"401":             {status(401, leak), OutcomeRefused, "status", 401},
		"404":             {status(404, leak), OutcomeRefused, "status", 404},
		"429":             {status(429, leak), OutcomeRefused, "rate_limited", 429},
		"408":             {status(408, leak), OutcomeUnknown, "status", 408},
		"500":             {status(500, leak), OutcomeUnknown, "status", 500},
		"503":             {status(503, leak), OutcomeUnknown, "status", 503},
		"200 not json":    {status(200, leak), OutcomeUnknown, "unexpected_answer", 200},
		"200 other type":  {status(200, `{"type":"x","claude_code_session_id":"session_1"}`), OutcomeUnknown, "unexpected_answer", 200},
		"200 odd session": {status(200, `{"type":"routine_fire","claude_code_session_id":"`+leak+` now"}`), OutcomeUnknown, "unexpected_answer", 200},
		"dropped":         {func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, OutcomeUnknown, "transport", nil},
		// The client would follow a 302 on its own; a 307 it only would with a
		// body it can rewind.
		"302 not followed": {func(rw http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/elsewhere" {
				fmt.Fprint(rw, `{"type":"routine_fire","claude_code_session_id":"session_1"}`)
				return
			}
			http.Redirect(rw, r, "/elsewhere", http.StatusFound)
		}, OutcomeUnknown, "status", 302},
		"307 not followed": {func(rw http.ResponseWriter, r *http.Request) {
			http.Redirect(rw, r, "/elsewhere", http.StatusTemporaryRedirect)
		}, OutcomeUnknown, "status", 307},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, goodDecl)
			f.answer = c.answer
			f.wake()
			if len(f.calls) != 1 {
				t.Fatalf("calls = %d, want exactly 1", len(f.calls))
			}
			d := f.last().data
			if d["outcome"] != c.outcome || d["reason"] != c.reason || d["status"] != c.status {
				t.Errorf("result = %+v", d)
			}
			if raw, _ := json.Marshal(d); strings.Contains(string(raw), leak) || strings.Contains(string(raw), testToken) {
				t.Errorf("result carries outside text: %s", raw)
			}
		})
	}
}

func TestTimeoutIsUnknown(t *testing.T) {
	f := newFixture(t, goodDecl)
	release := make(chan struct{})
	defer close(release)
	f.answer = func(http.ResponseWriter, *http.Request) { <-release }
	f.w.client.Timeout = 50 * time.Millisecond
	f.wake()
	if d := f.last().data; d["outcome"] != OutcomeUnknown || d["reason"] != "timeout" {
		t.Errorf("result = %+v", d)
	}
}

func TestRetryAfterHoldsTheSeat(t *testing.T) {
	for header, hold := range map[string]time.Duration{
		"90": 90 * time.Second, "": time.Minute, "soon": time.Minute, "-5": time.Second, "0": time.Second,
		"999999999999": time.Hour,
		time.Date(2026, 12, 22, 5, 2, 0, 0, time.UTC).Format(http.TimeFormat): 2 * time.Minute,
		time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Format(http.TimeFormat):   time.Second,
	} {
		f := newFixture(t, strings.Replace(goodDecl, "max_per_hour = 2", "", 1))
		f.answer = func(rw http.ResponseWriter, _ *http.Request) {
			if header != "" {
				rw.Header().Set("Retry-After", header)
			}
			rw.WriteHeader(429)
		}
		f.wake()
		f.advance(hold - time.Millisecond)
		if got := f.wake(); got != StateHeld {
			t.Errorf("%q: just before = %q", header, got)
		}
		f.advance(time.Millisecond)
		if got := f.wake(); got != StateQueued {
			t.Errorf("%q: after = %q", header, got)
		}
	}
}

// Two calls in flight can both be told to pause; the longer pause stands.
func TestAShorterPauseDoesNotCutALongerOne(t *testing.T) {
	f := newFixture(t, goodDecl)
	f.w.hold(testRoutine, "1800")
	f.w.hold(testRoutine, "")
	f.advance(30*time.Minute - time.Millisecond)
	if got := f.wake(); got != StateHeld {
		t.Errorf("inside the longer pause = %q", got)
	}
	f.advance(time.Millisecond)
	if got := f.wake(); got != StateQueued {
		t.Errorf("after it = %q", got)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// net/http sends a request again on its own only when it can rewind the body.
func TestTheRequestCannotBeSentAgain(t *testing.T) {
	f := newFixture(t, goodDecl)
	sent := 0
	f.w.client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		sent++
		if r.Body == nil || r.Body == http.NoBody || r.GetBody != nil {
			t.Errorf("the transport can rewind the body")
		}
		return nil, errors.New("dropped")
	})
	f.wake()
	if sent != 1 {
		t.Errorf("sent = %d", sent)
	}
}

func TestNoUsableTokenSendsNothing(t *testing.T) {
	for name, c := range map[string]struct {
		value  string
		err    error
		reason string
	}{
		"missing":        {"", errors.New("item not found"), "no_token"},
		"direct API key": {"sk-ant-api03-fake-key-for-tests", nil, "bad_token"},
		"two lines":      {testToken + "\nX-Other: 1", nil, "bad_token"},
		"short":          {"x", nil, "bad_token"},
	} {
		f := newFixture(t, goodDecl)
		f.vault = func() (string, error) { return c.value, c.err }
		f.wake()
		if len(f.calls) != 0 {
			t.Errorf("%s: a call was made", name)
		}
		if len(f.events) != 1 || f.last().data["outcome"] != OutcomeNotSent || f.last().data["reason"] != c.reason {
			t.Errorf("%s: events = %+v", name, f.events)
		}
	}
}

func TestNothingIsSentThatCannotBeRecorded(t *testing.T) {
	f := newFixture(t, goodDecl)
	f.recordErr = errors.New("ledger closed")
	f.wake()
	if len(f.calls) != 0 {
		t.Error("a call was made without a record of it")
	}
}

func TestTheTokenStaysOutOfLogs(t *testing.T) {
	var buf strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(old)
	for _, broken := range []bool{false, true} {
		f := newFixture(t, goodDecl)
		if broken {
			f.w.base = "http://127.0.0.1:1"
		}
		f.wake()
		for _, e := range f.events {
			if raw, _ := json.Marshal(e.data); strings.Contains(string(raw), testToken) {
				t.Errorf("event carries the token: %s", raw)
			}
		}
	}
	if strings.Contains(buf.String(), testToken) {
		t.Error("a log line carries the token")
	}
}

// A token pasted into the declaration, whichever field it lands in, refuses the
// file without being repeated in the error or the log.
func TestAPastedTokenIsNotRepeated(t *testing.T) {
	const pasted = "sk-ant-oat01-Pasted_by-Mistake00"
	var buf strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(old)
	for name, decl := range map[string]string{
		"seat name":           strings.Replace(goodDecl, `"duet"`, `"`+pasted+`"`, 1),
		"routine":             strings.Replace(goodDecl, testRoutine, pasted, 1),
		"token_item":          strings.Replace(goodDecl, "relay-wake/duet", pasted, 1),
		"token_item prefixed": strings.Replace(goodDecl, "relay-wake/duet", "relay-wake/"+pasted, 1),
		"rooms":               strings.Replace(goodDecl, testRoom, pasted, 1),
		"rooms not a list":    strings.Replace(goodDecl, `["e354e6"]`, `"`+pasted+`"`, 1),
		"max_per_hour":        strings.Replace(goodDecl, "= 2", `= "`+pasted+`"`, 1),
		"attribute":           strings.Replace(goodDecl, "max_per_hour = 2", `token = "`+pasted+`"`, 1),
		"attribute name":      strings.Replace(goodDecl, "max_per_hour = 2", pasted+` = 1`, 1),
		"bare":                goodDecl + pasted + "\n",
	} {
		if !strings.Contains(decl, pasted) {
			t.Fatalf("%s: nothing was pasted", name)
		}
		f := newFixture(t, decl)
		buf.Reset()
		_, err := Load(f.root)
		if err == nil || strings.Contains(err.Error(), pasted) {
			t.Errorf("%s: err = %v", name, err)
		}
		if got := f.wake(); got != StateInvalid || !strings.Contains(buf.String(), "does not validate") || strings.Contains(buf.String(), pasted) {
			t.Errorf("%s: state %q, log %s", name, got, buf.String())
		}
	}
}

// What an HCL error keeps is where to look.
func TestADeclarationErrorNamesTheLine(t *testing.T) {
	f := newFixture(t, strings.Replace(goodDecl, "max_per_hour = 2", `token = "x"`, 1))
	if _, err := Load(f.root); err == nil || err.Error() != "line 6: not a valid seat declaration" {
		t.Errorf("err = %v", err)
	}
}

// The production Waker talks to one fixed host.
func TestDefaultHost(t *testing.T) {
	if w := New(t.TempDir(), nil); w.base != "https://api.anthropic.com" {
		t.Errorf("base = %q", w.base)
	}
}
