// stage_key_scope.go — what a share key opens on the native key door
// (/mcp-connector/<key>/..., serve_stage_ui_native_doors.go).
//
// Attribution per link. The key door attributes each caller to the share link
// that admitted it: its link id, its actor, and the scope it was issued for.
// A room key (surface stage/room/<room>/..., Room <room>) reaches that one
// room. A home key (surface stage/home/..., no Room) reaches the rooms its
// actor holds a live room key for (ShareLinkStore.LiveRoomsOf), read live on
// every check, so revoking a room key takes the room out of the home key's
// view at once. A link with neither shape has no scope and is refused at the
// door. Room visibility (stageRoomVisible) and so every tool that takes a room
// (through attach_room, a binding or a room listing) is limited to that scope.
//
// Tools by class. Every tool the stage tool sets can serve is classified in
// stageToolPolicies: read, room-write, run-starting or owner-only, with what
// a share-key caller may do with it. A share-key caller is refused, before the
// tool's handler runs (stageKeyToolGate), any tool that is run-starting,
// owner-only, marked closed, or not classified at all. Two room-write tools
// start a run only for some arguments, and refuse those arguments themselves
// for a share-key caller: post_message (a turn other than "none", `to`, or a
// command line) and attach_room (a `brief`, which posts with a reply turn).
// Callers on the OAuth door and operators carry no key scope and are not
// affected.
package engine

import (
	"context"
	"errors"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stageKeyScope is the scope of the share link that admitted a key-door
// caller. Only the key door builds one (stageKeyScopeOf).
type stageKeyScope struct {
	LinkID string
	Actor  string
	// Room is the Python room id of a room key; "" for a home key.
	Room string
	Home bool
	// homeRooms answers, live, the rooms a home key reaches. nil reaches none.
	homeRooms func() map[string]bool
}

// stageKeyScopeOf derives the scope of l, or ok=false when it has none. links
// is the store l came from; a home key's rooms are read from it on each use.
func stageKeyScopeOf(l *ShareLink, links *ShareLinkStore) (stageKeyScope, bool) {
	if l == nil || l.LinkID == "" || l.Kind != ShareLinkKindShare || !validActorID(l.Actor) {
		return stageKeyScope{}, false
	}
	switch {
	case strings.HasPrefix(l.Surface, stageRoomSurfacePrefix):
		if l.Room == "" || !shareLinkRoomRe.MatchString(l.Room) || !strings.HasPrefix(l.Surface, stageRoomSurfacePrefix+l.Room+"/") {
			return stageKeyScope{}, false
		}
		return stageKeyScope{LinkID: l.LinkID, Actor: l.Actor, Room: l.Room}, true
	case strings.HasPrefix(l.Surface, stageHomeSurfacePrefix) && len(l.Surface) > len(stageHomeSurfacePrefix) && l.Room == "":
		actor := l.Actor
		return stageKeyScope{LinkID: l.LinkID, Actor: actor, Home: true, homeRooms: func() map[string]bool {
			return links.LiveRoomsOf(actor)
		}}, true
	}
	return stageKeyScope{}, false
}

// reaches reports whether the scope covers the Python room pythonRoom.
func (s *stageKeyScope) reaches(pythonRoom string) bool {
	if s == nil || pythonRoom == "" {
		return false
	}
	if s.Home {
		return s.homeRooms != nil && s.homeRooms()[pythonRoom]
	}
	return s.Room != "" && s.Room == pythonRoom
}

// stageKeyAttribution is the attribution of a key-door caller: its own link,
// never a shared surface name. It is not legacy (no relay mark), it carries no
// OAuth client, and Who names the link's actor, so no owner check passes it.
func stageKeyAttribution(s stageKeyScope) StageAttribution {
	scope := s
	return StageAttribution{
		Who:    s.Actor,
		By:     s.Actor,
		Source: "connector",
		// What a line and a card show: the kind of door and the link's actor.
		// The link's id and scope stay on Key (the seat, the rate bucket and
		// every room check read them), not on room content.
		Origin: map[string]any{"kind": "share-link", "label": s.Actor},
		Key:    &scope,
	}
}

// stageKeyScopeFromContext is the key scope a door recorded, or nil.
func stageKeyScopeFromContext(ctx context.Context) *stageKeyScope {
	if a, ok := stageAttributionFromContext(ctx); ok {
		return a.Key
	}
	return nil
}

// stageToolClass is what a tool does.
type stageToolClass string

const (
	// stageToolRead reads, at most sliding a binding the caller holds.
	stageToolRead stageToolClass = "read"
	// stageToolRoomWrite writes a room (a line, a card, a file, a binding, a
	// room) and starts nothing.
	stageToolRoomWrite stageToolClass = "room-write"
	// stageToolRunStarting starts, resumes, steers or stops a run, a seat
	// turn or a managed session.
	stageToolRunStarting stageToolClass = "run-starting"
	// stageToolOwnerOnly acts on the owner's own keys, sign-ins or outside
	// channels; the handler already admits only an owner OAuth seat.
	stageToolOwnerOnly stageToolClass = "owner-only"
)

// stageKeyAccess is what a share-key caller may do with a tool.
type stageKeyAccess string

const (
	stageKeyOpen   stageKeyAccess = "allowed"
	stageKeyArgs   stageKeyAccess = "allowed; run-starting arguments refused by the tool"
	stageKeyClosed stageKeyAccess = "refused"
)

type stageToolPolicy struct {
	class stageToolClass
	key   stageKeyAccess
	why   string // for the table and the refusal
}

// stageToolPolicies classifies every tool a stage tool set may serve
// (stageToolNames, plus open_desktop on the stage-app set). A tool not listed
// here is refused to every share-key caller; TestStageToolPolicies_Complete
// fails when one is registered without being classified.
var stageToolPolicies = map[string]stageToolPolicy{
	"memory_search":    {stageToolRead, stageKeyOpen, "searches node memory"},
	"read_cogdoc":      {stageToolRead, stageKeyOpen, "reads one document; owner-only documents stay owner-only"},
	"research_search":  {stageToolRead, stageKeyOpen, "searches research notes"},
	"observatory_read": {stageToolRead, stageKeyOpen, "reads activity of the rooms the caller sees"},
	"post_message":     {stageToolRoomWrite, stageKeyArgs, `writes a line; turn "reply", to and command lines wake an agent or a seat`},
	"await_run":        {stageToolRead, stageKeyOpen, "waits on a run's state"},
	"delegate_task":    {stageToolRunStarting, stageKeyClosed, "starts a background worker run"},
	"list_runs":        {stageToolRead, stageKeyOpen, "lists a room's worker runs"},
	"read_work_brief":  {stageToolRead, stageKeyOpen, "reads a worker run's task and report"},
	"stop_work":        {stageToolRunStarting, stageKeyClosed, "stops a worker run"},
	"attach_room":      {stageToolRoomWrite, stageKeyArgs, "mints a binding; a brief posts with a reply turn"},
	"stage_sync":       {stageToolRead, stageKeyOpen, "reads a room since a cursor (slides the binding)"},
	"fetch_message":    {stageToolRead, stageKeyOpen, "reads one line"},
	"room_events":      {stageToolRead, stageKeyOpen, "reads a room's events"},
	"read_presence":    {stageToolRead, stageKeyOpen, "reads a room's members and seats"},
	"list_rooms":       {stageToolRead, stageKeyOpen, "lists the rooms the caller sees"},
	"create_room":      {stageToolRoomWrite, stageKeyClosed, "makes a new room, outside any key's scope"},
	"list_pending":     {stageToolRead, stageKeyOpen, "lists approvals; empty for every caller but the owner's Stage page"},
	"read_board":       {stageToolRead, stageKeyOpen, "reads a room's board"},
	"write_board":      {stageToolRoomWrite, stageKeyOpen, "writes one board entry"},
	"list_files":       {stageToolRead, stageKeyOpen, "lists a room's files"},
	"fetch_attachment": {stageToolRead, stageKeyOpen, "reads one file"},
	"upload_file":      {stageToolRoomWrite, stageKeyOpen, "adds one file and its line"},
	"review_sign_ins":  {stageToolOwnerOnly, stageKeyClosed, "answers pending sign-ins"},
	"irc_sync":         {stageToolOwnerOnly, stageKeyClosed, "reads the IRC bridge for a configured OAuth seat"},
	"irc_send":         {stageToolOwnerOnly, stageKeyClosed, "sends on the IRC bridge for a configured OAuth seat"},
	"revoke_keys":      {stageToolOwnerOnly, stageKeyClosed, "revokes share keys"},
	stageAppTool:       {stageToolRead, stageKeyOpen, "shows the configured page (stage-app set only, never the key door's)"},
}

// stageKeyToolRefusal is the refusal a share-key caller gets for tool, or ""
// when the tool may run (its handler may still refuse some arguments).
func stageKeyToolRefusal(tool string) string {
	p, ok := stageToolPolicies[tool]
	switch {
	case !ok:
		return tool + " is not available on a share-key connector; nothing was done"
	case p.key != stageKeyClosed:
		return ""
	case p.class == stageToolRunStarting:
		return tool + " is not available on a share-key connector: it starts or steers a run, which only the owner's " +
			"signed-in connector (the /mcp door) may do; nothing was started"
	default:
		return tool + " is not available on a share-key connector: only the owner's signed-in connector (the /mcp door) " +
			"may use it; nothing was done"
	}
}

// stageKeyTurnRefusal is post_message's refusal of a reply turn for a
// share-key caller.
const stageKeyTurnRefusal = `turn "reply" is not available on a share-key connector: a reply turn runs the room's agent, ` +
	`which only the owner's signed-in connector (the /mcp door) may start; post with turn="none" to leave a line. Nothing was recorded`

const stageKeyToRefusal = "to is not available on a share-key connector: waking a seat is for the owner's signed-in connector (the /mcp door). Nothing was recorded"

const stageKeyCommandRefusal = "a line starting with / or ! is a command; commands are not available on a share-key connector. Nothing was recorded"

const stageKeyBriefRefusal = "brief is not available on a share-key connector: it posts with a reply turn, which only the owner's " +
	"signed-in connector (the /mcp door) may start; attach without a brief. Nothing was attached"

// stageKeyToolGate is the receiving middleware of every scoped MCP server: a
// tools/call from a share-key caller for a tool stageKeyToolRefusal refuses
// answers with an error result, and the tool's handler never runs. Any other
// method, and any caller with no key scope, passes unchanged.
func stageKeyToolGate(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method != "tools/call" || stageKeyScopeFromContext(ctx) == nil {
			return next(ctx, method, req)
		}
		name := ""
		if r, ok := req.(*mcp.CallToolRequest); ok && r.Params != nil {
			name = r.Params.Name
		}
		if msg := stageKeyToolRefusal(name); msg != "" {
			var res mcp.CallToolResult
			res.SetError(errors.New(msg))
			return &res, nil
		}
		return next(ctx, method, req)
	}
}
