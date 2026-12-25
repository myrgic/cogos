package engine

// OpenAI Responses API surface (POST /v1/responses).
//
// Design: a translating front end over the Chat Completions pipeline, the
// same way /v1/messages translates the Anthropic wire format. A Responses
// request is converted into an oaiChatRequest and handed to handleChat, so
// every rule that governs /v1/chat/completions applies here unchanged:
// model resolution (ResolveModelRequest), the per-provider deny policy, the
// unknown-model guard, client-tool admission (ledger L06), kernel-owned MCP
// tool execution, embodiment / context assembly, block + turn recording, and
// usage accounting. handleChat writes into a capturing ResponseWriter, and
// its output (one JSON body, or an SSE chunk stream) is re-rendered in the
// Responses shape: a "response" object, or the typed response.* event
// stream.
//
// Conversation state: previous_response_id is served from the
// content-addressed log, with no snapshot table (serve_responses_store.go).
// Each stored response's items and object are written to the blob store by
// content hash, and one hash-chained "response.stored" ledger event names
// them and the parent response. A follow-up request rebuilds the transcript
// by walking parent links and loading items by address. Instructions are NOT
// carried across turns, matching OpenAI. The turn itself is also recorded
// through the kernel's normal turn/block ledger by handleChat.
//
// Supported: string or item-array input; message items (user, assistant,
// system, developer) with input_text / output_text / input_image (URL or
// data URI) parts; function_call and function_call_output items; reasoning
// items (accepted and dropped); instructions; function tools; tool_choice
// (auto / none / required / {type:function,name}); max_output_tokens;
// temperature; top_p; parallel_tool_calls; user / safety_identifier;
// metadata (echoed); store; previous_response_id; stream. Also
// GET /v1/responses/{id} and DELETE /v1/responses/{id}.
//
// Refused with 400 rather than silently ignored: hosted/built-in tools
// (web_search, file_search, code_interpreter, computer use, mcp, custom,
// local_shell, ...), input_file parts, image file_id references,
// item_reference items, conversation, background, prompt templates, and
// structured text.format (json_schema / json_object).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ── wire types ───────────────────────────────────────────────────────────────

type responsesRequest struct {
	Model              string            `json:"model"`
	Input              json.RawMessage   `json:"input,omitempty"`
	Instructions       *string           `json:"instructions,omitempty"`
	Tools              []json.RawMessage `json:"tools,omitempty"`
	ToolChoice         json.RawMessage   `json:"tool_choice,omitempty"`
	MaxOutputTokens    *int              `json:"max_output_tokens,omitempty"`
	Temperature        *float64          `json:"temperature,omitempty"`
	TopP               *float64          `json:"top_p,omitempty"`
	ParallelToolCalls  *bool             `json:"parallel_tool_calls,omitempty"`
	Stream             bool              `json:"stream,omitempty"`
	PreviousResponseID string            `json:"previous_response_id,omitempty"`
	Store              *bool             `json:"store,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
	User               string            `json:"user,omitempty"`
	SafetyIdentifier   string            `json:"safety_identifier,omitempty"`
	Text               json.RawMessage   `json:"text,omitempty"`
	Reasoning          json.RawMessage   `json:"reasoning,omitempty"`

	// Present only so they can be refused explicitly.
	Conversation json.RawMessage `json:"conversation,omitempty"`
	Background   *bool           `json:"background,omitempty"`
	Prompt       json.RawMessage `json:"prompt,omitempty"`
}

type responsesFunctionTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
	Strict      *bool          `json:"strict,omitempty"`
}

// responsesInputItem is a lenient decode target for one element of the
// input array. Which fields matter depends on Type.
type responsesInputItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"`
	CallID    string          `json:"call_id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Arguments string          `json:"arguments,omitempty"`
	Output    json.RawMessage `json:"output,omitempty"`
}

type responsesInputPart struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	Refusal  string          `json:"refusal,omitempty"`
	ImageURL json.RawMessage `json:"image_url,omitempty"`
	FileID   string          `json:"file_id,omitempty"`
	Detail   string          `json:"detail,omitempty"`
}

type responsesOutputText struct {
	Type        string `json:"type"`
	Text        string `json:"text"`
	Annotations []any  `json:"annotations"`
}

// responsesOutputItem covers the two output item kinds the kernel produces:
// "message" (assistant text) and "function_call" (client-owned tool call).
type responsesOutputItem struct {
	Type      string                `json:"type"`
	ID        string                `json:"id"`
	Status    string                `json:"status"`
	Role      string                `json:"role,omitempty"`
	Content   []responsesOutputText `json:"content,omitempty"`
	CallID    string                `json:"call_id,omitempty"`
	Name      string                `json:"name,omitempty"`
	Arguments *string               `json:"arguments,omitempty"`
}

type responsesUsage struct {
	InputTokens         int                       `json:"input_tokens"`
	InputTokensDetails  responsesInputTokenDetail `json:"input_tokens_details"`
	OutputTokens        int                       `json:"output_tokens"`
	OutputTokensDetails responsesOutTokenDetail   `json:"output_tokens_details"`
	TotalTokens         int                       `json:"total_tokens"`
}

type responsesInputTokenDetail struct {
	CachedTokens     int `json:"cached_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
}

type responsesOutTokenDetail struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

type responsesError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type responsesIncomplete struct {
	Reason string `json:"reason"`
}

type responsesObject struct {
	ID                 string                `json:"id"`
	Object             string                `json:"object"`
	CreatedAt          int64                 `json:"created_at"`
	CompletedAt        *int64                `json:"completed_at"`
	Status             string                `json:"status"`
	Background         bool                  `json:"background"`
	Error              *responsesError       `json:"error"`
	IncompleteDetails  *responsesIncomplete  `json:"incomplete_details"`
	Instructions       *string               `json:"instructions"`
	MaxOutputTokens    *int                  `json:"max_output_tokens"`
	Model              string                `json:"model"`
	Output             []responsesOutputItem `json:"output"`
	ParallelToolCalls  bool                  `json:"parallel_tool_calls"`
	PreviousResponseID *string               `json:"previous_response_id"`
	Reasoning          json.RawMessage       `json:"reasoning"`
	Store              bool                  `json:"store"`
	Temperature        *float64              `json:"temperature"`
	Text               json.RawMessage       `json:"text"`
	ToolChoice         json.RawMessage       `json:"tool_choice"`
	Tools              []json.RawMessage     `json:"tools"`
	TopP               *float64              `json:"top_p"`
	Truncation         string                `json:"truncation"`
	Usage              *responsesUsage       `json:"usage"`
	User               *string               `json:"user"`
	Metadata           map[string]string     `json:"metadata"`

	// Cogos is the kernel's extension: this response's ledger permalink and
	// the content address of each item. Clients that don't know it ignore it.
	Cogos *responsesCogos `json:"cogos,omitempty"`
}

// ── request translation ──────────────────────────────────────────────────────

// responsesRequestError is a client error raised while translating a
// Responses request. It renders as an OpenAI-shaped invalid_request_error.
type responsesRequestError struct {
	status  int
	code    string
	param   string
	message string
}

func (e *responsesRequestError) Error() string { return e.message }

func badResponsesRequest(code, param, format string, args ...any) *responsesRequestError {
	return &responsesRequestError{
		status:  http.StatusBadRequest,
		code:    code,
		param:   param,
		message: fmt.Sprintf(format, args...),
	}
}

func writeResponsesRequestError(w http.ResponseWriter, e *responsesRequestError) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.status)
	var param any
	if e.param != "" {
		param = e.param
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": e.message,
			"type":    "invalid_request_error",
			"param":   param,
			"code":    e.code,
		},
	})
}

// validateResponsesRequest refuses features the kernel cannot honour, so a
// client never gets a silently degraded answer.
func validateResponsesRequest(req *responsesRequest) *responsesRequestError {
	if len(req.Conversation) > 0 && string(req.Conversation) != "null" {
		return badResponsesRequest("unsupported_parameter", "conversation",
			"conversation objects are not supported by this kernel; use previous_response_id")
	}
	if req.Background != nil && *req.Background {
		return badResponsesRequest("unsupported_parameter", "background",
			"background responses are not supported by this kernel")
	}
	if len(req.Prompt) > 0 && string(req.Prompt) != "null" {
		return badResponsesRequest("unsupported_parameter", "prompt",
			"prompt templates are not supported by this kernel")
	}
	if len(req.Text) > 0 && string(req.Text) != "null" {
		var text struct {
			Format *struct {
				Type string `json:"type"`
			} `json:"format"`
		}
		if err := json.Unmarshal(req.Text, &text); err != nil {
			return badResponsesRequest("invalid_value", "text", "text must be an object: %v", err)
		}
		if text.Format != nil && text.Format.Type != "" && text.Format.Type != "text" {
			return badResponsesRequest("unsupported_parameter", "text.format",
				"text.format type %q is not supported by this kernel; only \"text\"", text.Format.Type)
		}
	}
	if len(req.Input) == 0 || string(req.Input) == "null" {
		if req.PreviousResponseID == "" {
			return badResponsesRequest("missing_required_parameter", "input", "input is required")
		}
	}
	return nil
}

// responsesToolsToOpenAI converts function tools to the Chat Completions
// envelope. Any non-function (hosted) tool is refused: the kernel has no
// executor for web_search, file_search, code_interpreter and the like, and
// dropping one silently would change what the model is able to do.
func responsesToolsToOpenAI(raw []json.RawMessage) ([]oaiToolDefinition, *responsesRequestError) {
	var out []oaiToolDefinition
	for i, r := range raw {
		var t responsesFunctionTool
		if err := json.Unmarshal(r, &t); err != nil {
			return nil, badResponsesRequest("invalid_value", fmt.Sprintf("tools[%d]", i), "invalid tool: %v", err)
		}
		if t.Type != "function" {
			return nil, badResponsesRequest("unsupported_tool_type", fmt.Sprintf("tools[%d].type", i),
				"tool type %q is not supported by this kernel; only function tools are", t.Type)
		}
		if t.Name == "" {
			return nil, badResponsesRequest("missing_required_parameter", fmt.Sprintf("tools[%d].name", i),
				"function tool name is required")
		}
		out = append(out, oaiToolDefinition{
			Type: "function",
			Function: oaiToolFunction{
				Name:        t.Name,
				Description: t.Description,
				Parameters:  t.Parameters,
			},
		})
	}
	return out, nil
}

// responsesToolChoiceToOpenAI maps tool_choice to the Chat Completions form.
func responsesToolChoiceToOpenAI(raw json.RawMessage) (json.RawMessage, *responsesRequestError) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		switch s {
		case "auto", "none", "required":
			return raw, nil
		}
		return nil, badResponsesRequest("invalid_value", "tool_choice", "unsupported tool_choice %q", s)
	}
	var obj struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, badResponsesRequest("invalid_value", "tool_choice", "invalid tool_choice: %v", err)
	}
	if obj.Type != "function" || obj.Name == "" {
		return nil, badResponsesRequest("unsupported_parameter", "tool_choice",
			"tool_choice type %q is not supported by this kernel; use auto, none, required or a function", obj.Type)
	}
	out, _ := json.Marshal(map[string]any{
		"type":     "function",
		"function": map[string]string{"name": obj.Name},
	})
	return out, nil
}

// responsesContentToOpenAI converts message content (a string, or an array
// of input/output parts) to the Chat Completions content field. Text-only
// content collapses to a plain string; content with images becomes the
// multi-part array form that extractContentParts understands.
func responsesContentToOpenAI(raw json.RawMessage, param string) (json.RawMessage, *responsesRequestError) {
	if len(raw) == 0 || string(raw) == "null" {
		return mustMarshalString(""), nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return mustMarshalString(s), nil
	}
	var parts []responsesInputPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil, badResponsesRequest("invalid_value", param, "content must be a string or an array of parts: %v", err)
	}
	var (
		oaiParts []oaiContentPart
		texts    []string
		hasImage bool
	)
	for i, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text":
			oaiParts = append(oaiParts, oaiContentPart{Type: "text", Text: p.Text})
			texts = append(texts, p.Text)
		case "refusal":
			oaiParts = append(oaiParts, oaiContentPart{Type: "text", Text: p.Refusal})
			texts = append(texts, p.Refusal)
		case "input_image":
			url := ""
			if len(p.ImageURL) > 0 {
				// image_url is a plain string in the Responses API; accept the
				// Chat Completions {url} object too.
				if err := json.Unmarshal(p.ImageURL, &url); err != nil {
					var obj struct {
						URL string `json:"url"`
					}
					if json.Unmarshal(p.ImageURL, &obj) == nil {
						url = obj.URL
					}
				}
			}
			if url == "" {
				return nil, badResponsesRequest("unsupported_parameter", fmt.Sprintf("%s[%d]", param, i),
					"input_image needs an image_url (URL or data URI); file_id references are not supported by this kernel")
			}
			oaiParts = append(oaiParts, oaiContentPart{Type: "image_url", ImageURL: &oaiImageURL{URL: url, Detail: p.Detail}})
			hasImage = true
		default:
			return nil, badResponsesRequest("unsupported_content_type", fmt.Sprintf("%s[%d].type", param, i),
				"content part type %q is not supported by this kernel", p.Type)
		}
	}
	if !hasImage {
		return mustMarshalString(strings.Join(texts, "")), nil
	}
	out, _ := json.Marshal(oaiParts)
	return out, nil
}

// functionCallOutputText flattens a function_call_output's output, which is
// a string or an array of input_text parts. Any other part type (an image or
// file returned by a tool) is refused rather than silently dropped, since the
// tool message the kernel forwards carries text only.
func functionCallOutputText(raw json.RawMessage, param string) (string, *responsesRequestError) {
	if len(raw) == 0 {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}
	var parts []responsesInputPart
	if err := json.Unmarshal(raw, &parts); err == nil {
		var texts []string
		for i, p := range parts {
			if p.Type != "" && p.Type != "input_text" && p.Type != "output_text" {
				return "", badResponsesRequest("unsupported_content_type", fmt.Sprintf("%s[%d].type", param, i),
					"function_call_output part type %q is not supported by this kernel; only text", p.Type)
			}
			if p.Text != "" {
				texts = append(texts, p.Text)
			}
		}
		return strings.Join(texts, "\n"), nil
	}
	return string(raw), nil
}

// responsesInputToMessages converts the input field (a string, or an array
// of items) into Chat Completions messages. Consecutive function_call items
// fold into one assistant message's tool_calls (attached to a directly
// preceding assistant message when there is one), which is the shape every
// Chat Completions provider expects ahead of the role:"tool" results.
func responsesInputToMessages(raw json.RawMessage) ([]oaiMessage, *responsesRequestError) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return []oaiMessage{{Role: "user", Content: mustMarshalString(s)}}, nil
	}
	var items []responsesInputItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, badResponsesRequest("invalid_value", "input", "input must be a string or an array of items: %v", err)
	}

	var (
		out []oaiMessage
		// pendingCalls collects a run of function_call items; pendingOwner is
		// the index in out of the assistant message they attach to (-1 when
		// a fresh assistant message must be created).
		pendingCalls []oaiToolCall
		pendingOwner = -1
	)
	flushCalls := func() {
		if len(pendingCalls) == 0 {
			return
		}
		if pendingOwner >= 0 {
			var existing []oaiToolCall
			if len(out[pendingOwner].ToolCalls) > 0 {
				_ = json.Unmarshal(out[pendingOwner].ToolCalls, &existing)
			}
			existing = append(existing, pendingCalls...)
			rawCalls, _ := json.Marshal(existing)
			out[pendingOwner].ToolCalls = rawCalls
		} else {
			rawCalls, _ := json.Marshal(pendingCalls)
			out = append(out, oaiMessage{Role: "assistant", Content: mustMarshalString(""), ToolCalls: rawCalls})
		}
		pendingCalls = nil
		pendingOwner = -1
	}

	for i, it := range items {
		param := fmt.Sprintf("input[%d]", i)
		typ := it.Type
		if typ == "" && it.Role != "" {
			typ = "message" // EasyInputMessage: {role, content} with no type
		}
		switch typ {
		case "message":
			flushCalls()
			role := it.Role
			switch role {
			case "user", "assistant", "system":
			case "developer":
				role = "system"
			default:
				return nil, badResponsesRequest("invalid_value", param+".role", "unsupported message role %q", it.Role)
			}
			content, cerr := responsesContentToOpenAI(it.Content, param+".content")
			if cerr != nil {
				return nil, cerr
			}
			out = append(out, oaiMessage{Role: role, Content: content})
		case "function_call":
			if it.CallID == "" || it.Name == "" {
				return nil, badResponsesRequest("missing_required_parameter", param,
					"function_call items need call_id and name")
			}
			if len(pendingCalls) == 0 {
				pendingOwner = -1
				if n := len(out); n > 0 && out[n-1].Role == "assistant" {
					pendingOwner = n - 1
				}
			}
			args := it.Arguments
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			pendingCalls = append(pendingCalls, oaiToolCall{
				ID:       it.CallID,
				Type:     "function",
				Function: oaiToolCallFunc{Name: it.Name, Arguments: args},
			})
		case "function_call_output":
			flushCalls()
			if it.CallID == "" {
				return nil, badResponsesRequest("missing_required_parameter", param+".call_id",
					"function_call_output items need call_id")
			}
			text, perr := functionCallOutputText(it.Output, param+".output")
			if perr != nil {
				return nil, perr
			}
			out = append(out, oaiMessage{
				Role:       "tool",
				Content:    mustMarshalString(text),
				ToolCallID: it.CallID,
			})
		case "reasoning":
			// Reasoning items carry provider-private state the kernel's
			// providers cannot consume; drop them rather than fail the turn.
		default:
			return nil, badResponsesRequest("unsupported_input_item", param+".type",
				"input item type %q is not supported by this kernel", typ)
		}
	}
	flushCalls()
	return out, nil
}

// ── handler ──────────────────────────────────────────────────────────────────

// responsesSurfaceKey marks a request context as arriving via /v1/responses
// so handleChat can label the request source for attribution.
type responsesSurfaceKey struct{}

func isResponsesSurface(ctx context.Context) bool {
	v, _ := ctx.Value(responsesSurfaceKey{}).(bool)
	return v
}

// handleResponses is POST /v1/responses.
func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	body, err := readLimitedBody(w, r, maxInferenceRequestBodyBytes)
	if err != nil {
		if errors.Is(err, errRequestBodyTooLarge) {
			writeResponsesRequestError(w, &responsesRequestError{
				status: http.StatusRequestEntityTooLarge, code: "request_too_large", message: err.Error(),
			})
			return
		}
		writeResponsesRequestError(w, badResponsesRequest("invalid_request", "", "read body: %v", err))
		return
	}
	var req responsesRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeResponsesRequestError(w, badResponsesRequest("invalid_json", "", "parse body: %v", err))
		return
	}
	if verr := validateResponsesRequest(&req); verr != nil {
		writeResponsesRequestError(w, verr)
		return
	}
	tools, terr := responsesToolsToOpenAI(req.Tools)
	if terr != nil {
		writeResponsesRequestError(w, terr)
		return
	}
	toolChoice, tcerr := responsesToolChoiceToOpenAI(req.ToolChoice)
	if tcerr != nil {
		writeResponsesRequestError(w, tcerr)
		return
	}
	newItems, ierr := responsesInputItems(req.Input)
	if ierr != nil {
		writeResponsesRequestError(w, ierr)
		return
	}
	// Validate the new items on their own first, so error params point at
	// the caller's own input positions.
	newMsgs, ierr := responsesInputToMessages(itemsJSON(newItems))
	if ierr != nil {
		writeResponsesRequestError(w, ierr)
		return
	}

	store := s.responsesState()
	owner := responsesOwner(r.Context())
	// An inference-only grant continues only chains stored for inference-only
	// requests (serve_pure_inference.go, responseLog.history).
	pure := isPureInferenceRequest(r)
	var history []oaiMessage
	if req.PreviousResponseID != "" {
		items, err := store.history(owner, req.PreviousResponseID, pure)
		if err != nil {
			var ce *chainError
			missing := req.PreviousResponseID
			if errors.As(err, &ce) {
				missing = ce.missingID
			}
			if !errors.Is(err, errResponseNotFound) {
				slog.Warn("responses: chain could not be rebuilt", "previous_response_id", req.PreviousResponseID, "err", err)
			}
			status := http.StatusNotFound
			msg := fmt.Sprintf("Previous response with id '%s' not found.", req.PreviousResponseID)
			if missing != req.PreviousResponseID {
				status = http.StatusBadRequest
				msg = fmt.Sprintf("Previous response '%s' cannot be continued: response '%s' in its chain is not available.", req.PreviousResponseID, missing)
			}
			writeResponsesRequestError(w, &responsesRequestError{
				status: status, code: "previous_response_not_found", param: "previous_response_id", message: msg,
			})
			return
		}
		h, herr := responsesInputToMessages(itemsJSON(items))
		if herr != nil {
			slog.Warn("responses: stored chain no longer translates", "previous_response_id", req.PreviousResponseID, "err", herr.message)
			writeResponsesRequestError(w, &responsesRequestError{
				status: http.StatusInternalServerError, code: "server_error",
				message: "stored conversation for previous_response_id could not be replayed",
			})
			return
		}
		history = h
	}

	messages := make([]oaiMessage, 0, len(history)+len(newMsgs)+1)
	if req.Instructions != nil && strings.TrimSpace(*req.Instructions) != "" {
		messages = append(messages, oaiMessage{Role: "system", Content: mustMarshalString(*req.Instructions)})
	}
	messages = append(messages, history...)
	messages = append(messages, newMsgs...)

	user := req.User
	if user == "" {
		user = req.SafetyIdentifier
	}
	chatReq := oaiChatRequest{
		Model:             req.Model,
		Messages:          messages,
		Stream:            req.Stream,
		Temperature:       req.Temperature,
		TopP:              req.TopP,
		Tools:             tools,
		ToolChoice:        toolChoice,
		ParallelToolCalls: req.ParallelToolCalls,
		User:              user,
	}
	if req.MaxOutputTokens != nil && *req.MaxOutputTokens > 0 {
		chatReq.MaxCompletionTokens = *req.MaxOutputTokens
	}
	if req.Stream {
		// Ask for usage on the final chunk so response.completed carries it.
		chatReq.StreamOptions = &oaiStreamOpts{IncludeUsage: true}
	}
	chatBody, err := json.Marshal(chatReq)
	if err != nil {
		writeResponsesRequestError(w, &responsesRequestError{
			status: http.StatusInternalServerError, code: "server_error", message: "encode chat request: " + err.Error(),
		})
		return
	}

	shell := newResponsesShell(&req)
	if pure {
		// The chat handler drops every tool for an inference-only grant
		// (serve_pure_inference.go); the response object says so rather
		// than echoing the client's tools back.
		shell.Tools = []json.RawMessage{}
		shell.ToolChoice = json.RawMessage(`"none"`)
	}
	ctx := context.WithValue(r.Context(), responsesSurfaceKey{}, true)
	inner := r.Clone(ctx)
	inner.Body = io.NopCloser(bytes.NewReader(chatBody))
	inner.ContentLength = int64(len(chatBody))
	inner.Header.Set("Content-Type", "application/json")

	// Store the turn on the content-addressed log: the new input items (never
	// the instructions, never the inherited history) plus the output items.
	persist := func(obj responsesObject) responsesObject {
		if !shell.Store || obj.Status == "failed" {
			return obj
		}
		rec, err := store.record(owner, req.PreviousResponseID, obj, newItems, pure)
		if err != nil {
			slog.Warn("responses: could not store response", "id", obj.ID, "err", err)
			return obj
		}
		obj.Cogos = cogosBinding(rec)
		return obj
	}

	if req.Stream {
		sw := newResponsesStreamWriter(w, shell, persist)
		s.handleChat(sw, inner)
		sw.finish()
		return
	}

	bw := &bufferedResponseWriter{header: http.Header{}}
	s.handleChat(bw, inner)
	status := bw.status
	if status == 0 {
		status = http.StatusOK
	}
	if status != http.StatusOK {
		passThroughResponse(w, bw.header, status, bw.body.Bytes())
		return
	}
	var chat oaiChatResponse
	if err := json.Unmarshal(bw.body.Bytes(), &chat); err != nil || len(chat.Choices) == 0 {
		slog.Warn("responses: could not decode chat completion", "err", err)
		writeResponsesRequestError(w, &responsesRequestError{
			status: http.StatusBadGateway, code: "server_error", message: "kernel returned an unreadable completion",
		})
		return
	}
	obj := persist(shell.fromChatCompletion(&chat))
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(obj)
}

func writeResponseNotFound(w http.ResponseWriter, id string) {
	writeResponsesRequestError(w, &responsesRequestError{
		status: http.StatusNotFound, code: "not_found", param: "response_id",
		message: fmt.Sprintf("Response with id '%s' not found.", id),
	})
}

// handleGetResponse is GET /v1/responses/{id}. A request without kernel
// authority (isPureInferenceRequest) finds only responses stored for such a
// request, the same rule previous_response_id follows: 404 for any other,
// even one with the same owner.
func (s *Server) handleGetResponse(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	obj, err := s.responsesState().object(responsesOwner(r.Context()), id, isPureInferenceRequest(r))
	if err != nil {
		if !errors.Is(err, errResponseNotFound) {
			slog.Warn("responses: stored response unreadable", "id", id, "err", err)
		}
		writeResponseNotFound(w, id)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(obj)
}

// handleDeleteResponse is DELETE /v1/responses/{id}. The ledger is
// append-only, so this appends a tombstone; the items stay addressable. A
// request without kernel authority (isPureInferenceRequest) may delete only
// a response stored for such a request: any other is 404 and stays live.
func (s *Server) handleDeleteResponse(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.responsesState().delete(responsesOwner(r.Context()), id, isPureInferenceRequest(r)); err != nil {
		if !errors.Is(err, errResponseNotFound) {
			slog.Warn("responses: delete failed", "id", id, "err", err)
			writeResponsesRequestError(w, &responsesRequestError{
				status: http.StatusInternalServerError, code: "server_error", message: "could not record the deletion",
			})
			return
		}
		writeResponseNotFound(w, id)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "object": "response.deleted", "deleted": true})
}

// responsesInputItems normalizes the input field to a list of items: a bare
// string becomes one user message item.
func responsesInputItems(raw json.RawMessage) ([]json.RawMessage, *responsesRequestError) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		item, _ := json.Marshal(map[string]any{"type": "message", "role": "user", "content": str})
		return []json.RawMessage{item}, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, badResponsesRequest("invalid_value", "input", "input must be a string or an array of items: %v", err)
	}
	return items, nil
}

func itemsJSON(items []json.RawMessage) json.RawMessage {
	if items == nil {
		items = []json.RawMessage{}
	}
	b, _ := json.Marshal(items)
	return b
}

// ── response shaping ─────────────────────────────────────────────────────────

// responsesShell holds the request-derived fields every response object
// echoes, so the streaming and non-streaming paths render identically.
type responsesShell struct {
	ID                 string
	CreatedAt          int64
	Instructions       *string
	MaxOutputTokens    *int
	ParallelToolCalls  bool
	PreviousResponseID *string
	Reasoning          json.RawMessage
	Store              bool
	Temperature        *float64
	Text               json.RawMessage
	ToolChoice         json.RawMessage
	Tools              []json.RawMessage
	TopP               *float64
	User               *string
	Metadata           map[string]string
	RequestModel       string
}

func newResponsesShell(req *responsesRequest) *responsesShell {
	sh := &responsesShell{
		ID:                "resp_" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		CreatedAt:         time.Now().Unix(),
		Instructions:      req.Instructions,
		MaxOutputTokens:   req.MaxOutputTokens,
		ParallelToolCalls: true,
		Reasoning:         json.RawMessage(`{"effort":null,"summary":null}`),
		Store:             true,
		Temperature:       req.Temperature,
		Text:              json.RawMessage(`{"format":{"type":"text"}}`),
		ToolChoice:        json.RawMessage(`"auto"`),
		Tools:             req.Tools,
		TopP:              req.TopP,
		Metadata:          req.Metadata,
		RequestModel:      req.Model,
	}
	if req.ParallelToolCalls != nil {
		sh.ParallelToolCalls = *req.ParallelToolCalls
	}
	if req.PreviousResponseID != "" {
		p := req.PreviousResponseID
		sh.PreviousResponseID = &p
	}
	if len(req.Reasoning) > 0 && string(req.Reasoning) != "null" {
		sh.Reasoning = req.Reasoning
	}
	if req.Store != nil {
		sh.Store = *req.Store
	}
	if len(req.Text) > 0 && string(req.Text) != "null" {
		sh.Text = req.Text
	}
	if len(req.ToolChoice) > 0 && string(req.ToolChoice) != "null" {
		sh.ToolChoice = req.ToolChoice
	}
	if sh.Tools == nil {
		sh.Tools = []json.RawMessage{}
	}
	if sh.Metadata == nil {
		sh.Metadata = map[string]string{}
	}
	if req.User != "" {
		u := req.User
		sh.User = &u
	}
	return sh
}

func (sh *responsesShell) object(model, status string) responsesObject {
	if model == "" {
		model = sh.RequestModel
	}
	return responsesObject{
		ID:                 sh.ID,
		Object:             "response",
		CreatedAt:          sh.CreatedAt,
		Status:             status,
		Instructions:       sh.Instructions,
		MaxOutputTokens:    sh.MaxOutputTokens,
		Model:              model,
		Output:             []responsesOutputItem{},
		ParallelToolCalls:  sh.ParallelToolCalls,
		PreviousResponseID: sh.PreviousResponseID,
		Reasoning:          sh.Reasoning,
		Store:              sh.Store,
		Temperature:        sh.Temperature,
		Text:               sh.Text,
		ToolChoice:         sh.ToolChoice,
		Tools:              sh.Tools,
		TopP:               sh.TopP,
		Truncation:         "disabled",
		User:               sh.User,
		Metadata:           sh.Metadata,
	}
}

// finalize stamps terminal status, error/incomplete details and usage onto
// obj from the Chat Completions finish_reason.
func (sh *responsesShell) finalize(obj *responsesObject, finishReason string, usage *oaiUsage) {
	now := time.Now().Unix()
	switch finishReason {
	case "length":
		obj.Status = "incomplete"
		obj.IncompleteDetails = &responsesIncomplete{Reason: "max_output_tokens"}
	case "content_filter":
		obj.Status = "incomplete"
		obj.IncompleteDetails = &responsesIncomplete{Reason: "content_filter"}
	case "error":
		obj.Status = "failed"
		obj.Error = &responsesError{Code: "server_error", Message: "the model stream ended with an error"}
	default:
		obj.Status = "completed"
		obj.CompletedAt = &now
	}
	if obj.Status != "failed" {
		for i := range obj.Output {
			if obj.Status == "incomplete" && obj.Output[i].Type == "message" {
				obj.Output[i].Status = "incomplete"
			} else {
				obj.Output[i].Status = "completed"
			}
		}
	}
	obj.Usage = responsesUsageFrom(usage)
}

func responsesUsageFrom(u *oaiUsage) *responsesUsage {
	if u == nil {
		return &responsesUsage{}
	}
	out := &responsesUsage{
		InputTokens:  u.PromptTokens,
		OutputTokens: u.CompletionTokens,
		TotalTokens:  u.TotalTokens,
	}
	if u.PromptTokensDetails != nil {
		out.InputTokensDetails.CachedTokens = u.PromptTokensDetails.CachedTokens
		out.InputTokensDetails.CacheWriteTokens = u.PromptTokensDetails.CacheWriteTokens
	}
	return out
}

func newMessageItemID() string  { return "msg_" + strings.ReplaceAll(uuid.NewString(), "-", "") }
func newFunctionItemID() string { return "fc_" + strings.ReplaceAll(uuid.NewString(), "-", "") }

// fromChatCompletion renders a non-streaming chat completion as a response.
func (sh *responsesShell) fromChatCompletion(chat *oaiChatResponse) responsesObject {
	obj := sh.object(chat.Model, "completed")
	choice := chat.Choices[0]
	text := ""
	var calls []oaiToolCall
	if choice.Message != nil {
		text = extractContent(choice.Message.Content)
		if len(choice.Message.ToolCalls) > 0 {
			_ = json.Unmarshal(choice.Message.ToolCalls, &calls)
		}
	}
	if text != "" || len(calls) == 0 {
		obj.Output = append(obj.Output, responsesOutputItem{
			Type: "message", ID: newMessageItemID(), Role: "assistant",
			Content: []responsesOutputText{{Type: "output_text", Text: text, Annotations: []any{}}},
		})
	}
	for _, tc := range calls {
		args := tc.Function.Arguments
		obj.Output = append(obj.Output, responsesOutputItem{
			Type: "function_call", ID: newFunctionItemID(),
			CallID: nonEmptyID(tc.ID), Name: tc.Function.Name, Arguments: &args,
		})
	}
	finish := ""
	if choice.FinishReason != nil {
		finish = *choice.FinishReason
	}
	sh.finalize(&obj, finish, chat.Usage)
	return obj
}

// ── capture writers ──────────────────────────────────────────────────────────

// bufferedResponseWriter captures a whole handler response in memory.
type bufferedResponseWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (b *bufferedResponseWriter) Header() http.Header { return b.header }
func (b *bufferedResponseWriter) WriteHeader(code int) {
	if b.status == 0 {
		b.status = code
	}
}
func (b *bufferedResponseWriter) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.body.Write(p)
}

func passThroughResponse(w http.ResponseWriter, header http.Header, status int, body []byte) {
	for k, vs := range header {
		if strings.EqualFold(k, "Content-Length") {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// responsesStreamWriter sits between handleChat and the client. While the
// chat handler streams Chat Completions SSE chunks into it, it re-emits them
// as Responses API events. If the chat handler answers with anything other
// than a 200 event stream (an error before streaming started), the bytes
// pass through unchanged: those bodies are already OpenAI-shaped errors.
type responsesStreamWriter struct {
	out     http.ResponseWriter
	flusher http.Flusher
	shell   *responsesShell
	persist func(responsesObject) responsesObject

	header  http.Header
	status  int
	mode    int // 0 undecided, 1 translate, 2 passthrough
	pending bytes.Buffer

	seq          int
	obj          responsesObject
	model        string
	finishReason string
	usage        *oaiUsage
	msgIndex     int // output index of the open message item, -1 when none
	msgText      strings.Builder
	calls        map[int]int // chat tool_call index → output index
	callOrder    []int
	done         bool
}

const (
	streamModeUndecided = iota
	streamModeTranslate
	streamModePassthrough
)

func newResponsesStreamWriter(out http.ResponseWriter, shell *responsesShell, persist func(responsesObject) responsesObject) *responsesStreamWriter {
	fl, _ := out.(http.Flusher)
	return &responsesStreamWriter{
		out: out, flusher: fl, shell: shell, persist: persist,
		header: http.Header{}, msgIndex: -1, calls: map[int]int{},
	}
}

func (sw *responsesStreamWriter) Header() http.Header { return sw.header }

func (sw *responsesStreamWriter) WriteHeader(code int) {
	if sw.status == 0 {
		sw.status = code
	}
}

func (sw *responsesStreamWriter) decide() {
	if sw.mode != streamModeUndecided {
		return
	}
	if sw.status == 0 {
		sw.status = http.StatusOK
	}
	ct := sw.header.Get("Content-Type")
	if sw.status == http.StatusOK && strings.HasPrefix(ct, "text/event-stream") {
		sw.mode = streamModeTranslate
		h := sw.out.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("X-Accel-Buffering", "no")
		sw.out.WriteHeader(http.StatusOK)
		sw.obj = sw.shell.object("", "in_progress")
		sw.emit("response.created", map[string]any{"response": sw.obj})
		sw.emit("response.in_progress", map[string]any{"response": sw.obj})
		return
	}
	sw.mode = streamModePassthrough
	for k, vs := range sw.header {
		if strings.EqualFold(k, "Content-Length") {
			continue
		}
		for _, v := range vs {
			sw.out.Header().Add(k, v)
		}
	}
	sw.out.WriteHeader(sw.status)
}

func (sw *responsesStreamWriter) Write(p []byte) (int, error) {
	sw.decide()
	if sw.mode == streamModePassthrough {
		return sw.out.Write(p)
	}
	sw.pending.Write(p)
	sw.drainFrames()
	return len(p), nil
}

func (sw *responsesStreamWriter) Flush() {
	if sw.mode == streamModePassthrough && sw.flusher != nil {
		sw.flusher.Flush()
	}
}

// drainFrames consumes every complete SSE frame in the pending buffer.
func (sw *responsesStreamWriter) drainFrames() {
	for {
		buf := sw.pending.Bytes()
		i := bytes.Index(buf, []byte("\n\n"))
		if i < 0 {
			return
		}
		frame := string(buf[:i])
		sw.pending.Next(i + 2)
		var data strings.Builder
		for _, line := range strings.Split(frame, "\n") {
			if strings.HasPrefix(line, "data:") {
				data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			}
		}
		sw.handleChunk(data.String())
	}
}

func (sw *responsesStreamWriter) handleChunk(data string) {
	if data == "" || sw.done {
		return
	}
	if data == "[DONE]" {
		sw.complete()
		return
	}
	var chunk struct {
		Model   string `json:"model"`
		Choices []struct {
			Delta *struct {
				Content   json.RawMessage     `json:"content"`
				ToolCalls []oaiStreamToolCall `json:"tool_calls"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		} `json:"choices"`
		Usage *oaiUsage `json:"usage"`
	}
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		slog.Warn("responses: undecodable chat stream chunk", "err", err)
		return
	}
	if chunk.Model != "" {
		sw.model = chunk.Model
	}
	if chunk.Usage != nil {
		sw.usage = chunk.Usage
	}
	for _, ch := range chunk.Choices {
		if ch.Delta != nil {
			if text := extractContent(ch.Delta.Content); text != "" {
				sw.appendText(text)
			}
			for _, tc := range ch.Delta.ToolCalls {
				sw.appendToolCall(tc)
			}
		}
		if ch.FinishReason != nil && *ch.FinishReason != "" {
			sw.finishReason = *ch.FinishReason
		}
	}
}

func (sw *responsesStreamWriter) emit(event string, payload map[string]any) {
	payload["type"] = event
	payload["sequence_number"] = sw.seq
	sw.seq++
	b, _ := json.Marshal(payload)
	_, _ = fmt.Fprintf(sw.out, "event: %s\ndata: %s\n\n", event, b)
	if sw.flusher != nil {
		sw.flusher.Flush()
	}
}

func (sw *responsesStreamWriter) appendText(text string) {
	if sw.msgIndex < 0 {
		item := responsesOutputItem{
			Type: "message", ID: newMessageItemID(), Status: "in_progress", Role: "assistant",
			Content: []responsesOutputText{},
		}
		sw.obj.Output = append(sw.obj.Output, item)
		sw.msgIndex = len(sw.obj.Output) - 1
		sw.msgText.Reset()
		sw.emit("response.output_item.added", map[string]any{"output_index": sw.msgIndex, "item": item})
		sw.emit("response.content_part.added", map[string]any{
			"item_id": item.ID, "output_index": sw.msgIndex, "content_index": 0,
			"part": responsesOutputText{Type: "output_text", Text: "", Annotations: []any{}},
		})
	}
	sw.msgText.WriteString(text)
	sw.emit("response.output_text.delta", map[string]any{
		"item_id": sw.obj.Output[sw.msgIndex].ID, "output_index": sw.msgIndex,
		"content_index": 0, "delta": text, "logprobs": []any{},
	})
}

// closeMessage finishes the open message item, if any.
func (sw *responsesStreamWriter) closeMessage(status string) {
	if sw.msgIndex < 0 {
		return
	}
	idx := sw.msgIndex
	text := sw.msgText.String()
	part := responsesOutputText{Type: "output_text", Text: text, Annotations: []any{}}
	item := &sw.obj.Output[idx]
	item.Content = []responsesOutputText{part}
	item.Status = status
	sw.emit("response.output_text.done", map[string]any{
		"item_id": item.ID, "output_index": idx, "content_index": 0, "text": text, "logprobs": []any{},
	})
	sw.emit("response.content_part.done", map[string]any{
		"item_id": item.ID, "output_index": idx, "content_index": 0, "part": part,
	})
	sw.emit("response.output_item.done", map[string]any{"output_index": idx, "item": *item})
	sw.msgIndex = -1
}

func (sw *responsesStreamWriter) appendToolCall(tc oaiStreamToolCall) {
	outIdx, ok := sw.calls[tc.Index]
	if !ok {
		sw.closeMessage("completed")
		empty := ""
		name := ""
		if tc.Function != nil {
			name = tc.Function.Name
		}
		item := responsesOutputItem{
			Type: "function_call", ID: newFunctionItemID(), Status: "in_progress",
			CallID: nonEmptyID(tc.ID), Name: name, Arguments: &empty,
		}
		sw.obj.Output = append(sw.obj.Output, item)
		outIdx = len(sw.obj.Output) - 1
		sw.calls[tc.Index] = outIdx
		sw.callOrder = append(sw.callOrder, outIdx)
		sw.emit("response.output_item.added", map[string]any{"output_index": outIdx, "item": item})
	}
	item := &sw.obj.Output[outIdx]
	if tc.Function != nil {
		if item.Name == "" && tc.Function.Name != "" {
			item.Name = tc.Function.Name
		}
		if tc.Function.Arguments != "" {
			args := *item.Arguments + tc.Function.Arguments
			item.Arguments = &args
			sw.emit("response.function_call_arguments.delta", map[string]any{
				"item_id": item.ID, "output_index": outIdx, "delta": tc.Function.Arguments,
			})
		}
	}
}

// complete closes every open item and emits the terminal event.
func (sw *responsesStreamWriter) complete() {
	if sw.done {
		return
	}
	sw.done = true

	status := "completed"
	switch sw.finishReason {
	case "length", "content_filter":
		status = "incomplete"
	case "error", "":
		if sw.finishReason == "error" || len(sw.obj.Output) == 0 {
			status = "failed"
		}
	}

	if status != "failed" && len(sw.obj.Output) == 0 {
		// Empty answer: still render one (empty) message item, matching the
		// non-streaming path.
		sw.appendTextItemOnly()
	}
	itemStatus := "completed"
	if status == "incomplete" {
		itemStatus = "incomplete"
	}
	sw.closeMessage(itemStatus)
	for _, idx := range sw.callOrder {
		item := &sw.obj.Output[idx]
		item.Status = "completed"
		sw.emit("response.function_call_arguments.done", map[string]any{
			"item_id": item.ID, "output_index": idx, "name": item.Name, "arguments": *item.Arguments,
		})
		sw.emit("response.output_item.done", map[string]any{"output_index": idx, "item": *item})
	}

	sw.obj.Model = sw.model
	if sw.obj.Model == "" {
		sw.obj.Model = sw.shell.RequestModel
	}
	finish := sw.finishReason
	if status == "failed" {
		finish = "error"
	}
	sw.shell.finalize(&sw.obj, finish, sw.usage)
	if sw.finishReason == "" && status == "failed" {
		sw.obj.Error = &responsesError{Code: "server_error", Message: "the model stream ended without a result"}
	}

	// Store before the terminal event so it can carry the ledger binding,
	// and so a client that chains the moment it sees response.completed
	// finds its parent.
	if sw.persist != nil {
		sw.obj = sw.persist(sw.obj)
	}
	switch sw.obj.Status {
	case "completed":
		sw.emit("response.completed", map[string]any{"response": sw.obj})
	case "incomplete":
		sw.emit("response.incomplete", map[string]any{"response": sw.obj})
	default:
		sw.emit("response.failed", map[string]any{"response": sw.obj})
	}
}

// appendTextItemOnly opens an empty message item without a text delta.
func (sw *responsesStreamWriter) appendTextItemOnly() {
	item := responsesOutputItem{
		Type: "message", ID: newMessageItemID(), Status: "in_progress", Role: "assistant",
		Content: []responsesOutputText{},
	}
	sw.obj.Output = append(sw.obj.Output, item)
	sw.msgIndex = len(sw.obj.Output) - 1
	sw.msgText.Reset()
	sw.emit("response.output_item.added", map[string]any{"output_index": sw.msgIndex, "item": item})
	sw.emit("response.content_part.added", map[string]any{
		"item_id": item.ID, "output_index": sw.msgIndex, "content_index": 0,
		"part": responsesOutputText{Type: "output_text", Text: "", Annotations: []any{}},
	})
}

// finish runs after handleChat returns. A handler that wrote nothing is an
// internal error; a stream that never sent [DONE] is closed as failed or
// completed depending on whether a finish_reason arrived.
func (sw *responsesStreamWriter) finish() {
	if sw.mode == streamModeUndecided {
		if sw.status == 0 {
			writeResponsesRequestError(sw.out, &responsesRequestError{
				status: http.StatusInternalServerError, code: "server_error", message: "kernel produced no response",
			})
			return
		}
		sw.decide()
	}
	if sw.mode == streamModeTranslate {
		if sw.pending.Len() > 0 {
			sw.pending.WriteString("\n\n")
			sw.drainFrames()
		}
		sw.complete()
	}
}
