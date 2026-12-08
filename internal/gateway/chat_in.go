package gateway

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

// chatIn serves the OpenAI Chat Completions shape (POST /v1/chat/completions).
type chatIn struct{}

func (chatIn) Format() Format { return FormatChat }

var chatCoreKeys = map[string]bool{"model": true, "messages": true, "tools": true, "tool_choice": true, "parallel_tool_calls": true, "reasoning_effort": true, "max_completion_tokens": true, "max_tokens": true, "response_format": true, "n": true, "stop": true, "temperature": true, "top_p": true, "logprobs": true, "stream": true, "stream_options": true}

var dataURLRe = regexp.MustCompile(`(?s)^data:([^;,]+);base64,(.*)$`)

func imageFromURL(u, detail string) Part {
	if m := dataURLRe.FindStringSubmatch(u); m != nil {
		return Part{Type: PartImage, Source: &Source{Kind: "base64", MediaType: m[1], Data: m[2]}, Detail: detail}
	}
	return Part{Type: PartImage, Source: &Source{Kind: "url", URL: u}, Detail: detail}
}

func chatContentParts(v any) []Part {
	switch c := v.(type) {
	case string:
		return []Part{{Type: PartText, Text: c}}
	case []any:
		var out []Part
		for _, x := range c {
			xm := mapOf(x)
			switch str(xm, "type") {
			case "text", "input_text", "output_text":
				out = append(out, Part{Type: PartText, Text: str(xm, "text")})
			case "refusal":
				out = append(out, Part{Type: PartRefusal, Text: str(xm, "refusal")})
			case "image_url":
				iu := mapOf(xm["image_url"])
				out = append(out, imageFromURL(str(iu, "url"), str(iu, "detail")))
			case "file":
				f := mapOf(xm["file"])
				if fd := str(f, "file_data"); fd != "" {
					if m := dataURLRe.FindStringSubmatch(fd); m != nil {
						out = append(out, Part{Type: PartDocument, Source: &Source{Kind: "base64", MediaType: m[1], Data: m[2], Filename: str(f, "filename")}, Title: str(f, "filename")})
						continue
					}
				}
				out = append(out, Part{Type: PartDocument, Source: &Source{Kind: "file", FileID: str(f, "file_id"), Filename: str(f, "filename")}})
			}
		}
		return out
	}
	return nil
}

func (chatIn) Parse(body []byte, h http.Header) (*Request, error) {
	b, err := decode(body)
	if err != nil {
		return nil, Errorf(400, "invalid_request", "body must be a JSON object: %v", err)
	}
	msgs, ok := b["messages"].([]any)
	if !ok {
		return nil, Errorf(400, "invalid_request", "messages must be an array")
	}
	req := &Request{Model: str(b, "model"), Meta: Meta{Inbound: FormatChat}}
	var sys []string
	leading := true
	for _, m := range msgs {
		mm := mapOf(m)
		role := str(mm, "role")
		switch role {
		case "system", "developer":
			t := joinText(chatContentParts(mm["content"]))
			if leading {
				sys = append(sys, t)
			} else {
				req.Items = append(req.Items, Item{Role: RoleSystem, Parts: []Part{{Type: PartText, Text: t}}})
			}
			continue
		}
		leading = false
		switch role {
		case "user":
			req.Items = append(req.Items, Item{Role: RoleUser, Parts: chatContentParts(mm["content"])})
		case "assistant":
			it := Item{Role: RoleAssistant}
			for _, p := range chatContentParts(mm["content"]) {
				if p.Text != "" {
					it.Parts = append(it.Parts, p)
				}
			}
			if r := str(mm, "refusal"); r != "" {
				it.Parts = append(it.Parts, Part{Type: PartRefusal, Text: r})
			}
			for _, tc := range listOf(mm["tool_calls"]) {
				tm := mapOf(tc)
				fn := mapOf(tm["function"])
				in, rawText := parseArgs(str(fn, "arguments"))
				it.Parts = append(it.Parts, Part{Type: PartToolCall, ID: str(tm, "id"), Name: str(fn, "name"), Input: in, Raw: rawText})
			}
			req.Items = append(req.Items, it)
		case "tool", "function":
			id := str(mm, "tool_call_id")
			if id == "" {
				id = str(mm, "name")
			}
			res := Part{Type: PartToolResult, CallID: id, Parts: chatContentParts(mm["content"])}
			if n := len(req.Items); n > 0 && req.Items[n-1].Role == RoleTool {
				req.Items[n-1].Parts = append(req.Items[n-1].Parts, res)
			} else {
				req.Items = append(req.Items, Item{Role: RoleTool, Parts: []Part{res}})
			}
		}
	}
	req.Instructions = strings.Join(sys, "\n\n")
	for _, t := range listOf(b["tools"]) {
		tm := mapOf(t)
		if str(tm, "type") != "function" {
			req.HostedTools = append(req.HostedTools, HostedTool{Provider: FormatChat, Type: str(tm, "type"), Raw: raw(t)})
			continue
		}
		fn := mapOf(tm["function"])
		td := ToolDef{Name: str(fn, "name"), Description: str(fn, "description"), Schema: raw(fn["parameters"])}
		if fn["parameters"] == nil {
			td.Schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		if st, ok := fn["strict"].(bool); ok {
			td.Strict = &st
		}
		req.Tools = append(req.Tools, td)
	}
	s := &req.Settings
	s.Stream, _ = b["stream"].(bool)
	switch tc := b["tool_choice"].(type) {
	case string:
		s.ToolChoice = &ToolChoice{Type: tc}
	case map[string]any:
		if n := str(mapOf(tc["function"]), "name"); n != "" {
			s.ToolChoice = &ToolChoice{Type: "tool", Name: n}
		} else {
			s.ToolChoice = &ToolChoice{Type: "auto"}
		}
	}
	if v, ok := b["parallel_tool_calls"].(bool); ok {
		s.ParallelTools = &v
	}
	s.Effort = str(b, "reasoning_effort")
	s.MaxOutput = num(b, "max_completion_tokens")
	if s.MaxOutput == 0 {
		s.MaxOutput = num(b, "max_tokens")
	}
	if rf := mapOf(b["response_format"]); rf != nil {
		switch str(rf, "type") {
		case "json_schema":
			js := mapOf(rf["json_schema"])
			st, _ := js["strict"].(bool)
			s.OutputSchema = &OutputSchema{Name: str(js, "name"), Schema: raw(js["schema"]), Strict: st}
		case "json_object":
			s.JSONObject = true
		}
	}
	s.N = num(b, "n")
	switch st := b["stop"].(type) {
	case string:
		s.Stop = []string{st}
	case []any:
		for _, x := range st {
			if v, ok := x.(string); ok {
				s.Stop = append(s.Stop, v)
			}
		}
	}
	if v, ok := b["temperature"].(float64); ok {
		s.Temperature = &v
	}
	if v, ok := b["top_p"].(float64); ok {
		s.TopP = &v
	}
	s.Logprobs, _ = b["logprobs"].(bool)
	if so := mapOf(b["stream_options"]); so != nil {
		req.Meta.IncludeUsage, _ = so["include_usage"].(bool)
	}
	pt := map[string]json.RawMessage{}
	for k, v := range b {
		if !chatCoreKeys[k] {
			pt[k] = raw(v)
		}
	}
	if len(pt) > 0 {
		s.Passthrough = pt
	}
	return req, nil
}

var chatFinish = map[string]string{StopEnd: "stop", StopSequence: "stop", StopMaxTokens: "length", StopToolCalls: "tool_calls", StopRefusal: "content_filter", StopContentFilter: "content_filter", StopPause: "stop"}

func chatUsage(u Usage) obj {
	in := u.Input + u.CacheRead + u.CacheWrite
	return obj{"prompt_tokens": in, "completion_tokens": u.Output, "total_tokens": in + u.Output,
		"prompt_tokens_details":     obj{"cached_tokens": u.CacheRead},
		"completion_tokens_details": obj{"reasoning_tokens": u.Reasoning}}
}

func chatMessage(r *Reply) (obj, string) {
	msg := obj{"role": "assistant", "content": nil, "refusal": nil}
	var text, refusal strings.Builder
	var calls []obj
	var ann []json.RawMessage
	for _, p := range r.Parts() {
		switch p.Type {
		case PartText:
			text.WriteString(p.Text)
			for _, c := range p.Citations {
				if c.URL != "" {
					ann = append(ann, raw(obj{"type": "url_citation", "url_citation": obj{"url": c.URL, "title": c.Title}}))
				}
			}
		case PartRefusal:
			refusal.WriteString(p.Text)
		case PartToolCall:
			calls = append(calls, obj{"id": p.ID, "type": "function", "function": obj{"name": p.Name, "arguments": argsText(p)}})
		}
	}
	if text.Len() > 0 {
		msg["content"] = text.String()
	}
	if refusal.Len() > 0 {
		msg["refusal"] = refusal.String()
	}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	if len(ann) > 0 {
		msg["annotations"] = ann
	}
	fin := chatFinish[r.Stop.Reason]
	if fin == "" {
		fin = "stop"
	}
	return msg, fin
}

func (chatIn) Render(r *Reply, req *Request, ctx RenderCtx) any {
	all := append([]*Reply{r}, r.Candidates...)
	var choices []obj
	for i, c := range all {
		msg, fin := chatMessage(c)
		choices = append(choices, obj{"index": i, "message": msg, "finish_reason": fin, "logprobs": nil})
	}
	u := r.Usage
	for _, c := range r.Candidates {
		u.Output += c.Usage.Output
	}
	return obj{"id": ctx.ResponseID, "object": "chat.completion", "created": ctx.Created, "model": ctx.Model,
		"choices": choices, "usage": chatUsage(u), "_meta": obj{"degraded": ctx.Degraded, "receipt": ctx.Receipt}}
}

func (chatIn) ErrorBody(e *Error) any {
	return obj{"error": obj{"message": e.Message, "type": e.Code, "param": nil, "code": e.Code}}
}

type chatStream struct {
	ctx      RenderCtx
	include  bool
	started  bool
	calls    map[int]int
	nextCall int
	usage    Usage
	argsSent map[int]bool
}

func (chatIn) Stream(req *Request, ctx RenderCtx) StreamRenderer {
	return &chatStream{ctx: ctx, include: req.Meta.IncludeUsage, calls: map[int]int{}, argsSent: map[int]bool{}}
}

func (s *chatStream) chunk(delta obj, finish any) []byte {
	return sseFrame("", obj{"id": s.ctx.ResponseID, "object": "chat.completion.chunk", "created": s.ctx.Created, "model": s.ctx.Model,
		"choices": []obj{{"index": 0, "delta": delta, "finish_reason": finish, "logprobs": nil}}})
}

func (s *chatStream) Frames(ev Event) [][]byte {
	var out [][]byte
	if !s.started {
		s.started = true
		out = append(out, s.chunk(obj{"role": "assistant", "content": ""}, nil))
	}
	switch ev.Type {
	case EvPartStart:
		if ev.Part.Type == PartToolCall {
			k := s.nextCall
			s.nextCall++
			s.calls[ev.Index] = k
			out = append(out, s.chunk(obj{"tool_calls": []obj{{"index": k, "id": ev.Part.ID, "type": "function", "function": obj{"name": ev.Part.Name, "arguments": ""}}}}, nil))
		}
	case EvTextDelta:
		if ev.Text != "" {
			out = append(out, s.chunk(obj{"content": ev.Text}, nil))
		}
	case EvToolArgsDelta:
		if k, ok := s.calls[ev.Index]; ok && ev.Text != "" {
			s.argsSent[ev.Index] = true
			out = append(out, s.chunk(obj{"tool_calls": []obj{{"index": k, "function": obj{"arguments": ev.Text}}}}, nil))
		}
	case EvPartEnd:
		if k, ok := s.calls[ev.Index]; ok && !s.argsSent[ev.Index] {
			out = append(out, s.chunk(obj{"tool_calls": []obj{{"index": k, "function": obj{"arguments": argsText(*ev.Part)}}}}, nil))
		}
		if ev.Part.Type == PartRefusal {
			out = append(out, s.chunk(obj{"refusal": ev.Part.Text}, nil))
		}
	case EvUsage:
		applyUsage(&s.usage, ev.Usage)
	case EvEnd:
		fin := chatFinish[ev.Stop.Reason]
		if fin == "" {
			fin = "stop"
		}
		out = append(out, s.chunk(obj{}, fin))
		if s.include {
			out = append(out, sseFrame("", obj{"id": s.ctx.ResponseID, "object": "chat.completion.chunk", "created": s.ctx.Created, "model": s.ctx.Model, "choices": []obj{}, "usage": chatUsage(s.usage)}))
		}
		out = append(out, sseFrame("", "[DONE]"))
	case EvError:
		out = append(out, sseFrame("", obj{"error": obj{"message": ev.Err.Error(), "type": "upstream_error"}}))
	}
	return out
}
