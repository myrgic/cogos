package gateway

import (
	"encoding/json"
	"io"
	"sort"
	"strings"
)

// responsesOut calls an OpenAI Responses provider. It always streams, never asks the
// provider to store state (the hub owns conversation state), and always asks for
// encrypted reasoning so reasoning can be replayed to the model that produced it.
type responsesOut struct{}

func (responsesOut) Format() Format { return FormatResponses }

func responsesInputParts(parts []Part, role string) []obj {
	var out []obj
	for _, p := range parts {
		switch p.Type {
		case PartText:
			if role == RoleAssistant {
				out = append(out, obj{"type": "output_text", "text": p.Text, "annotations": responsesAnnotations(p.Citations, p.Text)})
			} else {
				out = append(out, obj{"type": "input_text", "text": p.Text})
			}
		case PartRefusal:
			if role == RoleAssistant {
				out = append(out, obj{"type": "refusal", "refusal": p.Text})
			} else {
				out = append(out, obj{"type": "input_text", "text": p.Text})
			}
		case PartImage:
			im := obj{"type": "input_image", "detail": "auto"}
			if p.Detail != "" {
				im["detail"] = p.Detail
			}
			if p.Source.Kind == "file" {
				im["file_id"] = p.Source.FileID
			} else {
				im["image_url"] = imageURL(p.Source)
			}
			out = append(out, im)
		case PartDocument:
			out = append(out, docAsOpenAI(p, "input"))
		}
	}
	return out
}

func (responsesOut) Build(req *Request, route Route) (string, map[string]string, []byte, error) {
	sys, rest := leadingSystem(req)
	var input []any
	for _, it := range rest {
		switch it.Role {
		case RoleSystem:
			input = append(input, obj{"type": "message", "role": "developer", "content": joinText(it.Parts)})
		case RoleUser:
			var content []obj
			flush := func() {
				if len(content) > 0 {
					input = append(input, obj{"type": "message", "role": "user", "content": content})
					content = nil
				}
			}
			for _, p := range it.Parts {
				if p.Type == PartServerTool {
					flush()
					input = append(input, json.RawMessage(p.Opaque))
					continue
				}
				content = append(content, responsesInputParts([]Part{p}, RoleUser)...)
			}
			flush()
		case RoleAssistant:
			var content []obj
			flush := func() {
				if len(content) > 0 {
					input = append(input, obj{"type": "message", "role": "assistant", "content": content})
					content = nil
				}
			}
			for _, p := range it.Parts {
				switch p.Type {
				case PartText, PartRefusal:
					content = append(content, responsesInputParts([]Part{p}, RoleAssistant)...)
				case PartToolCall:
					flush()
					input = append(input, obj{"type": "function_call", "call_id": p.ID, "name": p.Name, "arguments": argsText(p)})
				case PartReasoning:
					flush()
					// Negotiate has already dropped reasoning this provider did not produce.
					item := responsesReasoningItem(p)
					delete(item, "status")
					input = append(input, item)
				case PartServerTool:
					flush()
					input = append(input, json.RawMessage(p.Opaque))
				}
			}
			flush()
		case RoleTool:
			for _, p := range it.Parts {
				if p.Type != PartToolResult {
					continue
				}
				var output any
				if len(p.Parts) == 1 && p.Parts[0].Type == PartText {
					output = p.Parts[0].Text
				} else if len(p.Parts) == 0 {
					output = ""
				} else {
					output = responsesInputParts(p.Parts, RoleUser)
				}
				input = append(input, obj{"type": "function_call_output", "call_id": p.CallID, "output": output})
			}
		}
	}
	if input == nil {
		input = []any{}
	}
	body := obj{"model": route.Model, "input": input, "stream": true, "store": false, "include": []string{"reasoning.encrypted_content"}}
	if len(sys) > 0 {
		body["instructions"] = strings.Join(sys, "\n\n")
	}
	var tools []any
	for _, t := range req.Tools {
		// Responses makes function tools strict by default; the turn format does not.
		strict := false
		if t.Strict != nil {
			strict = *t.Strict
		}
		fn := obj{"type": "function", "name": t.Name, "parameters": t.Schema, "strict": strict}
		if t.Description != "" {
			fn["description"] = t.Description
		}
		tools = append(tools, fn)
	}
	for _, h := range req.HostedTools {
		if h.Provider == FormatResponses {
			tools = append(tools, h.Raw)
		}
	}
	s := req.Settings
	if len(tools) > 0 {
		body["tools"] = tools
		if s.ParallelTools != nil {
			body["parallel_tool_calls"] = *s.ParallelTools
		}
	}
	if tc := s.ToolChoice; tc != nil {
		switch tc.Type {
		case "tool":
			body["tool_choice"] = obj{"type": "function", "name": tc.Name}
		default:
			body["tool_choice"] = tc.Type
		}
	}
	reasoning := obj{}
	if s.Effort != "" {
		reasoning["effort"] = s.Effort
	}
	if s.MaxOutput > 0 {
		body["max_output_tokens"] = s.MaxOutput
	}
	text := obj{}
	if s.OutputSchema != nil {
		name := s.OutputSchema.Name
		if name == "" {
			name = "output"
		}
		text["format"] = obj{"type": "json_schema", "name": name, "schema": s.OutputSchema.Schema, "strict": s.OutputSchema.Strict}
	} else if s.JSONObject {
		text["format"] = obj{"type": "json_object"}
	}
	if s.Temperature != nil {
		body["temperature"] = *s.Temperature
	}
	if s.TopP != nil {
		body["top_p"] = *s.TopP
	}
	if s.Logprobs {
		body["top_logprobs"] = 5
	}
	if route.Features["cache_key"] != Degrade {
		body["prompt_cache_key"] = CacheKey(req)
	}
	if req.Meta.Inbound == FormatResponses {
		for k, v := range s.Passthrough {
			switch k {
			case "__reasoning_summary":
				var sm string
				_ = json.Unmarshal(v, &sm)
				reasoning["summary"] = sm
			case "__text_verbosity":
				var vb string
				_ = json.Unmarshal(v, &vb)
				text["verbosity"] = vb
			case "tool_choice":
				body["tool_choice"] = v
			default:
				if _, set := body[k]; !set {
					body[k] = v
				}
			}
		}
	}
	if len(reasoning) > 0 {
		body["reasoning"] = reasoning
	}
	if len(text) > 0 {
		body["text"] = text
	}
	h := map[string]string{"content-type": "application/json"}
	for k, v := range route.Headers {
		h[k] = v
	}
	b, err := json.Marshal(body)
	return route.URL(), h, b, err
}

func (responsesOut) Events(r io.Reader, route Route, emit func(Event) error) error {
	next := 0
	items := map[int]int{}      // output_index -> part index (non-message items)
	content := map[[2]int]int{} // (output_index, content_index) -> part index
	parts := map[int]*Part{}
	ended := map[int]bool{}
	args := map[int]string{}
	summaries := map[int]int{} // part index -> last summary_index seen
	started, calls := false, false
	open := func(p Part) (int, error) {
		i := next
		next++
		cp := p
		parts[i] = &cp
		pp := p
		return i, emit(Event{Type: EvPartStart, Index: i, Part: &pp})
	}
	end := func(i int) error {
		if ended[i] {
			return nil
		}
		ended[i] = true
		p := *parts[i]
		return emit(Event{Type: EvPartEnd, Index: i, Part: &p})
	}
	start := func(resp map[string]any) error {
		if started {
			return nil
		}
		started = true
		model := str(resp, "model")
		if model == "" {
			model = route.Model
		}
		return emit(Event{Type: EvStart, ID: str(resp, "id"), Model: model})
	}
	var final *Stop
	err := readSSE(r, func(e SSE) error {
		d, err := decode([]byte(e.Data))
		if err != nil {
			return nil
		}
		typ := str(d, "type")
		if typ == "" {
			typ = e.Event
		}
		oi := num(d, "output_index")
		switch typ {
		case "response.created", "response.in_progress":
			return start(mapOf(d["response"]))
		case "error":
			return Errorf(502, "upstream_error", "provider stream error: %s", str(d, "message"))
		case "response.failed":
			resp := mapOf(d["response"])
			return Errorf(502, "upstream_error", "provider response failed: %s", str(mapOf(resp["error"]), "message"))
		}
		if err := start(nil); err != nil {
			return err
		}
		switch typ {
		case "response.output_item.added":
			item := mapOf(d["item"])
			switch str(item, "type") {
			case "message":
			case "function_call":
				calls = true
				i, err := open(Part{Type: PartToolCall, ID: str(item, "call_id"), Name: str(item, "name")})
				items[oi] = i
				return err
			case "reasoning":
				i, err := open(Part{Type: PartReasoning, Provider: FormatResponses, Model: route.Model, Opaque: raw(obj{"type": "reasoning", "id": str(item, "id")})})
				items[oi] = i
				summaries[i] = -1
				return err
			default:
				i, err := open(Part{Type: PartServerTool, Provider: FormatResponses, Kind: str(item, "type"), ID: str(item, "id")})
				items[oi] = i
				return err
			}
		case "response.content_part.added":
			part := mapOf(d["part"])
			t := PartText
			if str(part, "type") == "refusal" {
				t = PartRefusal
			}
			i, err := open(Part{Type: t})
			content[[2]int{oi, num(d, "content_index")}] = i
			return err
		case "response.output_text.delta", "response.refusal.delta":
			i, ok := content[[2]int{oi, num(d, "content_index")}]
			if !ok {
				return nil
			}
			delta := str(d, "delta")
			parts[i].Text += delta
			return emit(Event{Type: EvTextDelta, Index: i, Text: delta})
		case "response.output_text.annotation.added":
			i, ok := content[[2]int{oi, num(d, "content_index")}]
			if !ok {
				return nil
			}
			a := mapOf(d["annotation"])
			parts[i].Citations = append(parts[i].Citations, Citation{Raw: raw(a), URL: str(a, "url"), Title: str(a, "title")})
		case "response.output_text.done", "response.refusal.done", "response.content_part.done":
			i, ok := content[[2]int{oi, num(d, "content_index")}]
			if !ok {
				return nil
			}
			if t, ok := d["text"].(string); ok && parts[i].Type == PartText {
				parts[i].Text = t
			}
			if t, ok := d["refusal"].(string); ok && parts[i].Type == PartRefusal {
				parts[i].Text = t
			}
			if typ == "response.content_part.done" {
				return end(i)
			}
		case "response.function_call_arguments.delta":
			i, ok := items[oi]
			if !ok {
				return nil
			}
			args[i] += str(d, "delta")
			return emit(Event{Type: EvToolArgsDelta, Index: i, Text: str(d, "delta")})
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			i, ok := items[oi]
			if !ok {
				return nil
			}
			delta := str(d, "delta")
			if si := num(d, "summary_index"); typ == "response.reasoning_summary_text.delta" && si != summaries[i] {
				if summaries[i] >= 0 {
					delta = "\n\n" + delta
				}
				summaries[i] = si
			}
			parts[i].Summary += delta
			return emit(Event{Type: EvReasoningDelta, Index: i, Text: delta})
		case "response.output_item.done":
			item := mapOf(d["item"])
			switch str(item, "type") {
			case "message":
				var idx []int
				for k, i := range content {
					if k[0] == oi {
						idx = append(idx, i)
					}
				}
				sort.Ints(idx)
				for _, i := range idx {
					if err := end(i); err != nil {
						return err
					}
				}
			case "function_call":
				i, ok := items[oi]
				if !ok {
					return nil
				}
				a := str(item, "arguments")
				if a == "" {
					a = args[i]
				}
				parts[i].Input, parts[i].Raw = parseArgs(a)
				parts[i].ID = str(item, "call_id")
				parts[i].Name = str(item, "name")
				return end(i)
			case "reasoning":
				i, ok := items[oi]
				if !ok {
					return nil
				}
				rp := responsesReasoningPart(item)
				parts[i].Opaque = rp.Opaque
				if rp.Summary != "" {
					parts[i].Summary = rp.Summary
				}
				return end(i)
			default:
				i, ok := items[oi]
				if !ok {
					return nil
				}
				parts[i].Opaque = raw(item)
				return end(i)
			}
		case "response.completed", "response.incomplete":
			resp := mapOf(d["response"])
			if u := mapOf(resp["usage"]); u != nil {
				cached := num(mapOf(u["input_tokens_details"]), "cached_tokens")
				if err := emit(Event{Type: EvUsage, Usage: &UsageDelta{Input: intp(num(u, "input_tokens") - cached), Output: intp(num(u, "output_tokens")), CacheRead: intp(cached), Reasoning: intp(num(mapOf(u["output_tokens_details"]), "reasoning_tokens"))}}); err != nil {
					return err
				}
			}
			st := Stop{Reason: StopEnd, Raw: str(resp, "status")}
			if typ == "response.incomplete" {
				why := str(mapOf(resp["incomplete_details"]), "reason")
				st.Raw = why
				switch why {
				case "max_output_tokens":
					st.Reason = StopMaxTokens
				case "content_filter":
					st.Reason = StopContentFilter
				}
			} else if calls {
				st.Reason = StopToolCalls
			}
			final = &st
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := start(nil); err != nil {
		return err
	}
	for i := 0; i < next; i++ {
		if err := end(i); err != nil {
			return err
		}
	}
	if final == nil {
		return Errorf(502, "upstream_error", "provider stream ended without response.completed")
	}
	return emit(Event{Type: EvEnd, Stop: final})
}
