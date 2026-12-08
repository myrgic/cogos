package gateway

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Action is what the gateway does with a feature the request uses.
type Action string

const (
	Pass    Action = "pass"
	Emulate Action = "emulate"
	Degrade Action = "degrade"
	Reject  Action = "reject"
)

// FeatureInfo describes each feature for notes and errors.
var FeatureInfo = map[string]string{
	"tools":              "client tool definitions",
	"images":             "image inputs",
	"documents":          "document inputs",
	"tool_result_images": "images inside tool results",
	"tool_result_error":  "the error flag on tool results",
	"cache_marks":        "explicit prompt-cache breakpoints",
	"citations":          "document citations",
	"mid_system":         "system or developer instructions mid-conversation",
	"forced_tool_choice": "tool_choice required or a named tool",
	"n":                  "several candidates (n > 1)",
	"stop":               "stop sequences",
	"temperature":        "temperature",
	"top_p":              "top_p",
	"logprobs":           "log probabilities",
	"output_schema":      "structured output with a JSON schema",
	"json_object":        "JSON object mode",
	"effort":             "reasoning effort",
	"tool_hints":         "Messages-only tool hints",
	"parallel_tools":     "turning parallel tool calls off",
	"stage_context":      "stage events appended by the hub",
}

// The newest Claude models reject tool_choice any/tool (Claude API, Dec 2026).
var noForcedTool = regexp.MustCompile(`(opus-5-5|sonnet-5-5|fable-5-[12]|mythos-5-[12])`)

// DefaultFeatures is the feature table of a route: its provider kind's defaults with the
// route's overrides on top.
func DefaultFeatures(r Route) map[string]Action {
	var t map[string]Action
	switch r.Provider {
	case FormatAnthropic:
		forced := Pass
		if noForcedTool.MatchString(r.Model) {
			forced = Emulate
		}
		t = map[string]Action{
			"tools": Pass, "images": Pass, "documents": Pass, "tool_result_images": Pass, "tool_result_error": Pass,
			"cache_marks": Pass, "citations": Pass, "mid_system": Pass, "forced_tool_choice": forced,
			"n": Emulate, "stop": Pass,
			// API version 2026-10-21 rejects temperature, top_p and top_k on every model.
			"temperature": Degrade, "top_p": Degrade, "logprobs": Degrade,
			"output_schema": Pass, "json_object": Emulate, "effort": Pass, "tool_hints": Pass, "parallel_tools": Pass,
			"stage_context": Emulate,
		}
	case FormatChat:
		t = map[string]Action{
			"tools": Pass, "images": Pass, "documents": Emulate, "tool_result_images": Degrade, "tool_result_error": Emulate,
			"cache_marks": Emulate, "citations": Degrade, "mid_system": Pass, "forced_tool_choice": Pass,
			"n": Pass, "stop": Pass, "temperature": Pass, "top_p": Pass, "logprobs": Pass,
			"output_schema": Pass, "json_object": Pass, "effort": Pass, "tool_hints": Degrade, "parallel_tools": Pass,
			"stage_context": Emulate,
		}
	default:
		t = map[string]Action{
			"tools": Pass, "images": Pass, "documents": Emulate, "tool_result_images": Pass, "tool_result_error": Emulate,
			"cache_marks": Emulate, "citations": Degrade, "mid_system": Pass, "forced_tool_choice": Pass,
			"n": Emulate, "stop": Degrade, "temperature": Pass, "top_p": Pass, "logprobs": Degrade,
			"output_schema": Pass, "json_object": Pass, "effort": Pass, "tool_hints": Degrade, "parallel_tools": Pass,
			"stage_context": Emulate,
		}
	}
	for k, v := range r.Features {
		t[k] = v
	}
	return t
}

func eachPart(items []Item, fn func(*Part)) {
	for i := range items {
		for j := range items[i].Parts {
			p := &items[i].Parts[j]
			fn(p)
			for k := range p.Parts {
				fn(&p.Parts[k])
			}
		}
	}
}

// UsedFeatures lists the features a request actually uses.
func UsedFeatures(req *Request) map[string]bool {
	f := map[string]bool{}
	s := req.Settings
	if len(req.Tools) > 0 {
		f["tools"] = true
	}
	eachPart(req.Items, func(p *Part) {
		switch p.Type {
		case PartImage:
			f["images"] = true
		case PartDocument:
			f["documents"] = true
			if p.CitationsOn {
				f["citations"] = true
			}
		case PartCacheMark:
			f["cache_marks"] = true
		case PartStageContext:
			f["stage_context"] = true
		case PartText:
			if len(p.Citations) > 0 {
				f["citations"] = true
			}
		case PartToolResult:
			if p.IsError {
				f["tool_result_error"] = true
			}
			for _, x := range p.Parts {
				if x.Type == PartImage {
					f["tool_result_images"] = true
				}
			}
		}
	})
	seenNonSystem := false
	for _, it := range req.Items {
		if it.Role != RoleSystem {
			seenNonSystem = true
		} else if seenNonSystem {
			f["mid_system"] = true
		}
	}
	if s.ToolChoice != nil && (s.ToolChoice.Type == "required" || s.ToolChoice.Type == "tool") {
		f["forced_tool_choice"] = true
	}
	if s.N > 1 {
		f["n"] = true
	}
	if len(s.Stop) > 0 {
		f["stop"] = true
	}
	if s.Temperature != nil {
		f["temperature"] = true
	}
	if s.TopP != nil {
		f["top_p"] = true
	}
	if s.Logprobs {
		f["logprobs"] = true
	}
	if s.OutputSchema != nil {
		f["output_schema"] = true
	}
	if s.JSONObject {
		f["json_object"] = true
	}
	if s.Effort != "" {
		f["effort"] = true
	}
	for _, t := range req.Tools {
		if len(t.Hints) > 0 {
			f["tool_hints"] = true
		}
	}
	if s.ParallelTools != nil && !*s.ParallelTools {
		f["parallel_tools"] = true
	}
	return f
}

var effortAnthropic = map[string]string{"none": "low", "minimal": "low", "low": "low", "medium": "medium", "high": "high", "xhigh": "xhigh", "max": "max"}

// Plan is a negotiated request: a transformed copy, the action per used feature, and notes.
type Plan struct {
	Req      *Request
	Actions  map[string]Action
	Degraded []Degradation
}

func (p *Plan) note(feature string, a Action, why string) {
	p.Degraded = append(p.Degraded, Degradation{Feature: feature, Action: string(a), Why: why})
}

func clone(req *Request) *Request {
	b, _ := json.Marshal(req)
	var out Request
	_ = json.Unmarshal(b, &out)
	return &out
}

// Negotiate compares what the request uses with what the route carries and picks one
// action per feature. It returns a transformed copy; outbound adapters carry out the
// emulations that need wire knowledge (cache keys, document parts).
func Negotiate(in *Request, route Route) (*Plan, error) {
	req := clone(in)
	table := DefaultFeatures(route)
	used := UsedFeatures(req)
	strict := req.Meta.Strict || route.Pinned
	plan := &Plan{Req: req, Actions: map[string]Action{}}

	if route.Pinned && req.Meta.Inbound != route.Provider {
		return nil, Errorf(400, "pinned_route", "the route for %q is pinned to the %s format; this request came in as %s", req.Model, route.Provider, req.Meta.Inbound)
	}
	names := make([]string, 0, len(used))
	for f := range used {
		names = append(names, f)
	}
	sort.Strings(names)
	for _, f := range names {
		a, ok := table[f]
		if !ok {
			a = Degrade
		}
		if a == Degrade && strict {
			a = Reject
		}
		plan.Actions[f] = a
		if a == Reject {
			msg := fmt.Sprintf("the route for %q (%s) cannot carry %s", req.Model, route.Provider, info(f))
			if strict {
				msg += ", and strict mode turns degrades into rejects"
			}
			return nil, &Error{Status: 400, Code: "feature_rejected", Message: msg, Details: map[string]string{"feature": f}}
		}
	}

	FilterReasoning(req, route, plan)

	for _, h := range req.HostedTools {
		if h.Provider != route.Provider {
			return nil, Errorf(400, "hosted_tool", "hosted tool %q belongs to %s and the route for %q is %s; pin the provider or supply the tool from the hub", h.Type, h.Provider, req.Model, route.Provider)
		}
	}
	dropped := 0
	for i := range req.Items {
		kept := req.Items[i].Parts[:0]
		for _, p := range req.Items[i].Parts {
			if p.Type == PartServerTool && p.Provider != route.Provider {
				dropped++
				continue
			}
			kept = append(kept, p)
		}
		req.Items[i].Parts = kept
	}
	if dropped > 0 {
		plan.note("server_tool_replay", Degrade, fmt.Sprintf("omitted %d hosted-tool block(s) from another provider; they replay only to their own provider", dropped))
	}

	s := &req.Settings
	for _, f := range names {
		a := plan.Actions[f]
		if a == Pass {
			continue
		}
		switch f {
		case "temperature":
			s.Temperature = nil
			plan.note(f, a, fmt.Sprintf("temperature is not sent to %s", route.Provider))
		case "top_p":
			s.TopP = nil
			plan.note(f, a, fmt.Sprintf("top_p is not sent to %s", route.Provider))
		case "logprobs":
			s.Logprobs = false
			plan.note(f, a, fmt.Sprintf("%s returns no log probabilities here", route.Provider))
		case "stop":
			s.Stop = nil
			plan.note(f, a, fmt.Sprintf("%s has no stop sequences; the reply may run past them", route.Provider))
		case "tool_hints":
			for i := range req.Tools {
				req.Tools[i].Hints = nil
			}
			plan.note(f, a, "Messages-only tool hints were dropped")
		case "citations":
			eachPart(req.Items, func(p *Part) { p.Citations = nil; p.CitationsOn = false })
			plan.note(f, a, "document citations become plain text on this route")
		case "tool_result_images":
			eachPart(req.Items, func(p *Part) {
				if p.Type != PartToolResult {
					return
				}
				for k, x := range p.Parts {
					if x.Type == PartImage {
						p.Parts[k] = Part{Type: PartText, Text: "[image omitted: this route cannot carry images in tool results]"}
					}
				}
			})
			plan.note(f, a, "images in tool results were replaced with a text marker")
		case "tool_result_error":
			eachPart(req.Items, func(p *Part) {
				if p.Type != PartToolResult || !p.IsError {
					return
				}
				if len(p.Parts) > 0 && p.Parts[0].Type == PartText {
					p.Parts[0].Text = "Error: " + p.Parts[0].Text
				} else {
					p.Parts = append([]Part{{Type: PartText, Text: "Error:"}}, p.Parts...)
				}
			})
			plan.note(f, a, `tool errors were marked with an "Error:" prefix`)
		case "forced_tool_choice":
			which := "one of the available tools"
			if s.ToolChoice.Type == "tool" {
				which = "the tool `" + s.ToolChoice.Name + "`"
			}
			s.ToolChoice = &ToolChoice{Type: "auto"}
			req.Items = append(req.Items, Item{Role: RoleSystem, Parts: []Part{{Type: PartText, Text: "In this turn you must call " + which + ". Do not answer in text only."}}})
			plan.note(f, a, fmt.Sprintf("%s rejects forced tool choice; sent auto with an instruction naming %s", route.Model, which))
		case "json_object":
			s.JSONObject = false
			req.Items = append(req.Items, Item{Role: RoleSystem, Parts: []Part{{Type: PartText, Text: "Respond with a single valid JSON object and nothing else."}}})
			plan.note(f, a, "JSON mode emulated with an instruction")
		case "stage_context":
			eachPart(req.Items, func(p *Part) {
				if p.Type == PartStageContext {
					*p = Part{Type: PartText, Text: fmt.Sprintf("<stage_context rev=\"%d\">\n%s\n</stage_context>", p.Rev, string(p.Events))}
				}
			})
		case "cache_marks":
			for i := range req.Items {
				kept := req.Items[i].Parts[:0]
				for _, p := range req.Items[i].Parts {
					if p.Type != PartCacheMark {
						kept = append(kept, p)
					}
				}
				req.Items[i].Parts = kept
			}
			plan.note(f, a, "cache breakpoints became a prompt_cache_key derived from the conversation")
		case "documents":
			plan.note(f, a, "documents were sent as file or text inputs")
		case "n":
			if s.Stream {
				s.N = 1
				plan.Actions["n"] = Degrade
				plan.note(f, Degrade, "several candidates are emulated only for non-streaming calls; streamed one")
			} else {
				plan.note(f, a, fmt.Sprintf("n=%d emulated with parallel requests", s.N))
			}
		default:
			plan.note(f, a, info(f)+": "+string(a))
		}
	}
	if s.Effort != "" && route.Provider == FormatAnthropic {
		if m, ok := effortAnthropic[s.Effort]; ok && m != s.Effort {
			plan.note("effort", Emulate, fmt.Sprintf("effort %q mapped to %q", s.Effort, m))
			s.Effort = m
		}
	}
	if strict {
		var why []string
		for _, d := range plan.Degraded {
			if d.Action == string(Degrade) {
				why = append(why, d.Why)
			}
		}
		if len(why) > 0 {
			return nil, Errorf(400, "feature_rejected", "strict mode: %s", strings.Join(why, "; "))
		}
	}
	return plan, nil
}

func info(f string) string {
	if s, ok := FeatureInfo[f]; ok {
		return s
	}
	return f
}

// FilterReasoning applies the hard rule: reasoning goes back only to the provider and model
// that produced it, within its conversation. Reasoning that never passed through the gateway
// (no model recorded) is kept only for its own provider, which can only have produced it and
// checks it itself.
func FilterReasoning(req *Request, route Route, plan *Plan) {
	dropped, unknown := 0, 0
	for i := range req.Items {
		kept := req.Items[i].Parts[:0]
		for _, p := range req.Items[i].Parts {
			if p.Type == PartReasoning {
				switch {
				case p.Provider == "" || p.Provider != route.Provider || len(p.Opaque) == 0:
					dropped++
					continue
				case p.Model != "" && p.Model != route.Model:
					dropped++
					continue
				case p.Conversation != "" && req.Conversation != "" && p.Conversation != req.Conversation:
					dropped++
					continue
				case p.Model == "":
					unknown++
				}
			}
			kept = append(kept, p)
		}
		req.Items[i].Parts = kept
	}
	if dropped > 0 {
		plan.note("reasoning_replay", Degrade, fmt.Sprintf("omitted %d reasoning block(s) from another provider or model; they are kept for their own route", dropped))
	}
	if unknown > 0 {
		plan.note("reasoning_provenance", "note", fmt.Sprintf("%d reasoning block(s) did not pass through the gateway; sent to their own provider (%s), which checks them", unknown, route.Provider))
	}
}
