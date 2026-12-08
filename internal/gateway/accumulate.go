package gateway

// Accumulator builds a Reply from core events. It serves non-streaming callers and
// records streamed replies for receipts.
type Accumulator struct {
	ID, Model string
	parts     []*Part
	args      map[int]string
	Usage     Usage
	Stop      Stop
	Done      bool
}

func NewAccumulator() *Accumulator {
	return &Accumulator{args: map[int]string{}, Stop: Stop{Reason: StopEnd}}
}

func (a *Accumulator) at(i int) *Part {
	if i < 0 || i >= len(a.parts) {
		return nil
	}
	return a.parts[i]
}

// Push adds one event.
func (a *Accumulator) Push(ev Event) {
	switch ev.Type {
	case EvStart:
		a.ID, a.Model = ev.ID, ev.Model
	case EvPartStart:
		for len(a.parts) <= ev.Index {
			a.parts = append(a.parts, nil)
		}
		p := *ev.Part
		a.parts[ev.Index] = &p
	case EvTextDelta:
		if p := a.at(ev.Index); p != nil {
			p.Text += ev.Text
		}
	case EvToolArgsDelta:
		a.args[ev.Index] += ev.Text
	case EvReasoningDelta:
		if p := a.at(ev.Index); p != nil {
			p.Summary += ev.Text
		}
	case EvPartEnd:
		for len(a.parts) <= ev.Index {
			a.parts = append(a.parts, nil)
		}
		p := *ev.Part
		if p.Type == PartToolCall && (len(p.Input) == 0 || string(p.Input) == "{}") && p.Raw == "" && a.args[ev.Index] != "" {
			p.Input, p.Raw = parseArgs(a.args[ev.Index])
		}
		a.parts[ev.Index] = &p
	case EvUsage:
		applyUsage(&a.Usage, ev.Usage)
	case EvEnd:
		a.Stop = *ev.Stop
		a.Done = true
	}
}

func applyUsage(u *Usage, d *UsageDelta) {
	if d == nil {
		return
	}
	if d.Input != nil {
		u.Input = *d.Input
	}
	if d.Output != nil {
		u.Output = *d.Output
	}
	if d.CacheRead != nil {
		u.CacheRead = *d.CacheRead
	}
	if d.CacheWrite != nil {
		u.CacheWrite = *d.CacheWrite
	}
	if d.Reasoning != nil {
		u.Reasoning = *d.Reasoning
	}
}

// Reply returns the reply built so far.
func (a *Accumulator) Reply() *Reply {
	item := Item{Role: RoleAssistant, Parts: []Part{}}
	for _, p := range a.parts {
		if p != nil {
			item.Parts = append(item.Parts, *p)
		}
	}
	return &Reply{ID: a.ID, Model: a.Model, Items: []Item{item}, Stop: a.Stop, Usage: a.Usage}
}

// ReplyEvents replays a finished reply as core events.
func ReplyEvents(r *Reply) []Event {
	evs := []Event{{Type: EvStart, ID: r.ID, Model: r.Model}}
	for i, p := range r.Parts() {
		p := p
		start := p
		switch p.Type {
		case PartText, PartRefusal:
			start.Text = ""
			evs = append(evs, Event{Type: EvPartStart, Index: i, Part: &start})
			if p.Text != "" {
				evs = append(evs, Event{Type: EvTextDelta, Index: i, Text: p.Text})
			}
		case PartToolCall:
			start.Input = nil
			evs = append(evs, Event{Type: EvPartStart, Index: i, Part: &start}, Event{Type: EvToolArgsDelta, Index: i, Text: argsText(p)})
		case PartReasoning:
			start.Summary = ""
			evs = append(evs, Event{Type: EvPartStart, Index: i, Part: &start})
			if p.Summary != "" {
				evs = append(evs, Event{Type: EvReasoningDelta, Index: i, Text: p.Summary})
			}
		default:
			evs = append(evs, Event{Type: EvPartStart, Index: i, Part: &start})
		}
		evs = append(evs, Event{Type: EvPartEnd, Index: i, Part: &p})
	}
	u := r.Usage
	evs = append(evs, Event{Type: EvUsage, Usage: &UsageDelta{Input: &u.Input, Output: &u.Output, CacheRead: &u.CacheRead, CacheWrite: &u.CacheWrite, Reasoning: &u.Reasoning}})
	st := r.Stop
	return append(evs, Event{Type: EvEnd, Stop: &st})
}
