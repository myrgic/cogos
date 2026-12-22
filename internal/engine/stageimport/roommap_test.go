package stageimport

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/engine"
)

// newStageServer builds (not serves) a kernel Server on k's root, the way
// the cutover's operator step will, and attaches its room map to k. HOME is
// a fresh temp dir: NewProcess mints a node identity under $HOME/.cog.
func newStageServer(t *testing.T, k *Kernel) *engine.Server {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	for _, d := range []string{".cog/config", ".cog/mem/semantic", "projects/cog_lab_package/identities"} {
		if err := os.MkdirAll(filepath.Join(k.Root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(k.Root, ".cog/config/identity.yaml"),
		"default_identity: test\nidentity_directory: projects/cog_lab_package/identities\n")
	writeFile(t, filepath.Join(k.Root, "projects/cog_lab_package/identities/identity_test.md"), "# Test\nRole: tester\n")
	cfg := &engine.Config{WorkspaceRoot: k.Root, CogDir: filepath.Join(k.Root, ".cog"), Port: 0,
		ConsolidationInterval: 99999, HeartbeatInterval: 99999, SalienceDaysWindow: 90,
		ToolCallValidationEnabled: true, WriteRouteGrantAuthDisabled: true,
		AllowedHosts: []string{"example.com"}} // httptest.NewRequest's Host; the kernel's Host allowlist refuses unlisted names
	nuc := &engine.Nucleus{Name: "Test", Role: "tester", Card: "# Test\n", WorkspaceRoot: k.Root, LoadedAt: time.Now()}
	srv := engine.NewServer(cfg, nuc, engine.NewProcess(cfg, nuc))
	if err := k.AttachServer(srv); err != nil {
		t.Fatalf("AttachServer: %v", err)
	}
	return srv
}

// Dot's map-retire-through-retry case, end to end through #794's API on the
// server's own instance (Server.StageRoomMap): attempt A imports, passes G2,
// publishes its map; the Stage resolves A's rooms. A is rolled back, which
// retires A's map first, so the Stage is empty again. Attempt B then
// imports, passes G2 and publishes its own map cleanly; the Stage resolves
// B's rooms, never A's, and A can never write a map again. A restart (a
// fresh Server on the same root) replays to B's map.
func TestRoomMapRetireThroughRetry(t *testing.T) {
	f := newFixture(t)
	k := newKernel(t)
	srv := newStageServer(t, k)
	m := srv.StageRoomMap()
	if k.RoomMap != m {
		t.Fatal("the kernel did not take the server's own room map instance")
	}
	shift := time.Since(f.snap)
	jdir := t.TempDir()
	jA := filepath.Join(jdir, "attempt-a.jsonl")

	// A map is not written by the import itself, only after G2.
	imA, repA := runImport(t, k, f.load(t), jA, "", Options{TimeShift: shift})
	if m.Written() {
		t.Fatal("the import wrote the room map before G2")
	}
	if err := PublishRoomMap(k, imA, &G2{}); err == nil || m.Written() {
		t.Fatal("PublishRoomMap accepted a failing G2")
	}
	gA, err := imA.Verify()
	if err != nil || !gA.OK() {
		t.Fatalf("attempt A G2: %v %+v", err, gA)
	}
	if err := PublishRoomMap(k, imA, gA); err != nil {
		t.Fatal(err)
	}
	if got := m.CurrentAttempt(); got != repA.Attempt {
		t.Fatalf("current attempt %q, want A %q", got, repA.Attempt)
	}
	if kid, ok := m.Lookup("r1"); !ok || kid != repA.RoomMap["r1"] {
		t.Fatalf("Stage lookup r1 = %q %v, want A's %q", kid, ok, repA.RoomMap["r1"])
	}

	// While A's map is current, B refuses before any write, even with A's
	// bindings out of the way: the map itself is a live unit of A.
	if _, err := k.Bindings.RetireAttempt(repA.Attempt); err != nil {
		t.Fatal(err)
	}
	jB := filepath.Join(jdir, "attempt-b.jsonl")
	_, before, _ := k.LedgerCounts()
	if _, err := NewImporter(k, f.load(t), jB, "", Options{TimeShift: shift}); !errors.Is(err, ErrStaleGlobalUnits) {
		t.Fatalf("attempt B with A's map current = %v, want stale_global_units", err)
	}
	if _, err := os.Stat(jB); !os.IsNotExist(err) {
		t.Fatal("a refused attempt B created its journal")
	}
	if _, after, _ := k.LedgerCounts(); after != before {
		t.Fatalf("a refused attempt B wrote %d ledger events", after-before)
	}

	// Rolling back an attempt that is not current is refused and touches
	// nothing (the map's state machine, through Rollback).
	other := "0123456789ab"
	if _, _, err := Rollback(k, jA, other); !errors.Is(err, engine.ErrStageRoomMapNotCurrent) {
		t.Fatalf("rollback of a non-current attempt = %v, want ErrStageRoomMapNotCurrent", err)
	}
	if !m.Written() {
		t.Fatal("a refused rollback emptied the Stage")
	}

	// Roll A back: its map is retired first, the Stage is empty again.
	if _, nl, err := Rollback(k, jA, repA.Attempt); err != nil || nl != 1 {
		t.Fatalf("rollback A: links %d err %v", nl, err)
	}
	if m.Written() || m.CurrentAttempt() != "" {
		t.Fatalf("after rollback the map is still current (%q)", m.CurrentAttempt())
	}
	if _, ok := m.Lookup("r1"); ok {
		t.Fatal("after rollback the Stage still resolves r1")
	}
	// Rolling A back again is a no-op, not an error.
	if _, _, err := Rollback(k, jA, repA.Attempt); err != nil {
		t.Fatalf("second rollback of A: %v", err)
	}
	// A retired attempt never writes its map again.
	if err := m.Write(repA.Attempt, repA.RoomMap, "test"); !errors.Is(err, engine.ErrStageRoomMapAttemptRetired) {
		t.Fatalf("re-writing A's map = %v, want ErrStageRoomMapAttemptRetired", err)
	}

	// B retries: imports, passes G2, publishes cleanly.
	imB, repB := runImport(t, k, f.load(t), jB, "", Options{TimeShift: shift, PriorJournals: []string{jA}})
	if repB.Attempt == repA.Attempt || repB.RoomMap["r1"] == repA.RoomMap["r1"] {
		t.Fatal("attempt B reused attempt A's id or rooms")
	}
	gB, err := imB.Verify()
	if err != nil || !gB.OK() {
		t.Fatalf("attempt B G2: %v %+v", err, gB)
	}
	if err := PublishRoomMap(k, imB, gB); err != nil {
		t.Fatalf("publish B after A's retire: %v", err)
	}
	if m.CurrentAttempt() != repB.Attempt {
		t.Fatalf("current attempt %q, want B %q", m.CurrentAttempt(), repB.Attempt)
	}
	for rid, kid := range repB.RoomMap {
		if got, ok := m.Lookup(rid); !ok || got != kid {
			t.Errorf("Stage lookup %s = %q %v, want B's %q", rid, got, ok, kid)
		}
		if got, _ := m.Lookup(rid); got == repA.RoomMap[rid] {
			t.Errorf("Stage lookup %s resolves to A's room", rid)
		}
	}
	// A second publish of B is refused by the map, not silently repeated.
	if err := PublishRoomMap(k, imB, gB); !errors.Is(err, engine.ErrStageRoomMapAlreadyWritten) {
		t.Fatalf("second publish of B = %v, want ErrStageRoomMapAlreadyWritten", err)
	}

	// Restart: a fresh Server on the same root replays to B's map.
	k2, err := NewRehearsalKernel(k.Root, testHMACKey)
	if err != nil {
		t.Fatal(err)
	}
	srv2 := newStageServer(t, k2)
	if got := srv2.StageRoomMap().CurrentAttempt(); got != repB.Attempt {
		t.Fatalf("after restart the current map is %q, want B %q", got, repB.Attempt)
	}
	if kid, ok := srv2.StageRoomMap().Lookup("r1"); !ok || kid != repB.RoomMap["r1"] {
		t.Fatalf("after restart r1 = %q %v, want B's %q", kid, ok, repB.RoomMap["r1"])
	}
}

// AttachServer refuses a server on another root: its map would publish this
// attempt's rooms to a Stage that does not hold them.
func TestAttachServerRefusesOtherRoot(t *testing.T) {
	k := newKernel(t)
	other := newKernel(t)
	srv := newStageServer(t, other)
	if err := k.AttachServer(srv); err == nil {
		t.Fatal("AttachServer accepted a server on another root")
	}
	if k.RoomMap != nil {
		t.Fatal("a refused AttachServer set the room map")
	}
	if err := PublishRoomMap(k, nil, nil); !errors.Is(err, ErrNoRoomMap) {
		t.Fatalf("publish with no map = %v, want ErrNoRoomMap", err)
	}
}
