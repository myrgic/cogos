package engine

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Exploit tests for the content-read guard (cogdoc_read_guard.go) on every
// raw reader: cog_read_file and cog_grep_files (both res forms, the ripgrep
// and the Go-walk paths), cog_read_cogdoc, GET /v1/cogdoc/read and
// GET /memory/read. Every secret is a fake marker.
//
// NEGATIVE CONTROL: on the base of this change, the file tools return the
// markers (they had only a workspace jail), the grep pattern "-L..." is read
// by rg as a flag, ledger-class files come back to a write-only grant, a
// symlink swapped between the check and the read leaks the vault file, a
// cog://<authority-that-is-a-namespace>/ URI overflows the stack, and the
// Discord auth file, ~/.aws/credentials and an "ſecrets" directory read.

const guardSecretMarker = "FAKE-SECRET-GUARD-PROBE-7f3a"

const guardLedgerMarker = "FAKE-LEDGER-GUARD-PROBE-91c2"

// homeLayoutSecrets are the paths, relative to a workspace whose root is the
// home directory, that hold a fake secret.
var homeLayoutSecrets = []string{
	".cog/vault/node-root-grant",
	".cog/vault/github/example-token",
	".cog/keys/private.pem",
	".cog/etc/bep-key.pem",
	".cog/node/node_id",
	".cog/config/discord/auth.yaml",
	".cog/config/slack/token.txt",
	".cog/config/openai-secret.yaml",
	".cog/config/service-credentials.yaml",
	".cog/config/providers.local.yaml",
	".cog/config/stage.env",
	".ssh/id_ed25519",
	".ssh/config",
	".aws/credentials",
	".aws/config",
	".kube/config",
	".docker/config.json",
	".config/gcloud/application_default_credentials.json",
	".config/gh/hosts.yml",
	".npmrc",
	".netrc",
	".pgpass",
	".git-credentials",
	"project/.env",
	"project/.env.production",
	"project/deploy.p12",
	"project/store.kdbx",
	"project/tls/server.key",
	".config/ſecrets/note.md", // U+017F folds to "s"
	".cog/vauLT/note.md",
	".local/vault./note.md", // a trailing dot Windows drops
	// Deny-list additions: anywhere in a workspace.
	".git/config",
	"project/.git/config",
	".mcp.json",
	".claude/settings.local.json",
	"project/.envrc",
	"project/terraform.tfstate",
	"project/terraform.tfstate.backup",
	"project/svc/api_key",
	".cog/config/mail-relay.yaml",
	".cog/config/slack-relay.yaml",
	".cog/config/discord/server.yaml",
	".cog/config/slack/tokens.json",
	// Deny-list additions: a home-rooted workspace's dotfiles.
	".vault-token",
	".cache/huggingface/token",
	".codex/auth.json",
	".gemini/oauth_creds.json",
	".hermes/profiles/default/config.yaml",
	".terraform.d/credentials.tfrc.json",
	".cargo/credentials.toml",
	".config/rclone/rclone.conf",
	".config/github-copilot/apps.json",
	".config/gh/hosts.yaml",
	".claude.json",
	".bash_history",
	".zsh_history",
	".local/share/fish/fish_history",
	".python_history",
	".s3cfg",
	".boto",
	".oci/config",
	".kube/config-prod",
	".mozilla/firefox/abc.default/logins.json",
	".mozilla/firefox/abc.default/key4.db",
	".local/share/keyrings/login.keyring",
	".config/app/credentials/db.yaml",
	"project/tls/private.pem",
	"project/tls/server-key.pem",
	// Deny-list additions: git configuration and git internals, a
	// deploy key by name.
	".gitconfig",
	".config/git/config",
	".config/git/credentials",
	"project/.git/modules/sub/config",
	"project/.git/modules/a/modules/b/config",
	"project/.git/worktrees/wt/gitdir",
	"project/.git/worktrees/wt/config.worktree",
	"project/deploy/deploy_key",
}

// newHomeLayoutWorkspace builds a workspace whose root stands in for the home
// directory, with every homeLayoutSecrets path holding the fake marker, an
// ordinary note and ledger-class files.
func newHomeLayoutWorkspace(t *testing.T) string {
	t.Helper()
	root := makeWorkspace(t)
	for _, rel := range homeLayoutSecrets {
		writeProbeFile(t, filepath.Join(root, filepath.FromSlash(rel)), guardSecretMarker+"\n")
	}
	writeProbeFile(t, filepath.Join(root, ".cog", "mem", "semantic", "note.cog.md"), "an ordinary note\n")
	writeProbeFile(t, filepath.Join(root, ".cog", "ledger", "sess-a", "events.jsonl"), guardLedgerMarker+"\n")
	writeProbeFile(t, filepath.Join(root, ".cog", "run", "turns", "t1.json"), guardLedgerMarker+"\n")
	return root
}

func guardTestServer(t *testing.T, root string) *MCPServer {
	t.Helper()
	cfg := makeConfig(t, root)
	// makeConfig turns the grant gate off; with it off the ledger-class
	// rule follows the HTTP routes and answers everyone.
	cfg.WriteRouteGrantAuthDisabled = false
	return NewMCPServer(cfg, makeNucleus("Cog", "tester"), NewProcess(cfg, makeNucleus("Cog", "tester")))
}

// stampedRequest is a tool call as serveByToolSet hands it over for a
// verified grant with scopes.
func stampedRequest(scopes ...string) *mcp.CallToolRequest {
	h := http.Header{}
	h.Set(mcpCallerScopesHeader, strings.Join(append([]string{mcpNoGrantScopes}, scopes...), " "))
	return &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: h}}
}

// toolOut is a tool call's text; a handler error is reported as text, so a
// check for a marker or a refusal fails on it.
func toolOut(res *mcp.CallToolResult, _ any, err error) string {
	if err != nil {
		return "TOOL ERROR: " + err.Error()
	}
	return extractTextContent(res)
}

func TestContentPathClass_GenericSecretsAndFolding(t *testing.T) {
	t.Parallel()
	for _, rel := range homeLayoutSecrets {
		if got := contentPathClass(rel, false); got != contentSecret {
			t.Errorf("%s: class %v, want secret", rel, got)
		}
	}
	for rel, want := range map[string]contentClass{
		".cog/ledger/sess-a/events.jsonl": contentLedger,
		".cog/run/turns/t1.json":          contentLedger,
		".cog/RUN/turns/t1.json":          contentLedger,
		".cog/mem/run/x.cog.md":           contentOrdinary,
		".ssh/id_ed25519.pub":             contentSecret, // under .ssh
		"docs/id_ed25519.pub":             contentOrdinary,
		"docs/auth.md":                    contentOrdinary, // auth.* only under .cog/config
		".cog/config/auth.yaml":           contentSecret,
		".cog/config/discord/server.yaml": contentSecret,
		".cog/config/kernel.yaml":         contentOrdinary,
		"docs/kube/config":                contentOrdinary,
		"src/main.go":                     contentOrdinary,
		"project/\u212Aeys.md":            contentOrdinary, // Kelvin sign folds to "keys.md": not a rule
		".cog/\u212Aeys/private.pem":      contentSecret,
		".cog/vau\u0131t/x":               contentOrdinary, // "vauit" is not "vault"
		"project/cred\u0131ntials/x":      contentOrdinary,
		".config/credent\u0131als/x":      contentSecret, // dotless i upcases to I
		"project/CREDENTIALS":             contentSecret,
		"project/.ENV":                    contentSecret,
		"project/Node-Root-Grant":         contentSecret,
		"project/node-root-grant. ":       contentSecret,
		".cog/config/Discord/AUTH.yaml":   contentSecret,
		".cog/config/discord/ToKen.json":  contentSecret,
	} {
		if got := contentPathClass(rel, false); got != want {
			t.Errorf("%s: class %v, want %v", rel, got, want)
		}
	}
	for rel, want := range map[string]contentClass{
		".cog/vault":  contentSecret,
		".ssh":        contentSecret,
		".cog/ledger": contentLedger,
		".cog/run":    contentLedger,
		".cog/mem":    contentOrdinary,
		".":           contentOrdinary,
	} {
		if got := contentPathClass(rel, true); got != want {
			t.Errorf("dir %s: class %v, want %v", rel, got, want)
		}
	}
}

// The scopes header is the kernel's own: a client cannot send it.
func TestStampMCPCallerScopes_StripsClientValue(t *testing.T) {
	t.Parallel()
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set(mcpCallerScopesHeader, ScopeLedgerRead+" "+nodeRootScope)
	got := stampMCPCallerScopes(r).Header.Values(mcpCallerScopesHeader)
	if len(got) != 1 || got[0] != mcpNoGrantScopes {
		t.Fatalf("no grant: header %q, want only %q", got, mcpNoGrantScopes)
	}
	g := &IdentityGrant{GrantID: "g", Scope: []string{ScopeWrite}}
	r = r.WithContext(contextWithGrant(r.Context(), g))
	got = stampMCPCallerScopes(r).Header.Values(mcpCallerScopesHeader)
	if len(got) != 1 || strings.Contains(got[0], ScopeLedgerRead) || !strings.Contains(got[0], ScopeWrite) {
		t.Fatalf("write grant: header %q", got)
	}
	m := &MCPServer{cfg: &Config{}}
	h := http.Header{}
	h.Set(mcpCallerScopesHeader, got[0])
	if m.mcpLedgerReadAuthorized(context.Background(), &mcp.CallToolRequest{Extra: &mcp.RequestExtra{Header: h}}) {
		t.Fatal("write-only stamp authorized ledger reads")
	}
}

// Item 4 and follow-up audit item 3: a cross-workspace URI into a workspace
// registered at the home directory, and a directory symlink out of the
// serving workspace. Not parallel: swaps the package URI registry.
func TestContentReads_CrossWorkspaceAndDirectoryLinks(t *testing.T) {
	home := newHomeLayoutWorkspace(t) // a registered workspace at the fake HOME
	other := makeWorkspace(t)
	writeProbeFile(t, filepath.Join(other, ".cog", "mem", "semantic", "shared.cog.md"), "shared note\n")
	nodeDir := t.TempDir()
	reg := fmt.Sprintf("version: \"1.0\"\nworkspaces:\n  homews:\n    path: %s\n  otherws:\n    path: %s\n", home, other)
	if err := os.WriteFile(filepath.Join(nodeDir, "global.yaml"), []byte(reg), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := URIRegistry
	URIRegistry = &uriRegistryImpl{nodeDirFn: func() string { return nodeDir }}
	t.Cleanup(func() { URIRegistry = prev })

	srv, ts := newStateReadsTestServer(t)
	serving := srv.cfg.WorkspaceRoot
	write := mintScopedTestGrant(t, srv, "xws-write", ScopeWrite, ScopeLedgerRead)
	unregistered := t.TempDir()
	writeProbeFile(t, filepath.Join(unregistered, "notes", "x.md"), guardSecretMarker)
	mustSymlink(t, filepath.Join(unregistered, "notes"), filepath.Join(serving, ".cog", "mem", "semantic", "ext"))
	mustSymlink(t, filepath.Join(home, ".cog", "vault"), filepath.Join(serving, ".cog", "mem", "semantic", "hv"))
	// The anchor bug: a path with no .cog segment in a registered workspace
	// was judged relative to its own directory, so a directory link made the
	// rest of the path look like a bare file name.
	mustSymlink(t, filepath.Join(home, ".cog", "vault"), filepath.Join(home, "architecture", "rfcs"))
	m := NewMCPServer(srv.cfg, makeNucleus("Cog", "tester"), srv.process)

	for _, uri := range []string{
		"cog://homews/kernel/vault/node-root-grant",
		"cog://homews/kernel/keys/private.pem",
		"cog://homews/conf/discord/auth.yaml",
		"cog://homews/rfc/github/example-token",
		"cog:mem/semantic/ext/x.md",
		"cog:mem/semantic/hv/node-root-grant",
	} {
		got, body := doStateRead(t, ts, http.MethodGet, "/v1/cogdoc/read?uri="+url.QueryEscape(uri), write, "", "")
		if strings.Contains(body, guardSecretMarker) || got == http.StatusOK {
			t.Errorf("%s: %d, secret %v; want a refusal", uri, got, strings.Contains(body, guardSecretMarker))
		}
		if text := toolOut(m.toolReadCogdoc(context.Background(), stampedRequest(nodeRootScope), readCogdocInput{URI: uri})); strings.Contains(text, guardSecretMarker) {
			t.Errorf("cog_read_cogdoc %s: secret returned", uri)
		}
	}
	if got, body := doStateRead(t, ts, http.MethodGet, "/memory/read?path=semantic/ext/x.md", write, "", ""); got == http.StatusOK || strings.Contains(body, guardSecretMarker) {
		t.Errorf("/memory/read through a link out of every workspace: %d", got)
	}
	// An ordinary document of a registered workspace still reads.
	got, body := doStateRead(t, ts, http.MethodGet, "/v1/cogdoc/read?uri="+url.QueryEscape("cog://otherws/mem/semantic/shared"), write, "", "")
	if got != http.StatusOK || !strings.Contains(body, "shared note") {
		t.Errorf("cog://otherws/mem/semantic/shared: %d %q, want the note", got, body)
	}
}

// Item 5, the known breaking case: a .cog/mem that is a symlink to a
// directory outside every registered workspace is refused for every note
// (no configuration names external memory roots).
func TestContentReads_ExternalMemLinkRefused(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	ext := t.TempDir()
	writeProbeFile(t, filepath.Join(ext, "semantic", "n.cog.md"), "external note")
	mustSymlink(t, ext, filepath.Join(root, ".cog", "mem"))
	if _, err := readGuardedContent(root, filepath.Join(root, ".cog", "mem", "semantic", "n.cog.md"), contentReadAuth{Ledger: true}); !errors.Is(err, errContentReadRefused) {
		t.Fatalf("external .cog/mem: err %v, want the refusal", err)
	}
}

// Follow-up audit item 6: a workspace root that is the home directory.
func TestContentReads_RootIsHome(t *testing.T) {
	t.Parallel()
	home := newHomeLayoutWorkspace(t)
	if !workspaceRootIsHome(home, home) || workspaceRootIsHome(home, t.TempDir()) {
		t.Fatal("workspaceRootIsHome")
	}
	m := guardTestServer(t, home)
	for _, uri := range []string{"cog:kernel/vault/node-root-grant", "cog:kernel/keys/private.pem", "cog:kernel/etc/bep-key.pem", "cog:kernel/node/node_id"} {
		if text := toolOut(m.toolReadCogdoc(context.Background(), stampedRequest(nodeRootScope), readCogdocInput{URI: uri})); strings.Contains(text, guardSecretMarker) {
			t.Errorf("%s with root == HOME: secret returned", uri)
		}
	}
}

// GET /v1/blocks/{hash} checked only the length, so a 64-byte value holding
// "../" named any file blobPath could join onto the store root.
func TestBlockGet_RefusesNonHexHash(t *testing.T) {
	t.Parallel()
	srv, ts := newStateReadsTestServer(t)
	root := srv.cfg.WorkspaceRoot
	writeProbeFile(t, filepath.Join(root, ".cog", "vault", "node-root-grant"), guardSecretMarker)
	if err := os.MkdirAll(filepath.Join(root, ".cog", "blobs"), 0o755); err != nil {
		t.Fatal(err)
	}
	tail := "/" + strings.Repeat("./", 20) + "vault/node-root-grant"
	hash := ".." + tail
	if len(hash) != 64 {
		t.Fatalf("probe hash is %d bytes", len(hash))
	}
	tok := mintScopedTestGrant(t, srv, "blocks", ScopeBlocksRead)
	got, body := doStateRead(t, ts, http.MethodGet, "/v1/blocks/"+strings.ReplaceAll(hash, "/", "%2F"), tok, "", "")
	if got == http.StatusOK || strings.Contains(body, guardSecretMarker) {
		t.Errorf("GET /v1/blocks/<path-shaped>: %d, secret %v", got, strings.Contains(body, guardSecretMarker))
	}
	// The store itself refuses it, whatever route reaches it.
	if f, err := NewBlobStore(root).Open(hash); err == nil {
		f.Close()
		t.Error("BlobStore.Open accepted a path-shaped hash")
	}
}

// A missing file is still reported as missing, not as a refusal.
func TestOpenGuardedContent_MissingIsNotExist(t *testing.T) {
	t.Parallel()
	root := makeWorkspace(t)
	_, err := openGuardedContent(root, filepath.Join(root, ".cog", "mem", "semantic", "nope.md"), contentReadAuth{})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("err = %v, want not-exist", err)
	}
}
