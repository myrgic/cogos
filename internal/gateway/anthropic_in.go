package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
)

// anthropicIn serves the Anthropic Messages shape (POST /v1/messages).
type anthropicIn struct{}

func (anthropicIn) Format() Format { return FormatAnthropic }

var anthropicCoreKeys = map[string]bool{"model": true, "messages": true, "system": true, "max_tokens": true, "tools": true, "tool_choice": true, "output_config": true, "stop_sequences": true, "temperature": true, "top_p": true, "stream": true}
var anthropicHintKeys = []string{"eager_input_streaming", "defer_loading", "cache_control", "input_examples", "allowed_callers"}

func srcFromAnthropic(s map[string]any) (*Source, error) {
	switch str(s, "type") {
	case "base64":
		return &Source{Kind: "base64", MediaType: str(s, "media_type"), Data: str(s, "data")}, nil
	case "url":
		return &Source{Kind: "url", URL: str(s, "url")}, nil
	case "file":
		return &Source{Kind: "file", FileID: str(s, "file_id")}, nil
	case "text":
		return &Source{Kind: "text", Text: str(s, "data"), MediaType: str(s, "media_type")}, nil
	case "content":
		var b strings.Builder
		switch c := s["content"].(type) {
		case string:
			b.WriteString(c)
		case []any:
			for _, x := range c {
				b.WriteString(str(mapOf(x), "text"))
			}
		}
		return &Source{Kind: "text", Text: b.String()}, nil
	}
	return nil, Errorf(400, "invalid_request", "unsupported source type %q", str(s, "type"))
}

func anthropicBlockParts(b map[string]any) ([]Part, error) {
	var out []Part
	switch str(b, "type") {
	case "text":
		p := Part{Type: PartText, Text: str(b, "text")}
		for _, c := range listOf(b["citations"]) {
			cm := mapOf(c)
			p.Citations = append(p.Citations, Citation{Raw: raw(c), CitedText: str(cm, "cited_text"), URL: str(cm, "url"), Title: str(cm, "document_title")})
		}
		out = append(out, p)
	case "image":
		src, err := srcFromAnthropic(mapOf(b["source"]))
		if err != nil {
			return nil, err
		}
		out = append(out, Part{Type: PartImage, Source: src})
	case "document":
		src, err := srcFromAnthropic(mapOf(b["source"]))
		if err != nil {
			return nil, err
		}
		on, _ := mapOf(b["citations"])["enabled"].(bool)
		out = append(out, Part{Type: PartDocument, Source: src, Title: str(b, "title"), Context: str(b, "context"), CitationsOn: on})
	case "tool_use":
		in := raw(b["input"])
		if b["input"] == nil {
			in = json.RawMessage(`{}`)
		}
		out = append(out, Part{Type: PartToolCall, ID: str(b, "id"), Name: str(b, "name"), Input: normJSON(in)})
	case "tool_result":
		tr := Part{Type: PartToolResult, CallID: str(b, "tool_use_id")}
		tr.IsError, _ = b["is_error"].(bool)
		switch c := b["content"].(type) {
		case string:
			tr.Parts = []Part{{Type: PartText, Text: c}}
		case []any:
			for _, x := range c {
				ps, err := anthropicBlockParts(mapOf(x))
				if err != nil {
					return nil, err
				}
				tr.Parts = append(tr.Parts, ps...)
			}
		}
		out = append(out, tr)
	case "thinking", "redacted_thinking":
		o := map[string]any{}
		for k, v := range b {
			if k != "cache_control" {
				o[k] = v
			}
		}
		out = append(out, Part{Type: PartReasoning, Provider: FormatAnthropic, Opaque: raw(o), Summary: str(b, "thinking")})
	case "search_result":
		var t []string
		for _, c := range listOf(b["content"]) {
			t = append(t, str(mapOf(c), "text"))
		}
		out = append(out, Part{Type: PartText, Text: strings.Join(t, "\n")})
	default:
		out = append(out, Part{Type: PartServerTool, Provider: FormatAnthropic, Kind: str(b, "type"), Opaque: raw(b)})
	}
	if cc := mapOf(b["cache_control"]); cc != nil {
		out = append(out, Part{Type: PartCacheMark, TTL: str(cc, "ttl")})
	}
	return out, nil
}

func anthropicContent(v any) []map[string]any {
	switch c := v.(type) {
	case string:
		return []map[string]any{{"type": "text", "text": c}}
	case []any:
		out := make([]map[string]any, 0, len(c))
		for _, x := range c {
			out = append(out, mapOf(x))
		}
		return out
	}
	return nil
}

func (anthropicIn) Parse(body []byte, h http.Header) (*Request, error) {
	b, err := decode(body)
	if err != nil {
		return nil, Errorf(400, "invalid_request", "body must be a JSON object: %v", err)
	}
	if str(b, "model") == "" {
		return nil, Errorf(400, "invalid_request", "model is required")
	}
	msgs, ok := b["messages"].([]any)
	if !ok {
		return nil, Errorf(400, "invalid_request", "messages must be an array")
	}
	req := &Request{Model: str(b, "model"), Meta: Meta{Inbound: FormatAnthropic}}
	pt := map[string]json.RawMessage{}
	switch s := b["system"].(type) {
	case string:
		req.Instructions = s
	case []any:
		var t []string
		for _, x := range s {
			xm := mapOf(x)
			t = append(t, str(xm, "text"))
			if cc := xm["cache_control"]; cc != nil {
				pt["__system_cache_control"] = raw(cc)
			}
		}
		req.Instructions = strings.Join(t, "\n\n")
	}
	for _, m := range msgs {
		mm := mapOf(m)
		blocks := anthropicContent(mm["content"])
		role := str(mm, "role")
		parts := func(bs []map[string]any) ([]Part, error) {
			var out []Part
			for _, x := range bs {
				ps, err := anthropicBlockParts(x)
				if err != nil {
					return nil, err
				}
				out = append(out, ps...)
			}
			return out, nil
		}
		switch role {
		case "system":
			ps, err := parts(blocks)
			if err != nil {
				return nil, err
			}
			req.Items = append(req.Items, Item{Role: RoleSystem, Parts: ps})
		case "user":
			var results, rest []map[string]any
			for _, x := range blocks {
				if str(x, "type") == "tool_result" {
					results = append(results, x)
				} else {
					rest = append(rest, x)
				}
			}
			if len(results) > 0 {
				ps, err := parts(results)
				if err != nil {
					return nil, err
				}
				req.Items = append(req.Items, Item{Role: RoleTool, Parts: ps})
			}
			if len(rest) > 0 {
				ps, err := parts(rest)
				if err != nil {
					return nil, err
				}
				req.Items = append(req.Items, Item{Role: RoleUser, Parts: ps})
			}
		default:
			ps, err := parts(blocks)
			if err != nil {
				return nil, err
			}
			req.Items = append(req.Items, Item{Role: RoleAssistant, Parts: ps})
		}
	}
	for _, t := range listOf(b["tools"]) {
		tm := mapOf(t)
		if ty := str(tm, "type"); ty != "" && ty != "custom" {
			req.HostedTools = append(req.HostedTools, HostedTool{Provider: FormatAnthropic, Type: ty, Raw: raw(t)})
			continue
		}
		td := ToolDef{Name: str(tm, "name"), Description: str(tm, "description"), Schema: raw(tm["input_schema"])}
		if tm["input_schema"] == nil {
			td.Schema = json.RawMessage(`{"type":"object"}`)
		}
		if st, ok := tm["strict"].(bool); ok {
			td.Strict = &st
		}
		for _, k := range anthropicHintKeys {
			if v, ok := tm[k]; ok {
				if td.Hints == nil {
					td.Hints = map[string]json.RawMessage{}
				}
				td.Hints[k] = raw(v)
			}
		}
		req.Tools = append(req.Tools, td)
	}
	s := &req.Settings
	s.Stream, _ = b["stream"].(bool)
	s.MaxOutput = num(b, "max_tokens")
	if tc := mapOf(b["tool_choice"]); tc != nil {
		switch str(tc, "type") {
		case "any":
			s.ToolChoice = &ToolChoice{Type: "required"}
		case "tool":
			s.ToolChoice = &ToolChoice{Type: "tool", Name: str(tc, "name")}
		case "none":
			s.ToolChoice = &ToolChoice{Type: "none"}
		default:
			s.ToolChoice = &ToolChoice{Type: "auto"}
		}
		if d, _ := tc["disable_parallel_tool_use"].(bool); d {
			f := false
			s.ParallelTools = &f
		}
	}
	if oc := mapOf(b["output_config"]); oc != nil {
		s.Effort = str(oc, "effort")
		if f := mapOf(oc["format"]); str(f, "type") == "json_schema" {
			s.OutputSchema = &OutputSchema{Schema: raw(f["schema"]), Strict: true}
		}
		rest := obj{}
		for k, v := range oc {
			if k != "effort" && k != "format" {
				rest[k] = v
			}
		}
		if len(rest) > 0 {
			pt["__output_config"] = raw(rest)
		}
	}
	for _, x := range listOf(b["stop_sequences"]) {
		if st, ok := x.(string); ok {
			s.Stop = append(s.Stop, st)
		}
	}
	if v, ok := b["temperature"].(float64); ok {
		s.Temperature = &v
	}
	if v, ok := b["top_p"].(float64); ok {
		s.TopP = &v
	}
	for k, v := range b {
		if !anthropicCoreKeys[k] {
			pt[k] = raw(v)
		}
	}
	if len(pt) > 0 {
		s.Passthrough = pt
	}
	if beta := h.Get("anthropic-beta"); beta != "" {
		s.Headers = map[string]string{"anthropic-beta": beta}
	}
	return req, nil
}

var anthropicStopOut = map[string]string{StopEnd: "end_turn", StopMaxTokens: "max_tokens", StopToolCalls: "tool_use", StopRefusal: "refusal", StopPause: "pause_turn", StopSequence: "stop_sequence", StopContentFilter: "refusal"}
var anthropicStops = map[string]bool{"end_turn": true, "max_tokens": true, "stop_sequence": true, "tool_use": true, "pause_turn": true, "refusal": true, "model_context_window_exceeded": true}

func anthropicStop(st Stop) (reason string, seq any, details json.RawMessage) {
	reason = anthropicStopOut[st.Reason]
	if anthropicStops[st.Raw] {
		reason = st.Raw
	}
	if reason == "" {
		reason = "end_turn"
	}
	if st.Reason == StopSequence {
		var d map[string]any
		_ = json.Unmarshal(st.Detail, &d)
		seq = d["sequence"]
	}
	if st.Reason == StopRefusal {
		details = st.Detail
	}
	return
}

func anthropicUsage(u Usage) obj {
	return obj{"input_tokens": u.Input, "output_tokens": u.Output, "cache_read_input_tokens": u.CacheRead, "cache_creation_input_tokens": u.CacheWrite}
}

// AnthropicContent renders parts as Messages content blocks for a caller.
func AnthropicContent(parts []Part) []any {
	out := []any{}
	for _, p := range parts {
		switch p.Type {
		case PartText:
			b := obj{"type": "text", "text": p.Text}
			if len(p.Citations) > 0 {
				var cs []json.RawMessage
				for _, c := range p.Citations {
					cs = append(cs, c.Raw)
				}
				b["citations"] = cs
			}
			out = append(out, b)
		case PartRefusal:
			out = append(out, obj{"type": "text", "text": p.Text})
		case PartToolCall:
			out = append(out, obj{"type": "tool_use", "id": p.ID, "name": p.Name, "input": objectInput(p)})
		case PartReasoning:
			if Carries(FormatAnthropic, p) {
				out = append(out, p.Opaque)
			}
		case PartServerTool:
			if p.Provider == FormatAnthropic {
				out = append(out, p.Opaque)
			}
		}
	}
	return out
}

func (anthropicIn) Render(r *Reply, req *Request, ctx RenderCtx) any {
	reason, seq, det := anthropicStop(r.Stop)
	id := r.ID
	if id == "" {
		id = ctx.ResponseID
	}
	body := obj{
		"id": id, "type": "message", "role": "assistant", "model": ctx.Model,
		"content": AnthropicContent(r.Parts()), "stop_reason": reason, "stop_sequence": seq,
		"usage": anthropicUsage(r.Usage), "_meta": obj{"degraded": ctx.Degraded, "receipt": ctx.Receipt},
	}
	if det != nil {
		body["stop_details"] = det
	}
	return body
}

func (anthropicIn) ErrorBody(e *Error) any {
	t := map[int]string{400: "invalid_request_error", 401: "authentication_error", 403: "permission_error", 404: "not_found_error", 413: "request_too_large", 429: "rate_limit_error", 529: "overloaded_error"}[e.Status]
	if t == "" {
		t = "api_error"
	}
	return obj{"type": "error", "error": obj{"type": t, "message": e.Message}}
}

type anthropicStream struct {
	ctx      RenderCtx
	idx      map[int]int
	next     int
	argsSent map[int]bool
	started  bool
	usage    Usage
}

func (anthropicIn) Stream(req *Request, ctx RenderCtx) StreamRenderer {
	return &anthropicStream{ctx: ctx, idx: map[int]int{}, argsSent: map[int]bool{}}
}

func (s *anthropicStream) start(id string) []byte {
	s.started = true
	if id == "" {
		id = s.ctx.ResponseID
	}
	return sseFrame("message_start", obj{"type": "message_start", "message": obj{
		"id": id, "type": "message", "role": "assistant", "model": s.ctx.Model, "content": []any{},
		"stop_reason": nil, "stop_sequence": nil, "usage": anthropicUsage(s.usage),
		"_meta": obj{"degraded": s.ctx.Degraded, "receipt": s.ctx.Receipt},
	}})
}

func anthropicStartBlock(p *Part) any {
	switch p.Type {
	case PartText, PartRefusal:
		return obj{"type": "text", "text": ""}
	case PartToolCall:
		return obj{"type": "tool_use", "id": p.ID, "name": p.Name, "input": obj{}}
	case PartReasoning:
		if p.Provider != FormatAnthropic {
			return nil
		}
		var o map[string]any
		_ = json.Unmarshal(p.Opaque, &o)
		if str(o, "type") == "redacted_thinking" {
			return o
		}
		return obj{"type": "thinking", "thinking": "", "signature": ""}
	case PartServerTool:
		if p.Provider == FormatAnthropic {
			return p.Opaque
		}
	}
	return nil
}

func (s *anthropicStream) Frames(ev Event) [][]byte {
	var out [][]byte
	if ev.Type == EvStart {
		return [][]byte{s.start(ev.ID)}
	}
	if !s.started {
		out = append(out, s.start(""))
	}
	delta := func(i int, d any) []byte {
		return sseFrame("content_block_delta", obj{"type": "content_block_delta", "index": i, "delta": d})
	}
	switch ev.Type {
	case EvPartStart:
		b := anthropicStartBlock(ev.Part)
		if b == nil {
			break
		}
		s.idx[ev.Index] = s.next
		out = append(out, sseFrame("content_block_start", obj{"type": "content_block_start", "index": s.next, "content_block": b}))
		s.next++
	case EvTextDelta:
		if i, ok := s.idx[ev.Index]; ok && ev.Text != "" {
			out = append(out, delta(i, obj{"type": "text_delta", "text": ev.Text}))
		}
	case EvToolArgsDelta:
		if i, ok := s.idx[ev.Index]; ok && ev.Text != "" {
			s.argsSent[ev.Index] = true
			out = append(out, delta(i, obj{"type": "input_json_delta", "partial_json": ev.Text}))
		}
	case EvReasoningDelta:
		if i, ok := s.idx[ev.Index]; ok && ev.Text != "" {
			out = append(out, delta(i, obj{"type": "thinking_delta", "thinking": ev.Text}))
		}
	case EvPartEnd:
		i, ok := s.idx[ev.Index]
		if !ok {
			break
		}
		p := ev.Part
		if p.Type == PartToolCall && !s.argsSent[ev.Index] {
			out = append(out, delta(i, obj{"type": "input_json_delta", "partial_json": string(objectInput(*p))}))
		}
		if p.Type == PartReasoning {
			var o map[string]any
			_ = json.Unmarshal(p.Opaque, &o)
			if str(o, "type") == "thinking" {
				out = append(out, delta(i, obj{"type": "signature_delta", "signature": str(o, "signature")}))
			}
		}
		if p.Type == PartText {
			for _, c := range p.Citations {
				out = append(out, delta(i, obj{"type": "citations_delta", "citation": c.Raw}))
			}
		}
		out = append(out, sseFrame("content_block_stop", obj{"type": "content_block_stop", "index": i}))
	case EvUsage:
		applyUsage(&s.usage, ev.Usage)
	case EvEnd:
		reason, seq, det := anthropicStop(*ev.Stop)
		d := obj{"stop_reason": reason, "stop_sequence": seq}
		if det != nil {
			d["stop_details"] = det
		}
		out = append(out,
			sseFrame("message_delta", obj{"type": "message_delta", "delta": d, "usage": anthropicUsage(s.usage)}),
			sseFrame("message_stop", obj{"type": "message_stop"}))
	case EvError:
		out = append(out, sseFrame("error", obj{"type": "error", "error": obj{"type": "api_error", "message": ev.Err.Error()}}))
	}
	return out
}
