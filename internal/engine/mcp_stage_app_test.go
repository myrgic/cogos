// mcp_stage_app_test.go — stage_ui.app: one page served as an MCP App to the
// OAuth clients the block lists, off by default. The page here is a made-up placeholder.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"
)

const (
	testAppPage   = "<!doctype html><title>Placeholder</title><p>placeholder-page \u00e9 &amp; <script>1 < 2</script></p>\n"
	testAppMarker = "placeholder-page"
)

// testAppConfig writes body to a file and returns the config that serves it.
func testAppConfig(t *testing.T, body string, aliases ...string) StageUIAppConfig {
	t.Helper()
	p := filepath.Join(t.TempDir(), "page.html")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return StageUIAppConfig{Present: true, Path: p, SHA256: sha256Hex(body), Clients: []string{stageOAuthClaudeAIClient}, Aliases: aliases}
}

func testAppURI(digest string) string { return "ui://cogos/desktop/" + digest[:16] }

func newStageAppServer(t *testing.T, app StageUIAppConfig) *MCPServer {
	t.Helper()
	cfg := makeConfig(t, makeWorkspace(t))
	cfg.StageUI.App = app
	nuc := makeNucleus("Cog", "tester")
	return NewMCPServer(cfg, nuc, NewProcess(cfg, nuc))
}

func appResources(t *testing.T, sess *mcp.ClientSession) []string {
	t.Helper()
	res, err := sess.ListResources(t.Context(), nil)
	if err != nil {
		t.Fatalf("resources/list: %v", err)
	}
	var uris []string
	for _, r := range res.Resources {
		uris = append(uris, r.URI)
	}
	slices.Sort(uris)
	return uris
}

// wantNoResource fails unless reading uri answers "resource not found".
func wantNoResource(t *testing.T, who string, sess *mcp.ClientSession, uri string) {
	t.Helper()
	res, err := sess.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: uri})
	var we *jsonrpc.Error
	if err == nil {
		t.Errorf("%s: read of %s answered %d contents, want not found", who, uri, len(res.Contents))
	} else if !errors.As(err, &we) || we.Code != mcp.CodeResourceNotFound {
		t.Errorf("%s: read of %s = %v, want resource not found", who, uri, err)
	}
}

// wantPage reads uri and checks the bytes, the media type and the _meta.
func wantPage(t *testing.T, who string, sess *mcp.ClientSession, uri string) {
	t.Helper()
	res, err := sess.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: uri})
	if err != nil || len(res.Contents) != 1 {
		t.Errorf("%s: read of %s: %v", who, uri, err)
		return
	}
	c := res.Contents[0]
	if c.Text != testAppPage || c.URI != uri || c.MIMEType != "text/html;profile=mcp-app" {
		t.Errorf("%s: read of %s = uri %q, mime %q, %d bytes of text", who, uri, c.URI, c.MIMEType, len(c.Text))
	}
	meta, _ := json.Marshal(c.Meta)
	if want := `{"ui":{"availableDisplayModes":["inline","fullscreen"],"csp":{},"preferredDisplayMode":"fullscreen","prefersBorder":false}}`; string(meta) != want {
		t.Errorf("%s: _meta = %s, want %s", who, meta, want)
	}
}

// operatorResourceURIs are the kernel's own resources (registerResources).
var operatorResourceURIs = []string{"cog://kernel/status", "cogos://config", "cogos://field", "cogos://nucleus", "cogos://state"}

func TestStageApp_ServedToTheStageAppSet(t *testing.T) {
	alias := sha256Hex("an earlier page")
	// An alias in capitals, one listed twice and one equal to the current
	// digest are all accepted, and listed once.
	app := testAppConfig(t, testAppPage, strings.ToUpper(alias), alias, sha256Hex(testAppPage))
	app.SHA256 = strings.ToUpper(app.SHA256)
	m := newStageAppServer(t, app)
	// The bytes that matched at start are the ones served.
	if err := os.WriteFile(app.Path, []byte("changed later"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := serveWithToolSets(t, m)
	uri := testAppURI(sha256Hex(testAppPage))
	aliasURI := testAppURI(alias)

	stage := connectAs(t, srv.URL, strp(string(MCPToolSetStageApp)))
	list, err := stage.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(stageToolNames), "open_desktop")
	slices.Sort(want)
	if got := sortedToolNames(list.Tools); !slices.Equal(got, want) {
		t.Fatalf("stage-app catalog = %v, want %v", got, want)
	}
	i := slices.IndexFunc(list.Tools, func(tl *mcp.Tool) bool { return tl.Name == "open_desktop" })
	tool := list.Tools[i]
	meta, _ := json.Marshal(tool.Meta)
	if want := `{"ui":{"resourceUri":"` + uri + `"},"ui/resourceUri":"` + uri + `"}`; string(meta) != want {
		t.Errorf("open_desktop _meta = %s, want %s", meta, want)
	}
	if a := tool.Annotations; a == nil || !a.ReadOnlyHint || a.DestructiveHint == nil || *a.DestructiveHint {
		t.Errorf("open_desktop annotations = %+v, want read-only", tool.Annotations)
	}

	wantURIs := []string{uri, aliasURI}
	slices.Sort(wantURIs)
	if got := appResources(t, stage); !slices.Equal(got, wantURIs) {
		t.Errorf("stage resources = %v, want %v", got, wantURIs)
	}
	wantPage(t, "stage", stage, uri)
	wantPage(t, "stage", stage, aliasURI)
	for _, bad := range []string{testAppURI(sha256Hex("never served")), "ui://cogos/desktop/", uri + "0", "file://" + app.Path} {
		wantNoResource(t, "stage", stage, bad)
	}

	// The call answers one fixed sentence, in the shape of every Stage tool.
	res, err := stage.CallTool(t.Context(), &mcp.CallToolParams{Name: "open_desktop"})
	if err != nil || res.IsError {
		t.Fatalf("open_desktop: %v %+v", err, res)
	}
	out, _ := res.StructuredContent.(map[string]any)
	if text := probeResultText(res); text != stageAppText || out["result"] != text {
		t.Errorf("open_desktop = %q, structured %v", text, res.StructuredContent)
	}

	// The operator's own resources stay the operator's, page or no page.
	for _, u := range operatorResourceURIs {
		wantNoResource(t, "stage", stage, u)
	}
	// Every other named set, the plain stage set first, gets neither.
	for _, set := range []string{string(MCPToolSetStage), string(MCPToolSetIRC), "bogus", "", "operator"} {
		sess := connectAs(t, srv.URL, strp(set))
		if sess.InitializeResult().Capabilities.Resources != nil {
			t.Errorf("set %q advertises resources", set)
		}
		if got := appResources(t, sess); len(got) != 0 {
			t.Errorf("set %q lists resources %v", set, got)
		}
		for _, u := range append([]string{uri, aliasURI}, operatorResourceURIs...) {
			wantNoResource(t, "set "+set, sess, u)
		}
		if hasTool(listToolsAs(t, srv.URL, strp(set)), "open_desktop") {
			t.Errorf("set %q lists open_desktop", set)
		}
		if _, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "open_desktop"}); err == nil {
			t.Errorf("set %q may call open_desktop", set)
		}
	}

	// Nor does the operator, on whose catalog the kernel's own chat draws.
	op := connectAs(t, srv.URL, nil)
	if got := appResources(t, op); !slices.Equal(got, operatorResourceURIs) {
		t.Errorf("operator resources = %v, want only %v", got, operatorResourceURIs)
	}
	for _, u := range []string{uri, aliasURI} {
		wantNoResource(t, "operator", op, u)
	}
	if hasTool(listToolsAs(t, srv.URL, nil), "open_desktop") {
		t.Error("operator catalog has open_desktop")
	}
	if slices.ContainsFunc(m.ToolDefinitions(), func(d ToolDefinition) bool { return d.Name == "open_desktop" }) {
		t.Error("the kernel's own tool definitions have open_desktop")
	}
	if _, err := op.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "cogos://config"}); err != nil {
		var we *jsonrpc.Error
		if errors.As(err, &we) && we.Code == mcp.CodeResourceNotFound {
			t.Errorf("operator cannot reach cogos://config: the refusals above prove nothing")
		}
	}
}

// catalogOf is everything a caller of set learns by listing.
func catalogOf(t *testing.T, url string, set *string) string {
	t.Helper()
	sess := connectAs(t, url, set)
	tools, err := sess.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := sess.ListResources(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := sess.ListResourceTemplates(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal([]any{sess.InitializeResult(), tools, res, tmpl})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// With no app block, and with any broken one, every catalog is the one a
// kernel without the setting serves; a broken block says so in the log.
func TestStageApp_AbsentOrBrokenChangesNothing(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	sets := map[string]*string{"operator": nil, "stage": strp(string(MCPToolSetStage)), "stage-app": strp(string(MCPToolSetStageApp)), "irc": strp(string(MCPToolSetIRC)), "unknown": strp("bogus")}
	catalogs := func(m *MCPServer) map[string]string {
		srv := serveWithToolSets(t, m)
		out := map[string]string{}
		for name, set := range sets {
			out[name] = catalogOf(t, srv.URL, set)
		}
		return out
	}
	base := catalogs(newStageAppServer(t, StageUIAppConfig{}))
	if strings.Contains(base["stage"], "ui://") || strings.Contains(base["stage"], `"resources":{`) || strings.Contains(base["operator"], "open_desktop") {
		t.Fatalf("a kernel with no app block offers one: %s", base["stage"])
	}
	if strings.Contains(logs.String(), "stage_ui.app") {
		t.Errorf("no app block, but the log says: %s", logs.String())
	}

	if base["stage-app"] != base["stage"] {
		t.Errorf("no page, but stage-app differs from stage:\n%s\n%s", base["stage-app"], base["stage"])
	}

	good := testAppConfig(t, testAppPage)
	with := func(f func(*StageUIAppConfig)) StageUIAppConfig { c := good; f(&c); return c }
	big := testAppConfig(t, strings.Repeat("a", stageAppMaxBytes+1))
	many := make([]string, stageAppMaxAliases+1)
	for i := range many {
		many[i] = sha256Hex(string(rune('a' + i)))
	}
	for _, tc := range []struct {
		name string
		app  StageUIAppConfig
		log  string // part of the logged error
	}{
		{"empty block", StageUIAppConfig{Present: true}, "clients: none listed"},
		{"undecodable block", with(func(c *StageUIAppConfig) { c.Err = errors.New("bad block") }), "bad block"},
		{"undecodable block without clients", with(func(c *StageUIAppConfig) { c.Err, c.Clients = errors.New("bad block"), nil }), "bad block"},
		{"relative path", with(func(c *StageUIAppConfig) { c.Path = "page.html" }), "absolute path"},
		{"missing file", with(func(c *StageUIAppConfig) { c.Path += ".gone" }), "no such file"},
		{"directory", with(func(c *StageUIAppConfig) { c.Path = filepath.Dir(c.Path) }), "not a regular file"},
		{"too large", big, "larger than"},
		{"empty file", testAppConfig(t, ""), "non-empty"},
		{"not UTF-8", testAppConfig(t, "a\xffb"), "UTF-8"},
		{"another page's digest", with(func(c *StageUIAppConfig) { c.SHA256 = sha256Hex("other") }), "not the configured"},
		{"no digest", with(func(c *StageUIAppConfig) { c.SHA256 = "" }), "64 hex digits"},
		{"short digest", with(func(c *StageUIAppConfig) { c.SHA256 = c.SHA256[:16] }), "64 hex digits"},
		{"digest not hex", with(func(c *StageUIAppConfig) { c.SHA256 = strings.Repeat("z", 64) }), "64 hex digits"},
		{"no clients", with(func(c *StageUIAppConfig) { c.Clients = nil }), "clients: none listed"},
		{"unregistered client", with(func(c *StageUIAppConfig) { c.Clients = append(slices.Clone(c.Clients), "https://example.com/c") }), "clients[1]"},
		{"client by seat name", with(func(c *StageUIAppConfig) { c.Clients = []string{"cog-duet"} }), "clients[0]"},
		{"bad alias", with(func(c *StageUIAppConfig) { c.Aliases = []string{sha256Hex("x"), "../config"} }), "aliases[1]"},
		{"too many aliases", with(func(c *StageUIAppConfig) { c.Aliases = many }), "at most 8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs.Reset()
			m := newStageAppServer(t, tc.app)
			if set := m.stageSetForClient(stageOAuthClaudeAIClient); set != MCPToolSetStage {
				t.Errorf("set = %q, want stage", set)
			}
			got := catalogs(m)
			for name := range sets {
				if got[name] != base[name] {
					t.Errorf("%s catalog changed\n got: %s\nwant: %s", name, got[name], base[name])
				}
			}
			if l := logs.String(); strings.Count(l, "stage_ui.app not served") != 1 || !strings.Contains(l, tc.log) {
				t.Errorf("log = %q, want one error with %q", l, tc.log)
			}
		})
	}
}

// The largest page allowed is read whole.
func TestStageApp_LargestPage(t *testing.T) {
	c := testAppConfig(t, strings.Repeat("a", stageAppMaxBytes))
	page, _, err := loadStageApp(c)
	if err != nil || len(page) != stageAppMaxBytes {
		t.Fatalf("%d bytes, err %v", len(page), err)
	}
}

// A scoped resource reaches the sets it names, those already built included,
// and no other; naming an unrecognised set serves nobody.
func TestMCPToolSetScopedResource(t *testing.T) {
	m, _ := newToolSetTestServer(t)
	srv := serveWithToolSets(t, m)
	listToolsAs(t, srv.URL, strp(string(MCPToolSetStage))) // built before the registration
	h := func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{Text: "x"}}}, nil
	}
	m.scopes.recordResource([]MCPToolSet{MCPToolSetStage, "bogus"}, &mcp.Resource{URI: "test://stage", Name: "a"}, h)
	m.scopes.recordResource([]MCPToolSet{MCPToolSetIRC}, &mcp.Resource{URI: "test://irc", Name: "b"}, h)

	for set, want := range map[string][]string{"stage": {"test://stage"}, "irc": {"test://irc"}, "bogus": nil} {
		if got := appResources(t, connectAs(t, srv.URL, strp(set))); !slices.Equal(got, want) {
			t.Errorf("set %q lists %v, want %v", set, got, want)
		}
	}
	if op := appResources(t, connectAs(t, srv.URL, nil)); slices.Contains(op, "test://stage") || slices.Contains(op, "test://irc") {
		t.Errorf("operator lists a set's resource: %v", op)
	}
}

// checkNoStageApp checks that an admitted seat has the plain stage set only.
// want is the number of tools the caller is offered: the whole stage set for
// an OAuth client, the share-key subset (stageKeyListedNames) for a key.
func checkNoStageApp(t *testing.T, who string, sess *mcp.ClientSession, want int) {
	t.Helper()
	if got := appResources(t, sess); len(got) != 0 {
		t.Errorf("%s: resources/list = %v, want none", who, got)
	}
	wantNoResource(t, who, sess, testAppURI(sha256Hex(testAppPage)))
	res, err := sess.ListTools(t.Context(), nil)
	if err != nil || hasTool(res.Tools, "open_desktop") || len(res.Tools) != want {
		t.Errorf("%s: tools/list = %d tools (err %v), want the stage set alone", who, len(res.Tools), err)
	}
	if _, err := sess.CallTool(t.Context(), &mcp.CallToolParams{Name: "open_desktop"}); err == nil {
		t.Errorf("%s: may call open_desktop", who)
	}
}

// checkStageAppDoor checks what a listed client gets through the real door.
func checkStageAppDoor(t *testing.T, sess *mcp.ClientSession) {
	t.Helper()
	uri := testAppURI(sha256Hex(testAppPage))
	if got := appResources(t, sess); !slices.Equal(got, []string{uri}) {
		t.Errorf("resources/list = %v, want [%s]", got, uri)
	}
	wantPage(t, "door", sess, uri)
	for _, u := range operatorResourceURIs {
		wantNoResource(t, "door", sess, u)
	}
	res, err := sess.ListTools(t.Context(), nil)
	if err != nil || !hasTool(res.Tools, "open_desktop") || len(res.Tools) != len(stageToolNames)+1 {
		t.Errorf("tools/list = %d tools (err %v), want the stage set and open_desktop", len(res.Tools), err)
	}
}

// stageAppAsks are the three requests a caller with no valid credential tries.
func stageAppAsks() []string {
	uri := testAppURI(sha256Hex(testAppPage))
	return []string{
		`{"jsonrpc":"2.0","id":1,"method":"resources/list","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"` + uri + `"}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}`,
	}
}

// A connector key never opens the page, not even the owner's: a key does not
// say which AI host holds it.
func TestStageApp_KeyDoor(t *testing.T) {
	app := testAppConfig(t, testAppPage)
	f := newNativeFixtureWith(t, StageUIUpstreamNone, true, func(c *StageUIConfig) { c.App = app })
	if set := f.m.stageSetForClient(stageOAuthClaudeAIClient); set != MCPToolSetStageApp {
		t.Fatalf("the page is not served (set %q): the checks below prove nothing", set)
	}
	sess := f.connect(nativeKeyWeb)
	checkNoStageApp(t, "key door", sess, len(stageKeyListedNames()))

	hdr := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
	for _, body := range stageAppAsks() {
		for _, sid := range []string{"", sess.ID()} { // also with a live session's id
			hdr["Mcp-Session-Id"] = sid
			for _, key := range []string{nativeKeyBad, nativeKeyOther, nativeKeyGuest} {
				if code, got, _ := f.raw("POST", "/mcp-connector/"+key+"/mcp", hdr, body); code != 403 || got != string(stageConnectorKeyRefusal) {
					t.Errorf("key %q, session %q: %s = %d %.200q, want the Stage's 403", key, sid, body, code, got)
				}
			}
		}
	}
}

func TestStageApp_OAuthDoor(t *testing.T) {
	app := testAppConfig(t, testAppPage)
	// The page is named on the primary block, which has no listener here: the
	// door is a stage_ui_listeners entry's. The edge check in front of the door
	// is off, so the refusals below are the door's own.
	e := newOAuthDoorEnv(t, func(c *Config) {
		c.StageUI.App = app
		c.StageUIListeners[0].StageUI.ConnectorAuth = StageUIConnectorAuthOff
	})
	tok := e.signIn(stageOAuthClaudeAIClient, doorClaudeCB, testVerifier)
	sess, _ := e.connect(tok.AccessToken)
	checkStageAppDoor(t, sess)

	hdr := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
	for _, body := range stageAppAsks() {
		for _, sid := range []string{"", sess.ID()} {
			hdr["Mcp-Session-Id"] = sid
			for _, auth := range []string{"", "Bearer cgat_nope", "Bearer " + tok.RefreshToken} {
				hdr["Authorization"] = auth
				if code, got, _ := e.do("POST", "/mcp", hdr, body); code != 401 || strings.Contains(got, testAppMarker) || strings.Contains(got, "open_desktop") || strings.Contains(got, "ui://") {
					t.Errorf("auth %.12q, session %q: %s = %d %.200q, want 401", auth, sid, body, code, got)
				}
			}
		}
	}
}

// Only the clients the block lists get the page: another seat signed in at the
// same door, with the same rights otherwise, gets the plain stage set.
func TestStageApp_OnlyListedClients(t *testing.T) {
	app := testAppConfig(t, testAppPage)
	app.Clients = []string{stageOAuthClaudeAIClient, stageOAuthDuetClient}
	var doors *stageNativeDoors
	stageNativeDoorsTestHook = func(d *stageNativeDoors) { doors = d }
	t.Cleanup(func() { stageNativeDoorsTestHook = nil })
	e := newOAuthDoorEnv(t, func(c *Config) { c.StageUI.App = app })
	m := e.s.mcpServer

	for id, want := range map[string]MCPToolSet{
		stageOAuthClaudeAIClient: MCPToolSetStageApp, stageOAuthDuetClient: MCPToolSetStageApp,
		stageOAuthDotClient: MCPToolSetStage, stageOAuthCodexClient: MCPToolSetStage, stageOAuthStageWebClient: MCPToolSetStage,
		"": MCPToolSetStage, "cog-duet": MCPToolSetStage,
	} {
		if got := m.stageSetForClient(id); got != want {
			t.Errorf("client %q gets %q, want %q", id, got, want)
		}
	}
	dot, _ := e.connect(e.signIn(stageOAuthDotClient, doorChatGPTCB, testVerifier).AccessToken)
	checkNoStageApp(t, "unlisted client", dot, len(stageToolNames))
	duet, _ := e.connect(e.signIn(stageOAuthDuetClient, doorClaudeCB, doorVerifierAlt).AccessToken)
	checkStageAppDoor(t, duet)

	// A session with the page is ended and forgotten like any other.
	if n := doors.sessions.len(); n != 2 {
		t.Fatalf("records = %d, want 2", n)
	}
	closeStageSession(m, duet.ID())
	for end := time.Now().Add(5 * time.Second); doors.sessions.len() != 1 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	if n := doors.sessions.len(); n != 1 {
		t.Errorf("records = %d after one session ended, want 1", n)
	}
}

func TestStageUIApp_Config(t *testing.T) {
	load := func(y string) *Config {
		t.Helper()
		root := makeWorkspace(t)
		p := filepath.Join(root, ".cog", "config", "kernel.yaml")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(y), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(root, 0)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	if app := load("stage_ui:\n  keys: enforce\n").StageUI.App; app.Present {
		t.Errorf("no app block, got %+v", app)
	}
	app := load("stage_ui:\n  app:\n    path: /srv/page.html\n    sha256: abc\n    clients: [c1]\n    aliases: [d1, d2]\n").StageUI.App
	if !app.Present || app.Err != nil || app.Path != "/srv/page.html" || app.SHA256 != "abc" || !slices.Equal(app.Clients, []string{"c1"}) || !slices.Equal(app.Aliases, []string{"d1", "d2"}) {
		t.Errorf("app = %+v", app)
	}
	// v3 replaces the block whole.
	app = load("stage_ui:\n  app: {path: /a, sha256: abc, clients: [c1], aliases: [d1]}\nv3:\n  stage_ui:\n    app: {path: /b}\n").StageUI.App
	if !app.Present || app.Path != "/b" || app.SHA256 != "" || app.Clients != nil || app.Aliases != nil {
		t.Errorf("v3 app = %+v", app)
	}
	// A malformed block is kept as an error: the rest of the file still counts.
	for _, bad := range []string{"app: /srv/page.html", "app: {path: /a, aliases: d1}", "app: [x]", "app: {path: /a, alias: [d1]}"} {
		cfg := load("stage_ui:\n  keys: enforce\n  " + bad + "\n")
		if cfg.StageUI.Keys != "enforce" || !cfg.StageUI.App.Present || cfg.StageUI.App.Err == nil {
			t.Errorf("%s: keys %q, app %+v", bad, cfg.StageUI.Keys, cfg.StageUI.App)
		}
	}
	// The page is the kernel's, so an added listener may not name one.
	var n yaml.Node
	if err := yaml.Unmarshal([]byte("- name: a\n  addr: 127.0.0.1:0\n  upstream: none\n  app: {path: /a}\n"), &n); err != nil {
		t.Fatal(err)
	}
	var cfg Config
	applyStageUIListenersSection(&cfg, *n.Content[0])
	if err := validateStageUIListener(cfg.StageUIListeners[0]); err == nil || !strings.Contains(err.Error(), "app is not allowed") {
		t.Errorf("listener entry with app: %v", err)
	}
}
