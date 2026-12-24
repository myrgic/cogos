package engine

// room_board_import_test.go - CreateImportRoom and AppendLines, the two
// importer-only room writes (room_board_import.go).

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func newImportTestStore(t *testing.T) *RoomBoardStore {
	t.Helper()
	f := newRoomStoreFixture(t)
	st := NewRoomBoardStore(t.TempDir())
	st.now = func() time.Time { return batchTestClock }
	if err := st.ConfigureNodeKey(f.certDir); err != nil {
		t.Fatalf("ConfigureNodeKey: %v", err)
	}
	return st
}

// A raised quota admits a line the default genesis refuses; the same alias
// returns the same room; a bad owner or negative quota writes nothing.
func TestCreateImportRoomRaisedQuota(t *testing.T) {
	st := newImportTestStore(t)
	admin := RoomCaller{Admin: true}
	big := strings.Repeat("x", 200<<10) // over the 64 KiB default, under 256 KiB

	def, _, err := st.CreateRoom("d00001", "Default", RoomCaller{Actor: "chaz"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendLine(def, map[string]any{"text": big}, admin); err == nil {
		t.Fatal("default-quota room admitted a 200 KiB line")
	}

	id, created, err := st.CreateImportRoom("3f912b", "Imported", "chaz", 256<<10, admin)
	if err != nil || !created {
		t.Fatalf("CreateImportRoom = %q %v %v", id, created, err)
	}
	spec, ok := st.Spec(id)
	if !ok || spec.Quota.EntryBodyBytes != 256<<10 || spec.Owner != "chaz" {
		t.Fatalf("spec = %+v", spec)
	}
	if _, err := st.AppendLine(id, map[string]any{"text": big}, admin); err != nil {
		t.Fatalf("raised-quota room refused a 200 KiB line: %v", err)
	}
	again, created, err := st.CreateImportRoom("3f912b", "Other title", "chaz", 1<<20, admin)
	if err != nil || created || again != id {
		t.Fatalf("re-run = %q %v %v, want %q false nil", again, created, err, id)
	}
	if n := len(st.Rooms()); n != 2 {
		t.Fatalf("rooms = %d, want 2", n)
	}
	for _, c := range []struct {
		alias, owner string
		q            int64
	}{{"", "chaz", 0}, {"bad001", "", 0}, {"bad002", "no spaces", 0}, {"bad003", "chaz", -1}} {
		if _, _, err := st.CreateImportRoom(c.alias, "x", c.owner, c.q, admin); !errors.Is(err, ErrRoomInvalid) {
			t.Errorf("CreateImportRoom(%+v) err = %v, want ErrRoomInvalid", c, err)
		}
	}
	if n := len(st.Rooms()); n != 2 {
		t.Fatalf("refused creates left rooms behind: %d", n)
	}
}

// AppendLines lands every body in order with its fields intact, chains with
// AppendLine before and after, and stops at the first refused body.
func TestAppendLinesBatch(t *testing.T) {
	st := newImportTestStore(t)
	admin := RoomCaller{Admin: true}
	id, _, err := st.CreateImportRoom("a1b2c3", "Room", "chaz", 0, admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendLine(id, map[string]any{"text": "first"}, admin); err != nil {
		t.Fatal(err)
	}
	bodies := []map[string]any{
		{"text": "one", "stage_id": "h-1", "rev": 7, "by": "cog", "kind": "say", "ts": 1.5},
		{"text": "two", "stage_id": "h-2", "rev": 3}, // non-increasing rev is the body's business
		{"text": "three", "stage_id": "h-3"},
	}
	views, err := st.AppendLines(id, bodies, admin)
	if err != nil || len(views) != 3 {
		t.Fatalf("AppendLines = %d views, %v", len(views), err)
	}
	if _, err := st.AppendLine(id, map[string]any{"text": "after"}, admin); err != nil {
		t.Fatalf("AppendLine after a batch: %v", err)
	}
	lines := st.LineBodies(id)
	want := []string{"first", "one", "two", "three", "after"}
	if len(lines) != len(want) {
		t.Fatalf("lines = %d, want %d", len(lines), len(want))
	}
	for i, w := range want {
		if lines[i].Body["text"] != w || lines[i].Actor != "person:chaz" {
			t.Errorf("line %d = %+v, want text %q by person:chaz", i, lines[i], w)
		}
	}
	if lines[1].Body["stage_id"] != "h-1" || lines[1].Body["by"] != "cog" || lines[1].Body["kind"] != "say" {
		t.Errorf("original fields lost: %+v", lines[1].Body)
	}

	// Validation refusals write nothing.
	for _, bad := range [][]map[string]any{{{"text": "ok"}, {"by": "x"}}, {{"text": "x", "to": []any{"cog"}}}} {
		_, err := st.AppendLines(id, bad, admin)
		var be *RoomBatchError
		if !errors.As(err, &be) {
			t.Fatalf("AppendLines(%v) err = %v, want *RoomBatchError", bad, err)
		}
	}
	if n := len(st.LineBodies(id)); n != 5 {
		t.Fatalf("refused batches wrote: lines = %d", n)
	}
	// An admission refusal mid-batch keeps the prefix and names the index;
	// the next write still chains.
	_, err = st.AppendLines(id, []map[string]any{{"text": "p"}, {"text": strings.Repeat("y", 70<<10)}, {"text": "never"}}, admin)
	var be *RoomBatchError
	if !errors.As(err, &be) || be.Index != 1 {
		t.Fatalf("oversize mid-batch err = %v, want RoomBatchError index 1", err)
	}
	if n := len(st.LineBodies(id)); n != 6 {
		t.Fatalf("lines after partial batch = %d, want 6", n)
	}
	if _, err := st.AppendLines(id, []map[string]any{{"text": "resumed"}}, admin); err != nil {
		t.Fatalf("append after partial batch: %v", err)
	}
	if _, err := st.AppendLines(id, []map[string]any{{"text": "x"}}, RoomCaller{Actor: "stranger"}); !errors.Is(err, ErrRoomNotMember) {
		t.Errorf("stranger err = %v", err)
	}
	if _, err := st.AppendLines("nope", []map[string]any{{"text": "x"}}, admin); !errors.Is(err, ErrRoomNotFound) {
		t.Errorf("missing room err = %v", err)
	}
}
