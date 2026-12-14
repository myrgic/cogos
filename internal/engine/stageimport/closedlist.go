package stageimport

import (
	"fmt"
	"path"
	"sort"
)

// Disposition is one closed-list treatment (amendment §5.6).
type Disposition string

const (
	Import Disposition = "IMPORT"  // into a kernel store
	ByHash Disposition = "BY-HASH" // into the share-link store, by hash only
	Verify Disposition = "VERIFY"  // already in the kernel; checked, not written
	Carry  Disposition = "CARRY"   // stays in the stopped STATE; not served
	Secret Disposition = "SECRET"  // never read by the importer
)

// EntryRule names one STATE top-level entry, or a glob of them, and its
// disposition. Phase is the importer phase that reads it ("" = none).
type EntryRule struct {
	Pattern     string
	Disposition Disposition
	Phase       string
}

// ClosedList is §5.6's table, row for row. Globs use path.Match.
var ClosedList = []EntryRule{
	{"rooms.json", Import, "rooms"},
	{"uploads", Import, "files"},
	{"artifacts", Import, "files"},
	{"canvases", Import, "files"},
	{"decks", Import, "files"},
	{"layouts", Import, "files"},
	{"surface", Import, "files"},
	{"briefs", Import, "files"},
	{"job-results", Import, "files"},
	{"said", Import, "files"},
	{"shots", Import, "files"},
	{"oracles-versions", Import, "files"},
	{"oracles-pins.json", Import, "side"},
	{"approval_holds.json", Import, "side"},
	{"approvals.jsonl", Import, "side"},
	{"mcp_events.json", Import, "side"},
	{"connector-bindings.json", Import, "bindings"},
	{"guest-connectors.json", ByHash, "links"},
	{"connector-enroll.json", Import, "side"},
	{"devices.json", Verify, "links"}, // trusted: VERIFY; single-use records: IMPORT (side)
	{"people.json", Import, "side"},   // home keys BY-HASH, VERIFY (already mirrored)
	{"keys-sync.json", Verify, ""},
	{"secret-reveals.json", Import, "side"},
	{"kernel-session-classes.json", Import, "side"},
	{"kanban-cursors.json", Carry, ""},
	{"worker-wakes.json", Carry, ""},
	{"repo-board-state.json", Carry, ""},
	{"heartbeats.json", Carry, ""},
	{"settings.json", Carry, ""},
	{"collab-dismissed.json", Carry, ""},
	{"acp-commands.json", Carry, ""},
	{"field-827c85.json", Carry, ""},
	{"front-door", Import, "side"},
	{"front-door-published.json", Import, "side"},
	{"url", Import, "side"},
	{"front-door-repo", Carry, ""},
	{"key", Secret, ""},
	{"home-key", Secret, ""},
	{"gateway-grant.env", Secret, ""},
	{"token.html", Secret, ""},
	{"stage.env", Secret, ""},
	{"stage.env.*", Secret, ""},
	{"pad-events.jsonl", Carry, ""},
	{"avatar-packs", Carry, ""},
	{"usage-state.json", Carry, ""},
	{"usage-log.jsonl", Carry, ""},
	{"pads-now.json", Carry, ""},
	{"say.json", Carry, ""},
	{"answer.json", Carry, ""},
	{"oracles-pins.json.lock", Carry, ""},
	{"index-lock-reported", Carry, ""},
	{"room-exports", Carry, ""},
	{"recovery", Carry, ""},
	{"backups", Carry, ""},
	{"unit-backup-20261106", Carry, ""},
	{"rooms.json.*", Carry, ""},
	{"rooms-wg4.json", Carry, ""},
	{"people.json.bak-*", Carry, ""},
	{"session-*-model_config.backup-*", Carry, ""},
	{"server.log", Carry, ""},
	{"tunnel.log", Carry, ""},
	{"cutover.log", Carry, ""},
	{"watchdog.log", Carry, ""},
	{"post-restart-verify.log", Carry, ""},
	{"post-restart-verify.out", Carry, ""},
	{"restart-kills.json.delivered.*", Carry, ""},
	{"pre-start.done.*", Carry, ""},
	{"cutover-when-idle.sh", Carry, ""},
	{"post-restart-verify.sh", Carry, ""},
	{"greet.py", Carry, ""},
	{"greet.sh", Carry, ""},
	{"repro_turn.py", Carry, ""},
	{"probe*.py", Carry, ""},
	{"*.png", Carry, ""},
	{"viz.html", Carry, ""},
	{"notes.txt", Carry, ""},
	{"url.bak-20261014-quick-tunnel", Carry, ""},
	{"approvals-test.jsonl", Carry, ""},
	{"deploy-digiel-rollback-branch", Carry, ""},
	{"audit", Carry, ""},
	{"scratch", Carry, ""},
	{"poc-loop", Carry, ""},
	{"jev-end", Carry, ""},
	{"open-loops-seen", Carry, ""},
	{"snap-follow-you", Carry, ""},
	{"skills-prefilter", Carry, ""},
	{"voice-lab", Carry, ""},
	{"claude-seat-cfg", Carry, ""},
}

// FieldTreatment is how one rooms.json room field is imported.
type FieldTreatment string

const (
	FieldByHash FieldTreatment = "BY-HASH"
	FieldMapped FieldTreatment = "IMPORT mapped"
	FieldOpaque FieldTreatment = "IMPORT opaque"
)

// RoomFields is §5.6's 43-field table. Mapped fields without a native kernel
// reader yet (everything but history, board, files, artifacts, archived,
// id, title and owner) are carried byte-exact in the room metadata store's
// legacy bag, like the opaque ones, until their readers land.
var RoomFields = map[string]FieldTreatment{
	"key": FieldByHash, "member_keys": FieldByHash,

	"id": FieldMapped, "title": FieldMapped, "owner": FieldMapped, "members": FieldMapped,
	"history": FieldMapped, "board": FieldMapped, "board_mid": FieldMapped, "files": FieldMapped,
	"artifacts": FieldMapped, "prefs": FieldMapped, "caps": FieldMapped, "views": FieldMapped,
	"views_v": FieldMapped, "feed": FieldMapped, "field": FieldMapped, "digest_mode": FieldMapped,
	"edit_mode": FieldMapped, "yolo_until": FieldMapped, "work_queue": FieldMapped,
	"acp_session": FieldMapped, "past_sessions": FieldMapped, "source_session": FieldMapped,
	"session_host": FieldMapped, "agents": FieldMapped, "agent": FieldMapped, "turns": FieldMapped,
	"kernel_seqs": FieldMapped, "thread_id": FieldMapped, "last_discord_mid": FieldMapped,
	"last_canvas": FieldMapped, "archived": FieldMapped, "archive_tombstone": FieldMapped,
	"updated": FieldMapped,

	"agents_dead": FieldOpaque, "console_recent": FieldOpaque, "ctx_last": FieldOpaque,
	"bubble_used": FieldOpaque, "bubble_note_turns": FieldOpaque, "guest_noted": FieldOpaque,
	"model_applied": FieldOpaque, "rotation_seed": FieldOpaque,
}

// nativeFields are the room fields the importer maps into native kernel
// state; every other field goes to the legacy bag.
var nativeFields = map[string]bool{
	"key": true, "member_keys": true, "id": true, "title": true, "owner": true,
	"history": true, "board": true, "archived": true,
}

// ClosedListResult is the check of a STATE directory's entries against the
// list.
type ClosedListResult struct {
	Matched  map[string]Disposition `json:"matched"`  // present entry -> disposition
	Unnamed  []string               `json:"unnamed"`  // present, named by no rule: refuses the import
	Excluded []string               `json:"excluded"` // absent, named in excluded.json (D7)
	Absent   []string               `json:"absent"`   // exact rules with no entry, not excluded
	// AbsentNeeded are absent exact rules whose disposition the import
	// reads (IMPORT, BY-HASH, VERIFY): refuses the import too.
	AbsentNeeded []string `json:"absent_needed"`
}

// OK reports zero closed-list misses.
func (r ClosedListResult) OK() bool { return len(r.Unnamed) == 0 && len(r.AbsentNeeded) == 0 }

func ruleFor(name string) (EntryRule, bool) {
	for _, r := range ClosedList {
		if r.Pattern == name {
			return r, true
		}
	}
	for _, r := range ClosedList {
		if ok, _ := path.Match(r.Pattern, name); ok {
			return r, true
		}
	}
	return EntryRule{}, false
}

func isGlob(p string) bool {
	for _, c := range p {
		if c == '*' || c == '?' || c == '[' {
			return true
		}
	}
	return false
}

// CheckClosedList judges entries (ls -A of STATE) against the list. excluded
// names the entries the copy left out by design (excluded.json, bucket
// "state"); D7: their absence is expected, not a miss.
func CheckClosedList(entries []string, excluded map[string]bool) ClosedListResult {
	res := ClosedListResult{Matched: map[string]Disposition{}}
	present := map[string]bool{}
	for _, e := range entries {
		present[e] = true
		if r, ok := ruleFor(e); ok {
			res.Matched[e] = r.Disposition
		} else {
			res.Unnamed = append(res.Unnamed, e)
		}
	}
	for _, r := range ClosedList {
		if isGlob(r.Pattern) || present[r.Pattern] {
			continue
		}
		switch {
		// D7, narrowed after review: excluded.json may excuse only an entry
		// no importer phase reads (CARRY, SECRET, or a phase-less VERIFY such
		// as keys-sync.json). An excluded entry the import needs is still a
		// miss, so an over-broad excluded.json cannot silently drop data.
		case excluded[r.Pattern] && r.Phase == "" && r.Disposition != Import && r.Disposition != ByHash:
			res.Excluded = append(res.Excluded, r.Pattern)
		case r.Disposition == Carry || r.Disposition == Secret:
			res.Absent = append(res.Absent, r.Pattern)
		default:
			res.AbsentNeeded = append(res.AbsentNeeded, r.Pattern)
		}
	}
	sort.Strings(res.Unnamed)
	sort.Strings(res.Excluded)
	sort.Strings(res.Absent)
	sort.Strings(res.AbsentNeeded)
	return res
}

// CheckRoomFields refuses a room field the 43-field table does not name.
func CheckRoomFields(rid string, fields []string) error {
	for _, f := range fields {
		if _, ok := RoomFields[f]; !ok {
			return fmt.Errorf("%w: room %s field %q is not on the closed list", ErrClosedList, rid, f)
		}
	}
	return nil
}
