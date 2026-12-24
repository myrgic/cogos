package engine

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// With no agent session in any room the settings view still lists rooms,
// as an empty list: a null broke the page's YOLO panel, leaving it on
// "Loading…" with no switches.
func TestApprovalAutonomy_EmptyListsAreNotNull(t *testing.T) {
	e := newApprovalDoorEnv(t)
	check := func(when string) {
		t.Helper()
		code, raw, _ := e.do("GET", "/approvals", withHdr(doorCookie(doorDeviceCook), "Accept", "application/json"), "")
		if code != http.StatusOK {
			t.Fatalf("%s: list = %d %s", when, code, raw)
		}
		var body struct {
			Holds    json.RawMessage            `json:"holds"`
			Autonomy map[string]json.RawMessage `json:"autonomy"`
		}
		if err := json.Unmarshal([]byte(raw), &body); err != nil {
			t.Fatalf("%s: %v", when, err)
		}
		if string(body.Holds) == "null" {
			t.Errorf("%s: holds is null", when)
		}
		for _, k := range []string{"rooms", "presets", "grants", "recent"} {
			v, ok := body.Autonomy[k]
			if !ok || string(v) == "null" || !strings.HasPrefix(string(v), "[") {
				t.Errorf("%s: autonomy.%s = %q, want a JSON list", when, k, v)
			}
		}
	}
	check("no sessions")
	if string(autonomyRaw(t, e, "rooms")) != "[]" {
		t.Fatalf("rooms = %s, want []", autonomyRaw(t, e, "rooms"))
	}
	// Developer mode's every-room grant is not a room, so rooms stays empty.
	autonomyPost(t, e, map[string]any{"action": "developer_on"})
	if code, out := autonomyPost(t, e, map[string]any{"action": "yolo_on", "room": "*", "minutes": 0}); code != http.StatusOK {
		t.Fatalf("yolo_on * = %d %s", code, out)
	}
	check("every-room grant only")
	if string(autonomyRaw(t, e, "rooms")) != "[]" {
		t.Fatalf("rooms with only * = %s, want []", autonomyRaw(t, e, "rooms"))
	}
}

func autonomyRaw(t *testing.T, e *oauthDoorEnv, key string) json.RawMessage {
	t.Helper()
	_, raw, _ := e.do("GET", "/approvals", withHdr(doorCookie(doorDeviceCook), "Accept", "application/json"), "")
	var body struct {
		Autonomy map[string]json.RawMessage `json:"autonomy"`
	}
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatal(err)
	}
	return body.Autonomy[key]
}

var approvalPageScriptRe = regexp.MustCompile(`(?s)<script nonce="[^"]*">(.*?)</script>`)

// The served page script, run under Node against a fake DOM: the hold list
// goes live and the YOLO panel draws its switches, including when a kernel
// sends settings with missing or null lists.
func TestApprovalPage_ScriptRendersHoldsAndYOLO(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	e := newApprovalDoorEnv(t)
	raiseFor(t, e.s.ApprovalBroker(), "ls", `{"command":"ls"}`, "")
	code, html, _ := e.do("GET", "/approvals", doorCookie(doorDeviceCook), "")
	if code != http.StatusOK {
		t.Fatalf("page = %d", code)
	}
	m := approvalPageScriptRe.FindStringSubmatch(html)
	if m == nil {
		t.Fatal("page has no nonce'd script")
	}
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "page.js")
	if err := os.WriteFile(scriptPath, []byte(m[1]), 0o600); err != nil {
		t.Fatal(err)
	}
	_, rawJSON, _ := e.do("GET", "/approvals", withHdr(doorCookie(doorDeviceCook), "Accept", "application/json"), "")
	var live map[string]any
	if err := json.Unmarshal([]byte(rawJSON), &live); err != nil {
		t.Fatal(err)
	}

	type shown struct {
		Status      string   `json:"status"`
		Holds       int      `json:"holds"`
		Auto        string   `json:"auto"`
		AutoButtons []string `json:"autoButtons"`
		Dev         string   `json:"dev"`
		Recent      string   `json:"recent"`
		Polls       int      `json:"polls"`
		Errors      int      `json:"errors"`
	}
	// exec1 runs the page against one payload, or a list of payloads that
	// are one poll each.
	exec1 := func(name string, p any) shown {
		t.Helper()
		pb, _ := json.Marshal(p)
		payloadPath := filepath.Join(dir, name+".json")
		if err := os.WriteFile(payloadPath, pb, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(node, "testdata/approval_page_harness.js", scriptPath, payloadPath).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: node: %v\n%s", name, err, out)
		}
		var s shown
		if err := json.Unmarshal(out, &s); err != nil {
			t.Fatalf("%s: harness output %q: %v", name, out, err)
		}
		return s
	}
	payload := func(mutate func(a map[string]any)) map[string]any {
		var p map[string]any
		b, _ := json.Marshal(live)
		_ = json.Unmarshal(b, &p)
		if mutate != nil {
			mutate(p["autonomy"].(map[string]any))
		}
		return p
	}
	run := func(name string, mutate func(a map[string]any)) shown {
		t.Helper()
		s := exec1(name, payload(mutate))
		if !strings.HasPrefix(s.Status, "Live.") || s.Holds != 1 {
			t.Errorf("%s: hold list not live: status %q holds %d", name, s.Status, s.Holds)
		}
		if strings.Contains(s.Auto, "Loading") {
			t.Errorf("%s: YOLO panel still loading: %q", name, s.Auto)
		}
		if name != "broken" && !strings.Contains(s.Dev, "developer mode") {
			t.Errorf("%s: developer switch missing: %q", name, s.Dev)
		}
		return s
	}

	if s := run("kernel", nil); !strings.Contains(s.Auto, "No agent session is running in a room") || !strings.Contains(s.Auto, "Developer mode below") {
		t.Errorf("kernel: auto = %q", s.Auto)
	}
	run("null-rooms", func(a map[string]any) { a["rooms"] = nil })
	run("missing-lists", func(a map[string]any) {
		delete(a, "rooms")
		delete(a, "presets")
		delete(a, "recent")
		a["grants"] = nil
	})
	if s := run("one-room", func(a map[string]any) { a["rooms"] = []any{"home"} }); strings.Join(s.AutoButtons, ",") != "15 min,30 min,60 min" {
		t.Errorf("one-room: switches = %v", s.AutoButtons)
	}
	// Settings that cannot be drawn at all still leave the hold list live.
	// A panel that throws late clears the developer and recent boxes rather
	// than leaving stale controls beside the error.
	if s := run("broken", func(a map[string]any) { a["recent"] = []any{nil} }); !strings.Contains(s.Auto, "could not be shown") || s.Dev != "" || s.Recent != "" {
		t.Errorf("broken: auto %q dev %q recent %q", s.Auto, s.Dev, s.Recent)
	}

	// With no room listed, developer mode offers every room in one tap.
	if s := run("dev-no-rooms", func(a map[string]any) { a["developer"] = true }); !strings.Contains(s.Auto, "Every room") || strings.Join(s.AutoButtons, ",") != "15 min,30 min,60 min" {
		t.Errorf("dev-no-rooms: auto %q switches %v", s.Auto, s.AutoButtons)
	}

	// A draw that failed is not taken for a drawn panel when the next poll
	// brings the same settings: the error stays (logged once, not every
	// second), and settings that can be drawn are drawn at the next poll.
	broken := func(a map[string]any) { a["recent"] = []any{nil} }
	oneRoom := func(a map[string]any) { a["rooms"] = []any{"home"} }
	if s := exec1("broken-twice", []any{payload(broken), payload(broken)}); s.Polls != 2 || !strings.Contains(s.Auto, "could not be shown") || s.Errors != 1 {
		t.Errorf("broken-twice: polls %d errors %d auto %q", s.Polls, s.Errors, s.Auto)
	}
	if s := exec1("broken-then-fixed", []any{payload(broken), payload(broken), payload(oneRoom)}); s.Polls != 3 || strings.Join(s.AutoButtons, ",") != "15 min,30 min,60 min" || !strings.Contains(s.Dev, "developer mode") {
		t.Errorf("broken-then-fixed: polls %d auto %q switches %v dev %q", s.Polls, s.Auto, s.AutoButtons, s.Dev)
	}
	if s := exec1("one-room-twice", []any{payload(oneRoom), payload(oneRoom)}); s.Errors != 0 || strings.Join(s.AutoButtons, ",") != "15 min,30 min,60 min" {
		t.Errorf("one-room-twice: errors %d switches %v", s.Errors, s.AutoButtons)
	}

	// When the list itself fails, the panel says why instead of "Loading…".
	for _, c := range []struct {
		name    string
		payload map[string]any
		want    string
	}{
		{"signed-out", map[string]any{"__status": 401}, "isn't signed in"},
		{"refused", map[string]any{"__status": 500}, "refused the list (500)"},
		{"unreachable", map[string]any{"__throw": true}, "Can't reach the kernel"},
	} {
		s := exec1(c.name, c.payload)
		if !strings.Contains(s.Auto, "YOLO controls not loaded") || !strings.Contains(s.Auto, c.want) {
			t.Errorf("%s: auto = %q, want the status %q", c.name, s.Auto, c.want)
		}
	}
	var noAuto map[string]any
	b, _ := json.Marshal(live)
	_ = json.Unmarshal(b, &noAuto)
	delete(noAuto, "autonomy")
	if s := exec1("no-autonomy", noAuto); !strings.HasPrefix(s.Status, "Live.") || !strings.Contains(s.Auto, "sent no YOLO settings") {
		t.Errorf("no-autonomy: status %q auto %q", s.Status, s.Auto)
	}
}
