// mcp_stage_presence.go — native read_presence on the scoped "stage" tool
// set: who the bound room's spec names as members, and which connector seats
// hold a binding on it now.
//
// The Python connector had no such tool (docs/rfc-drafts/stage-connector-gap-
// list-2026-12-12.md, `read_members` and `read_presence`), so the arguments
// and result are the kernel's own, in the style of read_board: a str result
// (stageTextResult) holding Python json.dumps text (pyJSON).
//
// Visibility is stage_sync's, exactly: the binding must resolve for the caller
// (ResolveStageBinding), with the same refusal texts byte for byte. A guest
// resolves no room, so a guest reads nothing here.
//
// Members come from the room's signed spec: id, type and role. An agent's id
// is name@node; only the name is shown, and any member id is cut at an "@" the
// same way, so neither a node name nor an address is. Homes, node, class and
// the surface mapping are not shown.
//
// Attached seats come from the connector binding table, the live KB- rows the
// kernel minted for the room (LiveMintedSeats). A seat is shown by the name
// its messages already carry in the room (stageSeatName), never by its client
// id, link id or binding, and once however many bindings it holds. Not shown,
// because the table cannot name them or their binding no longer opens a room:
// an imported CW- id (a bearer id bound to no seat), a guest's row, a client
// that is no longer registered, a seat the room is no longer visible to
// (stageRoomVisible, attach_room's own rule), and a seat whose sign-in was
// revoked or has expired (stageLiveSeats): a share link that is gone, or a
// client with no live OAuth grant left.
//
// last_active_ts is the binding's last use. While the kernel does not record
// uses for the room (writesAdmitted, the fence TouchStageBinding is under) it
// is left out rather than shown stale.
//
// It is a read, as read_board: it does not slide the binding, and writes no
// line, item or ledger event.
package engine

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/room"
)

const stageReadPresenceDescription = "Who is in the bound room: its members, and the connector seats attached to it now. Read-only: it changes\n" +
	"    nothing (it does not even refresh the binding).\n" +
	"    `attached` means only that the seat holds a live binding on this room (one lapses after 24 idle hours). It does\n" +
	"    NOT prove that anyone is watching, or that a message will be read soon. Someone with the room open on the Stage\n" +
	"    page is not listed for that (the page's own connector seat, `stage-web`, is, when it attaches), nor are Cog's\n" +
	"    own turns, or bindings carried over from the old Stage, so an empty list does not prove that nobody is there.\n" +
	"    A seat that may no longer open the room, or whose sign-in was revoked, is left out.\n" +
	"    Output JSON: {room_id, members: [{id, type, role}, ...], attached: [{seat, callsigns?, last_active_ts?}, ...]}.\n" +
	"    `members` are the people and agents the room's own signed record names. `seat` is the connector's name as its\n" +
	"    messages show it (`from`, or `origin.actor`), once however many chats it has here; `callsigns` are this node's\n" +
	"    names for those of its chats that have one. `last_active_ts` is when it\n" +
	"    last attached, synced, posted, wrote the board or awaited a run in this room, in Unix seconds; read-only tools\n" +
	"    such as this one do not count, and it can be up to 5 minutes early after a kernel restart. It is left out when\n" +
	"    the kernel is not recording it."

// StageAttachedSeat is one connector seat holding a live binding on a room.
type StageAttachedSeat struct {
	Name string
	// LastActive is zero when uses of the room's bindings are not recorded.
	LastActive time.Time
	// Sessions are what its bindings were attached with, for their callsigns.
	// They are not shown.
	Sessions []string
}

// StageSeatLister is the optional half of a StageBindingResolver that lists
// the seats attached to a resolved binding's room (stageMappedBindings).
type StageSeatLister interface {
	AttachedStageSeats(b StageBinding) []StageAttachedSeat
}

var _ StageSeatLister = (*stageMappedBindings)(nil)

// AttachedStageSeats implements StageSeatLister, by name.
func (r *stageMappedBindings) AttachedStageSeats(b StageBinding) []StageAttachedSeat {
	acc, known := r.roomMap.Access(b.PythonRoom)
	var live map[string]bool
	if r.liveSeats != nil {
		live = r.liveSeats()
	}
	last, sessions := map[string]time.Time{}, map[string][]string{}
	attachedAs := r.table().LiveMintedSessions(b.PythonRoom)
	for seat, at := range r.table().LiveMintedSeats(b.PythonRoom) {
		name, ok := stageSeatName(seat)
		if !ok || !stageRoomVisible(stageSeatContext(seat), b.PythonRoom, acc, known) || (r.liveSeats != nil && !live[seat]) {
			continue
		}
		if cur, seen := last[name]; !seen || at.After(cur) {
			last[name] = at
		}
		sessions[name] = append(sessions[name], attachedAs[seat]...)
	}
	recorded := r.writesAdmitted(b.PythonRoom)
	out := make([]StageAttachedSeat, 0, len(last))
	for name, at := range last {
		s := StageAttachedSeat{Name: name, Sessions: sessions[name]}
		if recorded {
			s.LastActive = at
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b StageAttachedSeat) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// stageSeatName is the name a seat (stageSeatOf) has in a room: claude-web for
// a key link and for claude.ai's OAuth client, the registered seat's actor id
// for any other client. ok is false for a seat with no such name, a guest's
// included.
func stageSeatName(seat string) (name string, ok bool) {
	if id, isClient := strings.CutPrefix(seat, "client:"); isClient {
		name, ok = stageOAuthSeats[id]
		return name, ok
	}
	if strings.HasPrefix(seat, "link:") || seat == "oauth:"+stageClaudeWeb {
		return stageClaudeWeb, true
	}
	return "", false
}

// stageSeatContext is the attribution the doors give a seat stageSeatName
// names, for stageRoomVisible: the OAuth client's own, or the legacy
// claude-web one for a key link and claude.ai's client.
func stageSeatContext(seat string) context.Context {
	id, isClient := strings.CutPrefix(seat, "client:")
	if !isClient {
		id = stageOAuthClaudeAIClient
	}
	return withStageAttribution(context.Background(), stageOAuthAttribution(stageOAuthPrincipal{Actor: oauthActor, ClientID: id}))
}

// stageLiveSeats is every seat (stageSeatOf) whose sign-in is still live: each
// live share link, and each client with a live OAuth grant whose approving
// device is live too (as stageOAuthDecide checks). It is stageMappedBindings'
// liveSeats in production.
func (s *Server) stageLiveSeats() map[string]bool {
	out := map[string]bool{}
	if s.shareLinks != nil {
		for _, l := range s.shareLinks.Snapshot() {
			out["link:"+l.LinkID] = true
		}
	}
	if s.oauth != nil {
		for _, g := range s.oauth.Snapshot() {
			if p, ok := stageOAuthPrincipalOf(g, s.oauthSettings().PersonalGemini); ok && g.ApproverDeviceLive(s.shareLinks) {
				out[stageSeatOf(withStageAttribution(context.Background(), stageOAuthAttribution(p)))] = true
			}
		}
	}
	return out
}

// registerStagePresenceTools adds read_presence. Called from
// registerStageTools.
func (m *MCPServer) registerStagePresenceTools() {
	addScopedRawTool(m, &mcp.Tool{
		Name:        "read_presence",
		Title:       "Who is in a room",
		Description: stageReadPresenceDescription,
		Annotations: &mcp.ToolAnnotations{Title: "Who is in a room", ReadOnlyHint: true, DestructiveHint: stageBool(false)},
		InputSchema: &jsonschema.Schema{
			Type:       "object",
			Title:      "read_presenceArguments",
			Properties: map[string]*jsonschema.Schema{"binding_id": {Type: "string", Title: "Binding Id"}},
			Required:   []string{"binding_id"},
		},
		OutputSchema: stageTextOutputSchema("read_presence"),
	}, stageRawText(stageReadPresenceArgs, m.stageReadPresenceText))
}

// stageReadPresenceArgs is FastMCP's handling of read_presence(binding_id:
// str); the result is the binding id.
func stageReadPresenceArgs(raw json.RawMessage) (string, error) {
	args, err := stageArgObject(raw)
	if err != nil {
		return "", err
	}
	return stageStrArg(args, "binding_id", nil)
}

// stageReadPresenceText is read_presence's body.
func (m *MCPServer) stageReadPresenceText(ctx context.Context, bindingID string) string {
	w := m.stageReady()
	if w == nil {
		return stageErr(stageNotReady, true)
	}
	seats, ok := w.b.Bindings.(StageSeatLister)
	if !ok {
		return stageErr(stageNotReady, true)
	}
	binding, errText := w.b.Bindings.ResolveStageBinding(ctx, bindingID)
	if errText != "" {
		return stageErr(errText, false)
	}
	// No touch: read_presence is a read (see the file header).
	spec, ok := w.b.Rooms.Spec(binding.RoomID)
	if !ok {
		return stageErr("the room's members cannot be read right now", true)
	}
	attached := []pyObj{}
	list := w.b.callsigns()
	for _, s := range seats.AttachedStageSeats(binding) {
		o := pyObj{{"seat", s.Name}}
		var names []string
		for _, session := range s.Sessions {
			if name := list.name(s.Name, session); name != "" {
				names = append(names, name)
			}
		}
		if len(names) > 0 {
			slices.Sort(names)
			o = append(o, pyKV{"callsigns", names})
		}
		if !s.LastActive.IsZero() {
			o = append(o, pyKV{"last_active_ts", s.LastActive.Unix()})
		}
		attached = append(attached, o)
	}
	return pyJSON(pyObj{{"room_id", binding.PythonRoom}, {"members", stageMemberList(spec)}, {"attached", attached}})
}

// stageMemberList is a spec's members as read_presence shows them, by id.
func stageMemberList(spec *room.Spec) []pyObj {
	ids := make([]string, 0, len(spec.Members))
	for id := range spec.Members {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]pyObj, 0, len(ids))
	for _, id := range ids {
		name, _, _ := strings.Cut(id, "@")
		out = append(out, pyObj{{"id", name}, {"type", spec.Members[id].Type}, {"role", spec.Members[id].Role}})
	}
	return out
}
