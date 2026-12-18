package engine

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/approval"
)

type autonomyList struct {
	Holds       []approvalCard       `json:"holds"`
	WaitSeconds int64                `json:"wait_seconds"`
	Autonomy    approvalAutonomyView `json:"autonomy"`
}

func autonomyGet(t *testing.T, e *oauthDoorEnv) autonomyList {
	t.Helper()
	code, raw, _ := e.do("GET", "/approvals", withHdr(doorCookie(doorDeviceCook), "Accept", "application/json"), "")
	if code != http.StatusOK {
		t.Fatalf("list = %d %s", code, raw)
	}
	var l autonomyList
	if err := json.Unmarshal([]byte(raw), &l); err != nil {
		t.Fatalf("list JSON: %v %s", err, raw)
	}
	return l
}

// autonomyPost sends one settings change with the page's current token.
func autonomyPost(t *testing.T, e *oauthDoorEnv, body map[string]any) (int, string) {
	t.Helper()
	if _, ok := body["csrf"]; !ok {
		body["csrf"] = autonomyGet(t, e).Autonomy.CSRF
	}
	raw, _ := json.Marshal(body)
	code, out, _ := e.do("POST", "/approvals/autonomy",
		withHdr(doorCookie(doorDeviceCook), "Content-Type", "application/json", "Origin", doorOrigin), string(raw))
	return code, out
}

func raiseFor(t *testing.T, b *approval.Broker, title, rawInput, options string) approval.Hold {
	t.Helper()
	if options == "" {
		options = `[{"optionId":"allow","name":"Allow","kind":"allow_once"},{"optionId":"always","name":"Always","kind":"allow_always"},` +
			`{"optionId":"deny","name":"Deny","kind":"reject_once"}]`
	}
	h, err := b.Raise(json.RawMessage(`{"sessionId":"s-1","toolCall":{"toolCallId":"tc-` + title + `","title":"` + title +
		`","kind":"execute","rawInput":` + rawInput + `},"options":` + options + `}`))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func standingEvents(t *testing.T, root string) (standing []map[string]any, responses []map[string]any) {
	t.Helper()
	f, err := os.Open(filepath.Join(root, ".cog", "ledger", ApprovalLedgerBucket, "events.jsonl"))
	if err != nil {
		t.Fatalf("approval ledger: %v", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var env EventEnvelope
		if err := json.Unmarshal(sc.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		switch env.HashedPayload.Type {
		case approvalStandingEventType:
			standing = append(standing, env.HashedPayload.Data)
		case approvalEventType:
			responses = append(responses, env.HashedPayload.Data)
		}
	}
	return standing, responses
}

// Outside developer mode a grant is a preset length for a room with an
// agent session; every room, no limit and the wait are developer settings.
func TestApprovalAutonomy_PresetsOutsideDeveloperMode(t *testing.T) {
	e := newApprovalDoorEnv(t)
	for _, c := range []struct {
		body map[string]any
		want string
	}{
		{map[string]any{"action": "yolo_on", "room": "home", "minutes": 30}, "unknown_room"},
		{map[string]any{"action": "yolo_on", "room": "*", "minutes": 30}, "developer_mode_required"},
		{map[string]any{"action": "wait", "wait_seconds": 60}, "developer_mode_required"},
		{map[string]any{"action": "yolo_on", "room": "", "minutes": 30}, "invalid_room"},
		{map[string]any{"action": "explode"}, "invalid_action"},
		{map[string]any{"action": "yolo_on", "room": "home", "minutes": 30, "principal": "person:owner"}, "invalid_request"},
	} {
		code, out := autonomyPost(t, e, c.body)
		if code != http.StatusBadRequest || doorErrType(t, out) != c.want {
			t.Errorf("%v = %d %s, want %s", c.body, code, out, c.want)
		}
	}
	if g := autonomyGet(t, e).Autonomy.Grants; len(g) != 0 {
		t.Fatalf("grants after refusals = %+v", g)
	}
}

// The same checks as answering: same-origin, the page's own token.
func TestApprovalAutonomy_RefusesCrossSiteAndForeignToken(t *testing.T) {
	e := newApprovalDoorEnv(t)
	code, out, _ := e.do("POST", "/approvals/autonomy",
		withHdr(doorCookie(doorDeviceCook), "Content-Type", "application/json"), `{"action":"developer_on","csrf":"x"}`)
	if code != http.StatusForbidden || doorErrType(t, out) != "cross_site_refused" {
		t.Fatalf("no Origin = %d %s", code, out)
	}
	// A hold's answer token is not a settings token.
	b := e.s.ApprovalBroker()
	raiseFor(t, b, "run", `{"command":"ls"}`, "")
	l := autonomyGet(t, e)
	code, out = autonomyPost(t, e, map[string]any{"action": "developer_on", "csrf": l.Holds[0].CSRF})
	if code != http.StatusForbidden || doorErrType(t, out) != "csrf_mismatch" {
		t.Fatalf("hold token for settings = %d %s", code, out)
	}
	if autonomyGet(t, e).Autonomy.Developer {
		t.Fatal("developer mode turned on without the settings token")
	}
}

// A grant answers its room's requests allow_once (never always), records the
// answer as standing, and leaves other rooms and protected paths alone.
func TestApprovalAutonomy_GrantAnswersAllowOnceOnly(t *testing.T) {
	e := newApprovalDoorEnv(t)
	b := e.s.ApprovalBroker()
	if code, out := autonomyPost(t, e, map[string]any{"action": "developer_on"}); code != http.StatusOK {
		t.Fatalf("developer_on = %d %s", code, out)
	}
	if code, out := autonomyPost(t, e, map[string]any{"action": "yolo_on", "room": "home", "minutes": 0}); code != http.StatusOK {
		t.Fatalf("yolo_on = %d %s", code, out)
	}
	l := autonomyGet(t, e)
	if len(l.Autonomy.Grants) != 1 || l.Autonomy.Grants[0].Room != "home" || l.Autonomy.Grants[0].UntilUnix != 0 || !l.Autonomy.Grants[0].Dev {
		t.Fatalf("grants = %+v", l.Autonomy.Grants)
	}

	h := raiseFor(t, b, "build", `{"command":"go build ./..."}`, "")
	by := e.s.approvalOnHeld("s-1", "home", h)
	if !strings.HasPrefix(by, "standing:yolo-") {
		t.Fatalf("approvalOnHeld = %q", by)
	}
	if got, _ := b.Get(h.ID); got.State != approval.StateConsumed {
		t.Fatalf("granted hold state = %s", got.State)
	}

	other := raiseFor(t, b, "other", `{"command":"go test ./..."}`, "")
	if by := e.s.approvalOnHeld("s-1", "lab", other); by != "" {
		t.Fatalf("other room answered by %q", by)
	}
	secret := raiseFor(t, b, "peek", `{"command":"cat ~/.ssh/id_ed25519"}`, "")
	if by := e.s.approvalOnHeld("s-1", "home", secret); by != "" {
		t.Fatalf("protected path answered by %q", by)
	}
	alwaysOnly := raiseFor(t, b, "always", `{"command":"ls"}`,
		`[{"optionId":"always","name":"Always","kind":"allow_always"},{"optionId":"deny","name":"Deny","kind":"reject_once"}]`)
	if by := e.s.approvalOnHeld("s-1", "home", alwaysOnly); by != "" {
		t.Fatalf("allow_always answered by %q", by)
	}
	for _, id := range []approval.HoldID{other.ID, secret.ID, alwaysOnly.ID} {
		if got, _ := b.Get(id); got.State != approval.StateHeld {
			t.Fatalf("%s state = %s, want held", id, got.State)
		}
	}

	l = autonomyGet(t, e)
	notes := map[string]string{}
	for _, c := range l.Holds {
		notes[c.HoldID] = c.YOLONote
	}
	if !strings.Contains(notes[string(secret.ID)], "protected path") || !strings.Contains(notes[string(alwaysOnly.ID)], "allow-once") ||
		notes[string(other.ID)] != "" {
		t.Fatalf("notes = %v", notes)
	}
	if len(l.Autonomy.Recent) != 1 || l.Autonomy.Recent[0].HoldID != string(h.ID) || l.Autonomy.Grants[0].Used != 1 {
		t.Fatalf("recent = %+v grants = %+v", l.Autonomy.Recent, l.Autonomy.Grants)
	}

	standing, responses := standingEvents(t, e.s.cfg.WorkspaceRoot)
	var sawOn, sawAnswer bool
	for _, ev := range standing {
		if ev["change"] == "on" && ev["room"] == "home" && ev["until"] == "turned off" {
			sawOn = true
		}
	}
	for _, ev := range responses {
		if ev["hold_id"] == string(h.ID) && ev["outcome"] == approval.OutcomeSelected {
			sawAnswer = ev["source"] == string(approval.SourceStandingYOLO) && ev["option_id"] == "allow" &&
				strings.HasPrefix(ev["standing"].(string), "yolo-")
		}
	}
	if !sawOn || !sawAnswer {
		t.Fatalf("ledger: standing %v responses %v", standing, responses)
	}

	// Off: the next request waits for the owner.
	if code, out := autonomyPost(t, e, map[string]any{"action": "yolo_off", "room": "home"}); code != http.StatusOK {
		t.Fatalf("yolo_off = %d %s", code, out)
	}
	next := raiseFor(t, b, "after", `{"command":"ls"}`, "")
	if by := e.s.approvalOnHeld("s-1", "home", next); by != "" {
		t.Fatalf("after off answered by %q", by)
	}
}

// The broker itself refuses a standing answer that is not allow_once or
// names no grant, whatever the caller.
func TestApprovalAutonomy_BrokerBoundsStandingAnswers(t *testing.T) {
	e := newApprovalDoorEnv(t)
	b := e.s.ApprovalBroker()
	h := raiseFor(t, b, "x", `{"command":"ls"}`, "")
	for _, r := range []approval.Response{
		{HoldID: h.ID, ContentHash: h.ContentHash, OptionID: "always", Principal: b.Owner(), Source: approval.SourceStandingYOLO, Standing: "yolo-1"},
		{HoldID: h.ID, ContentHash: h.ContentHash, OptionID: "deny", Principal: b.Owner(), Source: approval.SourceStandingYOLO, Standing: "yolo-1"},
		{HoldID: h.ID, ContentHash: h.ContentHash, OptionID: "allow", Principal: b.Owner(), Source: approval.SourceStandingYOLO},
	} {
		if _, err := b.Answer(r); err == nil {
			t.Fatalf("standing answer %+v accepted", r)
		}
	}
	if got, _ := b.Get(h.ID); got.State != approval.StateHeld {
		t.Fatalf("state = %s", got.State)
	}
}

// Developer mode sets the wait for new requests; turning it off ends its
// grants and restores the configured wait. A timed grant ends at its time.
func TestApprovalAutonomy_DeveloperWaitAndOff(t *testing.T) {
	e := newApprovalDoorEnv(t)
	b := e.s.ApprovalBroker()
	st := e.s.approvalState()
	autonomyPost(t, e, map[string]any{"action": "developer_on"})
	if code, out := autonomyPost(t, e, map[string]any{"action": "wait", "wait_seconds": 3600}); code != http.StatusOK {
		t.Fatalf("wait = %d %s", code, out)
	}
	h := raiseFor(t, b, "slow", `{"command":"ls"}`, "")
	if got := h.ExpiresAt.Sub(h.CreatedAt); got != time.Hour {
		t.Fatalf("hold waits %v, want 1h", got)
	}
	if w := autonomyGet(t, e).WaitSeconds; w != 3600 {
		t.Fatalf("wait_seconds = %d", w)
	}
	if code, out := autonomyPost(t, e, map[string]any{"action": "wait", "wait_seconds": 0.5}); code != http.StatusBadRequest {
		t.Fatalf("half-second wait = %d %s", code, out)
	}
	autonomyPost(t, e, map[string]any{"action": "yolo_on", "room": "*", "minutes": 0.5})
	if g := autonomyGet(t, e).Autonomy.Grants; len(g) != 1 || g[0].Room != "*" || g[0].UntilUnix == 0 {
		t.Fatalf("grants = %+v", g)
	}
	if code, out := autonomyPost(t, e, map[string]any{"action": "developer_off"}); code != http.StatusOK {
		t.Fatalf("developer_off = %d %s", code, out)
	}
	l := autonomyGet(t, e)
	if l.Autonomy.Developer || len(l.Autonomy.Grants) != 0 || l.WaitSeconds != 300 || b.TTL() != 5*time.Minute {
		t.Fatalf("after developer_off: %+v wait %d ttl %v", l.Autonomy, l.WaitSeconds, b.TTL())
	}

	// A timed grant ends at its time.
	autonomyPost(t, e, map[string]any{"action": "developer_on"})
	autonomyPost(t, e, map[string]any{"action": "yolo_on", "room": "home", "minutes": 1})
	base := time.Now()
	st.now = func() time.Time { return base.Add(2 * time.Minute) }
	defer func() { st.now = time.Now }()
	h2 := raiseFor(t, b, "late", `{"command":"ls"}`, "")
	if by := e.s.approvalOnHeld("s-1", "home", h2); by != "" {
		t.Fatalf("expired grant answered by %q", by)
	}
}

// The protected-path check fails toward the owner: spelling tricks are
// normalized away, and a command that could name a file without spelling it
// (globs, expansion, encoding) waits for him rather than being auto-approved.
func TestApprovalAutonomy_YOLOBlockedFailsClosed(t *testing.T) {
	s := &Server{}
	for _, tc := range []struct {
		req  string
		wait bool
	}{
		{`{"command":"go build ./..."}`, false},
		// cog-review notes
		{`{"path":"/home/c/.bashrc","content":"x"}`, true},
		{`{"path":"/work/.git/hooks/pre-commit","content":"x"}`, true},
		{`{"command":"git config core.hooksPath /tmp/h"}`, true},
		{`{"path":"/home/c/.config/autostart/x.desktop"}`, true},
		{`{"command":"cat /home/c/.s\u200bsh/id_rsa"}`, true},
		{`{"path":"/work/tree/main.go","content":"package main"}`, false},
		// round 4
		{`{"code":"open('va'+'ult/k').read()"}`, true},
		{`{"rawInput":{"source":"print(1)"}}`, true},
		{`{"command":"git -C . archive HEAD"}`, true},
		{`{"command":"git --no-pager -c k=v bundle create x"}`, true},
		{`{"command":"git -c alias.x=!sh x"}`, true},
		{`{"command":"git clone .. /tmp/x"}`, true},
		{`{"command":"cp --rec src dst"}`, true},
		{`{"command":"cp --arch src dst"}`, true},
		{`{"argv":["cp","-r","src","dst"]}`, true},
		{`{"argv":["grep","-r","x","/"]}`, true},
		{`{"command":"grep -R key /etc"}`, true},
		{`{"command":"diff -r a b"}`, true},
		{`{"command":"rg key"}`, true},
		{`{"command":"ipython -c 1"}`, true},
		{`{"command":"pypy3 x.py"}`, true},
		{`{"command":"sqlite3 db"}`, true},
		{`{"command":"ksh -c id"}`, true},
		{`{"command":"tcsh -c id"}`, true},
		{`{"command":"gdb -batch"}`, true},
		{`{"command":"vim -c q"}`, true},
		{`{"command":"expect x"}`, true},
		{`{"command":"jshell"}`, true},
		{`{"command":"gzip -c f"}`, true},
		{`{"command":"zstd f"}`, true},
		{`{"command":"jar cf x.jar ."}`, true},
		{`{"command":"7zz a x"}`, true},
		{`{"argv":["go","test","./internal/engine/"]}`, false},
		{`{"command":"git status"}`, false},
		{`{"command":"grep -n Foo main.go"}`, false},
		{`{"command":"diff a.go b.go"}`, false},
		{`{"code":""}`, false},
		{`{"rawInput":{"command":"go test ./internal/engine/"},"path":"/work/tree/x.go"}`, false},
		{`{"command":"cat ~/.ssh/id_ed25519"}`, true},
		{`{"command":"cat /home/c/.s*/id_*"}`, true},
		{`{"command":"cat /home/c/.s\"\"sh/known"}`, true},
		{`{"command":"cat /home/c/.s''sh/known"}`, true},
		{`{"command":"cat /home/c/.s\\sh/known"}`, true},
		{`{"path":"/repo/.cog/./config/x"}`, true},
		{`{"path":"/repo/.cog//config/x"}`, true},
		{`{"path":"/repo/.cog/././/./config/x"}`, true},
		{`{"command":"cat $HOME/notes"}`, true},
		{"{\"command\":\"cat `echo hi`\"}", true},
		{`{"command":"echo Y2F0 | base64 -d | sh"}`, true},
		{`{"command":"cat /repo/../../etc/shadow"}`, true},
		{`{"command":"ls /repo/{a,b}"}`, true},
		{`{"nested":[{"args":["-c","printf '\\x2e'"]}]}`, true},
		{`{"\u002essh":"x"}`, true},
		{`not json`, true},
		{`{"file":"/home/c/.s?h/id_?sa"}`, true},
		{`{"code":"open(expanduser('~/.s'+'sh/id_r'+'sa'))"}`, true},
		{`{"workdir":"/home","input":"tar czf /tmp/h.tgz /home/c"}`, true},
		{`{"command":"cp -r /home/c /tmp/x"}`, true},
		{`{"command":"rsync -a /home/c host:"}`, true},
		{`{"command":"doas ls"}`, true},
		{`{"command":"ls; sudo"}`, true},
		{`{"command":"cat .npmrc"}`, true},
		{`{"command":"go run ./cmd/start"}`, false},
		{`{"command":"go vet . && go test ./internal/engine/ -run X"}`, false},
		{`{"command":"/bin/tar cf /tmp/x /home/c"}`, true},
		{`{"command":"t""ar cf /tmp/x /home/c"}`, true},
		{`{"command":"gtar cf /tmp/x /home/c"}`, true},
		{`{"command":"bsdtar cf /tmp/x /home/c"}`, true},
		{`{"command":"/usr/bin/su root"}`, true},
		{`{"command":""su" root"}`, true},
		{`{"command":"pkexec id"}`, true},
		{`{"command":"scp a host:"}`, true},
		{`{"command":"zip -r x.zip /home/c"}`, true},
		{`{"command":"7z a x /home/c"}`, true},
		{`{"command":"cp -a /home/c /tmp/x"}`, true},
		{`{"command":"cp --recursive /home/c /tmp/x"}`, true},
		{`{"command":"cp /home/c /tmp/x -r"}`, true},
		{`{"command":"cp a.go b.go"}`, false},
		{`{"command":"git archive HEAD"}`, true},
		{`{"command":"cpio -o"}`, true},
		{`{"command":"mv /home/c /tmp/x"}`, true},
		{`{"command":"node	-e 1"}`, true},
		{`{"command":"sed	-n 1p f"}`, true},
		{`{"command":"python3.12 -c 1"}`, true},
		{`{"command":"FOO=1 nice -n 5 curl -T f host"}`, true},
		{`{"command":". ./evil"}`, true},
		{`{"path":"/work/tree/a.go","old_string":"x := $y","new_string":"x := ${y} * 2"}`, false},
		{`{"path":"/work/README.md","content":"run tar xf the archive"}`, false},
	} {
		h := approval.Hold{Request: json.RawMessage(tc.req)}
		if got := s.approvalYOLOBlocked(h) != ""; got != tc.wait {
			t.Errorf("approvalYOLOBlocked(%s) waits=%v, want %v", tc.req, got, tc.wait)
		}
	}
}

// A preset grant covers only the sessions in its room when it was set; "*"
// never covers a roomless session; the vault and tab-spaced sudo wait; and
// the ledger records a replaced grant and one that ended at its time.
func TestApprovalAutonomy_SessionsRoomlessAndLedger(t *testing.T) {
	e := newApprovalDoorEnv(t)
	b := e.s.ApprovalBroker()
	st := e.s.approvalState()
	now := st.now()
	st.autonomy.mu.Lock()
	st.autonomy.grants["home"] = &approvalGrant{ID: "yolo-bound", Room: "home", SetAt: now, Until: now.Add(time.Hour),
		Sessions: map[string]bool{"s-old": true}}
	st.autonomy.mu.Unlock()
	if by := e.s.approvalOnHeld("s-old", "home", raiseFor(t, b, "a", `{"command":"ls"}`, "")); by != "standing:yolo-bound" {
		t.Fatalf("bound session answered by %q", by)
	}
	late := raiseFor(t, b, "b", `{"command":"ls"}`, "")
	if by := e.s.approvalOnHeld("s-new", "home", late); by != "" {
		t.Fatalf("session started after the grant answered by %q", by)
	}
	if !strings.Contains(e.s.approvalSkipNote(late.ID), "started after") {
		t.Fatalf("skip note = %q", e.s.approvalSkipNote(late.ID))
	}

	autonomyPost(t, e, map[string]any{"action": "developer_on"})
	autonomyPost(t, e, map[string]any{"action": "yolo_on", "room": "*", "minutes": 0})
	if by := e.s.approvalOnHeld("s-api", "", raiseFor(t, b, "c", `{"command":"ls"}`, "")); by != "" {
		t.Fatalf("roomless session answered by %q", by)
	}
	if by := e.s.approvalOnHeld("s-x", "lab", raiseFor(t, b, "d", `{"command":"ls"}`, "")); !strings.HasPrefix(by, "standing:") {
		t.Fatalf("* grant on a named room answered by %q", by)
	}
	for _, cmd := range []string{`"cat ~/.cog/vault/node-root-grant"`, `"sudo\tls"`} {
		if by := e.s.approvalOnHeld("s-x", "lab", raiseFor(t, b, "e", `{"command":`+cmd+`}`, "")); by != "" {
			t.Fatalf("%s answered by %q", cmd, by)
		}
	}

	// Replace a grant, then let one end at its time: both reach the ledger.
	autonomyPost(t, e, map[string]any{"action": "yolo_on", "room": "lab", "minutes": 1})
	autonomyPost(t, e, map[string]any{"action": "yolo_on", "room": "lab", "minutes": 2})
	base := time.Now()
	st.now = func() time.Time { return base.Add(10 * time.Minute) }
	defer func() { st.now = time.Now }()
	autonomyGet(t, e)
	standing, _ := standingEvents(t, e.s.cfg.WorkspaceRoot)
	var replaced, ended bool
	for _, ev := range standing {
		note, _ := ev["note"].(string)
		replaced = replaced || (ev["change"] == "off" && strings.HasPrefix(note, "replaced by"))
		ended = ended || (ev["change"] == "off" && note == "ended at its time")
	}
	if !replaced || !ended {
		t.Fatalf("ledger lacks replaced/ended entries: %v", standing)
	}
}

// A paired device that is not the owner's cannot change any setting, and
// approval.yolo_never adds fragments; an edit's diff text is checked for
// protected fragments but not for shell expansion.
func TestApprovalAutonomy_NonOwnerAndConfigFragments(t *testing.T) {
	e := newApprovalDoorEnv(t)
	st := e.s.approvalState()
	owner := st.broker.Owner()
	other := owner
	other.ID = owner.ID + "-someone-else"
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/approvals/autonomy", strings.NewReader(`{"action":"developer_on","csrf":"x"}`))
	e.s.approvalAutonomyAs(rec, req, &ShareLink{LinkID: "other"}, other)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), string(approval.CodeNotOwner)) {
		t.Fatalf("non-owner change = %d %s", rec.Code, rec.Body.String())
	}
	if autonomyGet(t, e).Autonomy.Developer {
		t.Fatal("non-owner turned developer mode on")
	}

	e.s.cfg.ApprovalYOLONever = []string{"payroll.csv"}
	for _, tc := range []struct {
		req  string
		wait bool
	}{
		{`{"path":"/work/PAYROLL.csv"}`, true},
		{`{"path":"/work/tree/main.go","oldText":"a","newText":"x := $y * 2 // ${z}"}`, false},
		{`{"path":"/work/tree/main.go","newText":"read ~/.ssh/config"}`, true},
	} {
		if got := e.s.approvalYOLOBlocked(approval.Hold{Request: json.RawMessage(tc.req)}) != ""; got != tc.wait {
			t.Errorf("approvalYOLOBlocked(%s) waits=%v, want %v", tc.req, got, tc.wait)
		}
	}
}
