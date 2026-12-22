// mcp_stage_app.go — one HTML page served as an MCP App.
//
// Off unless kernel.yaml has a stage_ui.app block (serve_stage_ui.go, which
// documents it and what serving a page means for its source). With one, the
// kernel registers:
//
//   - the resource ui://cogos/desktop/<first 16 hex of the page's sha256>,
//     with the MCP Apps media type. The digest is in the URI because hosts
//     cache a page by its URI, so a new page needs a new one. Each configured
//     alias (an earlier page's digest) is a resource too, answering with the
//     current page, so a conversation that holds an old address still opens.
//     Aliases therefore show in resources/list; the count is bounded.
//   - the tool open_desktop, whose _meta names that resource. A host that
//     supports MCP Apps shows the page; any other shows the tool's sentence.
//     The sentence is fixed: the model reads it, so it carries no data.
//
// Both go to the stage tool set, and to the operator like every scoped tool
// (addScopedRawTool): operator means the full catalog, and a tool that names a
// resource its caller cannot read would be broken there. No other set gets
// either. The page calls tools as the seat that opened it, through its host;
// serving it grants nothing.
//
// The file is read once, here, and the bytes that matched the digest are the
// bytes served: a later change to the file changes nothing until a restart.
// Any fault registers neither the resource nor the tool.
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	stageAppMIMEType   = "text/html;profile=mcp-app" // MCP Apps
	stageAppURIPrefix  = "ui://cogos/desktop/"
	stageAppTool       = "open_desktop"
	stageAppMaxBytes   = 8 << 20
	stageAppMaxAliases = 8
	stageAppText       = "The desktop page opens in an app that can display one. If no page appears, the other tools work without it."
)

// registerStageApp adds the configured page and its tool. Called once, while
// the server is built.
func (m *MCPServer) registerStageApp() {
	if m.cfg == nil || !m.cfg.StageUI.App.Present {
		return
	}
	page, uris, err := loadStageApp(m.cfg.StageUI.App)
	if err != nil {
		slog.Error("mcp: stage_ui.app not served", "err", err)
		return
	}
	read := func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
			URI:      req.Params.URI,
			MIMEType: stageAppMIMEType,
			Text:     page,
			Meta: mcp.Meta{"ui": map[string]any{
				"csp":                   map[string]any{}, // no outside origin
				"prefersBorder":         false,
				"preferredDisplayMode":  "fullscreen",
				"availableDisplayModes": []string{"inline", "fullscreen"},
			}},
		}}}, nil
	}
	for _, uri := range uris {
		addScopedResource(m, []MCPToolSet{MCPToolSetStage}, &mcp.Resource{
			URI:         uri,
			Name:        "desktop",
			Title:       "Desktop",
			Description: "The page open_desktop shows.",
			MIMEType:    stageAppMIMEType,
		}, read)
	}
	m.scopes.allowTool(MCPToolSetStage, stageAppTool)
	addScopedRawTool(m, &mcp.Tool{
		Meta: mcp.Meta{
			"ui":             map[string]any{"resourceUri": uris[0]},
			"ui/resourceUri": uris[0], // the older flat key, for hosts that read only it
		},
		Name:         stageAppTool,
		Title:        "Open the desktop",
		Description:  "Show this server's desktop page, in an app that can display one. Takes no arguments and changes nothing.",
		Annotations:  &mcp.ToolAnnotations{Title: "Open the desktop", ReadOnlyHint: true, DestructiveHint: stageBool(false), OpenWorldHint: stageBool(false)},
		InputSchema:  &jsonschema.Schema{Type: "object", Title: stageAppTool + "Arguments", Properties: map[string]*jsonschema.Schema{}},
		OutputSchema: stageTextOutputSchema(stageAppTool),
	}, stageRawText(stageArgObject, func(context.Context, map[string]json.RawMessage) string { return stageAppText }))
	slog.Info("mcp: serving stage_ui.app", "uri", uris[0], "bytes", len(page), "aliases", len(uris)-1)
}

// loadStageApp checks the config, reads the page and returns it with the URIs
// that answer with it, the current one first.
func loadStageApp(c StageUIAppConfig) (page string, uris []string, err error) {
	if c.Err != nil {
		return "", nil, c.Err
	}
	if !filepath.IsAbs(c.Path) {
		return "", nil, fmt.Errorf("path %q: want an absolute path", c.Path)
	}
	want, err := stageAppDigest(c.SHA256)
	if err != nil {
		return "", nil, fmt.Errorf("sha256: %w", err)
	}
	if len(c.Aliases) > stageAppMaxAliases {
		return "", nil, fmt.Errorf("aliases: %d listed, want at most %d", len(c.Aliases), stageAppMaxAliases)
	}
	uris = []string{stageAppURIPrefix + want[:16]}
	for i, a := range c.Aliases {
		d, err := stageAppDigest(a)
		if err != nil {
			return "", nil, fmt.Errorf("aliases[%d]: %w", i, err)
		}
		if uri := stageAppURIPrefix + d[:16]; !slices.Contains(uris, uri) {
			uris = append(uris, uri)
		}
	}
	b, err := readStageAppFile(c.Path)
	if err != nil {
		return "", nil, err
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != want {
		return "", nil, fmt.Errorf("%s: sha256 is %x, not the configured %s", c.Path, sum, want)
	}
	// The page travels as a JSON string, which would silently replace bytes
	// that are not UTF-8 and leave out empty text.
	if len(b) == 0 || !utf8.Valid(b) {
		return "", nil, fmt.Errorf("%s: want a non-empty UTF-8 file", c.Path)
	}
	return string(b), uris, nil
}

// stageAppDigest returns s, a full sha256 in hex, in lower case.
func stageAppDigest(s string) (string, error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != sha256.Size {
		return "", errors.New("want a full sha256, 64 hex digits")
	}
	return hex.EncodeToString(b), nil
}

// readStageAppFile reads a regular file of at most stageAppMaxBytes. The open
// does not block, so a named pipe is refused rather than holding up the start,
// and the bound is on what is read, not on a size reported before.
func readStageAppFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, stageAppMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > stageAppMaxBytes {
		return nil, fmt.Errorf("%s: larger than %d bytes", path, stageAppMaxBytes)
	}
	return b, nil
}
