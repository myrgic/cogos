package gateway

import (
	"encoding/json"
	"io"
	"sort"
)

// AnthropicVersion is the API version the gateway sends (verified Dec 2026).
const AnthropicVersion = "2026-10-21"

const defaultMaxTokens = 32000

// anthropicOut calls a provider in the Anthropic Messages shape. It always streams.
type anthropicOut struct{}

func (anthropicOut) Format() Format { return FormatAnthropic }

func srcToAnthropic(s *Source, doc bool) obj {
	switch s.Kind {
	case "base64":
		return obj{"type": "base64", "media_type": s.MediaType, "data": s.Data}
	case "url":
		return obj{"type": "url", "url": s.URL}
	case "file":
		return obj{"type": "file", "file_id": s.FileID}
	}
	mt := s.MediaType
	if mt == "" {
		mt = "text/plain"
	}
	return obj{"type": "text", "media_type": mt, "data": s.Text}
}

func anthropicBlocks(parts []Part, role string) []obj {
	var out []obj
	for _, p := range parts {
		switch p.Type {
		case PartText:
			b := obj{"type": "text", "text": p.Text}
			if role == RoleAssistant && len(p.Citations) > 0 {
				var cs []json.RawMessage
				for _, c := range p.Citations {
					cs = append(cs, c.Raw)
				}
				b["citations"] = cs
			}
			out = append(out, b)
		case PartRefusal:
			out = append(out, obj{"type": "text", "text": p.Text})
		case PartImage:
			out = append(out, obj{"type": "image", "source": srcToAnthropic(p.Source, false)})
		case PartDocument:
			b := obj{"type": "document", "source": srcToAnthropic(p.Source, true)}
			if p.Title != "" {
				b["title"] = p.Title
			}
			if p.Context != "" {
				b["context"] = p.Context
			}
			if p.CitationsOn {
				b["citations"] = obj{"enabled": true}
			}
			out = append(out, b)
		case PartToolCall:
			out = append(out, obj{"type": "tool_use", "id": p.ID, "name": p.Name, "input": objectInput(p)})
		case PartToolResult:
			b := obj{"type": "tool_result", "tool_use_id": p.CallID, "content": anthropicBlocks(p.Parts, RoleUser)}
			if p.IsError {
				b["is_error"] = true
			}
			out = append(out, b)
		case PartReasoning, PartServerTool:
			var o obj
			if json.Unmarshal(p.Opaque, &o) == nil {
				out = append(out, o)
			}
		case PartCacheMark:
			if len(out) > 0 {
				cc := obj{"type": "ephemeral"}
				if p.TTL != "" {
					cc["ttl"] = p.TTL
				}
				out[len(out)-1]["cache_control"] = cc
			}
		case PartStageContext:
			out = append(out, obj{"type": "text", "text": "<stage_context>" + string(p.Events) + "</stage_context>"})
		}
	}
	return out
}

func isThinking(b obj) bool { t := str(b, "type"); return t == "thinking" || t == "redacted_thinking" }

func (anthropicOut) Build(req *Request, route Route) (string, map[string]string, []byte, error) {
	sys, rest := leadingSystem(req)
	var messages []obj
	for _, it := range rest {
		if it.Role == RoleSystem {
			messages = append(messages, obj{"role": "system", "content": joinText(it.Parts)})
			continue
		}
		role := "user"
		if it.Role == RoleAssistant {
			role = "assistant"
		}
		content := anthropicBlocks(it.Parts, it.Role)
		if role == "assistant" {
			// thinking blocks lead the assistant turn
			sort.SliceStable(content, func(i, j int) bool { return isThinking(content[i]) && !isThinking(content[j]) })
		}
		if n := len(messages); n > 0 && str(messages[n-1], "role") == role {
			prev := append(messages[n-1]["content"].([]obj), content...)
			if role == "user" { // tool_result blocks must lead a user turn
				sort.SliceStable(prev, func(i, j int) bool {
					return str(prev[i], "type") == "tool_result" && str(prev[j], "type") != "tool_result"
				})
			}
			messages[n-1]["content"] = prev
			continue
		}
		messages = append(messages, obj{"role": role, "content": content})
	}
	s := req.Settings
	pt := map[string]json.RawMessage{}
	if req.Meta.Inbound == FormatAnthropic {
		pt = s.Passthrough
	}
	maxTok := s.MaxOutput
	if maxTok == 0 {
		maxTok = defaultMaxTokens
	}
	body := obj{"model": route.Model, "max_tokens": maxTok, "messages": messages, "stream": true}
	if len(sys) > 0 {
		text := joinStrings(sys)
		if cc, ok := pt["__system_cache_control"]; ok {
			body["system"] = []obj{{"type": "text", "text": text, "cache_control": cc}}
		} else {
			body["system"] = text
		}
	}
	if len(req.Tools)+len(req.HostedTools) > 0 {
		var tools []any
		for _, t := range req.Tools {
			d := obj{"name": t.Name, "input_schema": t.Schema}
			if t.Description != "" {
				d["description"] = t.Description
			}
			if t.Strict != nil {
				d["strict"] = *t.Strict
			}
			for k, v := range t.Hints {
				d[k] = v
			}
			tools = append(tools, d)
		}
		for _, h := range req.HostedTools {
			tools = append(tools, h.Raw)
		}
		body["tools"] = tools
	}
	if s.ToolChoice != nil || (s.ParallelTools != nil && !*s.ParallelTools) {
		tc := ToolChoice{Type: "auto"}
		if s.ToolChoice != nil {
			tc = *s.ToolChoice
		}
		ty := tc.Type
		if ty == "required" {
			ty = "any"
		}
		c := obj{"type": ty}
		if ty == "tool" {
			c["name"] = tc.Name
		}
		if s.ParallelTools != nil && !*s.ParallelTools && ty != "none" {
			c["disable_parallel_tool_use"] = true
		}
		body["tool_choice"] = c
	}
	oc := obj{}
	if extra, ok := pt["__output_config"]; ok {
		_ = json.Unmarshal(extra, &oc)
	}
	if s.Effort != "" {
		oc["effort"] = s.Effort
	}
	if s.OutputSchema != nil {
		oc["format"] = obj{"type": "json_schema", "schema": s.OutputSchema.Schema}
	}
	if len(oc) > 0 {
		body["output_config"] = oc
	}
	if len(s.Stop) > 0 {
		body["stop_sequences"] = s.Stop
	}
	if s.Temperature != nil {
		body["temperature"] = *s.Temperature
	}
	if s.TopP != nil {
		body["top_p"] = *s.TopP
	}
	for k, v := range pt {
		if k[0] != '_' && body[k] == nil {
			body[k] = v
		}
	}
	h := map[string]string{"content-type": "application/json", "anthropic-version": AnthropicVersion}
	if req.Meta.Inbound == FormatAnthropic {
		for k, v := range s.Headers {
			h[k] = v
		}
	}
	for k, v := range route.Headers {
		h[k] = v
	}
	b, err := json.Marshal(body)
	return route.URL(), h, b, err
}

func joinStrings(ss []string) string {
	out := ""
	for i, s := range ss {
		if i > 0 {
			out += "\n\n"
		}
		out += s
	}
	return out
}

var anthropicStopIn = map[string]string{"end_turn": StopEnd, "max_tokens": StopMaxTokens, "stop_sequence": StopSequence, "tool_use": StopToolCalls, "pause_turn": StopPause, "refusal": StopRefusal, "model_context_window_exceeded": StopMaxTokens}

func (anthropicOut) Events(r io.Reader, route Route, emit func(Event) error) error {
	type state struct {
		part      Part
		json      string
		thinking  string
		signature string
	}
	st := map[int]*state{}
	stop := Stop{Reason: StopEnd}
	ended := false
	err := readSSE(r, func(e SSE) error {
		d, err := decode([]byte(e.Data))
		if err != nil {
			return nil
		}
		switch str(d, "type") {
		case "message_start":
			m := mapOf(d["message"])
			model := str(m, "model")
			if model == "" {
				model = route.Model
			}
			if err := emit(Event{Type: EvStart, ID: str(m, "id"), Model: model}); err != nil {
				return err
			}
			if u := mapOf(m["usage"]); u != nil {
				return emit(Event{Type: EvUsage, Usage: &UsageDelta{Input: intp(num(u, "input_tokens")), Output: intp(num(u, "output_tokens")), CacheRead: intp(num(u, "cache_read_input_tokens")), CacheWrite: intp(num(u, "cache_creation_input_tokens"))}})
			}
		case "content_block_start":
			i := num(d, "index")
			b := mapOf(d["content_block"])
			var p Part
			switch str(b, "type") {
			case "text":
				p = Part{Type: PartText}
			case "tool_use":
				p = Part{Type: PartToolCall, ID: str(b, "id"), Name: str(b, "name")}
			case "thinking":
				p = Part{Type: PartReasoning, Provider: FormatAnthropic, Model: route.Model}
			case "redacted_thinking":
				p = Part{Type: PartReasoning, Provider: FormatAnthropic, Model: route.Model, Opaque: raw(b)}
			default:
				p = Part{Type: PartServerTool, Provider: FormatAnthropic, Kind: str(b, "type"), Opaque: raw(b)}
			}
			st[i] = &state{part: p, thinking: str(b, "thinking"), signature: str(b, "signature")}
			cp := p
			return emit(Event{Type: EvPartStart, Index: i, Part: &cp})
		case "content_block_delta":
			i := num(d, "index")
			s := st[i]
			x := mapOf(d["delta"])
			if s == nil {
				return nil
			}
			switch str(x, "type") {
			case "text_delta":
				s.part.Text += str(x, "text")
				return emit(Event{Type: EvTextDelta, Index: i, Text: str(x, "text")})
			case "input_json_delta":
				s.json += str(x, "partial_json")
				if s.part.Type == PartToolCall {
					return emit(Event{Type: EvToolArgsDelta, Index: i, Text: str(x, "partial_json")})
				}
			case "thinking_delta":
				s.thinking += str(x, "thinking")
				return emit(Event{Type: EvReasoningDelta, Index: i, Text: str(x, "thinking")})
			case "signature_delta":
				s.signature += str(x, "signature")
			case "citations_delta":
				c := mapOf(x["citation"])
				s.part.Citations = append(s.part.Citations, Citation{Raw: raw(x["citation"]), CitedText: str(c, "cited_text"), URL: str(c, "url"), Title: str(c, "document_title")})
			}
		case "content_block_stop":
			i := num(d, "index")
			s := st[i]
			if s == nil {
				return nil
			}
			p := s.part
			switch {
			case p.Type == PartToolCall:
				p.Input, p.Raw = parseArgs(s.json)
			case p.Type == PartReasoning && len(p.Opaque) == 0:
				p.Opaque = raw(obj{"type": "thinking", "thinking": s.thinking, "signature": s.signature})
				p.Summary = s.thinking
			case p.Type == PartServerTool && s.json != "":
				var o obj
				_ = json.Unmarshal(p.Opaque, &o)
				in, _ := parseArgs(s.json)
				o["input"] = in
				p.Opaque = raw(o)
			}
			return emit(Event{Type: EvPartEnd, Index: i, Part: &p})
		case "message_delta":
			u := mapOf(d["usage"])
			ud := &UsageDelta{}
			if _, ok := u["output_tokens"]; ok {
				ud.Output = intp(num(u, "output_tokens"))
			}
			if v, ok := u["input_tokens"]; ok && v != nil {
				ud.Input = intp(num(u, "input_tokens"))
			}
			if v, ok := u["cache_read_input_tokens"]; ok && v != nil {
				ud.CacheRead = intp(num(u, "cache_read_input_tokens"))
			}
			if v, ok := u["cache_creation_input_tokens"]; ok && v != nil {
				ud.CacheWrite = intp(num(u, "cache_creation_input_tokens"))
			}
			dd := mapOf(d["delta"])
			if r := str(dd, "stop_reason"); r != "" {
				stop = Stop{Reason: anthropicStopIn[r], Raw: r}
				if stop.Reason == "" {
					stop.Reason = StopEnd
				}
				if r == "refusal" && dd["stop_details"] != nil {
					stop.Detail = raw(dd["stop_details"])
				}
				if r == "stop_sequence" {
					stop.Detail = raw(obj{"sequence": dd["stop_sequence"]})
				}
			}
			return emit(Event{Type: EvUsage, Usage: ud})
		case "message_stop":
			ended = true
			s := stop
			return emit(Event{Type: EvEnd, Stop: &s})
		case "error":
			return Errorf(502, "upstream_error", "anthropic stream error: %s", str(mapOf(d["error"]), "message"))
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !ended {
		s := stop
		return emit(Event{Type: EvEnd, Stop: &s})
	}
	return nil
}
