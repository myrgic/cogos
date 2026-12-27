// stage_relay_wake_test.go — post_message's `to`: what goes on the line, who
// is nudged, and that a call without it is unchanged.
package engine

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/providers/relaywake"
)

type wakeCall struct {
	room, entry string
	to          []string
	lines       int // lines in the room when the nudge was asked for
}

type fakeWaker struct {
	mu    sync.Mutex
	calls []wakeCall
	lines func() int
}

func (f *fakeWaker) Wake(room, entry string, to []string) []relaywake.Decision {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, wakeCall{room, entry, to, f.lines()})
	var out []relaywake.Decision
	for _, n := range to {
		out = append(out, relaywake.Decision{Seat: n, State: relaywake.StateQueued})
	}
	return out
}

func newStageWakeFixture(t *testing.T, withTurner bool) (*stagePostFixture, *fakeWaker) {
	t.Helper()
	f := newStagePostFixture(t, withTurner)
	w := &fakeWaker{lines: func() int { return len(f.lines()) }}
	b := f.m.stageWiring().Load().b
	b.Wake = w
	b.Bindings = fakeBindings{"CW-0001": {RoomID: f.roomID, Session: "sess-1", PythonRoom: "e354e6"}}
	return f, w
}

func TestStagePostToAddressesAndWakes(t *testing.T) {
	f, w := newStageWakeFixture(t, false)
	out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "duet: look", "turn": "none",
		"to": []any{"duet", "dot", "duet"}})
	mid, _ := out["message_id"].(string)
	if want := map[string]any{"duet": "queued", "dot": "queued"}; !reflect.DeepEqual(out["wakes"], want) {
		t.Errorf("wakes = %v, want %v", out["wakes"], want)
	}
	// The nudge names the room by the id the seat knows, after the line is in.
	if want := []wakeCall{{"e354e6", mid, []string{"duet", "dot"}, 1}}; mid == "" || !reflect.DeepEqual(w.calls, want) {
		t.Errorf("wake calls = %+v, want %+v", w.calls, want)
	}
	lines := f.lines()
	if len(lines) != 1 || !reflect.DeepEqual(lines[0].Body["to"], []any{"duet", "dot"}) {
		t.Errorf("lines = %+v", lines)
	}
}

// Without `to` (or with an empty one) the answer and the line are what they
// were before it existed.
func TestStagePostWithoutToIsUnchanged(t *testing.T) {
	f, w := newStageWakeFixture(t, false)
	for _, args := range []map[string]any{
		{"binding_id": "CW-0001", "text": "hi", "turn": "none"},
		{"binding_id": "CW-0001", "text": "hi", "turn": "none", "to": []any{}},
		{"binding_id": "CW-0001", "text": "hi", "turn": "none", "to": nil},
	} {
		got := probeResultText(callStageTool(t, f.url, "post_message", args))
		lines := f.lines()
		last := lines[len(lines)-1].Body
		want := `{"message_id": "` + last["mid"].(string) + `", "run_id": null, "summary": "posted; recorded in the room without waking Cog (turn=\"none\")."}`
		if got != want {
			t.Errorf("result = %s\nwant %s", got, want)
		}
		if _, has := last["to"]; has {
			t.Errorf("line carries to: %v", last)
		}
	}
	if len(w.calls) != 0 {
		t.Errorf("wake calls = %+v", w.calls)
	}
}

func TestStagePostToArg(t *testing.T) {
	for raw, want := range map[string][]string{
		``: nil, `null`: nil, `[]`: nil, `["duet"]`: {"duet"}, `["duet","dot","duet"]`: {"duet", "dot"},
		`"[\"duet\"]"`: {"duet"}, // a list sent as a JSON string
	} {
		if got, err := stagePostToArg(json.RawMessage(raw)); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %v, %v, want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{`"duet"`, `""`, `5`, `true`, `{}`, `[5]`, `[null]`, `["Duet"]`, `["duet dot"]`, `[""]`, `["../x"]`,
		`["a","b","c","d","e","f","g","h","i"]`} {
		if got, err := stagePostToArg(json.RawMessage(raw)); err == nil || !strings.HasPrefix(err.Error(), "to: ") {
			t.Errorf("%s = %v, %v, want a refusal", raw, got, err)
		}
	}
}

func TestStagePostToRefusals(t *testing.T) {
	f, w := newStageWakeFixture(t, false)
	f.attr.Store(&StageAttribution{Guest: "friend", Who: "friend", By: "friend", Source: "guest"})
	out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "x", "turn": "none", "to": []any{"duet"}})
	if out["error"] != "to is not available on a guest connector" {
		t.Errorf("guest = %v", out)
	}
	// A line that is not written wakes nobody.
	f.attr.Store(&StageAttribution{Legacy: true, Who: stageClaudeWeb, By: stageClaudeWeb, Source: stageClaudeWeb})
	f.owns.Store(false)
	f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "x", "turn": "none", "to": []any{"duet"}})
	if len(w.calls) != 0 || len(f.lines()) != 0 {
		t.Errorf("wake calls = %+v, lines = %d", w.calls, len(f.lines()))
	}
}

// `to` and Cog's turn are separate: a reply turn is still queued, and a turn
// that could not be queued still says what happened to the nudges.
func TestStagePostToBesideCogsTurn(t *testing.T) {
	f, w := newStageWakeFixture(t, true)
	args := map[string]any{"binding_id": "CW-0001", "text": "both of you", "to": []any{"duet"}}
	out := f.call(t, "post_message", args)
	if out["run_id"] == nil || len(f.turner.queued()) != 1 || !reflect.DeepEqual(out["wakes"], map[string]any{"duet": "queued"}) {
		t.Errorf("out = %v, queued = %d", out, len(f.turner.queued()))
	}
	f.turner.err = errors.New("busy")
	out = f.call(t, "post_message", args)
	if out["error"] == nil || out["retryable"] != false || !reflect.DeepEqual(out["wakes"], map[string]any{"duet": "queued"}) {
		t.Errorf("failed turn = %v", out)
	}
	if len(w.calls) != 2 {
		t.Errorf("wake calls = %+v", w.calls)
	}
}

func TestStagePostToWithoutAWakerIsOff(t *testing.T) {
	f := newStagePostFixture(t, false)
	out := f.call(t, "post_message", map[string]any{"binding_id": "CW-0001", "text": "x", "turn": "none", "to": []any{"duet"}})
	if !reflect.DeepEqual(out["wakes"], map[string]any{"duet": "off"}) {
		t.Errorf("wakes = %v", out["wakes"])
	}
}

// Production wiring: every native backend of a server shares one waker, it is
// off with no declaration, and its record is the server's ledger. The seat
// here has no vault item, so nothing can be sent.
func TestServerSeatWakerIsSharedAndOffByDefault(t *testing.T) {
	root := makeWorkspace(t)
	cfg := makeConfig(t, root)
	s := NewServer(cfg, makeNucleus("Cog", "tester"), NewProcess(cfg, makeNucleus("Cog", "tester")))
	a, b := s.newStageEmptyBackend(), s.newStageEmptyBackend()
	if a.Wake == nil || a.Wake != b.Wake {
		t.Fatalf("wakers = %p %p", a.Wake, b.Wake)
	}
	duet := []string{"duet"}
	if got := a.Wake.Wake("e354e6", "m-0123abcd", duet); got[0].State != relaywake.StateOff {
		t.Fatalf("with no declaration: %+v", got)
	}
	decl := filepath.Join(root, filepath.FromSlash(relaywake.DeclPath))
	if err := os.MkdirAll(filepath.Dir(decl), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(decl, []byte(`seat "duet" {
  routine      = "trig_0123456789abcdef"
  token_item   = "relay-wake/duet"
  rooms        = ["e354e6"]
  max_per_hour = 1
}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := a.Wake.Wake("e354e6", "m-0123abcd", duet); got[0].State != relaywake.StateQueued {
		t.Fatalf("declared: %+v", got)
	}
	// The cap is shared: the other backend's wake is the second this hour.
	if got := b.Wake.Wake("e354e6", "m-0123abce", duet); got[0].State != relaywake.StateCapped {
		t.Fatalf("second: %+v", got)
	}
	// Two results: the capped one at once, the other when its vault read ends.
	var got []string
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if got = readRelayLedger(t, root); len(got) >= 2 {
			break
		}
	}
	all := strings.Join(got, "\n")
	if len(got) != 2 || strings.Contains(all, relaywake.EventSending) ||
		!strings.Contains(all, relaywake.StateCapped) || !strings.Contains(all, "no_token") {
		t.Errorf("ledger = %s", all)
	}
}

// readRelayLedger returns every ledger line under root that names the relay.
func readRelayLedger(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(filepath.Join(root, ".cog", "ledger"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, l := range strings.Split(string(src), "\n") {
			if strings.Contains(l, "relay.nudge.") {
				out = append(out, l)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}
