package gateway

import (
	"io"
	"net/http"
)

// RenderCtx is what an inbound adapter needs to render a reply for its caller.
type RenderCtx struct {
	Model        string // the model name the caller asked for
	Degraded     []Degradation
	Receipt      string
	ResponseID   string
	Created      int64
	IncludeUsage bool
}

// StreamRenderer turns core events into wire frames for one caller. It is stateful.
type StreamRenderer interface {
	Frames(ev Event) [][]byte
}

// Inbound is a wire format the kernel serves.
type Inbound interface {
	Format() Format
	Parse(body []byte, h http.Header) (*Request, error)
	Render(r *Reply, req *Request, ctx RenderCtx) any
	Stream(req *Request, ctx RenderCtx) StreamRenderer
	ErrorBody(e *Error) any
}

// Outbound is a provider wire format the kernel calls.
type Outbound interface {
	Format() Format
	Build(req *Request, route Route) (url string, headers map[string]string, body []byte, err error)
	// Events parses the provider's streamed reply into core events.
	Events(r io.Reader, route Route, emit func(Event) error) error
}

// Carries reports whether an inbound format can carry a reasoning part back to its caller.
func Carries(f Format, p Part) bool { return p.Provider == f && len(p.Opaque) > 0 }

// leadingSystem splits instructions and leading system items from the rest.
func leadingSystem(req *Request) ([]string, []Item) {
	var sys []string
	if req.Instructions != "" {
		sys = append(sys, req.Instructions)
	}
	i := 0
	for ; i < len(req.Items) && req.Items[i].Role == RoleSystem; i++ {
		sys = append(sys, joinText(req.Items[i].Parts))
	}
	return sys, req.Items[i:]
}

// Inbounds and Outbounds by format.
var (
	Inbounds  = map[Format]Inbound{FormatAnthropic: anthropicIn{}, FormatChat: chatIn{}, FormatResponses: responsesIn{}}
	Outbounds = map[Format]Outbound{FormatAnthropic: anthropicOut{}, FormatChat: chatOut{}, FormatResponses: responsesOut{}}
)
