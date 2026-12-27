// stage_key_scope.go — what a share key opens on the native key door
// (/mcp-connector/<key>/..., serve_stage_ui_native_doors.go).
//
// Attribution per link. The key door attributes each caller to the share link
// that admitted it: its link id, its actor, and the scope it was issued for.
// A room key (surface stage/room/<room>/..., Room <room>) reaches that one
// room. A home key (surface stage/home/..., no Room) reaches the rooms its
// actor holds a live room key for (ShareLinkStore.LiveRoomsOf), read live on
// every check, so revoking a room key takes the room out of the home key's
// view at once. An IRC seat key (surface stage/irc/<account>) reaches no room:
// it is served the IRC tools only (stageIRCToolNames). A link with none of these shapes has no scope and is refused at the
// door. Room visibility (stageRoomVisible) and so every tool that takes a room
// (through attach_room, a binding or a room listing) is limited to that scope.
//
// Tools by class. Every tool the stage tool sets can serve is classified in
// stageToolPolicies: read, room-write, run-starting or owner-only, with what
// a share-key caller may do with it. A share-key caller is refused, before the
// tool's handler runs (stageKeyToolGate), any tool that is run-starting,
// owner-only, marked closed, or not classified at all, and tools/list does not
// offer it one of those tools. The reads that range over the whole node rather
// than a room (memory_search, research_search, read_cogdoc) are owner-only by
// default: a share key reaches rooms, not the node. Two room-write tools
// start a run only for some arguments, and refuse those arguments themselves
// for a share-key caller: post_message (a turn other than "none", `to`, or a
// command line) and attach_room (a `brief`, which posts with a reply turn).
// Callers on the OAuth door and operators carry no key scope and are not
// affected.
package engine

import (
	"context"
	"errors"
	"slices"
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
	// IRC is the IRC account of an IRC seat key; "" for every other key.
	IRC string
	// homeRooms answers, live, the rooms a home key reaches. nil reaches none.
	homeRooms func() map[string]bool
}

// stageKeyScopeOf derives the scope of l, or ok=false when it has none. links
// is the store l came from; a home key's rooms are read from it on each use.
func stageKeyScopeOf(l *ShareLink, links *ShareLinkStore) (stageKeyScope, bool) {
	if account, ok := stageIRCLinkAccount(l); ok {
		return stageKeyScope{LinkID: l.LinkID, Actor: l.Actor, IRC: account}, true
	}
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
		// What every line, card and file a key writes carries: the kind of
		// door, the link's actor and the link's own id, so two links of the
		// same actor are told apart in the room. The scope stays on Key (the
		// seat, the rate bucket and every room check read it).
		Origin: map[string]any{"kind": stageKeyOriginKind, "label": s.Actor, "link": s.LinkID},
		Key:    &scope,
	}
}

// stageKeyOriginKind is origin.kind on everything a share key writes. Cog's
// catch-up reads it to label such a line as a share link's, never the
// owner's (stageFrontSpeakerLabel).
const stageKeyOriginKind = "share-link"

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
	// channels, or reads across the whole node rather than a room. Only the
	// owner's signed-in connector uses it.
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
	"memory_search":    {stageToolOwnerOnly, stageKeyClosed, "searches the node's memory, not a room"},
	"read_cogdoc":      {stageToolOwnerOnly, stageKeyClosed, "reads a node document, not a room"},
	"research_search":  {stageToolOwnerOnly, stageKeyClosed, "searches the node's research notes, not a room"},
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
	"irc_status":       {stageToolOwnerOnly, stageKeyClosed, "reads the caller's IRC seat"},
	"irc_channels":     {stageToolOwnerOnly, stageKeyClosed, "lists IRC channels for a configured seat"},
	"irc_members":      {stageToolOwnerOnly, stageKeyClosed, "lists an IRC channel's members for a configured seat"},
	"irc_whois":        {stageToolOwnerOnly, stageKeyClosed, "looks up one IRC account for a configured seat"},
	"irc_join":         {stageToolOwnerOnly, stageKeyClosed, "enters or opens an IRC channel as a configured seat"},
	"irc_part":         {stageToolOwnerOnly, stageKeyClosed, "leaves an IRC channel as a configured seat"},
	"irc_topic":        {stageToolOwnerOnly, stageKeyClosed, "sets an IRC channel's topic as a configured seat"},
	"irc_away":         {stageToolOwnerOnly, stageKeyClosed, "sets a configured IRC seat's presence"},
	"irc_sync":         {stageToolOwnerOnly, stageKeyClosed, "reads the IRC bridge for a configured OAuth seat or IRC seat key"},
	"irc_send":         {stageToolOwnerOnly, stageKeyClosed, "sends on the IRC bridge for a configured OAuth seat or IRC seat key"},
	"discord_channels": {stageToolOwnerOnly, stageKeyClosed, "lists the owner's Discord server, for a listed seat"},
	"discord_read":     {stageToolOwnerOnly, stageKeyClosed, "reads the owner's Discord server, for a listed seat"},
	"discord_send":     {stageToolOwnerOnly, stageKeyClosed, "posts on the owner's Discord server, for a listed seat"},
	"repo_list":        {stageToolOwnerOnly, stageKeyClosed, "lists the owner's repositories, for a listed seat"},
	"repo_read":        {stageToolOwnerOnly, stageKeyClosed, "reads the owner's repositories, for a listed seat"},
	"repo_pull":        {stageToolOwnerOnly, stageKeyClosed, "reads the owner's pull requests, for a listed seat"},
	"repo_open_pull":   {stageToolOwnerOnly, stageKeyClosed, "opens a pull request as Cog, for a listed seat"},
	"repo_review":      {stageToolOwnerOnly, stageKeyClosed, "reviews a pull request as Cog, for a listed seat"},
	"append_log":       {stageToolOwnerOnly, stageKeyClosed, "writes a log on the node's ledger, not in a room"},
	"read_log":         {stageToolOwnerOnly, stageKeyClosed, "reads a log on the node's ledger, not a room"},
	"revoke_keys":      {stageToolOwnerOnly, stageKeyClosed, "revokes share keys"},
	"restart_kernel":   {stageToolOwnerOnly, stageKeyClosed, "puts a reviewed kernel build live, for a listed seat"},

	"kernel_restart_status": {stageToolOwnerOnly, stageKeyClosed, "reads what came of a kernel restart, for a listed seat"},
	"record_review":         {stageToolOwnerOnly, stageKeyClosed, "writes the kernel's review ledger, for a grant with the review:record scope"},
	"withdraw_review":       {stageToolOwnerOnly, stageKeyClosed, "withdraws a review record, for a grant with the review:record scope"},
	"list_review_records":   {stageToolOwnerOnly, stageKeyClosed, "reads the kernel's review ledger, for the seats that write it or restart"},

	stageAppTool: {stageToolRead, stageKeyOpen, "shows the configured page (stage-app set only, never the key door's)"},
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

// stageKeyToolGate is the receiving middleware of every scoped MCP server. For
// a share-key caller, a tools/call for a tool stageKeyToolRefusal refuses
// answers with an error result and the tool's handler never runs, and a
// tools/list leaves those tools out, so a key is not offered what it may not
// call. An IRC seat key is the mirror image: only the IRC tools pass. Any other
// method, and any caller with no key scope, passes unchanged.
func stageKeyToolGate(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		scope := stageKeyScopeFromContext(ctx)
		if scope == nil {
			return next(ctx, method, req)
		}
		switch method {
		case "tools/call":
			name := ""
			if r, ok := req.(*mcp.CallToolRequest); ok && r.Params != nil {
				name = r.Params.Name
			}
			if msg := scope.toolRefusal(name); msg != "" {
				var res mcp.CallToolResult
				res.SetError(errors.New(msg))
				return &res, nil
			}
		case "tools/list":
			res, err := next(ctx, method, req)
			if lr, ok := res.(*mcp.ListToolsResult); ok && err == nil {
				lr.Tools = scope.listedTools(lr.Tools)
			}
			return res, err
		}
		return next(ctx, method, req)
	}
}

// toolRefusal is the refusal this key's caller gets for tool, or "".
func (s *stageKeyScope) toolRefusal(tool string) string {
	if s.IRC == "" {
		return stageKeyToolRefusal(tool)
	}
	if slices.Contains(stageIRCToolNames, tool) {
		return ""
	}
	return tool + " is not available on an IRC seat key, which opens the irc_ tools only; nothing was done"
}

// listedTools is tools without the ones this key is refused. It
// returns a new slice and leaves the server's own list untouched.
func (s *stageKeyScope) listedTools(tools []*mcp.Tool) []*mcp.Tool {
	out := make([]*mcp.Tool, 0, len(tools))
	for _, t := range tools {
		if t != nil && s.toolRefusal(t.Name) == "" {
			out = append(out, t)
		}
	}
	return out
}
