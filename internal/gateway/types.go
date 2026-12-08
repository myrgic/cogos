// Package gateway is the kernel's lossless inference gateway: one turn format that is a
// superset of Anthropic Messages, OpenAI Chat Completions and OpenAI Responses, an inbound
// and outbound adapter per format, per-feature negotiation, reasoning provenance and
// content-addressed read receipts. See docs/rfcs/0010-lossless-inference-gateway.md.
package gateway

import (
	"encoding/json"
	"fmt"
)

// Format names a wire format. Inbound formats are what the kernel serves; outbound
// formats are what a provider speaks.
type Format string

const (
	FormatAnthropic Format = "anthropic"
	FormatChat      Format = "openai-chat"
	FormatResponses Format = "openai-responses"
)

// Part types.
const (
	PartText         = "text"
	PartImage        = "image"
	PartDocument     = "document"
	PartToolCall     = "tool_call"
	PartToolResult   = "tool_result"
	PartReasoning    = "reasoning"
	PartServerTool   = "server_tool"
	PartCacheMark    = "cache_mark"
	PartStageContext = "stage_context"
	PartRefusal      = "refusal"
)

// Roles.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleSystem    = "system"
	RoleTool      = "tool"
)

// Source is an image or document source.
type Source struct {
	Kind      string `json:"kind"` // base64 | url | file | text
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
	FileID    string `json:"file_id,omitempty"`
	Text      string `json:"text,omitempty"`
	Filename  string `json:"filename,omitempty"`
}

// Citation keeps the original wire object so it round-trips to its own format.
type Citation struct {
	Raw       json.RawMessage `json:"raw"`
	CitedText string          `json:"cited_text,omitempty"`
	URL       string          `json:"url,omitempty"`
	Title     string          `json:"title,omitempty"`
}

// Part is one typed piece of an item. Only the fields of its Type are set.
type Part struct {
	Type string `json:"type"`

	Text      string     `json:"text,omitempty"`      // text, refusal
	Citations []Citation `json:"citations,omitempty"` // text

	Source       *Source         `json:"source,omitempty"` // image, document
	Detail       string          `json:"detail,omitempty"` // image
	Title        string          `json:"title,omitempty"`  // document
	Context      string          `json:"context,omitempty"`
	CitationsOn  bool            `json:"citations_on,omitempty"`
	ID           string          `json:"id,omitempty"`      // tool_call
	Name         string          `json:"name,omitempty"`    // tool_call
	Input        json.RawMessage `json:"input,omitempty"`   // tool_call: always a JSON value, never a string of JSON
	Raw          string          `json:"raw,omitempty"`     // tool_call: exact argument text when it was not valid JSON
	CallID       string          `json:"call_id,omitempty"` // tool_result
	Parts        []Part          `json:"parts,omitempty"`   // tool_result
	IsError      bool            `json:"is_error,omitempty"`
	Provider     Format          `json:"provider,omitempty"` // reasoning, server_tool ("" = unknown)
	Model        string          `json:"model,omitempty"`    // reasoning
	Conversation string          `json:"conversation,omitempty"`
	Summary      string          `json:"summary,omitempty"`
	Opaque       json.RawMessage `json:"opaque,omitempty"` // reasoning, server_tool
	Kind         string          `json:"kind,omitempty"`   // server_tool
	TTL          string          `json:"ttl,omitempty"`    // cache_mark
	Events       json.RawMessage `json:"events,omitempty"` // stage_context
	Rev          int64           `json:"rev,omitempty"`
}

// Item is one conversation entry.
type Item struct {
	Role  string `json:"role"`
	Parts []Part `json:"parts"`
}

// ToolDef is a client (function) tool.
type ToolDef struct {
	Name        string                     `json:"name"`
	Description string                     `json:"description,omitempty"`
	Schema      json.RawMessage            `json:"schema"`
	Strict      *bool                      `json:"strict,omitempty"`
	Hints       map[string]json.RawMessage `json:"hints,omitempty"` // Messages-only: eager_input_streaming, defer_loading, cache_control, ...
}

// HostedTool is a provider-run tool definition (web search, code execution, ...).
type HostedTool struct {
	Provider Format          `json:"provider"`
	Type     string          `json:"type"`
	Raw      json.RawMessage `json:"raw"`
}

// ToolChoice: auto, none, required, or tool (with Name).
type ToolChoice struct {
	Type string `json:"type"`
	Name string `json:"name,omitempty"`
}

// OutputSchema is structured output with a JSON schema.
type OutputSchema struct {
	Name   string          `json:"name,omitempty"`
	Schema json.RawMessage `json:"schema"`
	Strict bool            `json:"strict,omitempty"`
}

// Settings are the generation settings of a request.
type Settings struct {
	MaxOutput     int           `json:"max_output,omitempty"`
	Effort        string        `json:"effort,omitempty"`
	OutputSchema  *OutputSchema `json:"output_schema,omitempty"`
	JSONObject    bool          `json:"json_object,omitempty"`
	ToolChoice    *ToolChoice   `json:"tool_choice,omitempty"`
	ParallelTools *bool         `json:"parallel_tools,omitempty"`
	Stop          []string      `json:"stop,omitempty"`
	N             int           `json:"n,omitempty"`
	Temperature   *float64      `json:"temperature,omitempty"`
	TopP          *float64      `json:"top_p,omitempty"`
	Logprobs      bool          `json:"logprobs,omitempty"`
	Stream        bool          `json:"stream"`
	// Passthrough holds inbound fields with no core field. They are sent only to a
	// provider that speaks the inbound format.
	Passthrough map[string]json.RawMessage `json:"passthrough,omitempty"`
	// Headers holds inbound headers that only make sense in the same format (anthropic-beta).
	Headers map[string]string `json:"headers,omitempty"`
}

// Meta is request metadata that never reaches a model.
type Meta struct {
	Inbound            Format `json:"inbound"`
	Strict             bool   `json:"strict,omitempty"`
	Agent              string `json:"agent,omitempty"`
	PreviousResponseID string `json:"previous_response_id,omitempty"`
	Store              *bool  `json:"store,omitempty"`
	IncludeUsage       bool   `json:"include_usage,omitempty"`
}

// Request is one model call in the turn format.
type Request struct {
	Model        string       `json:"model"`
	Conversation string       `json:"conversation,omitempty"`
	Instructions string       `json:"instructions,omitempty"`
	Items        []Item       `json:"items"`
	Tools        []ToolDef    `json:"tools,omitempty"`
	HostedTools  []HostedTool `json:"hosted_tools,omitempty"`
	Settings     Settings     `json:"settings"`
	Meta         Meta         `json:"meta"`
}

// Stop reasons.
const (
	StopEnd           = "end"
	StopMaxTokens     = "max_tokens"
	StopToolCalls     = "tool_calls"
	StopRefusal       = "refusal"
	StopPause         = "pause"
	StopSequence      = "stop_sequence"
	StopContentFilter = "content_filter"
)

// Stop says why a reply ended. Raw is the provider's own value.
type Stop struct {
	Reason string          `json:"reason"`
	Raw    string          `json:"raw,omitempty"`
	Detail json.RawMessage `json:"detail,omitempty"`
}

// Usage counts tokens. Input excludes cache reads and writes (Anthropic semantics).
type Usage struct {
	Input      int `json:"input"`
	Output     int `json:"output"`
	CacheRead  int `json:"cache_read"`
	CacheWrite int `json:"cache_write"`
	Reasoning  int `json:"reasoning"`
}

// Degradation records a feature that did not pass through unchanged.
type Degradation struct {
	Feature string `json:"feature"`
	Action  string `json:"action"` // emulate | degrade | note
	Why     string `json:"why"`
}

// Reply is a finished model reply.
type Reply struct {
	ID         string        `json:"id"`
	Model      string        `json:"model"`
	Items      []Item        `json:"items"`
	Stop       Stop          `json:"stop"`
	Usage      Usage         `json:"usage"`
	Degraded   []Degradation `json:"degraded,omitempty"`
	Candidates []*Reply      `json:"candidates,omitempty"`
}

// Parts returns all parts of the reply's items.
func (r *Reply) Parts() []Part {
	var out []Part
	for _, it := range r.Items {
		out = append(out, it.Parts...)
	}
	return out
}

// Event types.
const (
	EvStart          = "start"
	EvPartStart      = "part_start"
	EvTextDelta      = "text_delta"
	EvToolArgsDelta  = "tool_args_delta"
	EvReasoningDelta = "reasoning_delta"
	EvPartEnd        = "part_end"
	EvUsage          = "usage"
	EvEnd            = "end"
	EvError          = "error"
)

// Event is one core stream event. Index is the part's index in the reply's assistant item.
type Event struct {
	Type  string      `json:"type"`
	ID    string      `json:"id,omitempty"`
	Model string      `json:"model,omitempty"`
	Index int         `json:"index"`
	Part  *Part       `json:"part,omitempty"`
	Text  string      `json:"text,omitempty"`
	Usage *UsageDelta `json:"usage,omitempty"`
	Stop  *Stop       `json:"stop,omitempty"`
	Err   error       `json:"-"`
}

// UsageDelta sets only the fields that are non-nil.
type UsageDelta struct {
	Input, Output, CacheRead, CacheWrite, Reasoning *int
}

// Error is a gateway error with an HTTP status.
type Error struct {
	Status  int
	Code    string
	Message string
	Details any
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

// Errorf builds an *Error.
func Errorf(status int, code, format string, args ...any) *Error {
	return &Error{Status: status, Code: code, Message: fmt.Sprintf(format, args...)}
}

func intp(v int) *int { return &v }
