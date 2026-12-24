// serve_stage_board_json.go — a room's whole board, read from the kernel:
// GET /r/{key}/board.json and GET /k/{key}/board.json on the Stage listener's
// kernel seam (RFC draft rfc-stage-into-the-kernel, phase 1: boards).
//
// The Python Stage serves these from stage.py board_json: the room a key
// opens (common.caller_of: the owner's key or a member's own), then
// {"title", "ok": true, "items", "counts"} from its rooms.json cache
// (board.py board_op "list" with no caller, so no "who" on the items). This
// is the same answer built from the kernel's room board instead of the cache.
//
// Where the data comes from.
//   - The key. The share-link store (serve_share_links.go) holds every Stage
//     key by hash once keys_sync.py has imported it. A room key is a live
//     "share" link whose surface is stage/room/<rid>/owner or
//     stage/room/<rid>/member/<pid> and whose Room is <rid>. Anything else
//     gets the Stage's own 404 "not found": an unknown, revoked or removed
//     key, a room id, a device link, and a home key (stage/home/<pid>, which
//     the Stage answers 404 on /r/ and /k/ too). An unknown key counts toward
//     the guard's lockout the way an enforced key miss does; a home key does
//     not (K07).
//   - The room. board_sync.py mirrors each Stage room into the kernel with the
//     Stage room id as the room's alias, so the key's Room names it
//     (RoomBoardStore.BoardByAlias). A held key whose room is not in the
//     kernel answers 503: the kernel cannot give that room's board, and a
//     flip that reaches one has gone early, so it stays loud.
//   - The items. Each live (not archived) item of the folded board, its
//     fields decoded the way board_sync.py decode_item does, with four
//     differences on purpose:
//   - id is the item's stage_id field (the Stage's own b-xxxxxx id), and
//     stage_id itself is not an item field. An item with no stage_id (made
//     in the kernel, not by the Stage) keeps its kernel id.
//   - A field whose value the Stage stores as JSON is loaded back as JSON.
//     stageBoardJSONFields is the list, the same as board_sync.py's
//     JSON_FIELDS. An item written before JSON_FIELDS grew holds some of
//     those (answer, action) as plain strings; they come back as strings,
//     unless the old string itself parses as JSON.
//   - author is the item's stage_author field. The kernel keeps "author"
//     for the writing actor and drops a field of that name on create, so the
//     Stage's author name has to travel as stage_author; an item written
//     without it has no author here.
//   - Order. The cache is a list in insertion order. A kernel item's id is
//     <log short>-<seq> of the entry that created it, and the Stage's ops
//     are written on one log in the order it makes them, so seq order is
//     insertion order. Items sort by seq, then id.
//     A field with concurrent values takes the first, as board_sync.py does.
//   - counts: the tasks section's states, counted as board.py counts() does
//     (a reported card the front has collected is not counted).
//   - title: the room's display name in the kernel, set when board_sync.py
//     created it. A Stage rename does not reach the kernel today, so a
//     renamed room shows its old title here until that is synced.
//
// Parity is on the parsed JSON, not the bytes: Starlette keeps each item's
// keys in insertion order and Go sorts map keys.
//
// When this is right. Registering the routes changes nothing on its own; the
// flip is owning "/r/*/board.json" and "/k/*/board.json" in
// stage_ui.owned_prefixes, then POST /v1/stage-ui/reload. The flip waits for
// all of these, because until then the kernel's board or key store can
// differ from what the Python Stage answers:
//   - STAGE_BOARD_KERNEL=1, with a board_sync.py that sends one item.set
//     per field, a closure on every archive, and the author as stage_author
//     (myrgic/stage-python#67). An earlier board_sync had its multi-field
//     sets and empty archives refused and its author dropped.
//   - Every write to a cache item going through board_op, so the kernel gets
//     it. Some do not today (pending.py, workerstage.py, board_answer.py
//     change items after board_op returns). `stage-cli board check` showing
//     zero diffs for every room is the test.
//   - keys_sync.py has imported the keys, and every remove, rekey and room
//     close revokes in the kernel first (revoke-first), not on the mirror's
//     next pass. This route grants access on the kernel's word, so a key the
//     mirror has not yet revoked would still open the board.
//
// Open hardening (not needed for parity): BoardByAlias trusts whichever
// kernel room carries the alias, and any caller allowed to create rooms can
// claim an alias first; and a share-link store that failed to load at boot is
// empty, so every key would read as a guess. Both are worth closing before
// the kernel is the only Stage.
package engine

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/myrgic/cogos/internal/providers/room"
)

// stageRoomSurfacePrefix is the surface namespace of room keys
// (keys_sync.py: stage/room/<rid>/owner, stage/room/<rid>/member/<pid>).
const stageRoomSurfacePrefix = "stage/room/"

// stageBoardStageIDField is the kernel item field that carries the Stage's
// own item id (board_sync.py STAGE_ID).
const stageBoardStageIDField = "stage_id"

// stageBoardAuthorField carries the Stage item's author name on the kernel
// item. The kernel keeps "author" for itself (the fold skips it on create:
// Item.Author is the writing actor), so the Stage's own author ("cog", a
// worker's name) travels under this name and comes back as "author".
const stageBoardAuthorField = "stage_author"

// stageBoardJSONFields are the Stage item fields whose values are not
// strings. board_sync.py encodes every non-string value as JSON text, so these
// are loaded back as JSON. board_sync.py's JSON_FIELDS holds the same names;
// change both together. The first group is its older list; the second is the
// rest of the Stage's non-string item fields (board.py: unread,
// collected, acked_at; pending.py: parked, answer, relay, action_done;
// board_answer.py: answered_to; board.py add: truncated; pending.py: action;
// workerstage.py: reported). A list by name drifts as the Stage adds fields:
// the lasting fix is one list both sides read, or a type marker on each
// encoded value (board_sync.py). "report" is left a string: workers send
// text, and a field that is sometimes text cannot be decoded by name.
var stageBoardJSONFields = map[string]bool{
	"ts": true, "created": true, "turn": true, "set_turn": true, "dispatched": true,
	"options": true, "by": true, "set_by": true, "sparse": true, "pending": true,
	"hold": true, "origin": true, "notes": true, "args": true,

	"unread": true, "collected": true, "acked_at": true, "parked": true,
	"truncated": true, "action_done": true, "answer": true, "answered_to": true,
	"relay": true, "action": true, "reported": true,

	"stamp": true, // the kernel's own (stage_callsigns.go); board_sync.py has no such field
}

// stageBoardTaskStates are board.py STATES["tasks"], in its order.
var stageBoardTaskStates = []string{
	"queued", "running", "done", "blocked", "reported", "processed", "waiting", "stalled", "killed",
}

// registerStageBoardJSONRoutes adds the board reads to the Stage listener's
// own mux. Called once from the server's wiring, before the listener serves.
func (s *Server) registerStageBoardJSONRoutes() {
	h := http.HandlerFunc(s.serveStageBoardJSON)
	for _, class := range []string{"r", "k"} {
		s.RegisterStageUIRoute("GET /"+class+"/{key}/board.json", s.stageRoomKeyRoute, h)
	}
}

// stageRoomKeyLink returns the live room key link for key, or ok=false. home
// is true when key is a live home key (refused, but not a guess).
func (s *Server) stageRoomKeyLink(key string) (l *ShareLink, home, ok bool) {
	if s.shareLinks == nil || key == "" {
		return nil, false, false
	}
	l, found := s.shareLinks.Resolve(key)
	if !found || l.Kind != ShareLinkKindShare {
		return nil, false, false
	}
	if strings.HasPrefix(l.Surface, stageHomeSurfacePrefix) {
		return nil, true, false
	}
	if l.Room == "" || !strings.HasPrefix(l.Surface, stageRoomSurfacePrefix+l.Room+"/") {
		return nil, false, false
	}
	return l, false, true
}

// stageRoomKeyRoute is the authorizer for a kernel Stage route keyed by a
// room key in {key}: the key must open a room, as common.caller_of requires.
// A refusal is the Stage's own 404.
func (s *Server) stageRoomKeyRoute(w http.ResponseWriter, r *http.Request) bool {
	if _, home, ok := s.stageRoomKeyLink(r.PathValue("key")); !ok {
		if !home {
			s.stageUINoteKeyMiss(r)
		}
		writeStageKeyRefusal(w, false)
		return false
	}
	return true
}

// stageUINoteKeyMiss counts an unknown key toward the guard's lockout, as an
// enforced key miss does (serve_stage_ui.go). A self caller never counts.
func (s *Server) stageUINoteKeyMiss(r *http.Request) {
	info, _ := r.Context().Value(stageReqKey{}).(*stageReqInfo)
	if info == nil || info.self {
		return
	}
	// The guard that served the request: on a stage_ui_listeners entry that
	// is its own guard (whose table is shared with the primary's).
	g := info.guard
	if g == nil {
		s.stageUIMu.Lock()
		g = s.stageUIGuard
		s.stageUIMu.Unlock()
	}
	if g != nil {
		g.noteMiss(info.ip, info.path)
	}
}

// stageBoardJSONBody is the answer, in the Python Stage's key order.
type stageBoardJSONBody struct {
	Title  string           `json:"title"`
	OK     bool             `json:"ok"`
	Items  []map[string]any `json:"items"`
	Counts stageBoardCounts `json:"counts"`
}

// stageBoardCounts is board.py counts() for the tasks section, in STATES
// order.
type stageBoardCounts struct {
	Queued    int `json:"queued"`
	Running   int `json:"running"`
	Done      int `json:"done"`
	Blocked   int `json:"blocked"`
	Reported  int `json:"reported"`
	Processed int `json:"processed"`
	Waiting   int `json:"waiting"`
	Stalled   int `json:"stalled"`
	Killed    int `json:"killed"`
}

func (c *stageBoardCounts) slot(state string) *int {
	switch state {
	case "queued":
		return &c.Queued
	case "running":
		return &c.Running
	case "done":
		return &c.Done
	case "blocked":
		return &c.Blocked
	case "reported":
		return &c.Reported
	case "processed":
		return &c.Processed
	case "waiting":
		return &c.Waiting
	case "stalled":
		return &c.Stalled
	case "killed":
		return &c.Killed
	}
	return nil
}

// serveStageBoardJSON answers GET /{r,k}/{key}/board.json once the authorizer
// has passed.
func (s *Server) serveStageBoardJSON(w http.ResponseWriter, r *http.Request) {
	l, _, ok := s.stageRoomKeyLink(r.PathValue("key"))
	if !ok {
		// The link went away between the authorizer and here.
		writeStageKeyRefusal(w, false)
		return
	}
	if s.roomBoard == nil {
		stageBoardUnavailable(w)
		return
	}
	board, title, ok := s.roomBoard.BoardByAlias(l.Room)
	if !ok {
		stageBoardUnavailable(w)
		return
	}
	body := stageBoardJSONBody{Title: title, OK: true, Items: stageBoardItems(board)}
	for _, it := range body.Items {
		sec, _ := it["section"].(string)
		if sec == "" {
			sec = "tasks"
		}
		state, _ := it["state"].(string)
		if sec != "tasks" {
			continue
		}
		n := body.Counts.slot(state)
		if n == nil {
			continue
		}
		if state == "reported" && stageTruthy(it["collected"]) {
			continue
		}
		*n++
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(body); err != nil {
		http.Error(w, "stage-ui: board encode failed", http.StatusInternalServerError)
		return
	}
	out := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

// stageBoardUnavailable answers for a held key whose room the kernel does not
// have: the board cannot be read here.
func stageBoardUnavailable(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte("board not in the kernel"))
}

// stageBoardItems is the live items of a folded board as the Stage's cache
// holds them, in insertion order.
func stageBoardItems(b *room.Board) []map[string]any {
	type keyed struct {
		seq   uint64
		hasSq bool
		id    string
		item  map[string]any
	}
	var rows []keyed
	if b != nil {
		for _, it := range b.Items {
			if it == nil || it.Archived {
				continue
			}
			seq, hasSq := stageItemSeq(it.ID)
			rows = append(rows, keyed{seq: seq, hasSq: hasSq, id: it.ID, item: stageBoardItem(it)})
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		a, c := rows[i], rows[j]
		if a.hasSq != c.hasSq {
			return a.hasSq
		}
		if a.seq != c.seq {
			return a.seq < c.seq
		}
		return a.id < c.id
	})
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.item)
	}
	return out
}

// stageItemSeq is the seq of a kernel item id (<log short>-<seq>).
func stageItemSeq(id string) (uint64, bool) {
	i := strings.LastIndexByte(id, '-')
	if i < 0 || i == len(id)-1 {
		return 0, false
	}
	n, err := strconv.ParseUint(id[i+1:], 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// stageBoardItem is one kernel item as a Stage cache item (board_sync.py
// decode_item, with the differences in the file header).
func stageBoardItem(it *room.Item) map[string]any {
	out := make(map[string]any, len(it.Fields)+1)
	id := it.ID
	for name, f := range it.Fields {
		if len(f.Values) == 0 {
			continue
		}
		v, keep := stageBoardValue(name, f.Values[0].Value)
		if name == "stamp" {
			shown := stageStampShown(v)
			v, keep = shown, len(shown) > 0
		}
		if name == stageBoardStageIDField {
			if sid, _ := v.(string); keep && sid != "" {
				id = sid
			}
			continue
		}
		if name == stageBoardAuthorField {
			name = "author"
		}
		if keep {
			out[name] = v
		}
	}
	out["id"] = id
	return out
}

// stageBoardValue decodes one stored field value. keep is false for a value
// the Stage would not hold (empty, or null).
func stageBoardValue(name string, v any) (any, bool) {
	switch x := v.(type) {
	case nil:
		return nil, false
	case string:
		if x == "" {
			return nil, false
		}
		if stageBoardJSONFields[name] || (name == "executor" && strings.HasPrefix(x, "[")) {
			dec := json.NewDecoder(strings.NewReader(x))
			dec.UseNumber()
			var out any
			if err := dec.Decode(&out); err != nil || dec.More() {
				return x, true
			}
			if out == nil {
				return nil, false
			}
			return out, true
		}
		return x, true
	default:
		return v, true
	}
}

// stageTruthy is Python truthiness for a decoded JSON value.
func stageTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, err := x.Float64()
		return err != nil || f != 0
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}
