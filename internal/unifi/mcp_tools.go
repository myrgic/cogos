package unifi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Provider owns the workspace root and a lazily built client. Config is
// re-read when the client is first needed and after Reset, so editing
// config.yaml does not need a kernel restart once Reset is wired to it.
type Provider struct {
	mu     sync.Mutex
	root   string
	client *Client
	cfg    *Config
}

// NewProvider returns an unconfigured provider.
func NewProvider() *Provider { return &Provider{} }

// SetWorkspace sets the workspace root and drops any cached client.
func (p *Provider) SetWorkspace(root string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.root = root
	p.client, p.cfg = nil, nil
}

func (p *Provider) get() (*Client, *Config, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.client != nil {
		return p.client, p.cfg, nil
	}
	if p.root == "" {
		return nil, nil, errors.New("unifi: workspace not set")
	}
	cfg, err := LoadConfig(p.root)
	if err != nil {
		return nil, nil, err
	}
	p.cfg, p.client = cfg, NewClient(cfg)
	return p.client, p.cfg, nil
}

// ToolTracker records a tool in the manifest registry (MCPServer.TrackTool).
type ToolTracker func(*mcp.Tool) *mcp.Tool

const (
	defaultMaxBytes = 32 * 1024
	minMaxBytes     = 4 * 1024
)

var readOnly = &mcp.ToolAnnotations{ReadOnlyHint: true}

// RegisterTools registers the read-only UniFi tools. tracker may be nil.
func RegisterTools(server *mcp.Server, tracker ToolTracker, p *Provider, maxBytes int) {
	if tracker == nil {
		tracker = func(t *mcp.Tool) *mcp.Tool { return t }
	}
	if maxBytes <= 0 {
		maxBytes = defaultMaxBytes
	}
	if maxBytes < minMaxBytes {
		maxBytes = minMaxBytes
	}
	add := func(name, desc string, h mcp.ToolHandlerFor[listInput, map[string]any]) {
		mcp.AddTool(server, tracker(&mcp.Tool{Name: name, Description: desc, Annotations: readOnly}), h)
	}

	mcp.AddTool(server, tracker(&mcp.Tool{
		Name: "cog_unifi_status",
		Description: "Read-only. Report whether the UniFi gateway connector is configured and reachable: " +
			"host, site, API key source and fingerprint (never the key), the console's TLS certificate " +
			"fingerprint versus the pinned one, and the Network application version.",
		Annotations: readOnly,
	}), makeStatusHandler(p, maxBytes))

	add("cog_unifi_sites",
		"Read-only. List the sites on the UniFi console (id, internalReference, name).",
		listHandler(p, maxBytes, func(string, listInput) (string, error) { return "/v1/sites", nil }, false))

	add("cog_unifi_devices",
		"Read-only. List adopted UniFi devices (gateway, switches, access points) with model, IP, MAC, "+
			"state and firmware. Pass id for one device; add include_stats=true for its latest statistics "+
			"(uptime, CPU, memory, radio and uplink figures). Supports offset, limit (max 200), filter.",
		listHandler(p, maxBytes, func(site string, in listInput) (string, error) {
			if in.ID == "" {
				return "/v1/sites/" + site + "/devices", nil
			}
			if in.IncludeStats {
				return "/v1/sites/" + site + "/devices/" + in.ID + "/statistics/latest", nil
			}
			return "/v1/sites/" + site + "/devices/" + in.ID, nil
		}, true))

	add("cog_unifi_clients",
		"Read-only. List connected clients (name, IP, MAC, wired or wireless, uplink device, connected since). "+
			"Pass id for one client. Supports offset, limit (max 200), filter.",
		listHandler(p, maxBytes, func(site string, in listInput) (string, error) {
			if in.ID != "" {
				return "/v1/sites/" + site + "/clients/" + in.ID, nil
			}
			return "/v1/sites/" + site + "/clients", nil
		}, true))

	add("cog_unifi_networks",
		"Read-only. List configured networks and VLANs.",
		listHandler(p, maxBytes, sitePath("/networks"), false))

	add("cog_unifi_wifi",
		"Read-only. List WiFi broadcasts (SSIDs) and their settings. Passphrases are redacted.",
		listHandler(p, maxBytes, sitePath("/wifi/broadcasts"), false))

	add("cog_unifi_wans",
		"Read-only. List WAN interfaces on the gateway.",
		listHandler(p, maxBytes, sitePath("/wans"), false))

	add("cog_unifi_firewall",
		"Read-only. List firewall zones (kind=zones, default) or firewall policies (kind=policies).",
		listHandler(p, maxBytes, func(site string, in listInput) (string, error) {
			switch in.Kind {
			case "", "zones":
				return "/v1/sites/" + site + "/firewall/zones", nil
			case "policies":
				return "/v1/sites/" + site + "/firewall/policies", nil
			}
			return "", fmt.Errorf("kind must be zones or policies, got %q", in.Kind)
		}, false))
}

type listInput struct {
	ID           string `json:"id,omitempty"`
	IncludeStats bool   `json:"include_stats,omitempty"`
	Kind         string `json:"kind,omitempty"`
	Offset       int    `json:"offset,omitempty"`
	Limit        int    `json:"limit,omitempty"`
	Filter       string `json:"filter,omitempty"`
}

func sitePath(suffix string) func(string, listInput) (string, error) {
	return func(site string, _ listInput) (string, error) { return "/v1/sites/" + site + suffix, nil }
}

func listHandler(p *Provider, maxBytes int, path func(site string, in listInput) (string, error), idOK bool) mcp.ToolHandlerFor[listInput, map[string]any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in listInput) (*mcp.CallToolResult, map[string]any, error) {
		if !idOK && (in.ID != "" || in.IncludeStats) {
			return errResult("this tool takes no id"), nil, nil
		}
		if in.ID != "" && !PathAllowed("/v1/sites/x/devices/"+in.ID) {
			return errResult("id has invalid characters"), nil, nil
		}
		c, _, err := p.get()
		if err != nil {
			return errResult(err.Error()), nil, nil
		}
		site := ""
		// /v1/sites needs no site id; everything else does.
		probe, _ := path("", in)
		if probe != "/v1/sites" {
			if site, err = c.SiteID(ctx); err != nil {
				return errResult(err.Error()), nil, nil
			}
		}
		pth, err := path(site, in)
		if err != nil {
			return errResult(err.Error()), nil, nil
		}
		q := url.Values{}
		if in.Offset > 0 {
			q.Set("offset", strconv.Itoa(in.Offset))
		}
		if in.Limit > 0 {
			if in.Limit > 200 {
				in.Limit = 200
			}
			q.Set("limit", strconv.Itoa(in.Limit))
		}
		if in.Filter != "" {
			q.Set("filter", in.Filter)
		}
		v, err := c.Get(ctx, pth, q)
		if err != nil {
			return errResult(err.Error()), nil, nil
		}
		return okResult(map[string]any{"result": v}, maxBytes)
	}
}

func makeStatusHandler(p *Provider, maxBytes int) mcp.ToolHandlerFor[struct{}, map[string]any] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, map[string]any, error) {
		out := map[string]any{"read_only": true}
		c, cfg, err := p.get()
		if err != nil {
			out["configured"] = false
			out["error"] = err.Error()
			return okResult(out, maxBytes)
		}
		out["configured"] = true
		out["host"] = cfg.Host
		out["site"] = cfg.Site
		out["tls_pinned"] = cfg.TLSFingerprintSHA256 != ""

		if fp, err := ObserveCertificate(ctx, cfg.Host); err != nil {
			out["reachable"] = false
			out["error"] = err.Error()
			return okResult(out, maxBytes)
		} else {
			out["reachable"] = true
			out["tls_observed_sha256"] = fp
			if cfg.TLSFingerprintSHA256 != "" {
				out["tls_pin_matches"] = fp == cfg.TLSFingerprintSHA256
			}
		}

		if key, err := cfg.resolveAPIKey(ctx); err != nil {
			out["api_key"] = map[string]any{"resolved": false, "error": err.Error()}
		} else {
			src := "api_key_command"
			if strings.TrimSpace(envKey()) != "" {
				src = "env:UNIFI_API_KEY"
			}
			out["api_key"] = map[string]any{"resolved": true, "source": src, "fingerprint": Fingerprint(key)}
		}

		if info, err := c.Get(ctx, "/v1/info", nil); err != nil {
			out["api_ok"] = false
			out["api_error"] = err.Error()
		} else {
			out["api_ok"] = true
			out["info"] = info
		}
		return okResult(out, maxBytes)
	}
}

func okResult(v map[string]any, maxBytes int) (*mcp.CallToolResult, map[string]any, error) {
	b, _ := json.MarshalIndent(v, "", "  ")
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: capOutput(string(b), maxBytes)}}}, v, nil
}

func errResult(msg string) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: msg}}}
}

func capOutput(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n[output truncated: returned %d of %d bytes; narrow with offset/limit/filter or id]", cut, len(s))
}
