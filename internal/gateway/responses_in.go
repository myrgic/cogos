package gateway

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
)

// responsesIn serves the OpenAI Responses shape (POST /v1/responses).
type responsesIn struct{}

func (responsesIn) Format() Format { return FormatResponses }

var responsesCoreKeys = map[string]bool{"model": true, "input": true, "instructions": true, "tools": true, "tool_choice": true,
	"parallel_tool_calls": true, "reasoning": true, "max_output_tokens": true, "text": true, "temperature": true, "top_p": true,
	"store": true, "previous_response_id": true, "conversation": true, "stream": true, "include": true, "top_logprobs": true,
	"stream_options": true}

// responsesContentParts reads message content: a string or a list of input/output parts.
func responsesContentParts(v any) []Part {
	if s, ok := v.(string); ok {
		return []Part{{Type: PartText, Text: s}}
	}
	var out []Part
	for _, x := range listOf(v) {
		xm := mapOf(x)
		switch str(xm, "type") {
		case "input_text", "output_text", "text":
			p := Part{Type: PartText, Text: str(xm, "text")}
			for _, a := range listOf(xm["annotations"]) {
				am := mapOf(a)
				p.Citations = append(p.Citations, Citation{Raw: raw(a), URL: str(am, "url"), Title: str(am, "title")})
			}
			out = append(out, p)
		case "refusal":
			out = append(out, Part{Type: PartRefusal, Text: str(xm, "refusal")})
		case "input_image":
			if fid := str(xm, "file_id"); fid != "" {
				out = append(out, Part{Type: PartImage, Source: &Source{Kind: "file", FileID: fid}, Detail: str(xm, "detail")})
			} else {
				out = append(out, imageFromURL(str(xm, "image_url"), str(xm, "detail")))
			}
		case "input_file":
			name := str(xm, "filename")
			switch {
			case str(xm, "file_data") != "":
				fd := str(xm, "file_data")
				if m := dataURLRe.FindStringSubmatch(fd); m != nil {
					out = append(out, Part{Type: PartDocument, Source: &Source{Kind: "base64", MediaType: m[1], Data: m[2], Filename: name}, Title: name})
				} else {
					out = append(out, Part{Type: PartDocument, Source: &Source{Kind: "base64", MediaType: "application/pdf", Data: fd, Filename: name}, Title: name})
				}
			case str(xm, "file_url") != "":
				out = append(out, Part{Type: PartDocument, Source: &Source{Kind: "url", URL: str(xm, "file_url"), Filename: name}, Title: name})
			default:
				out = append(out, Part{Type: PartDocument, Source: &Source{Kind: "file", FileID: str(xm, "file_id"), Filename: name}, Title: name})
			}
		}
	}
	return out
}

// responsesReasoningPart keeps a Responses reasoning item whole as the opaque token.
func responsesReasoningPart(item map[string]any) Part {
	var sum []string
	for _, s := range listOf(item["summary"]) {
		sum = append(sum, str(mapOf(s), "text"))
	}
	if len(sum) == 0 {
		for _, c := range listOf(item["content"]) {
			sum = append(sum, str(mapOf(c), "text"))
		}
	}
	op := map[string]any{}
	for k, v := range item {
		if k != "status" {
			op[k] = v
		}
	}
	return Part{Type: PartReasoning, Provider: FormatResponses, Summary: strings.Join(sum, "\n\n"), Opaque: raw(op)}
}

func (responsesIn) Parse(body []byte, h http.Header) (*Request, error) {
	b, err := decode(body)
	if err != nil {
		return nil, Errorf(400, "invalid_request", "body must be a JSON object: %v", err)
	}
	req := &Request{Model: str(b, "model"), Instructions: str(b, "instructions"), Meta: Meta{Inbound: FormatResponses}}
	var items []any
	switch in := b["input"].(type) {
	case string:
		items = []any{obj{"type": "message", "role": "user", "content": in}}
	case []any:
		items = in
	case nil:
	default:
		return nil, Errorf(400, "invalid_request", "input must be a string or an array of items")
	}
	add := func(role string, p Part) {
		if n := len(req.Items); n > 0 && req.Items[n-1].Role == role && role != RoleUser && role != RoleSystem {
			req.Items[n-1].Parts = append(req.Items[n-1].Parts, p)
			return
		}
		req.Items = append(req.Items, Item{Role: role, Parts: []Part{p}})
	}
	var sys []string
	leading := true
	for _, x := range items {
		xm := mapOf(x)
		typ := str(xm, "type")
		if typ == "" && xm["role"] != nil {
			typ = "message"
		}
		if typ == "message" {
			switch role := str(xm, "role"); role {
			case "system", "developer":
				t := joinText(responsesContentParts(xm["content"]))
				if leading {
					sys = append(sys, t)
				} else {
					req.Items = append(req.Items, Item{Role: RoleSystem, Parts: []Part{{Type: PartText, Text: t}}})
				}
			case "assistant":
				leading = false
				for _, p := range responsesContentParts(xm["content"]) {
					add(RoleAssistant, p)
				}
			default:
				leading = false
				req.Items = append(req.Items, Item{Role: RoleUser, Parts: responsesContentParts(xm["content"])})
			}
			continue
		}
		leading = false
		switch typ {
		case "function_call":
			in, rawText := parseArgs(str(xm, "arguments"))
			add(RoleAssistant, Part{Type: PartToolCall, ID: str(xm, "call_id"), Name: str(xm, "name"), Input: in, Raw: rawText})
		case "function_call_output":
			res := Part{Type: PartToolResult, CallID: str(xm, "call_id")}
			res.Parts = responsesContentParts(xm["output"])
			add(RoleTool, res)
		case "reasoning":
			add(RoleAssistant, responsesReasoningPart(xm))
		default:
			// Hosted tool calls and their outputs, item references and anything newer stay
			// opaque; they replay only to a Responses provider.
			role := RoleAssistant
			if strings.HasSuffix(typ, "_output") {
				role = RoleUser
			}
			add(role, Part{Type: PartServerTool, Provider: FormatResponses, Kind: typ, ID: str(xm, "id"), Opaque: raw(x)})
		}
	}
	if len(sys) > 0 {
		if req.Instructions != "" {
			sys = append([]string{req.Instructions}, sys...)
		}
		req.Instructions = strings.Join(sys, "\n\n")
	}
	for _, t := range listOf(b["tools"]) {
		tm := mapOf(t)
		if str(tm, "type") != "function" {
			req.HostedTools = append(req.HostedTools, HostedTool{Provider: FormatResponses, Type: str(tm, "type"), Raw: raw(t)})
			continue
		}
		td := ToolDef{Name: str(tm, "name"), Description: str(tm, "description"), Schema: raw(tm["parameters"])}
		if tm["parameters"] == nil {
			td.Schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		if st, ok := tm["strict"].(bool); ok {
			td.Strict = &st
		}
		req.Tools = append(req.Tools, td)
	}
	s := &req.Settings
	switch tc := b["tool_choice"].(type) {
	case string:
		s.ToolChoice = &ToolChoice{Type: tc}
	case map[string]any:
		if str(tc, "type") == "function" {
			s.ToolChoice = &ToolChoice{Type: "tool", Name: str(tc, "name")}
		} else if s.Passthrough == nil {
			s.Passthrough = map[string]json.RawMessage{"tool_choice": raw(tc)}
		} else {
			s.Passthrough["tool_choice"] = raw(tc)
		}
	}
	if p, ok := b["parallel_tool_calls"].(bool); ok {
		s.ParallelTools = &p
	}
	if r := mapOf(b["reasoning"]); r != nil {
		s.Effort = str(r, "effort")
		if sm := str(r, "summary"); sm != "" {
			if s.Passthrough == nil {
				s.Passthrough = map[string]json.RawMessage{}
			}
			s.Passthrough["__reasoning_summary"] = raw(sm)
		}
	}
	s.MaxOutput = num(b, "max_output_tokens")
	if t := mapOf(b["text"]); t != nil {
		f := mapOf(t["format"])
		switch str(f, "type") {
		case "json_schema":
			st, _ := f["strict"].(bool)
			s.OutputSchema = &OutputSchema{Name: str(f, "name"), Schema: raw(f["schema"]), Strict: st}
		case "json_object":
			s.JSONObject = true
		}
		if v := str(t, "verbosity"); v != "" {
			if s.Passthrough == nil {
				s.Passthrough = map[string]json.RawMessage{}
			}
			s.Passthrough["__text_verbosity"] = raw(v)
		}
	}
	if v, ok := b["temperature"].(float64); ok {
		s.Temperature = &v
	}
	if v, ok := b["top_p"].(float64); ok {
		s.TopP = &v
	}
	if num(b, "top_logprobs") > 0 {
		s.Logprobs = true
	}
	s.Stream, _ = b["stream"].(bool)
	if st, ok := b["store"].(bool); ok {
		req.Meta.Store = &st
	}
	req.Meta.PreviousResponseID = str(b, "previous_response_id")
	switch c := b["conversation"].(type) {
	case string:
		req.Conversation = c
	case map[string]any:
		req.Conversation = str(c, "id")
	}
	req.Meta.IncludeUsage = true
	for k, v := range b {
		if !responsesCoreKeys[k] {
			if s.Passthrough == nil {
				s.Passthrough = map[string]json.RawMessage{}
			}
			s.Passthrough[k] = raw(v)
		}
	}
	if req.Model == "" {
		return nil, Errorf(400, "invalid_request", "model is required")
	}
	return req, nil
}

// responsesUsage renders usage; Responses counts cached tokens inside input_tokens.
func responsesUsage(u Usage) obj {
	in := u.Input + u.CacheRead + u.CacheWrite
	return obj{"input_tokens": in, "input_tokens_details": obj{"cached_tokens": u.CacheRead},
		"output_tokens": u.Output, "output_tokens_details": obj{"reasoning_tokens": u.Reasoning}, "total_tokens": in + u.Output}
}

// itemID is a stable output item id, the same in a stream and in the stored response.
func itemID(prefix, responseID string, i int) string {
	return prefix + "_" + sha(responseID + "#" + strconv.Itoa(i))[:32]
}

func responsesAnnotations(cs []Citation, text string) []any {
	out := []any{}
	for _, c := range cs {
		var m map[string]any
		_ = json.Unmarshal(c.Raw, &m)
		switch str(m, "type") {
		case "url_citation", "file_citation", "container_file_citation", "file_path":
			out = append(out, m)
			continue
		}
		if c.URL != "" {
			out = append(out, obj{"type": "url_citation", "url": c.URL, "title": c.Title, "start_index": 0, "end_index": len(text)})
		}
	}
	return out
}

// responsesOutput renders a reply's parts as Responses output items. Reasoning and hosted
// tool items appear only when they came from a Responses provider.
func responsesOutput(r *Reply, responseID string) []any {
	var out []any
	var msg obj
	var content []any
	flush := func() {
		if msg != nil {
			msg["content"] = content
			out = append(out, msg)
			msg, content = nil, nil
		}
	}
	for i, p := range r.Parts() {
		switch p.Type {
		case PartText, PartRefusal:
			if msg == nil {
				msg = obj{"type": "message", "id": itemID("msg", responseID, i), "status": "completed", "role": "assistant"}
				content = []any{}
			}
			if p.Type == PartText {
				content = append(content, obj{"type": "output_text", "text": p.Text, "annotations": responsesAnnotations(p.Citations, p.Text), "logprobs": []any{}})
			} else {
				content = append(content, obj{"type": "refusal", "refusal": p.Text})
			}
		case PartToolCall:
			flush()
			out = append(out, obj{"type": "function_call", "id": itemID("fc", responseID, i), "call_id": p.ID, "name": p.Name, "arguments": argsText(p), "status": "completed"})
		case PartReasoning:
			flush()
			if Carries(FormatResponses, p) {
				out = append(out, responsesReasoningItem(p))
			}
		case PartServerTool:
			flush()
			if p.Provider == FormatResponses && len(p.Opaque) > 0 {
				out = append(out, json.RawMessage(p.Opaque))
			}
		}
	}
	flush()
	if out == nil {
		out = []any{}
	}
	return out
}

func responsesReasoningItem(p Part) obj {
	var m map[string]any
	_ = json.Unmarshal(p.Opaque, &m)
	if m == nil {
		m = map[string]any{}
	}
	m["type"] = "reasoning"
	if _, ok := m["summary"]; !ok {
		sum := []any{}
		if p.Summary != "" {
			sum = append(sum, obj{"type": "summary_text", "text": p.Summary})
		}
		m["summary"] = sum
	}
	return m
}

var responsesIncomplete = map[string]string{StopMaxTokens: "max_output_tokens", StopContentFilter: "content_filter", StopRefusal: "content_filter"}

// responseObject is the full Responses object for a reply.
func responseObject(r *Reply, req *Request, ctx RenderCtx, status string) obj {
	var incomplete any
	if status == "" {
		status = "completed"
		if why, ok := responsesIncomplete[r.Stop.Reason]; ok && r.Stop.Reason != StopRefusal {
			status = "incomplete"
			incomplete = obj{"reason": why}
		}
	}
	var output []any
	if r != nil && status != "in_progress" {
		output = responsesOutput(r, ctx.ResponseID)
	} else {
		output = []any{}
	}
	o := obj{"id": ctx.ResponseID, "object": "response", "created_at": ctx.Created, "status": status, "model": ctx.Model,
		"output": output, "error": nil, "incomplete_details": incomplete, "instructions": nilIfEmpty(req.Instructions),
		"previous_response_id": nilIfEmpty(req.Meta.PreviousResponseID), "store": req.Meta.Store == nil || *req.Meta.Store,
		"_meta": obj{"degraded": ctx.Degraded, "receipt": ctx.Receipt}}
	if req.Conversation != "" {
		o["conversation"] = obj{"id": req.Conversation}
	}
	if r != nil && status != "in_progress" {
		o["usage"] = responsesUsage(r.Usage)
		var text strings.Builder
		for _, p := range r.Parts() {
			if p.Type == PartText {
				text.WriteString(p.Text)
			}
		}
		o["output_text"] = text.String()
	} else {
		o["usage"] = nil
	}
	return o
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (responsesIn) Render(r *Reply, req *Request, ctx RenderCtx) any {
	return responseObject(r, req, ctx, "")
}

func (responsesIn) ErrorBody(e *Error) any {
	return obj{"error": obj{"message": e.Message, "type": e.Code, "param": nil, "code": e.Code}}
}

// responsesStream renders core events as Responses streaming events.
type responsesStream struct {
	req     *Request
	ctx     RenderCtx
	seq     int
	acc     *Accumulator
	out     int            // next output_index
	outIdx  map[int]int    // part index -> output_index
	content map[int]int    // part index -> content_index within the open message
	msg     obj            // open message item
	msgOut  int            // its output_index
	msgN    int            // content parts in it
	skip    map[int]bool   // parts not shown in this format
	args    map[int]string // streamed arguments
	rsID    map[int]string // reasoning item ids
	started bool
}

func (responsesIn) Stream(req *Request, ctx RenderCtx) StreamRenderer {
	return &responsesStream{req: req, ctx: ctx, acc: NewAccumulator(), outIdx: map[int]int{}, content: map[int]int{}, skip: map[int]bool{}, args: map[int]string{}, rsID: map[int]string{}}
}

func (s *responsesStream) ev(typ string, fields obj) []byte {
	fields["type"] = typ
	fields["sequence_number"] = s.seq
	s.seq++
	return sseFrame(typ, fields)
}

func (s *responsesStream) closeMsg() [][]byte {
	if s.msg == nil {
		return nil
	}
	r := s.acc.Reply()
	var content []any
	for i, p := range r.Parts() {
		if _, ok := s.content[i]; ok && s.outIdx[i] == s.msgOut {
			if p.Type == PartText {
				content = append(content, obj{"type": "output_text", "text": p.Text, "annotations": responsesAnnotations(p.Citations, p.Text), "logprobs": []any{}})
			} else {
				content = append(content, obj{"type": "refusal", "refusal": p.Text})
			}
		}
	}
	s.msg["status"] = "completed"
	s.msg["content"] = content
	f := s.ev("response.output_item.done", obj{"output_index": s.msgOut, "item": s.msg})
	s.msg = nil
	return [][]byte{f}
}

func (s *responsesStream) Frames(ev Event) [][]byte {
	var out [][]byte
	if !s.started {
		s.started = true
		base := responseObject(nil, s.req, s.ctx, "in_progress")
		out = append(out, s.ev("response.created", obj{"response": base}), s.ev("response.in_progress", obj{"response": base}))
	}
	s.acc.Push(ev)
	i := ev.Index
	switch ev.Type {
	case EvPartStart:
		p := ev.Part
		switch p.Type {
		case PartText, PartRefusal:
			if s.msg == nil {
				s.msgOut = s.out
				s.out++
				s.msgN = 0
				s.msg = obj{"type": "message", "id": itemID("msg", s.ctx.ResponseID, i), "status": "in_progress", "role": "assistant", "content": []any{}}
				out = append(out, s.ev("response.output_item.added", obj{"output_index": s.msgOut, "item": s.msg}))
			}
			s.outIdx[i] = s.msgOut
			s.content[i] = s.msgN
			s.msgN++
			part := obj{"type": "output_text", "text": "", "annotations": []any{}, "logprobs": []any{}}
			if p.Type == PartRefusal {
				part = obj{"type": "refusal", "refusal": ""}
			}
			out = append(out, s.ev("response.content_part.added", obj{"item_id": s.msg["id"], "output_index": s.msgOut, "content_index": s.content[i], "part": part}))
		case PartToolCall:
			out = append(out, s.closeMsg()...)
			s.outIdx[i] = s.out
			s.out++
			out = append(out, s.ev("response.output_item.added", obj{"output_index": s.outIdx[i], "item": obj{"type": "function_call", "id": itemID("fc", s.ctx.ResponseID, i), "call_id": p.ID, "name": p.Name, "arguments": "", "status": "in_progress"}}))
		case PartReasoning:
			out = append(out, s.closeMsg()...)
			if p.Provider != FormatResponses {
				s.skip[i] = true
				break
			}
			s.outIdx[i] = s.out
			s.out++
			id := ""
			if len(p.Opaque) > 0 {
				id = str(mapOf(decodeAny(p.Opaque)), "id")
			}
			if id == "" {
				id = itemID("rs", s.ctx.ResponseID, i)
			}
			s.rsID[i] = id
			out = append(out, s.ev("response.output_item.added", obj{"output_index": s.outIdx[i], "item": obj{"type": "reasoning", "id": id, "summary": []any{}}}),
				s.ev("response.reasoning_summary_part.added", obj{"item_id": id, "output_index": s.outIdx[i], "summary_index": 0, "part": obj{"type": "summary_text", "text": ""}}))
		default:
			out = append(out, s.closeMsg()...)
			if p.Type != PartServerTool || p.Provider != FormatResponses {
				s.skip[i] = true
			}
		}
	case EvTextDelta:
		if c, ok := s.content[i]; ok && s.msg != nil && ev.Text != "" {
			typ := "response.output_text.delta"
			if p := s.acc.at(i); p != nil && p.Type == PartRefusal {
				typ = "response.refusal.delta"
			}
			out = append(out, s.ev(typ, obj{"item_id": s.msg["id"], "output_index": s.msgOut, "content_index": c, "delta": ev.Text, "logprobs": []any{}}))
		}
	case EvToolArgsDelta:
		if o, ok := s.outIdx[i]; ok && ev.Text != "" {
			s.args[i] += ev.Text
			out = append(out, s.ev("response.function_call_arguments.delta", obj{"item_id": itemID("fc", s.ctx.ResponseID, i), "output_index": o, "delta": ev.Text}))
		}
	case EvReasoningDelta:
		if o, ok := s.outIdx[i]; ok && !s.skip[i] {
			out = append(out, s.ev("response.reasoning_summary_text.delta", obj{"item_id": s.reasoningID(i), "output_index": o, "summary_index": 0, "delta": ev.Text}))
		}
	case EvPartEnd:
		p := *ev.Part
		if s.skip[i] {
			break
		}
		switch p.Type {
		case PartText, PartRefusal:
			c, ok := s.content[i]
			if !ok || s.msg == nil {
				break
			}
			if p.Type == PartText {
				out = append(out, s.ev("response.output_text.done", obj{"item_id": s.msg["id"], "output_index": s.msgOut, "content_index": c, "text": p.Text, "logprobs": []any{}}),
					s.ev("response.content_part.done", obj{"item_id": s.msg["id"], "output_index": s.msgOut, "content_index": c, "part": obj{"type": "output_text", "text": p.Text, "annotations": responsesAnnotations(p.Citations, p.Text), "logprobs": []any{}}}))
			} else {
				out = append(out, s.ev("response.refusal.done", obj{"item_id": s.msg["id"], "output_index": s.msgOut, "content_index": c, "refusal": p.Text}),
					s.ev("response.content_part.done", obj{"item_id": s.msg["id"], "output_index": s.msgOut, "content_index": c, "part": obj{"type": "refusal", "refusal": p.Text}}))
			}
		case PartToolCall:
			o := s.outIdx[i]
			id := itemID("fc", s.ctx.ResponseID, i)
			a := argsText(p)
			if s.args[i] == "" {
				out = append(out, s.ev("response.function_call_arguments.delta", obj{"item_id": id, "output_index": o, "delta": a}))
			}
			out = append(out, s.ev("response.function_call_arguments.done", obj{"item_id": id, "output_index": o, "arguments": a}),
				s.ev("response.output_item.done", obj{"output_index": o, "item": obj{"type": "function_call", "id": id, "call_id": p.ID, "name": p.Name, "arguments": a, "status": "completed"}}))
		case PartReasoning:
			o := s.outIdx[i]
			item := responsesReasoningItem(p)
			id := s.reasoningID(i)
			item["id"] = id
			out = append(out, s.ev("response.reasoning_summary_text.done", obj{"item_id": id, "output_index": o, "summary_index": 0, "text": p.Summary}),
				s.ev("response.reasoning_summary_part.done", obj{"item_id": id, "output_index": o, "summary_index": 0, "part": obj{"type": "summary_text", "text": p.Summary}}),
				s.ev("response.output_item.done", obj{"output_index": o, "item": item}))
		case PartServerTool:
			o := s.out
			s.out++
			var item any = json.RawMessage(p.Opaque)
			out = append(out, s.ev("response.output_item.added", obj{"output_index": o, "item": item}), s.ev("response.output_item.done", obj{"output_index": o, "item": item}))
		}
	case EvEnd:
		out = append(out, s.closeMsg()...)
		r := s.acc.Reply()
		final := responseObject(r, s.req, s.ctx, "")
		typ := "response.completed"
		if final["status"] == "incomplete" {
			typ = "response.incomplete"
		}
		out = append(out, s.ev(typ, obj{"response": final}))
	case EvError:
		out = append(out, s.closeMsg()...)
		failed := responseObject(nil, s.req, s.ctx, "failed")
		failed["error"] = obj{"code": "server_error", "message": ev.Err.Error()}
		out = append(out, s.ev("response.failed", obj{"response": failed}))
	}
	return out
}

// reasoningID is the id of a streamed reasoning item: the provider's own when it has one.
func (s *responsesStream) reasoningID(i int) string {
	if id := s.rsID[i]; id != "" {
		return id
	}
	return itemID("rs", s.ctx.ResponseID, i)
}

func decodeAny(b []byte) any {
	var v any
	_ = json.Unmarshal(b, &v)
	return v
}
