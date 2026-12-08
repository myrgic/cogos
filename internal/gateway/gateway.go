package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Resolver picks the route for a request. The kernel's router implements it.
type Resolver func(ctx context.Context, req *Request) (Route, error)

// Gateway serves the three inbound formats over any route without losing what the
// route can carry, and writes a read receipt for every call.
type Gateway struct {
	Store   *Store
	Resolve Resolver
	Client  *http.Client
	// Identify names the calling agent for receipts (the kernel passes the grant's subject).
	Identify func(r *http.Request) string
	// StageContext, when set, may return pending stage events to append at the request
	// tail as a stage_context part. Off by default (RFC-0010 open question 1).
	StageContext func(ctx context.Context, req *Request) *Part
	// OnReceipt is called after a receipt is written (the kernel records a ledger event).
	OnReceipt func(Receipt)
	Now       func() time.Time
}

func (g *Gateway) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *Gateway) client() *http.Client {
	if g.Client != nil {
		return g.Client
	}
	return http.DefaultClient
}

// Handle serves one inbound call in the given format.
func (g *Gateway) Handle(w http.ResponseWriter, r *http.Request, format Format) {
	in, ok := Inbounds[format]
	if !ok {
		http.Error(w, "unknown format", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 256<<20))
	if err != nil {
		writeError(w, in, Errorf(400, "invalid_request", "could not read body: %v", err))
		return
	}
	req, err := in.Parse(body, r.Header)
	if err != nil {
		writeError(w, in, asError(err))
		return
	}
	if v := strings.ToLower(r.Header.Get("X-Cogos-Strict")); v == "1" || v == "true" {
		req.Meta.Strict = true
	}
	if g.Identify != nil {
		req.Meta.Agent = g.Identify(r)
	}
	g.Serve(r.Context(), w, in, req)
}

// Serve runs a parsed request and writes the reply in the inbound format.
func (g *Gateway) Serve(ctx context.Context, w http.ResponseWriter, in Inbound, req *Request) {
	call, err := g.Prepare(ctx, req)
	if err != nil {
		writeError(w, in, asError(err))
		return
	}
	rctx := call.RenderCtx(in.Format())
	setHeaders(w, call)
	if !req.Settings.Stream {
		reply, err := g.Complete(ctx, call)
		if err != nil {
			writeError(w, in, asError(err))
			return
		}
		g.Finish(call, reply, in, nil)
		writeJSON(w, http.StatusOK, in.Render(reply, req, rctx))
		return
	}
	renderer := in.Stream(req, rctx)
	fl, _ := w.(http.Flusher)
	wrote := false
	acc := NewAccumulator()
	err = g.StreamCall(ctx, call, func(ev Event) error {
		acc.Push(ev)
		if !wrote {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			wrote = true
		}
		for _, f := range renderer.Frames(ev) {
			if _, err := w.Write(f); err != nil {
				return err
			}
		}
		if fl != nil {
			fl.Flush()
		}
		return nil
	})
	if err != nil {
		g.Fail(call, err)
		if !wrote {
			writeError(w, in, asError(err))
			return
		}
		for _, f := range renderer.Frames(Event{Type: EvError, Err: err}) {
			_, _ = w.Write(f)
		}
		return
	}
	g.Finish(call, acc.Reply(), in, nil)
}

// Call is one prepared model call.
type Call struct {
	In         *Request // as the caller sent it, with hub state restored
	Route      Route
	Plan       *Plan
	ReceiptID  string
	ResponseID string
	Created    int64
	window     []string
	instrHash  string
	toolsHash  string
	newBlocks  int
	history    []string // item hashes of In.Items, for Responses state
}

// RenderCtx is the render context for this call.
func (c *Call) RenderCtx(f Format) RenderCtx {
	return RenderCtx{Model: c.In.Model, Degraded: c.Plan.Degraded, Receipt: c.ReceiptID, ResponseID: c.ResponseID, Created: c.Created, IncludeUsage: c.In.Meta.IncludeUsage}
}

var idPrefix = map[Format]string{FormatAnthropic: "msg", FormatChat: "chatcmpl", FormatResponses: "resp"}

// Prepare restores hub state, resolves the route, negotiates, and stores the window.
func (g *Gateway) Prepare(ctx context.Context, req *Request) (*Call, error) {
	if err := g.restore(req); err != nil {
		return nil, err
	}
	if g.StageContext != nil {
		if p := g.StageContext(ctx, req); p != nil {
			req.Items = append(req.Items, Item{Role: RoleUser, Parts: []Part{*p}})
		}
	}
	if g.Resolve == nil {
		return nil, Errorf(500, "no_router", "the gateway has no router")
	}
	route, err := g.Resolve(ctx, req)
	if err != nil {
		return nil, err
	}
	plan, err := Negotiate(req, route)
	if err != nil {
		return nil, err
	}
	prefix := idPrefix[req.Meta.Inbound]
	if prefix == "" {
		prefix = "msg"
	}
	c := &Call{In: req, Route: route, Plan: plan, ReceiptID: newID("rcpt"), ResponseID: newID(prefix), Created: g.now().Unix()}
	if g.Store != nil {
		for _, it := range plan.Req.Items {
			h, n := g.Store.PutItem(it)
			c.window = append(c.window, h)
			c.newBlocks += n
		}
		if plan.Req.Instructions != "" {
			h, n := g.Store.PutBlock(plan.Req.Instructions)
			c.instrHash = h
			c.newBlocks += b2i(n)
		}
		if len(plan.Req.Tools)+len(plan.Req.HostedTools) > 0 {
			h, n := g.Store.PutBlock(obj{"tools": plan.Req.Tools, "hosted": plan.Req.HostedTools})
			c.toolsHash = h
			c.newBlocks += b2i(n)
		}
		if req.Meta.Inbound == FormatResponses {
			for _, it := range req.Items {
				h, n := g.Store.PutItem(it)
				c.history = append(c.history, h)
				c.newBlocks += n
			}
		}
	}
	return c, nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// restore puts back what the hub keeps: Responses history, reasoning provenance, and
// reasoning stashed for turns that went out in a format that could not carry it.
func (g *Gateway) restore(req *Request) error {
	if g.Store == nil {
		return nil
	}
	var prior []Item
	switch {
	case req.Meta.PreviousResponseID != "":
		sr, ok := g.Store.GetResponse(req.Meta.PreviousResponseID)
		if !ok || (sr.Agent != "" && sr.Agent != req.Meta.Agent) {
			return Errorf(404, "previous_response_not_found", "no stored response %q", req.Meta.PreviousResponseID)
		}
		if req.Conversation == "" {
			req.Conversation = sr.Conversation
		}
		for _, h := range append(append([]string{}, sr.Items...), sr.Output...) {
			if it, ok := g.Store.GetItem(h); ok {
				prior = append(prior, it)
			}
		}
	case req.Conversation != "" && req.Meta.Inbound == FormatResponses:
		for _, h := range g.Store.Conversation(req.Conversation) {
			if it, ok := g.Store.GetItem(h); ok {
				prior = append(prior, it)
			}
		}
	}
	if len(prior) > 0 {
		req.Items = append(prior, req.Items...)
	}
	for i := range req.Items {
		it := &req.Items[i]
		if it.Role != RoleAssistant {
			continue
		}
		has := false
		for j := range it.Parts {
			p := &it.Parts[j]
			if p.Type != PartReasoning || len(p.Opaque) == 0 {
				continue
			}
			has = true
			if prov, model, conv, ok := g.Store.LookupReasoning(p.Opaque); ok {
				p.Provider, p.Model, p.Conversation = prov, model, conv
			}
		}
		if !has {
			if parts := g.Store.Unstash(AssistantKey(*it)); len(parts) > 0 {
				it.Parts = append(append([]Part{}, parts...), it.Parts...)
			}
		}
	}
	return nil
}

// StreamCall calls the route and emits core events.
func (g *Gateway) StreamCall(ctx context.Context, c *Call, emit func(Event) error) error {
	out, ok := Outbounds[c.Route.Provider]
	if !ok {
		return Errorf(500, "no_adapter", "no outbound adapter for %s", c.Route.Provider)
	}
	url, headers, body, err := out.Build(c.Plan.Req, c.Route)
	if err != nil {
		return err
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	for k, v := range headers {
		hr.Header.Set(k, v)
	}
	hr.Header.Set("Accept", "text/event-stream")
	resp, err := g.client().Do(hr)
	if err != nil {
		return Errorf(502, "upstream_unreachable", "provider %s unreachable: %v", c.Route.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return upstreamError(resp)
	}
	model := c.Route.Model
	return out.Events(resp.Body, c.Route, func(ev Event) error {
		switch ev.Type {
		case EvPartStart, EvPartEnd:
			if ev.Part != nil && ev.Part.Type == PartReasoning {
				p := *ev.Part
				if p.Model == "" {
					p.Model = model
				}
				p.Conversation = c.In.Conversation
				ev.Part = &p
			}
		}
		return emit(ev)
	})
}

// Complete runs a non-streaming call, emulating n with parallel calls when needed.
func (g *Gateway) Complete(ctx context.Context, c *Call) (*Reply, error) {
	n := c.Plan.Req.Settings.N
	if n > 1 && c.Plan.Actions["n"] == Emulate {
		one := *c
		req := clone(c.Plan.Req)
		req.Settings.N = 1
		plan := *c.Plan
		plan.Req = req
		one.Plan = &plan
		replies := make([]*Reply, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				replies[i], errs[i] = g.collect(ctx, &one)
			}(i)
		}
		wg.Wait()
		for _, e := range errs {
			if e != nil {
				return nil, e
			}
		}
		first := replies[0]
		first.Candidates = replies[1:]
		return first, nil
	}
	return g.collect(ctx, c)
}

func (g *Gateway) collect(ctx context.Context, c *Call) (*Reply, error) {
	acc := NewAccumulator()
	if err := g.StreamCall(ctx, c, func(ev Event) error { acc.Push(ev); return nil }); err != nil {
		return nil, err
	}
	if !acc.Done {
		return nil, Errorf(502, "upstream_error", "provider stream ended early")
	}
	return acc.Reply(), nil
}

// Finish registers reasoning, stashes what the caller cannot carry, stores Responses
// state, and writes the receipt.
func (g *Gateway) Finish(c *Call, reply *Reply, in Inbound, callErr error) {
	if g.Store == nil {
		return
	}
	format := c.In.Meta.Inbound
	var replyHashes []string
	newBlocks := c.newBlocks
	for _, r := range append([]*Reply{reply}, reply.Candidates...) {
		for _, it := range r.Items {
			var stash []Part
			for _, p := range it.Parts {
				if p.Type == PartReasoning && len(p.Opaque) > 0 {
					g.Store.RegisterReasoning(p)
					if !Carries(format, p) {
						stash = append(stash, p)
					}
				}
			}
			if len(stash) > 0 {
				g.Store.Stash(AssistantKey(it), stash)
			}
		}
	}
	for _, it := range reply.Items {
		h, n := g.Store.PutItem(it)
		replyHashes = append(replyHashes, h)
		newBlocks += n
	}
	if format == FormatResponses && (c.In.Meta.Store == nil || *c.In.Meta.Store) {
		var b json.RawMessage
		if in != nil {
			b = raw(in.Render(reply, c.In, c.RenderCtx(format)))
		}
		g.Store.PutResponse(StoredResponse{ID: c.ResponseID, Agent: c.In.Meta.Agent, Conversation: c.In.Conversation, Model: c.In.Model, Created: c.Created, Items: c.history, Output: replyHashes, Body: b})
	}
	if format == FormatResponses && c.In.Conversation != "" {
		g.Store.SetConversation(c.In.Conversation, append(append([]string{}, c.history...), replyHashes...))
	}
	u := reply.Usage
	g.receipt(c, Receipt{Reply: replyHashes, Stop: reply.Stop.Reason, Usage: &u, NewBlocks: newBlocks})
}

// Fail writes the receipt of a call that did not finish: the model still read the window.
func (g *Gateway) Fail(c *Call, err error) {
	if g.Store == nil {
		return
	}
	g.receipt(c, Receipt{NewBlocks: c.newBlocks, Error: err.Error()})
}

func (g *Gateway) receipt(c *Call, r Receipt) {
	r.ID, r.At, r.Agent, r.Inbound = c.ReceiptID, g.now().UTC(), c.In.Meta.Agent, c.In.Meta.Inbound
	r.Route, r.Provider, r.Model, r.Conversation = c.Route.Name, c.Route.Provider, c.Route.Model, c.In.Conversation
	r.Instructions, r.Tools, r.Window, r.Degraded = c.instrHash, c.toolsHash, c.window, c.Plan.Degraded
	if r.Window == nil {
		r.Window = []string{}
	}
	if r.Reply == nil {
		r.Reply = []string{}
	}
	g.Store.AppendReceipt(r)
	if g.OnReceipt != nil {
		g.OnReceipt(r)
	}
}

// HandleGetResponse serves GET /v1/responses/{id} to the agent that created it.
func (g *Gateway) HandleGetResponse(w http.ResponseWriter, id, agent string) {
	in := Inbounds[FormatResponses]
	if g.Store == nil {
		writeError(w, in, Errorf(404, "not_found", "no stored response %q", id))
		return
	}
	sr, ok := g.Store.GetResponse(id)
	if !ok || len(sr.Body) == 0 || (sr.Agent != "" && sr.Agent != agent) {
		writeError(w, in, Errorf(404, "not_found", "no stored response %q", id))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(sr.Body)
}

func setHeaders(w http.ResponseWriter, c *Call) {
	w.Header().Set("X-Cogos-Receipt", c.ReceiptID)
	w.Header().Set("X-Cogos-Route", c.Route.Name)
	if len(c.Plan.Degraded) > 0 {
		var parts []string
		for _, d := range c.Plan.Degraded {
			parts = append(parts, d.Feature+"="+d.Action)
		}
		w.Header().Set("X-Cogos-Degraded", strings.Join(parts, ", "))
	}
}

func upstreamError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	msg := strings.TrimSpace(string(b))
	var m map[string]any
	if json.Unmarshal(b, &m) == nil {
		if e := mapOf(m["error"]); e != nil && str(e, "message") != "" {
			msg = str(e, "message")
		} else if s, ok := m["error"].(string); ok {
			msg = s
		}
	}
	code := "upstream_error"
	switch {
	case resp.StatusCode == 429:
		code = "rate_limited"
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		code = "upstream_auth"
	case resp.StatusCode == 400 || resp.StatusCode == 404 || resp.StatusCode == 422:
		code = "upstream_rejected"
	}
	status := resp.StatusCode
	if status == 401 || status == 403 {
		status = 502 // the caller's own credentials were fine; the route's were not
	}
	return &Error{Status: status, Code: code, Message: fmt.Sprintf("provider returned %d: %s", resp.StatusCode, msg)}
}

func asError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Status: 500, Code: "internal_error", Message: err.Error()}
}

func writeError(w http.ResponseWriter, in Inbound, e *Error) {
	if e.Status == 0 {
		e.Status = 500
	}
	writeJSON(w, e.Status, in.ErrorBody(e))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
