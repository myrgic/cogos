// mcp_tool_assets.go — cog_assets_list and cog_assets_get: the MCP
// counterparts of GET /v1/assets and GET /v1/assets/{hash}
// (serve_assets.go). Same snapshot, same filters, no bytes.
package engine

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/myrgic/cogos/internal/providers/assets"
)

type assetsListInput struct {
	Drift   string `json:"drift,omitempty" jsonschema:"Only assets with this drift kind: no-payload, no-manifest-line, hash-mismatch, or any"`
	Verify  string `json:"verify,omitempty" jsonschema:"Only assets in this verify state: ok, mismatch, unverified, missing"`
	Present string `json:"present,omitempty" jsonschema:"true or false: only assets whose payload is (or is not) on this node"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Maximum rows to return (default 200)"`
}

type assetsGetInput struct {
	Hash string `json:"hash" jsonschema:"The content hash, bare hex or sha256:<hex>"`
}

func (m *MCPServer) toolAssetsList(_ context.Context, _ *mcp.CallToolRequest, in assetsListInput) (*mcp.CallToolResult, any, error) {
	snap, err := assets.Global().Latest(m.cfg.WorkspaceRoot)
	if err != nil {
		return fallbackResult("cog_assets_list: the asset observatory has no observation yet",
			"GET /v1/assets (local port 6931)")
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 200
	}
	rows := filterAssets(snap, assetsQuery{Drift: in.Drift, Verify: in.Verify, Present: in.Present, Limit: limit})
	return m.cappedMarshal(map[string]any{
		"observed_at": snap.ObservedAt,
		"summary":     snap.Summary,
		"assets":      rows,
	})
}

func (m *MCPServer) toolAssetsGet(_ context.Context, _ *mcp.CallToolRequest, in assetsGetInput) (*mcp.CallToolResult, any, error) {
	snap, err := assets.Global().Latest(m.cfg.WorkspaceRoot)
	if err != nil {
		return fallbackResult("cog_assets_get: the asset observatory has no observation yet",
			"GET /v1/assets/{hash} (local port 6931)")
	}
	row, ok := findAsset(snap, in.Hash)
	if !ok {
		return fallbackResult(fmt.Sprintf("cog_assets_get: no asset %q on this node", in.Hash),
			"GET /v1/assets?drift=any to list drifted assets")
	}
	return m.cappedMarshal(row)
}
