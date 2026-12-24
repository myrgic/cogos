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
// Ledger-class content (cogdocLedgerCogSeqs: .cog/ledger, every bucket's
// events, so transcripts and tool-call arguments; .cog/run, turn records and
// the run logs; the conversation index and transcripts under
// .cog/state/conversations; the observatory's ingest, quarantine, ontology
// and vitals; the kernel's own logs and traces under .cog/var; approval
// holds; bridge envelopes) is a second class: GET /v1/ledger,
// /v1/uri/resolve and /v1/tool-calls need ledger:read for it, so the raw
// readers ask for the same authority and do not hand it to a write-only
// grant. The block store (.cog/blobs: stored chats and every other
// content-addressed blob; .cog/state/assets: the asset index over it) is a
// third: GET /v1/blobs and /v1/blocks need blocks:read for it, and so do the
// raw readers. A path can be in both (.cog/run/x/.cog/blobs/y) and then
// needs both scopes.
//
// The check is made on what was OPENED, not on a path checked beforehand
// (openGuardedContent): the file is opened through os.Root at the workspace
// root, then the real path of the open file (from the descriptor, where the
// platform names it: /proc/self/fd on Linux, GetFinalPathNameByHandle on
// Windows; elsewhere a re-resolve plus same-file check) is judged. A symlink
// swapped between the check and the read therefore cannot hand back bytes
// from a path the check refused.
//
// Where the bytes may come from depends on the reader (contentRootSet). The
// file tools (cog_read_file, cog_grep_files), /memory/read, cog_memory_toc
// and cog_memory_index take a path and stay inside the SERVING workspace
// root, both the path as given and the file as opened. Only cog: URI
// resolution (cog_read_cogdoc, /v1/cogdoc/read, the cog_patch_frontmatter
// read-back) may land in another workspace registered in the node's
// global.yaml, because cog://<workspace>/... names one (uri_registry.go).
// Either way the deny rules are judged against every registered root, so a
// registered workspace's .cog/vault stays secret when it is reached through
// a root that contains it.
//
// It is deliberately a deny list of secret locations plus one structural
// rule (the bytes must live inside the reader's roots), not an allow list of
// projections: every cog: projection that reads documents today keeps
// working.
package engine

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
)

// cogdocReadRefusedMessage is what a refused read answers. It names the rule,
// not the path, so a caller learns nothing about what is there.
const cogdocReadRefusedMessage = "this path holds secrets or leaves the workspace; cogdoc reads refuse it"

// contentReadLedgerMessage is what a read of ledger-class content answers to
// a caller without ledger:read.
const contentReadLedgerMessage = "this path holds ledger-class content (.cog/ledger, .cog/run, conversations, the observatory, kernel logs); reading it needs a grant with " + ScopeLedgerRead

// contentReadBlocksMessage is what a read of the block store answers to a
// caller without blocks:read.
const contentReadBlocksMessage = "this path holds the block store (.cog/blobs, .cog/state/assets); reading it needs a grant with " + ScopeBlocksRead

// contentReadMaxBytes caps a whole-file guarded read (cog_read_cogdoc,
// GET /v1/cogdoc/read, GET /memory/read, cog_memory_toc, cog_memory_index).
// The largest cogdoc or memory file in the repository is about 157 KB
// (docs/rfc-drafts); 8 MiB is some fifty times that. Without a cap a 128 MiB
// file of NULs drove one read to about 3.8 GB of memory.
const contentReadMaxBytes = 8 << 20

// contentReadTooLargeMessage is what an over-cap read answers.
const contentReadTooLargeMessage = "file is larger than the 8 MiB content read cap"

// contentReadAuth is what a raw content read may reach beyond ordinary
// workspace files: ledger-class content (ledger:read) and the block store
// (blocks:read). Its zero value reaches neither.
type contentReadAuth struct{ Ledger, Blocks bool }

var (
	errContentReadRefused     = errors.New(cogdocReadRefusedMessage)
	errContentReadNeedsLedger = errors.New(contentReadLedgerMessage)
	errContentReadNeedsBlocks = errors.New(contentReadBlocksMessage)
	errContentReadNotRegular  = errors.New("not a regular file")
	errContentReadTooLarge    = errors.New(contentReadTooLargeMessage)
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
	if errors.Is(err, errContentReadTooLarge) {
		return "read failed: " + contentReadTooLargeMessage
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
	if errors.Is(err, errContentReadTooLarge) {
		return fmt.Errorf("%s: %s", path, contentReadTooLargeMessage)
	}
	return fmt.Errorf("file not found: %s", path)
}

// contentClass is what a path holds, as a set of flags: a path can be both
// ledger-class and in the block store (.cog/run/x/.cog/blobs/y) and then
// needs both scopes. contentLedger and contentBlocks each need their own
// scope; contentSecret is never read.
type contentClass uint8

const (
	contentOrdinary contentClass = 0
	contentLedger   contentClass = 1 << iota
	contentBlocks
	contentSecret
)

// contentRoot is one workspace root in both its given and its real form.
type contentRoot struct{ abs, real string }

// contentRootSet is what a guarded read is judged against. judge holds every
// root the deny rules are applied relative to (the serving root and every
// registered workspace); contain holds the roots the bytes may come from,
// both the path as given and the file as opened. For a path-taking reader
// contain is the serving root alone (contentReadServingRoots); for cog: URI
// resolution it is every root (contentReadURIRoots).
type contentRootSet struct{ judge, contain []contentRoot }

// contentReadRootsCalls counts root-set builds (each reads global.yaml), so
// a test can hold a search to one per call.
var contentReadRootsCalls atomic.Int64

// contentReadServingRoots is the root set of a reader that takes a path:
// the bytes must sit inside the serving workspace root, judged against
// every registered root.
func contentReadServingRoots(servingRoot string) contentRootSet {
	all := contentReadRoots(servingRoot)
	return contentRootSet{judge: all, contain: buildContentRoots([]string{servingRoot})}
}

// contentReadURIRoots is the root set of cog: URI resolution, which may name
// another registered workspace (cog://<workspace>/...): the bytes may sit in
// any registered root.
func contentReadURIRoots(servingRoot string) contentRootSet {
	all := contentReadRoots(servingRoot)
	return contentRootSet{judge: all, contain: all}
}

// contentReadRoots returns the serving workspace root and every workspace
// registered in the node's global.yaml (the roots cross-workspace cog://
// URIs resolve into, uri_registry.go).
func contentReadRoots(servingRoot string) []contentRoot {
	contentReadRootsCalls.Add(1)
	return buildContentRoots(append([]string{servingRoot}, registeredWorkspaceRoots()...))
}

// buildContentRoots turns root paths into contentRoots, dropping empty and
// duplicate ones.
func buildContentRoots(paths []string) []contentRoot {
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
	for _, p := range paths {
		add(p)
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
// returns the union of the classes they give. found is false when no root
// contains p.
func classifyInRoots(roots []contentRoot, p string, isDir bool) (classes contentClass, found bool) {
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
			classes |= contentPathClass(rel, isDir)
		}
	}
	return classes, found
}

// rootsContain reports whether p is one of roots or below it, in either
// form of the root.
func rootsContain(roots []contentRoot, p string) bool {
	for _, r := range roots {
		for _, b := range []string{r.abs, r.real} {
			if _, ok := cogdocRelWithin(b, p); ok {
				return true
			}
		}
	}
	return false
}

// judgeContentPath turns a classification into the refusal it calls for:
// p must sit inside one of set.contain, and is judged against every root in
// set.judge. A path needing both ledger:read and blocks:read is refused for
// whichever the caller lacks.
func judgeContentPath(set contentRootSet, p string, isDir bool, auth contentReadAuth) error {
	if !rootsContain(set.contain, p) {
		return errContentReadRefused
	}
	classes, found := classifyInRoots(set.judge, p, isDir)
	switch {
	case !found || classes&contentSecret != 0:
		return errContentReadRefused
	case classes&contentLedger != 0 && !auth.Ledger:
		return errContentReadNeedsLedger
	case classes&contentBlocks != 0 && !auth.Blocks:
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

// openGuardedContent opens path for a raw content read by a path-taking
// reader, or refuses it: the path and the opened file must both sit inside
// the serving workspace root. auth says what the caller may reach beyond
// ordinary files. The returned file is a regular file whose real location
// was judged after it was opened. A missing file answers an error
// satisfying errors.Is(err, fs.ErrNotExist).
func openGuardedContent(servingRoot, path string, auth contentReadAuth) (*os.File, error) {
	return openGuardedContentIn(contentReadServingRoots(servingRoot), path, auth)
}

// openGuardedContentIn is openGuardedContent against a root set computed
// once by the caller (a search reads many files against the same roots).
func openGuardedContentIn(roots contentRootSet, path string, auth contentReadAuth) (*os.File, error) {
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
	keep = true
	return f, nil
}

// openWithinContentRoot opens p through os.Root at the workspace root it
// lexically sits in, so the open cannot leave that root. os.Root refuses
// absolute symlink targets even when they stay inside the root; where the
// platform names an open file (openedFileRealPath) the open is retried
// without the root, because the real-path check after it decides anyway.
// Elsewhere such a link is refused.
func openWithinContentRoot(roots contentRootSet, p string) (*os.File, error) {
	base, rel, ok := lexicalContentRoot(roots.contain, p)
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

// readGuardedContent is openGuardedContent plus a whole-file read capped at
// contentReadMaxBytes: a path-taking reader (GET /memory/read,
// cog_memory_toc, cog_memory_index).
func readGuardedContent(servingRoot, path string, auth contentReadAuth) ([]byte, error) {
	return readGuardedContentIn(contentReadServingRoots(servingRoot), path, auth)
}

// readGuardedURIContent is the same read for a path a cog: URI resolved to
// (cog_read_cogdoc, GET /v1/cogdoc/read, the cog_patch_frontmatter
// read-back), which may sit in another registered workspace.
func readGuardedURIContent(servingRoot, path string, auth contentReadAuth) ([]byte, error) {
	return readGuardedContentIn(contentReadURIRoots(servingRoot), path, auth)
}

func readGuardedContentIn(roots contentRootSet, path string, auth contentReadAuth) ([]byte, error) {
	f, err := openGuardedContentIn(roots, path, auth)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > contentReadMaxBytes {
		return nil, errContentReadTooLarge
	}
	// The size can change after the stat: read one byte past the cap to
	// notice.
	data, err := io.ReadAll(io.LimitReader(f, contentReadMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > contentReadMaxBytes {
		return nil, errContentReadTooLarge
	}
	return data, nil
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

// contentPathClass is glue for piece 3a of the split: it answers the guard
// from the deny list already on main (cogdocSecretPath below). Piece 3b
// replaces it, and that deny list, with the rule tables, which add the
// ledger-class and block-store classes, folding and the narrowed rules.
func contentPathClass(rel string, _ bool) contentClass {
	if cogdocSecretPath(rel) {
		return contentSecret
	}
	return contentOrdinary
}

// cogdocSecretDirs are directory names that hold secrets wherever they sit.
// The same names memory_read refuses (stageCogdocPrivate), plus the usual
// key-material homes.
var cogdocSecretDirs = map[string]bool{
	"vault": true, "secrets": true, "credentials": true, ".ssh": true, ".gnupg": true,
}

// cogdocSecretCogDirs are directory names that hold secrets when they sit
// directly under .cog/: the node signing key (.cog/keys), and, for a workspace
// whose .cog/ is the node's own ~/.cog/, the transport keys (etc) and the
// node identity cache (node).
var cogdocSecretCogDirs = map[string]bool{"keys": true, "etc": true, "node": true}

// cogdocSecretPath reports whether rel (relative to an anchor) names a
// secret-bearing location. Case-insensitive, so a case-insensitive filesystem
// cannot be used to step round it.
func cogdocSecretPath(rel string) bool {
	parts := strings.Split(strings.ToLower(filepath.ToSlash(rel)), "/")
	if len(parts) == 0 {
		return false
	}
	underCogConfig := false
	for i, part := range parts[:len(parts)-1] {
		if cogdocSecretDirs[part] {
			return true
		}
		if i > 0 && parts[i-1] == ".cog" {
			if cogdocSecretCogDirs[part] {
				return true
			}
			if part == "config" {
				underCogConfig = true
			}
		}
	}
	return cogdocSecretFileName(parts[len(parts)-1], underCogConfig)
}

// cogdocSecretFileName reports whether a file name is one that carries a
// secret: the node-root grant, key and certificate-bundle files, env files,
// credential files, and, under .cog/config/, secrets.* and the node-local
// *.local.yaml overrides that hold provider API keys.
func cogdocSecretFileName(name string, underCogConfig bool) bool {
	switch name {
	case nodeRootVaultFileName, ".env", ".netrc", ".credentials.json", "credentials.json",
		"id_rsa", "id_ecdsa", "id_ed25519", "id_dsa":
		return true
	}
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx", ".env"} {
		if strings.HasSuffix(name, ext) {
			return true
		}
	}
	if strings.HasPrefix(name, ".env.") {
		return true
	}
	if underCogConfig {
		if strings.HasPrefix(name, "secrets.") || strings.HasSuffix(name, ".local.yaml") || strings.HasSuffix(name, ".local.yml") {
			return true
		}
	}
	return false
}
