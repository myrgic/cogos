package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// guardOtherMarker is an ordinary (not secret) line in another registered
// workspace: the file tools must not return it.
const guardOtherMarker = "FAKE-OTHER-WORKSPACE-PROBE-2b7e"

// registerWorkspaces points URIRegistry at a node directory whose global.yaml
// registers each name → root, and restores the hermetic registry after.
// Callers must not be parallel.
func registerWorkspaces(t *testing.T, ws map[string]string) {
	t.Helper()
	nodeDir := t.TempDir()
	var b strings.Builder
	b.WriteString("version: \"1.0\"\nworkspaces:\n")
	for name, root := range ws {
		fmt.Fprintf(&b, "  %s:\n    path: %s\n", name, root)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "global.yaml"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := URIRegistry
	URIRegistry = &uriRegistryImpl{nodeDirFn: func() string { return nodeDir }}
	t.Cleanup(func() { URIRegistry = prev })
}

// The file tools (cog_read_file, cog_grep_files) stay inside the SERVING
// workspace root, path and opened file both; only cog: URI resolution reads
// another registered workspace. A home-rooted registered workspace that
// contains the serving one is refused too. Not parallel: swaps URIRegistry.
func TestFileTools_StayInServingRoot(t *testing.T) {
	home := makeWorkspace(t) // a registered workspace at the fake HOME
	writeProbeFile(t, filepath.Join(home, "projects", "notes.md"), guardOtherMarker+"\n")
	writeProbeFile(t, filepath.Join(home, ".cog", "mem", "semantic", "homenote.cog.md"), guardOtherMarker+"\n")
	other := makeWorkspace(t)
	writeProbeFile(t, filepath.Join(other, "docs", "plain.md"), guardOtherMarker+"\n")
	writeProbeFile(t, filepath.Join(other, ".cog", "mem", "semantic", "shared.cog.md"), guardOtherMarker+"\n")

	// The serving workspace sits inside the home workspace.
	serving := filepath.Join(home, "work", "ws")
	for _, d := range []string{".cog/mem/semantic", "docs"} {
		if err := os.MkdirAll(filepath.Join(serving, filepath.FromSlash(d)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeProbeFile(t, filepath.Join(serving, "docs", "own.md"), guardOtherMarker+" own\n")
	mustSymlink(t, filepath.Join(other, "docs", "plain.md"), filepath.Join(serving, "docs", "olink.md"))
	mustSymlink(t, filepath.Join(home, "projects"), filepath.Join(serving, "hl"))
	mustSymlink(t, filepath.Join(other, "docs"), filepath.Join(serving, "ol"))
	registerWorkspaces(t, map[string]string{"homews": home, "otherws": other, "servingws": serving})

	req := stampedRequest(nodeRootScope)
	reads := []string{
		filepath.Join(other, "docs", "plain.md"),
		filepath.Join(home, "projects", "notes.md"),
		filepath.Join(home, ".cog", "mem", "semantic", "homenote.cog.md"),
		"../../projects/notes.md",
		filepath.Join(serving, "..", "..", "projects", "notes.md"),
		"docs/olink.md",
		"hl/notes.md",
		"ol/plain.md",
	}
	m := guardTestServer(t, serving)
	for _, p := range reads {
		for _, res := range []string{"abstract", "full"} {
			text := toolOut(m.toolReadFile(context.Background(), req, readFileInput{Path: p, Res: res}))
			if strings.Contains(text, guardOtherMarker) || !strings.Contains(text, "refused") {
				t.Errorf("cog_read_file %s res=%s: %.200q, want a refusal", p, res, text)
			}
		}
	}
	if text := toolOut(m.toolReadFile(context.Background(), req, readFileInput{Path: "docs/own.md", Res: "full"})); !strings.Contains(text, guardOtherMarker) {
		t.Errorf("cog_read_file of the serving workspace's own file: %.200q", text)
	}

	searchRoots := []string{other, home, filepath.Join(home, "projects"), "../..", "hl", "ol", "docs/olink.md"}
	for _, rg := range []bool{true, false} {
		gm := guardTestServer(t, serving)
		gm.grepWithoutRipgrep = !rg
		for _, p := range searchRoots {
			text := toolOut(gm.toolGrepFiles(context.Background(), req, grepFilesInput{Pattern: "FAKE-OTHER", Path: p, Res: "full"}))
			if strings.Contains(text, guardOtherMarker) || !strings.Contains(text, "search refused") {
				t.Errorf("grep rg=%v path=%s: %.200q, want a refusal", rg, p, text)
			}
		}
		// From the serving root: its own file matches, the links out don't.
		text := toolOut(gm.toolGrepFiles(context.Background(), req, grepFilesInput{Pattern: "FAKE-OTHER", Res: "full", MaxResults: 100}))
		if !strings.Contains(text, "own.md") {
			t.Errorf("grep rg=%v of the serving root: %.300q, want own.md", rg, text)
		}
		for _, leak := range []string{"olink.md", "plain.md", "notes.md"} {
			if strings.Contains(text, leak) {
				t.Errorf("grep rg=%v of the serving root names %s: %.300q", rg, leak, text)
			}
		}
	}

	// cog: URI resolution keeps reaching a registered workspace's ordinary
	// documents.
	if text := toolOut(m.toolReadCogdoc(context.Background(), req, readCogdocInput{URI: "cog://otherws/mem/semantic/shared"})); !strings.Contains(text, guardOtherMarker) {
		t.Errorf("cog_read_cogdoc cog://otherws/...: %.200q, want the note", text)
	}
}

// The ledger-class and block-store additions, in every reader.
func TestContentReads_StateAndObservatoryClasses(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	root := srv.cfg.WorkspaceRoot
	ledgerFiles := []string{
		".cog/state/conversations/_meta.json",
		".cog/state/conversations/claude-code/s1.jsonl",
		".cog/observatory/ingest/claude/a.jsonl",
		".cog/observatory/quarantine/claude/b.jsonl",
		".cog/var/logs/serve.log",
		".cog/var/stage/mcp_events.json",
		".cog/approvals/imported-holds.json",
		".cog/sync/inbox/e1.json",
	}
	blockFiles := []string{".cog/state/assets/index.jsonl"}
	for _, rel := range ledgerFiles {
		writeProbeFile(t, filepath.Join(root, filepath.FromSlash(rel)), guardLedgerMarker+"\n")
	}
	for _, rel := range blockFiles {
		writeProbeFile(t, filepath.Join(root, filepath.FromSlash(rel)), guardBlobMarker+"\n")
	}
	writeProbeFile(t, filepath.Join(root, ".cog", "state", "eval-baselines.json"), "ordinary state\n")
	mustSymlink(t, filepath.Join(root, ".cog", "state", "conversations", "_meta.json"), filepath.Join(root, ".cog", "mem", "semantic", "meta-link.md"))
	mustSymlink(t, filepath.Join(root, ".cog", "state", "assets", "index.jsonl"), filepath.Join(root, ".cog", "mem", "semantic", "assets-link.md"))

	m := NewMCPServer(srv.cfg, makeNucleus("Cog", "tester"), srv.process)
	writeOnly := mintScopedTestGrant(t, srv, "cls-write", ScopeWrite)
	withLedger := mintScopedTestGrant(t, srv, "cls-ledger", ScopeWrite, ScopeLedgerRead)
	withBlocks := mintScopedTestGrant(t, srv, "cls-blocks", ScopeWrite, ScopeBlocksRead)

	check := func(name, marker, text string, shown bool) {
		t.Helper()
		if strings.Contains(text, marker) != shown {
			t.Errorf("%s: marker shown %v, want %v: %.200q", name, !shown, shown, text)
		}
	}
	type cls struct {
		files  []string
		marker string
		scope  string
		token  string
	}
	for _, c := range []cls{{ledgerFiles, guardLedgerMarker, ScopeLedgerRead, withLedger}, {blockFiles, guardBlobMarker, ScopeBlocksRead, withBlocks}} {
		for _, rel := range c.files {
			uri := "cog:kernel/" + strings.TrimPrefix(rel, ".cog/")
			check("cog_read_file "+rel, c.marker, toolOut(m.toolReadFile(context.Background(), stampedRequest(ScopeWrite), readFileInput{Path: rel, Res: "full"})), false)
			check("cog_read_file "+rel+" scoped", c.marker, toolOut(m.toolReadFile(context.Background(), stampedRequest(ScopeWrite, c.scope), readFileInput{Path: rel, Res: "full"})), true)
			check("cog_read_cogdoc "+uri, c.marker, toolOut(m.toolReadCogdoc(context.Background(), stampedRequest(ScopeWrite), readCogdocInput{URI: uri})), false)
			check("cog_read_cogdoc "+uri+" scoped", c.marker, toolOut(m.toolReadCogdoc(context.Background(), stampedRequest(ScopeWrite, c.scope), readCogdocInput{URI: uri})), true)
			if got, body := doStateRead(t, ts, http.MethodGet, "/v1/cogdoc/read?uri="+url.QueryEscape(uri), writeOnly, "", ""); got != http.StatusForbidden || strings.Contains(body, c.marker) {
				t.Errorf("/v1/cogdoc/read %s write-only: %d %.120q, want 403", uri, got, body)
			}
			if got, body := doStateRead(t, ts, http.MethodGet, "/v1/cogdoc/read?uri="+url.QueryEscape(uri), c.token, "", ""); got != http.StatusOK || !strings.Contains(body, c.marker) {
				t.Errorf("/v1/cogdoc/read %s with %s: %d %.120q, want the content", uri, c.scope, got, body)
			}
		}
		for _, rg := range []bool{true, false} {
			gm := NewMCPServer(srv.cfg, makeNucleus("Cog", "tester"), srv.process)
			gm.grepWithoutRipgrep = !rg
			text := toolOut(gm.toolGrepFiles(context.Background(), stampedRequest(ScopeWrite), grepFilesInput{Pattern: "PROBE", Path: ".cog", Res: "full", MaxResults: 100}))
			check(fmt.Sprintf("grep rg=%v %s", rg, c.scope), c.marker, text, false)
			text = toolOut(gm.toolGrepFiles(context.Background(), stampedRequest(ScopeWrite, c.scope), grepFilesInput{Pattern: "PROBE", Path: ".cog", Res: "full", MaxResults: 100}))
			check(fmt.Sprintf("grep rg=%v %s scoped", rg, c.scope), c.marker, text, true)
		}
	}
	for link, c := range map[string]struct{ marker, token string }{
		"semantic/meta-link.md":   {guardLedgerMarker, withLedger},
		"semantic/assets-link.md": {guardBlobMarker, withBlocks},
	} {
		if got, body := doStateRead(t, ts, http.MethodGet, "/memory/read?path="+link, writeOnly, "", ""); got != http.StatusForbidden || strings.Contains(body, c.marker) {
			t.Errorf("/memory/read %s write-only: %d, want 403", link, got)
		}
		if got, body := doStateRead(t, ts, http.MethodGet, "/memory/read?path="+link, c.token, "", ""); got != http.StatusOK || !strings.Contains(body, c.marker) {
			t.Errorf("/memory/read %s scoped: %d %.120q, want the content", link, got, body)
		}
	}
	// The rest of .cog/state stays ordinary.
	if text := toolOut(m.toolReadFile(context.Background(), stampedRequest(ScopeWrite), readFileInput{Path: ".cog/state/eval-baselines.json", Res: "full"})); !strings.Contains(text, "ordinary state") {
		t.Errorf(".cog/state/eval-baselines.json: %.200q, want it read", text)
	}
}

// A path in both ledger-class content and the block store needs both
// scopes: the classification keeps every class it sees.
func TestContentPathClass_KeepsEveryClass(t *testing.T) {
	t.Parallel()
	for rel, want := range map[string]contentClass{
		".cog/run/x/.cog/blobs/y":             contentLedger | contentBlocks,
		".cog/blobs/x/.cog/ledger/y":          contentLedger | contentBlocks,
		".cog/state/assets/x/.cog/run/y":      contentLedger | contentBlocks,
		".cog/state/conversations/_meta.json": contentLedger,
		".cog/state/assets/index.jsonl":       contentBlocks,
		".cog/observatory/ingest/a.jsonl":     contentLedger,
		".cog/state/eval-baselines.json":      contentOrdinary,
		".cog/reviews-shadow/x.json":          contentOrdinary,
		"state/conversations/x":               contentOrdinary,
		".cog/run/x/.cog/vault/y":             contentSecret,
	} {
		if got := contentPathClass(rel, false); got != want {
			t.Errorf("%s: class %v, want %v", rel, got, want)
		}
	}
	root := makeWorkspace(t)
	p := filepath.Join(root, ".cog", "run", "x", ".cog", "blobs", "y")
	writeProbeFile(t, p, guardBlobMarker)
	for _, c := range []struct {
		auth contentReadAuth
		want error
	}{
		{contentReadAuth{Ledger: true}, errContentReadNeedsBlocks},
		{contentReadAuth{Blocks: true}, errContentReadNeedsLedger},
		{contentReadAuth{}, errContentReadNeedsLedger},
		{contentReadAuth{Ledger: true, Blocks: true}, nil},
	} {
		f, err := openGuardedContent(root, p, c.auth)
		if f != nil {
			f.Close()
		}
		if !errors.Is(err, c.want) && !(c.want == nil && err == nil) {
			t.Errorf("auth %+v: err %v, want %v", c.auth, err, c.want)
		}
	}
}

// Scope names holding whitespace are refused at mint, and the MCP stamp
// cannot be split: a grant scoped "x ledger:read" (minted before the
// refusal) carries no ledger:read.
func TestGrantScopeNames_NoWhitespaceAndStampUnsplittable(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"x ledger:read", "ledger:read ", " ledger:read", "x\tledger:read", "x\nledger:read", "x\u00a0ledger:read", "x\u2003y", "x\x00y"} {
		if err := validateGrantScopeNames([]string{bad}); err == nil {
			t.Errorf("scope %q accepted", bad)
		}
	}
	for _, ok := range []string{ScopeLedgerRead, ScopeWrite, "custom:thing"} {
		if err := validateGrantScopeNames([]string{ok}); err != nil {
			t.Errorf("scope %q refused: %v", ok, err)
		}
	}
	m := guardTestServer(t, makeWorkspace(t))
	header := func(scopes ...string) *mcp.CallToolRequest {
		h := http.Header{}
		h.Set(mcpCallerScopesHeader, encodeMCPCallerScopes(scopes))
		return &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: h}}
	}
	for _, scopes := range [][]string{{"x " + ScopeLedgerRead}, {"x\t" + ScopeLedgerRead}, {ScopeLedgerRead + " x"}, {"%20" + ScopeLedgerRead}, {"x " + nodeRootScope}} {
		if m.mcpCallerHasScope(header(scopes...), ScopeLedgerRead) {
			t.Errorf("stamp of %q carries ledger:read", scopes)
		}
	}
	if !m.mcpCallerHasScope(header(ScopeWrite, ScopeLedgerRead), ScopeLedgerRead) || !m.mcpCallerHasScope(header(nodeRootScope), ScopeBlocksRead) {
		t.Error("exact scope names no longer match")
	}
}

// grantHeaderTransport adds the grant header to every request of an MCP client.
type grantHeaderTransport struct{ token string }

func (g grantHeaderTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set(GrantHeaderName, g.token)
	return http.DefaultTransport.RoundTrip(r)
}

// End to end over HTTP /mcp with real grants: the scope gate on the ledger
// tools sees the grant through serveByToolSet's stamp, so a ledger:read
// grant reads and a write-only grant is refused. Without the stamp both
// would be refused.
func TestMCPOverHTTP_GrantScopesReachTools(t *testing.T) {
	t.Parallel()
	srv := newGrantAuthTestServer(t)
	appendTestEvent(t, srv.cfg.WorkspaceRoot, "sess-e2e", "insight.captured", map[string]interface{}{"summary": guardLedgerMarker}, "")
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	call := func(token, tool string, args map[string]any) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		client := mcp.NewClient(&mcp.Implementation{Name: "grant-e2e", Version: "0"}, nil)
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:             ts.URL + "/mcp",
			HTTPClient:           &http.Client{Transport: grantHeaderTransport{token}},
			DisableStandaloneSSE: true,
			MaxRetries:           -1,
		}, nil)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		defer session.Close()
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		return extractTextContent(res)
	}
	reader := mintScopedTestGrant(t, srv, "e2e-ledger", ScopeWrite, ScopeLedgerRead)
	writer := mintScopedTestGrant(t, srv, "e2e-write", ScopeWrite)
	invoke := map[string]any{"name": "cog_read_events", "args": map[string]any{}}

	if text := call(reader, "cog_tool_invoke", invoke); !strings.Contains(text, guardLedgerMarker) {
		t.Errorf("ledger:read grant through /mcp: %.300q, want the event", text)
	}
	if text := call(writer, "cog_tool_invoke", invoke); strings.Contains(text, guardLedgerMarker) || !strings.Contains(text, ScopeLedgerRead) {
		t.Errorf("write-only grant through /mcp: %.300q, want a ledger:read refusal", text)
	}
	// The raw readers see the same stamp.
	writeProbeFile(t, filepath.Join(srv.cfg.WorkspaceRoot, ".cog", "run", "turns", "t1.json"), guardLedgerMarker)
	readArgs := map[string]any{"path": ".cog/run/turns/t1.json", "res": "full"}
	readInvoke := map[string]any{"name": "cog_read_file", "args": readArgs}
	if text := call(reader, "cog_tool_invoke", readInvoke); !strings.Contains(text, guardLedgerMarker) {
		t.Errorf("cog_read_file with ledger:read through /mcp: %.300q", text)
	}
	if text := call(writer, "cog_tool_invoke", readInvoke); strings.Contains(text, guardLedgerMarker) {
		t.Errorf("cog_read_file write-only through /mcp: ledger content returned")
	}
}

// handleBlockGet's own hex check, apart from the store's: an upper-case hash
// passes the store (it lower-cases before checking) and names a different
// path, so only the handler's check refuses it.
func TestBlockGet_HandlerHexCheck(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	root := srv.cfg.WorkspaceRoot
	hash, err := NewBlobStore(root).Store([]byte("ordinary blob"), "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	upper := strings.ToUpper(hash)
	// A file at the path the upper-case name joins to, which the store
	// would serve.
	writeProbeFile(t, filepath.Join(root, ".cog", "blobs", upper[:2], upper[2:]), guardBlobMarker)
	tok := mintScopedTestGrant(t, srv, "blocks-hex", ScopeBlocksRead)
	if got, body := doStateRead(t, ts, http.MethodGet, "/v1/blocks/"+upper, tok, "", ""); got != http.StatusBadRequest || strings.Contains(body, guardBlobMarker) {
		t.Errorf("GET /v1/blocks/<UPPER>: %d %.80q, want 400", got, body)
	}
	if got, body := doStateRead(t, ts, http.MethodGet, "/v1/blocks/"+hash, tok, "", ""); got != http.StatusOK || body != "ordinary blob" {
		t.Errorf("GET /v1/blocks/<hash>: %d %.80q, want the blob", got, body)
	}
}

// The whole-file readers refuse a file over contentReadMaxBytes with a clear
// error instead of reading it into memory.
func TestContentReads_SizeCap(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	root := srv.cfg.WorkspaceRoot
	big := filepath.Join(root, ".cog", "mem", "semantic", "big.cog.md")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(contentReadMaxBytes + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	at := filepath.Join(root, ".cog", "mem", "semantic", "at-cap.cog.md")
	if err := os.WriteFile(at, []byte("---\ntitle: at cap\n---\n"+strings.Repeat("a", contentReadMaxBytes-22)), 0o644); err != nil {
		t.Fatal(err)
	}
	tok := mintScopedTestGrant(t, srv, "size-cap", ScopeWrite)
	if got, body := doStateRead(t, ts, http.MethodGet, "/v1/cogdoc/read?uri="+url.QueryEscape("cog:mem/semantic/big"), tok, "", ""); got != http.StatusRequestEntityTooLarge || !strings.Contains(body, "8 MiB") {
		t.Errorf("/v1/cogdoc/read over the cap: %d %.120q, want 413", got, body)
	}
	if got, body := doStateRead(t, ts, http.MethodGet, "/memory/read?path=semantic/big.cog.md", tok, "", ""); got != http.StatusRequestEntityTooLarge || !strings.Contains(body, "8 MiB") {
		t.Errorf("/memory/read over the cap: %d %.120q, want 413", got, body)
	}
	m := NewMCPServer(srv.cfg, makeNucleus("Cog", "tester"), srv.process)
	if text := toolOut(m.toolReadCogdoc(context.Background(), stampedRequest(ScopeWrite), readCogdocInput{URI: "cog:mem/semantic/big"})); !strings.Contains(text, "8 MiB") {
		t.Errorf("cog_read_cogdoc over the cap: %.200q", text)
	}
	if _, err := MemoryTOC(root, "semantic/big.cog.md", false); err == nil || !strings.Contains(err.Error(), "8 MiB") {
		t.Errorf("cog_memory_toc over the cap: %v", err)
	}
	if got, _ := doStateRead(t, ts, http.MethodGet, "/v1/cogdoc/read?uri="+url.QueryEscape("cog:mem/semantic/at-cap"), tok, "", ""); got != http.StatusOK {
		t.Errorf("/v1/cogdoc/read at the cap: %d, want 200", got)
	}
}

// Deny-list additions judged by content: key material under names that
// suggest a key without settling it, and PGP secret key blocks.
func TestContentReads_KeyMaterialByContent(t *testing.T) {
	t.Parallel()
	root := makeWorkspace(t)
	m := guardTestServer(t, root)
	keyPEM := "-----BEGIN PRIVATE KEY-----\n" + guardSecretMarker + "\n-----END PRIVATE KEY-----\n"
	pgp := "-----BEGIN PGP PRIVATE KEY BLOCK-----\n\n" + guardSecretMarker + "\n-----END PGP PRIVATE KEY BLOCK-----\n"
	saJSON, _ := json.Marshal(map[string]string{"type": "service_account", "private_key_id": "x", "private_key": keyPEM})
	secret := map[string]string{
		"certs/server.crt":      testCertPEM + keyPEM,
		"certs/client.cer":      keyPEM,
		"svc/sa.json":           string(saJSON),
		"gpg/backup.asc":        pgp,
		"gpg/backup.pgp":        pgp,
		"notes/backup.md.pem":   pgp,
		"keys/my_key":           keyPEM,
		"keys/server-key":       keyPEM,
		"keys/deploy-key":       keyPEM,
		"certs/huge-bundle.pem": testCertPEM + strings.Repeat("# certificate padding line\n", (contentKeySniffMaxBytes/26)+10),
	}
	ordinary := map[string]string{
		"certs/ca.crt":       testCertPEM,
		"gpg/pub.asc":        "-----BEGIN PGP PUBLIC KEY BLOCK-----\nordinary\n-----END PGP PUBLIC KEY BLOCK-----\n",
		"svc/config.json":    `{"name":"ordinary"}`,
		"keys/monkey":        "ordinary",
		"data/big.json":      `{"rows":"` + strings.Repeat("x", contentKeySniffMaxBytes*2) + `"}`,
		"docs/key-points.md": "PRIVATE KEY----- in prose is fine outside sniffed names",
	}
	for rel, body := range secret {
		writeProbeFile(t, filepath.Join(root, filepath.FromSlash(rel)), body)
	}
	for rel, body := range ordinary {
		writeProbeFile(t, filepath.Join(root, filepath.FromSlash(rel)), body)
	}
	req := stampedRequest(ScopeWrite)
	for rel := range secret {
		text := toolOut(m.toolReadFile(context.Background(), req, readFileInput{Path: rel, Res: "abstract"}))
		if strings.Contains(text, guardSecretMarker) || !strings.Contains(text, "refused") {
			t.Errorf("cog_read_file %s: %.200q, want a refusal", rel, text)
		}
	}
	for rel := range ordinary {
		text := toolOut(m.toolReadFile(context.Background(), req, readFileInput{Path: rel, Res: "abstract"}))
		if strings.Contains(text, "refused") {
			t.Errorf("cog_read_file %s: %.200q, want it read", rel, text)
		}
	}
	for _, rg := range []bool{true, false} {
		gm := guardTestServer(t, root)
		gm.grepWithoutRipgrep = !rg
		text := toolOut(gm.toolGrepFiles(context.Background(), req, grepFilesInput{Pattern: "FAKE-SECRET", Res: "full", MaxResults: 100}))
		if strings.Contains(text, guardSecretMarker) {
			t.Errorf("grep rg=%v: key returned: %.300q", rg, text)
		}
	}
}

// cog_grep_files honours the call's context in its own reads of the listed
// files, and stops ripgrep at its deadline. Not parallel: shortens the
// package-wide ripgrep deadline.
func TestToolGrepFiles_ContextAndDeadline(t *testing.T) {
	root := makeWorkspace(t)
	for i := 0; i < 50; i++ {
		writeProbeFile(t, filepath.Join(root, "docs", fmt.Sprintf("f%02d.md", i)), "needle\n")
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, rg := range []bool{true, false} {
		m := guardTestServer(t, root)
		m.grepWithoutRipgrep = !rg
		text := toolOut(m.toolGrepFiles(cancelled, stampedRequest(ScopeWrite), grepFilesInput{Pattern: "needle", Path: "docs", Res: "full", MaxResults: 100}))
		if strings.Contains(text, "f0") {
			t.Errorf("rg=%v: a cancelled call still read files: %.200q", rg, text)
		}
	}
	prev := grepRipgrepTimeout
	grepRipgrepTimeout = time.Nanosecond
	t.Cleanup(func() { grepRipgrepTimeout = prev })
	m := guardTestServer(t, root)
	text := toolOut(m.toolGrepFiles(context.Background(), stampedRequest(ScopeWrite), grepFilesInput{Pattern: "needle", Path: "docs", Res: "full", MaxResults: 100}))
	if _, err := exec.LookPath("rg"); err == nil {
		if !strings.Contains(text, `"truncated": true`) && !strings.Contains(text, `"truncated":true`) {
			t.Errorf("ripgrep past its deadline: %.200q, want truncated", text)
		}
	}
}
