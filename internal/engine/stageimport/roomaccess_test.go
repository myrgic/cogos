package stageimport

import (
	"encoding/json"
	"testing"

	"github.com/myrgic/cogos/internal/engine"
)

// RoomAccess reads a room's visibility the way _attachable does: archived,
// bool(prefs["private"]), prefs["created_by"]; unreadable prefs stay hidden.
func TestRoomAccess_FromPythonPrefs(t *testing.T) {
	raw := func(s string) map[string]json.RawMessage {
		return map[string]json.RawMessage{"prefs": json.RawMessage(s)}
	}
	src := &Source{Rooms: []*Room{
		{ID: "open01", Raw: map[string]json.RawMessage{}},
		{ID: "nullp1", Raw: raw(`null`)},
		{ID: "priv01", Raw: raw(`{"private": true}`)},
		{ID: "priv02", Raw: raw(`{"private": 1, "created_by": "claude-web"}`)},
		{ID: "notp01", Raw: raw(`{"private": 0, "created_by": 5}`)},
		{ID: "arch01", Archived: true, Raw: raw(`{}`)},
		{ID: "bad001", Raw: raw(`[1]`)},
		{ID: "unmapd", Raw: raw(`{"private": true}`)},
	}}
	mapped := map[string]string{}
	for _, r := range src.Rooms[:7] {
		mapped[r.ID] = "k-" + r.ID
	}
	got := RoomAccess(src, mapped)
	want := map[string]engine.StageRoomAccess{
		"open01": {}, "nullp1": {}, "priv01": {Private: true}, "priv02": {Private: true, CreatedBy: "claude-web"},
		"notp01": {}, "arch01": {Archived: true}, "bad001": {Private: true},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d records, want %d: %+v", len(got), len(want), got)
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s = %+v, want %+v", id, got[id], w)
		}
	}
}
