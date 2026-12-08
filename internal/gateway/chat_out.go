package gateway

import (
	"encoding/json"
	"io"
	"sort"
	"strings"
)

// chatOut calls an OpenAI-compatible Chat Completions provider (OpenAI, LM Studio,
// Ollama, vLLM, MLX, ...). It always streams.
type chatOut struct{}

func (chatOut) Format() Format { return FormatChat }

func imageURL(s *Source) string {
	switch s.Kind {
	case "base64":
		return "data:" + s.MediaType + ";base64," + s.Data
	case "url":
		return s.URL
	}
	return ""
}

func chatParts(parts []Part) []obj {
	var out []obj
	for _, p := range parts {
		switch p.Type {
		case PartText, PartRefusal:
			out = append(out, obj{"type": "text", "text": p.Text})
		case PartImage:
			iu := obj{"url": imageURL(p.Source)}
			if p.Detail != "" {
				iu["detail"] = p.Detail
			}
			out = append(out, obj{"type": "image_url", "image_url": iu})
		case PartDocument:
			out = append(out, docAsOpenAI(p, "file"))
		}
	}
	return out
}

// docAsOpenAI maps a document to an OpenAI file part, or to text when it is text.
func docAsOpenAI(p Part, fileType string) obj {
	s := p.Source
	title := p.Title
	if title == "" {
		title = s.Filename
	}
	switch s.Kind {
	case "text":
		t := s.Text
		if title != "" {
			t = title + "\n\n" + t
		}
		if fileType == "file" {
			return obj{"type": "text", "text": t}
		}
		return obj{"type": "input_text", "text": t}
	case "url":
		if fileType == "file" {
			return obj{"type": "text", "text": "Document: " + s.URL}
		}
		return obj{"type": "input_file", "file_url": s.URL}
	case "file":
		if fileType == "file" {
			return obj{"type": "file", "file": obj{"file_id": s.FileID}}
		}
		return obj{"type": "input_file", "file_id": s.FileID}
	}
	name := title
	if name == "" {
		name = "document.pdf"
	}
	data := "data:" + s.MediaType + ";base64," + s.Data
	if fileType == "file" {
		return obj{"type": "file", "file": obj{"filename": name, "file_data": data}}
	}
	return obj{"type": "input_file", "filename": name, "file_data": data}
}

func onlyText(parts []obj) (string, bool) {
	var b strings.Builder
	for _, p := range parts {
		if str(p, "type") != "text" {
			return "", false
		}
		b.WriteString(str(p, "text"))
	}
	return b.String(), true
}

// CacheKey derives a prompt_cache_key from a conversation: stable across calls.
func CacheKey(req *Request) string {
	if req.Conversation != "" {
		return "cog-" + sha(req.Conversation)[:24]
	}
	var first any
	for _, it := range req.Items {
		if it.Role == RoleUser {
			first = it
			break
		}
	}
	h, _ := hashJSON(obj{"i": req.Instructions, "f": first})
	return "cog-" + h[:24]
}

func (chatOut) Build(req *Request, route Route) (string, map[string]string, []byte, error) {
	var msgs []obj
	if req.Instructions != "" {
		msgs = append(msgs, obj{"role": "system", "content": req.Instructions})
	}
	for _, it := range req.Items {
		switch it.Role {
		case RoleSystem:
			msgs = append(msgs, obj{"role": "system", "content": joinText(it.Parts)})
		case RoleUser:
			ps := chatParts(it.Parts)
			if t, ok := onlyText(ps); ok {
				msgs = append(msgs, obj{"role": "user", "content": t})
			} else {
				msgs = append(msgs, obj{"role": "user", "content": ps})
			}
		case RoleAssistant:
			m := obj{"role": "assistant", "content": nil}
			var text strings.Builder
			var calls []obj
			for _, p := range it.Parts {
				switch p.Type {
				case PartText, PartRefusal:
					text.WriteString(p.Text)
				case PartToolCall:
					calls = append(calls, obj{"id": p.ID, "type": "function", "function": obj{"name": p.Name, "arguments": argsText(p)}})
				}
			}
			if text.Len() > 0 {
				m["content"] = text.String()
			}
			if len(calls) > 0 {
				m["tool_calls"] = calls
			}
			msgs = append(msgs, m)
		case RoleTool:
			for _, p := range it.Parts {
				if p.Type != PartToolResult {
					continue
				}
				var t []string
				for _, x := range p.Parts {
					if x.Type == PartText {
						t = append(t, x.Text)
					}
				}
				msgs = append(msgs, obj{"role": "tool", "tool_call_id": p.CallID, "content": strings.Join(t, "\n")})
			}
		}
	}
	s := req.Settings
	body := obj{"model": route.Model, "messages": msgs, "stream": true, "stream_options": obj{"include_usage": true}}
	if len(req.Tools)+len(req.HostedTools) > 0 {
		var tools []any
		for _, t := range req.Tools {
			fn := obj{"name": t.Name, "parameters": t.Schema}
			if t.Description != "" {
				fn["description"] = t.Description
			}
			if t.Strict != nil {
				fn["strict"] = *t.Strict
			}
			tools = append(tools, obj{"type": "function", "function": fn})
		}
		for _, h := range req.HostedTools {
			tools = append(tools, h.Raw)
		}
		body["tools"] = tools
		if s.ParallelTools != nil {
			body["parallel_tool_calls"] = *s.ParallelTools
		}
	}
	if tc := s.ToolChoice; tc != nil {
		if tc.Type == "tool" {
			body["tool_choice"] = obj{"type": "function", "function": obj{"name": tc.Name}}
		} else {
			body["tool_choice"] = tc.Type
		}
	}
	if s.Effort != "" {
		body["reasoning_effort"] = s.Effort
	}
	if s.MaxOutput > 0 {
		body["max_completion_tokens"] = s.MaxOutput
	}
	if o := s.OutputSchema; o != nil {
		name := o.Name
		if name == "" {
			name = "output"
		}
		body["response_format"] = obj{"type": "json_schema", "json_schema": obj{"name": name, "schema": o.Schema, "strict": o.Strict}}
	} else if s.JSONObject {
		body["response_format"] = obj{"type": "json_object"}
	}
	if s.N > 1 {
		body["n"] = s.N
	}
	if len(s.Stop) > 0 {
		body["stop"] = s.Stop
	}
	if s.Temperature != nil {
		body["temperature"] = *s.Temperature
	}
	if s.TopP != nil {
		body["top_p"] = *s.TopP
	}
	if s.Logprobs {
		body["logprobs"] = true
	}
	if req.Meta.Inbound == FormatChat {
		for k, v := range s.Passthrough {
			if body[k] == nil {
				body[k] = v
			}
		}
	}
	if body["prompt_cache_key"] == nil && route.Features["cache_key"] != Degrade {
		body["prompt_cache_key"] = CacheKey(req)
	}
	h := map[string]string{"content-type": "application/json"}
	for k, v := range route.Headers {
		h[k] = v
	}
	b, err := json.Marshal(body)
	return route.URL(), h, b, err
}

func (chatOut) Events(r io.Reader, route Route, emit func(Event) error) error {
	text, refusal, reasoning := -1, -1, -1
	next := 0
	calls := map[int]int{}   // tool_call index -> part index
	parts := map[int]*Part{} // part index -> part
	args := map[int]string{} // part index -> argument text
	started, ended := false, false
	finish := ""
	open := func(p Part) (int, error) {
		i := next
		next++
		cp := p
		parts[i] = &cp
		pp := p
		return i, emit(Event{Type: EvPartStart, Index: i, Part: &pp})
	}
	err := readSSE(r, func(e SSE) error {
		if e.Data == "[DONE]" {
			ended = true
			return nil
		}
		d, err := decode([]byte(e.Data))
		if err != nil {
			return nil
		}
		if er := mapOf(d["error"]); er != nil {
			return Errorf(502, "upstream_error", "provider stream error: %s", str(er, "message"))
		}
		if !started {
			started = true
			model := str(d, "model")
			if model == "" {
				model = route.Model
			}
			if err := emit(Event{Type: EvStart, ID: str(d, "id"), Model: model}); err != nil {
				return err
			}
		}
		if u := mapOf(d["usage"]); u != nil {
			cached := num(mapOf(u["prompt_tokens_details"]), "cached_tokens")
			if err := emit(Event{Type: EvUsage, Usage: &UsageDelta{Input: intp(num(u, "prompt_tokens") - cached), Output: intp(num(u, "completion_tokens")), CacheRead: intp(cached), Reasoning: intp(num(mapOf(u["completion_tokens_details"]), "reasoning_tokens"))}}); err != nil {
				return err
			}
		}
		for _, c := range listOf(d["choices"]) {
			cm := mapOf(c)
			if num(cm, "index") != 0 {
				continue
			}
			x := mapOf(cm["delta"])
			// Local servers (LM Studio, vLLM, DeepSeek) stream reasoning as reasoning_content or reasoning.
			if rc := str(x, "reasoning_content") + str(x, "reasoning"); rc != "" {
				if reasoning < 0 {
					if reasoning, err = open(Part{Type: PartReasoning, Provider: FormatChat, Model: route.Model}); err != nil {
						return err
					}
				}
				parts[reasoning].Summary += rc
				if err := emit(Event{Type: EvReasoningDelta, Index: reasoning, Text: rc}); err != nil {
					return err
				}
			}
			if t := str(x, "content"); t != "" {
				if text < 0 {
					if text, err = open(Part{Type: PartText}); err != nil {
						return err
					}
				}
				parts[text].Text += t
				if err := emit(Event{Type: EvTextDelta, Index: text, Text: t}); err != nil {
					return err
				}
			}
			if t := str(x, "refusal"); t != "" {
				if refusal < 0 {
					if refusal, err = open(Part{Type: PartRefusal}); err != nil {
						return err
					}
				}
				parts[refusal].Text += t
				if err := emit(Event{Type: EvTextDelta, Index: refusal, Text: t}); err != nil {
					return err
				}
			}
			for _, tc := range listOf(x["tool_calls"]) {
				tm := mapOf(tc)
				k := num(tm, "index")
				fn := mapOf(tm["function"])
				i, ok := calls[k]
				if !ok {
					if i, err = open(Part{Type: PartToolCall, ID: str(tm, "id"), Name: str(fn, "name")}); err != nil {
						return err
					}
					calls[k] = i
				} else if n := str(fn, "name"); n != "" && parts[i].Name == "" {
					parts[i].Name = n
				}
				if a := str(fn, "arguments"); a != "" {
					args[i] += a
					if err := emit(Event{Type: EvToolArgsDelta, Index: i, Text: a}); err != nil {
						return err
					}
				}
			}
			if f := str(cm, "finish_reason"); f != "" {
				finish = f
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	_ = ended
	if !started {
		if err := emit(Event{Type: EvStart, Model: route.Model}); err != nil {
			return err
		}
	}
	idx := make([]int, 0, len(parts))
	for i := range parts {
		idx = append(idx, i)
	}
	sort.Ints(idx)
	for _, i := range idx {
		p := *parts[i]
		if p.Type == PartToolCall {
			p.Input, p.Raw = parseArgs(args[i])
		}
		if p.Type == PartReasoning {
			p.Opaque = raw(obj{"reasoning_content": p.Summary})
		}
		if err := emit(Event{Type: EvPartEnd, Index: i, Part: &p}); err != nil {
			return err
		}
	}
	stop := Stop{Reason: StopEnd, Raw: finish}
	switch finish {
	case "length":
		stop.Reason = StopMaxTokens
	case "tool_calls", "function_call":
		stop.Reason = StopToolCalls
	case "content_filter":
		stop.Reason = StopContentFilter
	}
	if len(calls) > 0 && stop.Reason == StopEnd {
		stop.Reason = StopToolCalls
	}
	return emit(Event{Type: EvEnd, Stop: &stop})
}
