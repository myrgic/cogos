package bitwarden

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/plugin"
)

type providerIn struct {
	Provider string `json:"provider" jsonschema:"provider id, <scope>/<owner>/<instance>, e.g. user/alice/vault"`
}

type searchIn struct {
	Provider string `json:"provider" jsonschema:"provider id, e.g. user/alice/vault"`
	Query    string `json:"query,omitempty" jsonschema:"matches item names and URIs; empty lists the exposed folder"`
}

type itemIn struct {
	Provider string `json:"provider" jsonschema:"provider id, e.g. user/alice/vault"`
	Item     string `json:"item" jsonschema:"item name in the exposed folder, or an id_hash"`
}

type injectIn struct {
	Provider   string `json:"provider" jsonschema:"provider id, e.g. user/alice/vault"`
	Item       string `json:"item" jsonschema:"item name in the exposed folder, or an id_hash"`
	Field      string `json:"field,omitempty" jsonschema:"password (default), username, totp, notes, or field:<name>"`
	Sink       string `json:"sink,omitempty" jsonschema:"name of a sink declared by the vault's owner (see cog_vault_status); not used by deposit"`
	Purpose    string `json:"purpose,omitempty" jsonschema:"one line shown to the person on the approval page"`
	ApprovalID string `json:"approval_id,omitempty" jsonschema:"from an earlier approval_required answer, after the person approved"`
}

type ensureIn struct {
	Provider   string `json:"provider" jsonschema:"provider id, e.g. user/alice/vault"`
	Name       string `json:"name" jsonschema:"item name to create in the exposed folder"`
	URI        string `json:"uri,omitempty"`
	Length     int    `json:"length,omitempty" jsonschema:"generated password length, 12 to 128, default 32"`
	Purpose    string `json:"purpose,omitempty"`
	ApprovalID string `json:"approval_id,omitempty"`
}

var (
	readOnly = &mcp.ToolAnnotations{ReadOnlyHint: true}
	falseP   = false
	acting   = &mcp.ToolAnnotations{DestructiveHint: &falseP}
)

// RegisterTools implements plugin.Plugin. Every tool takes a provider id;
// none returns a secret value.
func (p *Plugin) RegisterTools(server *mcp.Server, tracker plugin.ToolTracker, host *plugin.Host, maxBytes int) {
	if tracker == nil {
		tracker = func(t *mcp.Tool) *mcp.Tool { return t }
	}
	if maxBytes <= 0 {
		maxBytes = 32 << 10
	}
	const never = " Never returns a secret value: only metadata and fingerprints (first 6 and last 4 hex of SHA-256)."

	mcp.AddTool(server, tracker(&mcp.Tool{
		Name: "cog_vault_providers",
		Description: "List the Bitwarden-protocol vault providers declared in the constellation (user, node and " +
			"constellation namespaces): id, where each is served from, and whether this node can reach it.",
		Annotations: readOnly,
	}), func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		var rows []map[string]any
		for _, e := range host.List(PluginName) {
			row := map[string]any{"provider": e.Decl.ID.String(), "scope": string(e.Decl.ID.Scope), "owner": e.Decl.ID.Owner}
			if e.Decl.ServedFrom != "" {
				row["served_from"] = e.Decl.ServedFrom
			}
			if e.Err != nil {
				row["available_here"], row["reason"] = false, e.Err.Error()
			} else {
				row["available_here"] = true
			}
			rows = append(rows, row)
		}
		if rows == nil {
			rows = []map[string]any{}
		}
		return ok(map[string]any{"node": host.Node(), "providers": rows}, maxBytes)
	})

	add := func(name, desc string, ann *mcp.ToolAnnotations, h mcp.ToolHandlerFor[providerIn, map[string]any]) {
		mcp.AddTool(server, tracker(&mcp.Tool{Name: name, Description: desc + never, Annotations: ann}), h)
	}
	add("cog_vault_status",
		"Status of one vault provider: server kind (self-hosted or hosted), locked or unlocked, idle and hard lock timers, "+
			"exposed folder, item count, declared sinks, pending approvals.",
		readOnly, simple(host, maxBytes, Request{Op: OpStatus}, func() any { return &StatusResult{} }))
	add("cog_vault_request_unlock",
		"Ask the vault's owner to unlock it. Returns a one-time link to the broker's LAN unlock page (valid 5 minutes) "+
			"and pushes it to the owner. Never takes or asks for a password: do not ask the person to type one in chat.",
		acting, simple(host, maxBytes, Request{Op: OpRequestUnlock}, func() any { return &UnlockResult{} }))
	add("cog_vault_lock", "Lock the vault now.", acting,
		simple(host, maxBytes, Request{Op: OpLock}, func() any { return &LockResult{} }))
	add("cog_vault_sync", "Pull the vault from its server (after the owner edited it elsewhere).", acting,
		simple(host, maxBytes, Request{Op: OpSync}, func() any { return &SyncResult{} }))

	mcp.AddTool(server, tracker(&mcp.Tool{
		Name: "cog_vault_search",
		Description: "Search items in the provider's exposed folder by name or URI. Returns name, id_hash, type, URIs, " +
			"which values exist, field names, password length, value_hash, revision date and policy." + never,
		Annotations: readOnly,
	}), func(ctx context.Context, _ *mcp.CallToolRequest, in searchIn) (*mcp.CallToolResult, map[string]any, error) {
		return call(ctx, host, in.Provider, Request{Op: OpSearch, Query: in.Query}, &SearchResult{}, maxBytes)
	})

	mcp.AddTool(server, tracker(&mcp.Tool{
		Name:        "cog_vault_describe",
		Description: "Metadata for one item in the provider's exposed folder." + never,
		Annotations: readOnly,
	}), func(ctx context.Context, _ *mcp.CallToolRequest, in itemIn) (*mcp.CallToolResult, map[string]any, error) {
		return call(ctx, host, in.Provider, Request{Op: OpDescribe, Item: in.Item}, &ItemMeta{}, maxBytes)
	})

	mcp.AddTool(server, tracker(&mcp.Tool{
		Name: "cog_vault_inject",
		Description: "Deliver one value of an item into a sink the vault's owner declared (a command's env or stdin, " +
			"or an exact file). Returns length and value_hash. If the item's policy is ask, the first call returns " +
			"approval_required with a link for the owner; call again with approval_id after they approve." + never,
		Annotations: acting,
	}), func(ctx context.Context, _ *mcp.CallToolRequest, in injectIn) (*mcp.CallToolResult, map[string]any, error) {
		req := Request{Op: OpInject, Item: in.Item, Field: in.Field, Sink: in.Sink, ApprovalID: in.ApprovalID, Caller: caller(host, in.Purpose)}
		return call(ctx, host, in.Provider, req, &SinkResult{}, maxBytes)
	})

	mcp.AddTool(server, tracker(&mcp.Tool{
		Name: "cog_vault_deposit",
		Description: "Copy one value of an item into the vault's declared deposit sink, normally the node's system " +
			"vault, so Cog can use it unattended later. Same approval flow as cog_vault_inject." + never,
		Annotations: acting,
	}), func(ctx context.Context, _ *mcp.CallToolRequest, in injectIn) (*mcp.CallToolResult, map[string]any, error) {
		req := Request{Op: OpDeposit, Item: in.Item, Field: in.Field, ApprovalID: in.ApprovalID, Caller: caller(host, in.Purpose)}
		return call(ctx, host, in.Provider, req, &SinkResult{}, maxBytes)
	})

	mcp.AddTool(server, tracker(&mcp.Tool{
		Name: "cog_vault_ensure",
		Description: "Create a login with a generated password in the exposed folder, unless one with that name " +
			"exists. Returns its metadata and value_hash. Same approval flow as cog_vault_inject." + never,
		Annotations: acting,
	}), func(ctx context.Context, _ *mcp.CallToolRequest, in ensureIn) (*mcp.CallToolResult, map[string]any, error) {
		req := Request{Op: OpEnsure, Name: in.Name, URI: in.URI, Length: in.Length, ApprovalID: in.ApprovalID, Caller: caller(host, in.Purpose)}
		return call(ctx, host, in.Provider, req, &EnsureResult{}, maxBytes)
	})
}

func caller(host *plugin.Host, purpose string) string {
	c := "cog"
	if host.Node() != "" {
		c += "@" + host.Node()
	}
	if p := strings.TrimSpace(purpose); p != "" {
		if len(p) > 200 {
			p = p[:200]
		}
		c += ": " + p
	}
	return c
}

func simple(host *plugin.Host, maxBytes int, req Request, mk func() any) mcp.ToolHandlerFor[providerIn, map[string]any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in providerIn) (*mcp.CallToolResult, map[string]any, error) {
		return call(ctx, host, in.Provider, req, mk(), maxBytes)
	}
}

func call(ctx context.Context, host *plugin.Host, provider string, req Request, out any, maxBytes int) (*mcp.CallToolResult, map[string]any, error) {
	inst, _, err := host.Get(provider, PluginName)
	if err != nil {
		return fail(err.Error()), nil, nil
	}
	c, isClient := inst.(*Client)
	if !isClient {
		return fail("provider is not a bitwarden broker"), nil, nil
	}
	if err := c.Call(ctx, req, out); err != nil {
		return fail(err.Error()), nil, nil
	}
	var m map[string]any
	b, _ := json.Marshal(out)
	_ = json.Unmarshal(b, &m)
	if m == nil {
		m = map[string]any{}
	}
	m["provider"] = provider
	return ok(m, maxBytes)
}

func ok(v map[string]any, maxBytes int) (*mcp.CallToolResult, map[string]any, error) {
	b, _ := json.MarshalIndent(v, "", "  ")
	s := string(b)
	if len(s) > maxBytes {
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + fmt.Sprintf("\n[output truncated at %d of %d bytes; narrow the query]", cut, len(b))
	}
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}, v, nil
}

func fail(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}
}
