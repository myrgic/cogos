// cogdoc_read_guard.go — refuse secret-bearing paths on the raw content reads.
//
// GET /v1/cogdoc/read, GET /memory/read, the cog_read_cogdoc, cog_read_file,
// cog_grep_files, cog_memory_toc and cog_memory_index MCP tools (and the same
// tools in the kernel tool registry, tool_loop.go) take a caller-chosen path
// or cog: URI and return file content. cog:kernel/... and cog:canonical/...
// map onto the whole of the workspace's .cog/ directory (uri.go), and
// cog_read_file reaches the whole workspace, so a grant that may read memory
// could also read whatever else sits there. Three layouts put secrets in
// reach:
//
//   - a workspace whose root is the home directory (`cogos init` run in ~,
//     or a daemon started there once ~/.cog/config/ exists). Its .cog/ IS the
//     node's ~/.cog/, so cog:kernel/vault/node-root-grant was the node-root
//     grant (boot_node_root_grant.go), cog:kernel/etc/... the transport keys
//     (bep.CertDir) and cog:kernel/node/... the node identity cache; and
//     cog_read_file reached ~/.ssh, ~/.aws and the rest of the home;
//   - any workspace: .cog/keys/private.pem (the node signing key, ADR-062),
//     .cog/config/*.env, secrets.* and *.local.yaml (provider API keys),
//     .cog/config/discord/auth.yaml (the Discord bot token,
//     internal/linkfeed and providers/discord read it);
//   - a symlink inside the workspace pointing at any of the above, or at a
//     file outside every workspace.
//
// Ledger-class content (.cog/ledger: every bucket's events, so transcripts
// and tool-call arguments; .cog/run: turn records and the run logs) is a
// second class: GET /v1/ledger, /v1/uri/resolve and /v1/tool-calls need
// ledger:read for it, so the raw readers ask for the same authority and do
// not hand it to a write-only grant. The block store (.cog/blobs: stored
// chats and every other content-addressed blob) is a third: GET /v1/blobs
// and /v1/blocks need blocks:read for it, and so do the raw readers.
//
// The check is made on what was OPENED, not on a path checked beforehand
// (openGuardedContent): the file is opened through os.Root at the workspace
// root, then the real path of the open file (from the descriptor, where the
// platform names it: /proc/self/fd on Linux, GetFinalPathNameByHandle on
// Windows; elsewhere a re-resolve plus same-file check) is judged against
// every registered workspace root. A symlink swapped between the check and
// the read therefore cannot hand back bytes from a path the check refused.
//
// It is deliberately a deny list of secret locations plus one structural
// rule (the bytes must live inside a registered workspace), not an allow list
// of projections: every cog: projection that reads documents today keeps
// working.
package engine

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"
)

// cogdocReadRefusedMessage is what a refused read answers. It names the rule,
// not the path, so a caller learns nothing about what is there.
const cogdocReadRefusedMessage = "this path holds secrets or leaves the workspace; cogdoc reads refuse it"

// contentReadLedgerMessage is what a read of ledger-class content answers to
// a caller without ledger:read.
const contentReadLedgerMessage = "this path holds ledger-class content (.cog/ledger, .cog/run); reading it needs a grant with " + ScopeLedgerRead

// contentReadBlocksMessage is what a read of the block store answers to a
// caller without blocks:read.
const contentReadBlocksMessage = "this path holds the block store (.cog/blobs); reading it needs a grant with " + ScopeBlocksRead

// contentReadAuth is what a raw content read may reach beyond ordinary
// workspace files: ledger-class content (ledger:read) and the block store
// (blocks:read). Its zero value reaches neither.
type contentReadAuth struct{ Ledger, Blocks bool }

var (
	errContentReadRefused     = errors.New(cogdocReadRefusedMessage)
	errContentReadNeedsLedger = errors.New(contentReadLedgerMessage)
	errContentReadNeedsBlocks = errors.New(contentReadBlocksMessage)
	errContentReadNotRegular  = errors.New("not a regular file")
)

// contentReadRefusal reports whether err is one of the guard's refusals (as
// opposed to a missing file or an I/O error), and the message to answer.
func contentReadRefusal(err error) (string, bool) {
	switch {
	case errors.Is(err, errContentReadRefused):
		return cogdocReadRefusedMessage, true
	case errors.Is(err, errContentReadNeedsLedger):
		return contentReadLedgerMessage, true
	case errors.Is(err, errContentReadNeedsBlocks):
		return contentReadBlocksMessage, true
	}
	return "", false
}

// contentReadDescribe is the tool text for a failed guarded read.
func contentReadDescribe(err error) string {
	if msg, ok := contentReadRefusal(err); ok {
		return "read refused: " + msg
	}
	if errors.Is(err, errContentReadNotRegular) {
		return "read failed: not a regular file"
	}
	return fmt.Sprintf("read failed: %v", err)
}

// contentReadPathError is the error cog_memory_toc and cog_memory_index
// answer for a failed guarded read of path: the refusal, or "file not found"
// as before. They return headings and a sections block, so they carry no
// ledger:read authority.
func contentReadPathError(err error, path string) error {
	if msg, refused := contentReadRefusal(err); refused {
		return fmt.Errorf("%s: %s", path, msg)
	}
	return fmt.Errorf("file not found: %s", path)
}

// contentClass is what a path holds. contentLedger and contentBlocks each
// need their own scope; contentSecret is never read.
type contentClass int

const (
	contentOrdinary contentClass = iota
	contentLedger
	contentBlocks
	contentSecret
)

// contentRoot is one workspace root in both its given and its real form.
type contentRoot struct{ abs, real string }

// contentReadRootsCalls counts contentReadRoots calls (each reads
// global.yaml), so a test can hold a search to one per call.
var contentReadRootsCalls atomic.Int64

// contentReadRoots returns the serving workspace root and every workspace
// registered in the node's global.yaml (the roots cross-workspace cog://
// URIs resolve into, uri_registry.go).
func contentReadRoots(servingRoot string) []contentRoot {
	contentReadRootsCalls.Add(1)
	var out []contentRoot
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" {
			return
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return
		}
		abs = filepath.Clean(abs)
		real := abs
		if r, err := filepath.EvalSymlinks(abs); err == nil {
			real = filepath.Clean(r)
		}
		key := abs + "\x00" + real
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, contentRoot{abs: abs, real: real})
	}
	add(servingRoot)
	for _, r := range registeredWorkspaceRoots() {
		add(r)
	}
	return out
}

// registeredWorkspaceRoots reads the workspace registry the URI registry
// resolves authorities through (global.yaml in the node directory).
func registeredWorkspaceRoots() []string {
	nodeDir := defaultNodeDir()
	if impl, ok := URIRegistry.(*uriRegistryImpl); ok && impl.nodeDirFn != nil {
		nodeDir = impl.nodeDirFn()
	}
	data, err := os.ReadFile(filepath.Join(nodeDir, "global.yaml"))
	if err != nil {
		return nil
	}
	reg, err := parseGlobalYAML(data)
	if err != nil {
		return nil
	}
	var out []string
	for _, p := range reg {
		if filepath.IsAbs(p) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// classifyInRoots judges p relative to every root that contains it and
// returns every class any of them gives. found is false when no root
// contains p: the bytes would come from outside every workspace.
func classifyInRoots(roots []contentRoot, p string, isDir bool) (classes map[contentClass]bool, found bool) {
	classes = map[contentClass]bool{}
	for _, r := range roots {
		bases := []string{r.real}
		if r.abs != r.real {
			bases = append(bases, r.abs)
		}
		for _, base := range bases {
			rel, ok := cogdocRelWithin(base, p)
			if !ok {
				continue
			}
			found = true
			classes[contentPathClass(rel, isDir)] = true
		}
	}
	return classes, found
}

// judgeContentPath turns a classification into the refusal it calls for.
func judgeContentPath(roots []contentRoot, p string, isDir bool, auth contentReadAuth) error {
	classes, found := classifyInRoots(roots, p, isDir)
	switch {
	case !found || classes[contentSecret]:
		return errContentReadRefused
	case classes[contentLedger] && !auth.Ledger:
		return errContentReadNeedsLedger
	case classes[contentBlocks] && !auth.Blocks:
		return errContentReadNeedsBlocks
	}
	return nil
}

// lexicalContentRoot returns the root p lexically sits in (the longest match)
// and p relative to it.
func lexicalContentRoot(roots []contentRoot, p string) (base, rel string, ok bool) {
	for _, r := range roots {
		for _, b := range []string{r.abs, r.real} {
			if rr, within := cogdocRelWithin(b, p); within && len(b) > len(base) {
				base, rel, ok = b, rr, true
			}
		}
	}
	return base, rel, ok
}

// openGuardedContent opens path for a raw content read, or refuses it.
// auth says what the caller may reach beyond ordinary files. The returned
// file is a regular file whose real location was judged after it was
// opened. A missing file answers an error satisfying
// errors.Is(err, fs.ErrNotExist).
func openGuardedContent(servingRoot, path string, auth contentReadAuth) (*os.File, error) {
	return openGuardedContentIn(contentReadRoots(servingRoot), path, auth)
}

// openGuardedContentIn is openGuardedContent against roots computed once by
// the caller (a search reads many files against the same roots).
func openGuardedContentIn(roots []contentRoot, path string, auth contentReadAuth) (*os.File, error) {
	if path == "" {
		return nil, errContentReadRefused
	}
	p, err := filepath.Abs(path)
	if err != nil {
		return nil, errContentReadRefused
	}
	p = filepath.Clean(p)

	// The names the caller asked for.
	if err := judgeContentPath(roots, p, false, auth); err != nil {
		return nil, err
	}
	// Where they point now: an early refusal, not the decision.
	pre, err := filepath.EvalSymlinks(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return nil, errContentReadRefused
	}
	pre = filepath.Clean(pre)
	if err := judgeContentPath(roots, pre, false, auth); err != nil {
		return nil, err
	}
	// Only a regular file is opened: opening a FIFO for reading blocks until
	// a writer appears, which stalled a whole search walk. The open itself
	// is non-blocking where the platform allows it (contentOpenFlags), so a
	// FIFO swapped in after this check fails the regular-file check below
	// instead of hanging.
	if st, err := os.Stat(pre); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return nil, errContentReadRefused
	} else if !st.Mode().IsRegular() {
		return nil, errContentReadNotRegular
	}

	f, err := openWithinContentRoot(roots, p)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = f.Close()
		}
	}()
	info, err := f.Stat()
	if err != nil {
		return nil, errContentReadRefused
	}
	if !info.Mode().IsRegular() {
		return nil, errContentReadNotRegular
	}

	// The decision: where the open file actually lives.
	real, named, err := openedFileRealPath(f)
	if err != nil {
		return nil, errContentReadRefused
	}
	if !named {
		// The platform cannot name an open file: resolve again and require
		// the same answer and the same file as was opened.
		post, err := filepath.EvalSymlinks(p)
		if err != nil || filepath.Clean(post) != pre {
			return nil, errContentReadRefused
		}
		st, err := os.Stat(post)
		if err != nil || !os.SameFile(info, st) {
			return nil, errContentReadRefused
		}
		real = post
	}
	real = filepath.Clean(real)
	if err := judgeContentPath(roots, real, false, auth); err != nil {
		return nil, err
	}
	// A .pem whose name doesn't say "key" is a certificate unless its
	// content says otherwise.
	if contentNeedsKeySniff(p) || contentNeedsKeySniff(real) {
		if holdsPrivateKey(f) {
			return nil, errContentReadRefused
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, errContentReadRefused
		}
	}
	keep = true
	return f, nil
}

// privateKeyPEMMarker ends every PEM private-key header: "-----BEGIN PRIVATE
// KEY-----", "-----BEGIN RSA PRIVATE KEY-----", "-----BEGIN OPENSSH PRIVATE
// KEY-----", "-----BEGIN ENCRYPTED PRIVATE KEY-----" and the rest.
var privateKeyPEMMarker = []byte("PRIVATE KEY-----")

// holdsPrivateKey reports whether f holds a PEM private-key block anywhere
// (a bundle may put a key after its certificates). A read error counts as
// holding one.
func holdsPrivateKey(f *os.File) bool {
	buf := make([]byte, 64*1024)
	keep := len(privateKeyPEMMarker) - 1
	var carry []byte
	for {
		n, err := f.Read(buf)
		if n > 0 {
			chunk := append(carry, buf[:n]...)
			if bytes.Contains(chunk, privateKeyPEMMarker) {
				return true
			}
			if len(chunk) > keep {
				carry = append([]byte(nil), chunk[len(chunk)-keep:]...)
			} else {
				carry = chunk
			}
		}
		if err == io.EOF {
			return false
		}
		if err != nil {
			return true
		}
	}
}

// openWithinContentRoot opens p through os.Root at the workspace root it
// lexically sits in, so the open cannot leave that root. os.Root refuses
// absolute symlink targets even when they stay inside the root; where the
// platform names an open file (openedFileRealPath) the open is retried
// without the root, because the real-path check after it decides anyway.
// Elsewhere such a link is refused.
func openWithinContentRoot(roots []contentRoot, p string) (*os.File, error) {
	base, rel, ok := lexicalContentRoot(roots, p)
	if !ok {
		return nil, errContentReadRefused
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return nil, errContentReadRefused
	}
	defer root.Close()
	f, err := root.OpenFile(rel, contentOpenFlags, 0)
	if err == nil {
		return f, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if !openedFilePathSupported {
		return nil, errContentReadRefused
	}
	f, err = os.OpenFile(p, contentOpenFlags, 0)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return nil, errContentReadRefused
	}
	return f, nil
}

// readGuardedContent is openGuardedContent plus a full read.
func readGuardedContent(servingRoot, path string, auth contentReadAuth) ([]byte, error) {
	f, err := openGuardedContent(servingRoot, path, auth)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// guardedSearchRoot judges a directory (or file) a search starts from and
// returns its real path. A search may not start inside a secret location, or
// inside ledger-class content or the block store without the scope for it;
// what it then visits is judged directory by directory
// (guardedSearchSkipsDir) and file by file (openGuardedContentIn), against
// the same roots, computed once per search.
func guardedSearchRoot(roots []contentRoot, path string, auth contentReadAuth) (string, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return "", errContentReadRefused
	}
	p = filepath.Clean(p)
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		return "", errContentReadRefused
	}
	info, err := os.Stat(real)
	if err != nil {
		return "", errContentReadRefused
	}
	for _, q := range []string{p, filepath.Clean(real)} {
		if err := judgeContentPath(roots, q, info.IsDir(), auth); err != nil {
			return "", err
		}
	}
	return filepath.Clean(real), nil
}

// guardedSearchSkipsDir reports whether a search walk must not descend into
// dir (a path found while walking).
func guardedSearchSkipsDir(roots []contentRoot, dir string, auth contentReadAuth) bool {
	return judgeContentPath(roots, dir, true, auth) != nil
}

// cogdocRelWithin returns p relative to dir, and false when p is not dir or
// below it.
func cogdocRelWithin(dir, p string) (string, bool) {
	rel, err := filepath.Rel(dir, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", false
	}
	return rel, true
}

// ── The rules ──────────────────────────────────────────────────────────────

// cogdocSecretDirs are directory names that hold secrets wherever they sit:
// key-material, cloud-credential and password-store homes.
var cogdocSecretDirs = map[string]bool{
	".ssh": true, ".gnupg": true, ".aws": true, ".azure": true, ".password-store": true,
	".oci": true,
}

// cogdocGuardedDirNames hold secrets when they sit inside .cog/ or inside a
// dot-directory (a home-rooted workspace's ~/.config/..., ~/.local/...):
// the names memory_read refuses (stageCogdocPrivate). Elsewhere (a project's
// own docs/secrets/ or a vault/ package) they are ordinary.
var cogdocGuardedDirNames = map[string]bool{"vault": true, "secrets": true, "credentials": true}

// cogdocSecretDirSeqs are directory runs that hold secrets wherever they
// sit: cloud SDK and editor credential stores, and the desktop keyrings.
var cogdocSecretDirSeqs = [][]string{
	{".config", "gcloud"},
	{".config", "github-copilot"},
	{".local", "share", "keyrings"},
	{".local", "share", "kwalletd"},
	{".gnome2", "keyrings"},
	{"library", "keychains"},
}

// cogdocSecretCogDirs are directory names that hold secrets when they sit
// directly under .cog/: the node signing key (.cog/keys), and, for a workspace
// whose .cog/ is the node's own ~/.cog/, the transport keys (etc) and the
// node identity cache (node).
var cogdocSecretCogDirs = map[string]bool{"keys": true, "etc": true, "node": true}

// cogdocLedgerCogDirs are the directories directly under .cog/ that hold
// ledger-class content: the hash-chained ledger (every bucket, conversation
// turns and tool calls included) and the run directory (turn records,
// tool-call and kernel logs, session state).
var cogdocLedgerCogDirs = map[string]bool{"ledger": true, "run": true}

// cogdocBlocksCogDir is the block store directly under .cog/ (blobstore.go):
// stored Responses API items, conversations and every other blob.
const cogdocBlocksCogDir = "blobs"

// cogdocSecretFileNames are file names that carry a secret wherever they sit.
var cogdocSecretFileNames = map[string]bool{
	nodeRootVaultFileName: true, ".env": true, ".envrc": true, ".netrc": true, ".npmrc": true,
	".pypirc": true, ".pgpass": true, ".git-credentials": true, "credentials": true,
	".credentials.json": true, "credentials.json": true, "secret-reveals.json": true,
	".mcp.json": true, ".vault-token": true, ".claude.json": true, ".s3cfg": true, ".boto": true,
	"api_key": true,
	"id_rsa":  true, "id_dsa": true, "id_ecdsa": true, "id_ed25519": true,
	"id_ecdsa_sk": true, "id_ed25519_sk": true, "id_xmss": true,
	// Browser password stores (Firefox logins.json, key3.db, key4.db;
	// Chromium "Login Data").
	"logins.json": true, "key3.db": true, "key4.db": true, "login data": true,
	// Shell and REPL histories: commands typed with tokens in them.
	".bash_history": true, ".zsh_history": true, ".zhistory": true, ".histfile": true,
	".sh_history": true, ".history": true, "fish_history": true, ".python_history": true,
	".node_repl_history": true, ".psql_history": true, ".mysql_history": true,
	".sqlite_history": true, ".rediscli_history": true, ".irb_history": true,
}

// cogdocSecretFileSeqs are file paths, matched on the trailing components
// ("*" matches any one), that carry a secret wherever they sit.
var cogdocSecretFileSeqs = [][]string{
	{".git", "config"}, // remote URLs with embedded tokens, credential helpers
	{".claude", "settings.local.json"},
	{".cache", "huggingface", "token"},
	{".codex", "auth.json"},
	{".gemini", "oauth_creds.json"},
	{".hermes", "profiles", "*", "config.yaml"},
	{".terraform.d", "credentials.tfrc.json"},
	{".cargo", "credentials.toml"},
	{".config", "rclone", "rclone.conf"},
	{".config", "gh", "hosts.yml"},
	{".config", "gh", "hosts.yaml"},
	{".docker", "config.json"},
	// Relay and bot configs under .cog/config carry tokens and webhooks.
	{".cog", "config", "mail-relay.yaml"},
	{".cog", "config", "slack-relay.yaml"},
	{".cog", "config", "discord", "server.yaml"},
}

// cogdocSecretFileSuffixes are extensions that mark key material, keystores
// and env files. .pem is judged by name and content instead
// (cogdocPEMIsKeyName, holdsPrivateKey): a certificate bundle is public.
var cogdocSecretFileSuffixes = []string{".key", ".p12", ".pfx", ".kdbx", ".jks", ".keystore", ".env"}

// cogdocEnvSampleSuffixes mark committed env templates, which carry no
// secret: .env.example, prod.env.sample and the like.
var cogdocEnvSampleSuffixes = []string{".env.example", ".env.sample", ".env.template"}

// cogdocCogConfigTokenNames are the token files directly or deeper under
// .cog/config. Exact names: tokenizer.yaml and token-budget.yaml are config.
var cogdocCogConfigTokenNames = map[string]bool{
	"token": true, ".token": true, "token.json": true, "token.yaml": true, "token.yml": true,
	"token.txt": true, "tokens.json": true, "tokens.yaml": true, "tokens.yml": true,
}

// contentGuardWindowsNames turns on the Windows-only name rules: a component
// holding ':' (an NTFS alternate data stream, file:stream) and an 8.3 short
// name (SECRET~1) both open a file under a name the rules don't see. A
// variable so tests can exercise them on any platform.
var contentGuardWindowsNames = runtime.GOOS == "windows"

// shortNamePattern matches the ~N of an 8.3 short name.
var shortNamePattern = regexp.MustCompile(`~[0-9]`)

// contentPathClass reports what rel (relative to a workspace root) holds.
// isDir says rel names a directory (a search root), so its last component is
// judged as a directory too. Components are folded (foldPathComponent), so a
// case-insensitive filesystem cannot be used to step round a rule.
func contentPathClass(rel string, isDir bool) contentClass {
	rel = filepath.ToSlash(rel)
	var parts []string
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." {
			continue
		}
		if contentGuardWindowsNames && (strings.ContainsRune(part, ':') || shortNamePattern.MatchString(part)) {
			return contentSecret
		}
		parts = append(parts, foldPathComponent(part))
	}
	if len(parts) == 0 {
		return contentOrdinary
	}
	dirs, file := parts[:len(parts)-1], parts[len(parts)-1]
	if isDir {
		dirs, file = parts, ""
	}
	class := contentOrdinary
	underCogConfig, inCog, inDot := false, false, false
	for i, part := range dirs {
		if cogdocSecretDirs[part] {
			return contentSecret
		}
		if cogdocGuardedDirNames[part] && (inCog || inDot) {
			return contentSecret
		}
		for _, seq := range cogdocSecretDirSeqs {
			if i+len(seq) <= len(dirs) && componentsMatch(dirs[i:i+len(seq)], seq) {
				return contentSecret
			}
		}
		if !isDir && part == ".kube" && i == len(dirs)-1 && strings.HasPrefix(file, "config") {
			return contentSecret // .kube/config, config.bak, config-prod...
		}
		if i > 0 && parts[i-1] == ".cog" {
			if cogdocSecretCogDirs[part] {
				return contentSecret
			}
			if cogdocLedgerCogDirs[part] {
				class = contentLedger
			}
			if part == cogdocBlocksCogDir {
				class = contentBlocks
			}
			if part == "config" {
				underCogConfig = true
			}
		}
		if part == ".cog" {
			inCog = true
		}
		if strings.HasPrefix(part, ".") {
			inDot = true
		}
	}
	if file != "" {
		if cogdocSecretFileName(file, underCogConfig) {
			return contentSecret
		}
		for _, seq := range cogdocSecretFileSeqs {
			if len(seq) <= len(parts) && componentsMatch(parts[len(parts)-len(seq):], seq) {
				return contentSecret
			}
		}
	}
	return class
}

// componentsMatch reports whether got equals want component by component,
// "*" in want matching any one component.
func componentsMatch(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if want[i] != "*" && got[i] != want[i] {
			return false
		}
	}
	return true
}

// cogdocSecretFileName reports whether a (folded) file name carries a secret:
// the node-root grant, key, keystore and key-named .pem files, env files
// (not their committed templates), credential and token files, shell
// histories, browser password stores and, anywhere under .cog/config/,
// provider auth files (auth.*, the exact token file names, *secret*,
// *credential*, so secrets.* too) and the node-local *.local.yaml overrides
// that hold provider API keys.
func cogdocSecretFileName(name string, underCogConfig bool) bool {
	if cogdocSecretFileNames[name] {
		return true
	}
	if strings.HasPrefix(name, "terraform.tfstate") {
		return true // terraform.tfstate, terraform.tfstate.backup
	}
	if strings.HasSuffix(name, ".pem") && cogdocPEMIsKeyName(name) {
		return true
	}
	envSample := false
	for _, ext := range cogdocEnvSampleSuffixes {
		if strings.HasSuffix(name, ext) {
			envSample = true
		}
	}
	if !envSample {
		for _, ext := range cogdocSecretFileSuffixes {
			if strings.HasSuffix(name, ext) {
				return true
			}
		}
		if strings.HasPrefix(name, ".env.") {
			return true
		}
	}
	if underCogConfig {
		switch {
		case strings.HasPrefix(name, "auth."), cogdocCogConfigTokenNames[name],
			strings.Contains(name, "secret"), strings.Contains(name, "credential"),
			strings.HasSuffix(name, ".local.yaml"), strings.HasSuffix(name, ".local.yml"):
			return true
		}
	}
	return false
}

// cogdocPEMIsKeyName reports whether a (folded) .pem name says it holds a
// key: private.pem, key.pem, server-key.pem, privkey.pem.
func cogdocPEMIsKeyName(name string) bool {
	return strings.Contains(name, "key") || strings.Contains(name, "private")
}

// contentNeedsKeySniff reports whether the file at p is a .pem whose name
// doesn't mark it a key, so its content decides (holdsPrivateKey).
func contentNeedsKeySniff(p string) bool {
	name := foldPathComponent(filepath.Base(p))
	return strings.HasSuffix(name, ".pem") && !cogdocPEMIsKeyName(name)
}

// foldPathComponent maps a path component to the form the rules compare:
// every rune that some filesystem treats as the same letter as another is
// mapped to one representative, and trailing dots and spaces (which Windows
// drops from a name) are removed.
//
// Why not strings.ToLower or strings.EqualFold alone: a case-insensitive
// filesystem matches by its own folding table, under which U+017F (ſ) is "s",
// U+212A (the Kelvin sign) is "k" and, on an upcase-table filesystem such as
// NTFS, U+0131 (dotless ı) is "I". "ſecrets" does not lowercase to
// "secrets", yet would open .cog/secrets on such a filesystem. foldRune takes
// the smallest rune in the simple-fold orbits of the rune, its upper case and
// its lower case, and lower-cases that, so every rune Unicode relates to an
// ASCII letter compares as that letter. This needs only the standard library
// (golang.org/x/text is not a direct dependency). Normalization (NFC/NFD) is
// not applied: every rule name is ASCII and no ASCII letter has a canonical
// decomposition, so a normalization-insensitive filesystem (APFS) cannot make
// another spelling open a rule's name.
func foldPathComponent(s string) string {
	s = strings.TrimRight(s, ". ")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		b.WriteRune(foldRune(r))
	}
	return b.String()
}

func foldRune(r rune) rune {
	if r < utf8.RuneSelf {
		return unicode.ToLower(r)
	}
	best := r
	orbit := func(x rune) {
		if x < best {
			best = x
		}
		for y := unicode.SimpleFold(x); y != x; y = unicode.SimpleFold(y) {
			if y < best {
				best = y
			}
		}
	}
	orbit(r)
	orbit(unicode.ToUpper(r))
	orbit(unicode.ToLower(r))
	return unicode.ToLower(best)
}
