// stage_relay_wake.go — post_message's `to`: the seats a line is addressed
// to, and the nudge each declared one gets once the line is in the room.
//
// The names are information on the line, never an authority. Who may be woken,
// from which room and how often is the node's declaration
// (.cog/config/relay-wake.hcl, internal/providers/relaywake); with no such
// file a named seat is recorded on the line and nobody is called.
package engine

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/myrgic/cogos/internal/providers/relaywake"
)

// stagePostToMax bounds how many seats one line may name.
const stagePostToMax = 8

// stagePostToDescription is the kernel's own addition to post_message's
// Python description.
const stagePostToDescription = "\n    to=[\"seat\", ...] addresses the line to seats by name (at most 8). The names are the ones this node declares for\n" +
	"    waking: not a person, and not always the origin.actor on that seat's lines. The line stays visible to the whole\n" +
	"    room, and each seat declared for this room gets one nudge holding only the room id and message_id. It never\n" +
	"    wakes Cog: that is turn's job, so use turn=\"none\" with it to reach only the named seats. Name the seat in the\n" +
	"    text too. The output then also has wakes: {seat: state}, where \"" + relaywake.StateNotDeclared + "\" means this node wakes no seat of\n" +
	"    that name, and \"queued\" means the nudge is on its way, not that anyone has read the line."

// StageSeatWaker nudges the named seats about one recorded entry of a room
// (its Python id). It must not block on the calls it makes.
type StageSeatWaker interface {
	Wake(room, entry string, to []string) []relaywake.Decision
}

func stagePostToSchema() *jsonschema.Schema {
	return &jsonschema.Schema{Type: "array", Title: "To", Items: &jsonschema.Schema{Type: "string"},
		Default: json.RawMessage("[]")}
}

// stagePostToArg reads `to`: absent, null or [] is nobody. A list sent as a
// JSON string is read as that list, as FastMCP does for a non-str field. A
// repeated name counts once.
func stagePostToArg(v json.RawMessage) ([]string, error) {
	v = stagePreParse(v)
	if s := strings.TrimSpace(string(v)); s == "" || s == "null" {
		return nil, nil
	}
	var names []*string
	if err := json.Unmarshal(v, &names); err != nil {
		return nil, fmt.Errorf("to: Input should be a valid list of strings")
	}
	var out []string
	seen := map[string]bool{}
	for _, n := range names {
		if n == nil || !relaywake.ValidSeatName(*n) {
			return nil, fmt.Errorf("to: a seat name is lowercase letters, digits and hyphens, starting with a letter")
		}
		if !seen[*n] {
			seen[*n] = true
			out = append(out, *n)
		}
	}
	if len(out) > stagePostToMax {
		return nil, fmt.Errorf("to: at most %d seats", stagePostToMax)
	}
	return out, nil
}

// stagePostAddress puts the named seats on the line's body.
func stagePostAddress(body map[string]any, to []string) {
	if len(to) == 0 {
		return
	}
	l := make([]any, len(to))
	for i, n := range to {
		l[i] = n
	}
	body["to"] = l
}

// stagePostWake nudges the named seats and returns the result's extra field:
// none when nobody was named, so such a call answers exactly as before.
func stagePostWake(w StageSeatWaker, room, mid string, to []string) pyObj {
	if len(to) == 0 {
		return nil
	}
	states := pyObj{}
	if w == nil {
		for _, n := range to {
			states = append(states, pyKV{n, relaywake.StateOff})
		}
	} else {
		for _, d := range w.Wake(room, mid, to) {
			states = append(states, pyKV{d.Seat, d.State})
		}
	}
	return pyObj{{"wakes", states}}
}

// stageSeatWaker returns the server's one waker. It reads nothing until a
// line names a seat.
func (s *Server) stageSeatWaker() StageSeatWaker {
	s.relayWakeOnce.Do(func() {
		s.relayWaker = relaywake.New(s.cfg.WorkspaceRoot, func(eventType string, data map[string]any) error {
			return s.process.EmitEvent(eventType, data, "relay-wake")
		})
	})
	return s.relayWaker
}
