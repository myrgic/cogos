package stageimport

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Fixture values only: none of these is a real id or key. The shapes follow
// Python's mint code: "CW-" + token_hex(2).upper(), "gk_" + token_urlsafe(24).
var (
	fakeCW = "CW-0A1B"
	fakeGK = "gk_" + strings.Repeat("Ab3-_x9Z", 4) // 32 base64url characters
)

func TestRawTokenShapes(t *testing.T) {
	for _, c := range []struct {
		in   string
		real int
	}{
		// Mentions that only look alike pass (the real snapshot's shapes:
		// CW- with 7 and with 4 uppercase letters that are not hex).
		{"diff: -CW-ABCDEFG handled here", 0},
		{"grep -E 'CW-WXYZ' bindings.json", 0},
		{"see (CW-QRST) and [CW-HJKL]", 0},
		{"CW-0A1B5 is five digits", 0},
		{"CW-0a1b is lower case", 0},
		{"XCW-0A1B is inside a word", 0},
		{"gk_SECRETvalue is a short word", 0},
		{"gk_" + strings.Repeat("a", 31) + " one short", 0},
		{"gk_" + strings.Repeat("a", 33) + " one long", 0},
		{"xgk_" + strings.Repeat("a", 32) + " inside a token", 0},
		// Real shapes refuse, in free text too.
		{fakeCW, 1},
		{"curl -d binding=" + fakeCW + " http://127.0.0.1:7872/", 1},
		{"(" + fakeCW + ")", 1},
		{"CW-CW-0A1B overlapping text", 1},
		{"@@ -1 +1 @@\n-key = \"" + fakeGK + "\"\n", 1},
		{"Authorization: Bearer " + fakeGK, 1},
		{"two: " + fakeCW + " and " + fakeGK, 2},
	} {
		if got := rawTokenCount([]byte(c.in)); got != c.real {
			t.Errorf("rawTokenCount(%q) = %d, want %d", c.in, got, c.real)
		}
		if containsRawToken(c.in) != (c.real > 0) {
			t.Errorf("containsRawToken(%q) disagrees", c.in)
		}
	}
}

func sideSource(t *testing.T, files map[string]string) *Source {
	t.Helper()
	d := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(d, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return &Source{Dir: d}
}

// The real snapshot's free-text mentions pass; a real-shaped id or key in a
// hunk or a command still refuses.
func TestCheckSideStoresFreeText(t *testing.T) {
	ok := sideSource(t, map[string]string{
		"approval_holds.json": `{"holds":{"ap-000001":{"id":"ap-000001","state":"consumed","hunk":"@@ -3 +3 @@\n-old CW-ABCDEFG\n+new"}}}`,
		"approvals.jsonl":     `{"command":"grep -E \"CW-WXYZ|CW-[0-9A-F]{4}\" bindings.json"}` + "\n",
	})
	if err := CheckSideStores(ok); err != nil {
		t.Fatalf("look-alike mentions refused: %v", err)
	}
	for name, body := range map[string]string{
		"approval_holds.json": `{"holds":{"ap-000001":{"hunk":"@@ -1 +1 @@\n+key = \"` + fakeGK + `\""}}}`,
		"approvals.jsonl":     `{"command":"stage-cli attach ` + fakeCW + `"}` + "\n",
	} {
		err := CheckSideStores(sideSource(t, map[string]string{name: body}))
		if !errors.Is(err, ErrRawKey) {
			t.Fatalf("%s with a real-shaped credential: %v, want raw_key", name, err)
		}
		if strings.Contains(err.Error(), fakeGK) || strings.Contains(err.Error(), fakeCW) {
			t.Fatalf("the error carries the value: %v", err)
		}
	}
}

// A store keyed by a secret cannot leak it through the error's path: map
// keys that are not lowercase schema words print as "*".
func TestCheckSideStoresErrorPathSanitised(t *testing.T) {
	secretKey := "Zq9-Secret-Map-Key-7f3a"
	err := CheckSideStores(sideSource(t, map[string]string{
		"approval_holds.json": `{"holds":{"` + secretKey + `":{"token":"not-a-ref"}}}`,
	}))
	if !errors.Is(err, ErrRawKey) {
		t.Fatalf("raw token field: %v, want raw_key", err)
	}
	if strings.Contains(err.Error(), secretKey) || strings.Contains(err.Error(), "not-a-ref") {
		t.Fatalf("the error carries a map key or value: %v", err)
	}
	if !strings.Contains(err.Error(), "holds.*.token") {
		t.Fatalf("error path %q, want holds.*.token", err)
	}
	err = CheckSideStores(sideSource(t, map[string]string{
		"devices.json": `{"pending":{"pairing":{"pair_token":"not-a-ref"}}}`,
	}))
	if err == nil || !strings.Contains(err.Error(), "pending.pairing.pair_token") {
		t.Fatalf("schema words should stay in the path: %v", err)
	}
}

// RetireLinks revokes only links tagged with the journal's own attempt: after
// A is rolled back and B re-imports the same guest key, retiring A's links
// again leaves B's link alone (#804 low #5).
func TestRetireLinksLeavesAnotherAttemptsLink(t *testing.T) {
	f := newFixture(t)
	k := newKernel(t)
	shift := time.Since(f.snap)
	jdir := t.TempDir()
	jA, jB := filepath.Join(jdir, "a.jsonl"), filepath.Join(jdir, "b.jsonl")
	_, repA := runImport(t, k, f.load(t), jA, "", Options{TimeShift: shift})
	if _, nl, err := Rollback(k, jA, repA.Attempt); err != nil || nl != 1 {
		t.Fatalf("rollback A: links %d err %v", nl, err)
	}
	_, repB := runImport(t, k, f.load(t), jB, "", Options{TimeShift: shift, PriorJournals: []string{jA}})
	guest, ok := k.Links.LiveOnSurface("stage/guest/vroku")
	if !ok || guest.Attempt != repB.Attempt {
		t.Fatalf("B's guest link %+v, want live and tagged %s", guest, repB.Attempt)
	}
	if n, err := RetireLinks(k, jA); err != nil || n != 0 {
		t.Fatalf("RetireLinks(A) = %d %v, want 0", n, err)
	}
	if l, ok := k.Links.LiveOnSurface("stage/guest/vroku"); !ok || l.LinkID != guest.LinkID {
		t.Fatal("RetireLinks for A revoked B's guest link")
	}
	if n := k.Links.LiveByAttempt(repB.Attempt); n != 1 {
		t.Fatalf("LiveByAttempt(B) = %d, want 1", n)
	}
	if n := k.Links.LiveByAttempt(repA.Attempt); n != 0 {
		t.Fatalf("LiveByAttempt(A) = %d, want 0", n)
	}
}

// JournalRoomMap reads the attempt and its rooms from the journal alone.
func TestJournalRoomMap(t *testing.T) {
	f := newFixture(t)
	k := newKernel(t)
	j := filepath.Join(t.TempDir(), "a.jsonl")
	_, rep := runImport(t, k, f.load(t), j, "", Options{TimeShift: time.Since(f.snap)})
	attempt, rooms, err := JournalRoomMap(j)
	if err != nil || attempt != rep.Attempt {
		t.Fatalf("JournalRoomMap: %q %v, want %s", attempt, err, rep.Attempt)
	}
	for rid, kid := range rep.RoomMap {
		if rooms[rid] != kid {
			t.Errorf("room %s: journal %q, report %q", rid, rooms[rid], kid)
		}
	}
	if _, _, err := JournalRoomMap(filepath.Join(t.TempDir(), "missing.jsonl")); err == nil {
		t.Fatal("a missing journal was read")
	}
}
