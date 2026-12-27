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
// needs both scopes. The kernel's own config and logs (cogdocAdminClass:
// .cog/config/kernel.yaml and the files beside it under that name,
// .cog/run/kernel.log.jsonl and its rotations) are a fourth: GET /v1/config?include_raw_yaml
// and GET /v1/kernel-log need admin for them, so the raw readers ask for
// admin too. Admin is what such a path needs: it stands in for ledger:read
// there, as GET /v1/kernel-log takes admin alone. Every class is decided on
// the file as opened, so cog:conf/, cog:config/, cog:kernel/config/,
// cog:canonical/ and a symlink to the file all land on the same rule.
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
const contentReadLedgerMessage = "this path holds ledger-class content (.cog/ledger, .cog/run, conversations, the observatory, kernel logs); reading it needs a grant with " + ScopeLedgerRead

// contentReadBlocksMessage is what a read of the block store answers to a
// caller without blocks:read.
const contentReadBlocksMessage = "this path holds the block store (.cog/blobs, .cog/state/assets); reading it needs a grant with " + ScopeBlocksRead

// contentReadAdminMessage is what a read of the kernel's own config or logs
// answers to a caller without admin.
const contentReadAdminMessage = "this path holds the kernel's own config or log (kernel.yaml, kernel.log.jsonl); reading it needs a grant with " + ScopeAdmin

// contentReadMaxBytes caps a whole-file guarded read (cog_read_cogdoc,
// GET /v1/cogdoc/read, GET /memory/read, cog_memory_toc, cog_memory_index).
// The largest cogdoc or memory file in the repository is about 157 KB
// (docs/rfc-drafts); 8 MiB is some fifty times that. Without a cap a 128 MiB
// file of NULs drove one read to about 3.8 GB of memory.
const contentReadMaxBytes = 8 << 20

// contentReadTooLargeMessage is what an over-cap read answers.
const contentReadTooLargeMessage = "file is larger than the 8 MiB content read cap"

// contentReadAuth is what a raw content read may reach beyond ordinary
// workspace files: ledger-class content (ledger:read), the block store
// (blocks:read) and the kernel's own config and logs (admin). Its zero value
// reaches none of them.
type contentReadAuth struct{ Ledger, Blocks, Admin bool }

var (
	errContentReadRefused     = errors.New(cogdocReadRefusedMessage)
	errContentReadNeedsLedger = errors.New(contentReadLedgerMessage)
	errContentReadNeedsBlocks = errors.New(contentReadBlocksMessage)
	errContentReadNeedsAdmin  = errors.New(contentReadAdminMessage)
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
	case errors.Is(err, errContentReadNeedsAdmin):
		return contentReadAdminMessage, true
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
	contentAdmin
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
// whichever the caller lacks. A path of the kernel's own config or logs
// (contentAdmin) needs admin, which stands in for ledger:read there.
func judgeContentPath(set contentRootSet, p string, isDir bool, auth contentReadAuth) error {
	if !rootsContain(set.contain, p) {
		return errContentReadRefused
	}
	classes, found := classifyInRoots(set.judge, p, isDir)
	switch {
	case !found || classes&contentSecret != 0:
		return errContentReadRefused
	case classes&contentAdmin != 0 && !auth.Admin:
		return errContentReadNeedsAdmin
	case classes&contentLedger != 0 && !auth.Ledger && classes&contentAdmin == 0:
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
	// Last, after every cheap check: a file whose name suggests key material
	// but doesn't settle it (a .pem or .crt not named as a key, a .json, an
	// armored PGP file, an extensionless *key name) is judged by its content.
	if kind := contentKeySniffKind(p) | contentKeySniffKind(real); kind != sniffNone {
		if holdsPrivateKey(f, info.Size(), kind) {
			return nil, errContentReadRefused
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, errContentReadRefused
		}
	}
	keep = true
	return f, nil
}

// privateKeyMarkers end every PEM private-key header ("-----BEGIN PRIVATE
// KEY-----", "-----BEGIN RSA PRIVATE KEY-----", "-----BEGIN OPENSSH PRIVATE
// KEY-----", "-----BEGIN ENCRYPTED PRIVATE KEY-----" and the rest; a
// service-account .json carries the same header inside its "private_key"
// string) and the armored PGP secret key ("-----BEGIN PGP PRIVATE KEY
// BLOCK-----").
var privateKeyMarkers = [][]byte{[]byte("PRIVATE KEY-----"), []byte("PRIVATE KEY BLOCK-----")}

// contentKeySniffMaxBytes caps the content sniff. A PEM bundle can put a key
// after its certificates, so a PEM-family file (.pem, .crt, .cer) larger
// than the cap is refused rather than read past it; any other sniffed file
// (a service-account .json puts its key in the first few KB) is judged on
// its first contentKeySniffMaxBytes.
const contentKeySniffMaxBytes = 1 << 20

// holdsPrivateKey reports whether f holds a private-key block within the
// sniff cap. size is f's size; kind says whether f is PEM-family. A read
// error counts as holding one.
func holdsPrivateKey(f *os.File, size int64, kind keySniffKind) bool {
	if kind&sniffPEM != 0 && size > contentKeySniffMaxBytes {
		return true
	}
	keep := 0
	for _, m := range privateKeyMarkers {
		if len(m)-1 > keep {
			keep = len(m) - 1
		}
	}
	buf := make([]byte, 64*1024)
	var carry []byte
	var read int64
	for read < contentKeySniffMaxBytes {
		want := int64(len(buf))
		if rest := contentKeySniffMaxBytes - read; rest < want {
			want = rest
		}
		n, err := f.Read(buf[:want])
		if n > 0 {
			read += int64(n)
			chunk := append(carry, buf[:n]...)
			for _, m := range privateKeyMarkers {
				if bytes.Contains(chunk, m) {
					return true
				}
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
	return false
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

// guardedSearchRoot judges a directory (or regular file) a search starts
// from and returns its real path. A search may not start outside the
// serving root, inside a secret location, or inside ledger-class content or
// the block store without the scope for it; what it then visits is judged
// directory by directory (guardedSearchSkipsDir) and file by file
// (openGuardedContentIn), against the same roots, computed once per search.
// Anything but a directory or a regular file (a FIFO, a socket, a device,
// or a symlink to one) is refused: ripgrep opens an explicit path whatever
// its type, and a FIFO blocks the open until a writer appears.
func guardedSearchRoot(roots contentRootSet, path string, auth contentReadAuth) (string, error) {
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
	if !info.IsDir() && !info.Mode().IsRegular() {
		return "", errContentReadNotRegular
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
func guardedSearchSkipsDir(roots contentRootSet, dir string, auth contentReadAuth) bool {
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
	// A linked worktree's admin directory (gitdir, commondir, its own
	// config.worktree): git internals that point at and configure the main
	// repository.
	{".git", "worktrees"},
}

// cogdocSecretCogDirs are directory names that hold secrets when they sit
// directly under .cog/: the node signing key (.cog/keys), and, for a workspace
// whose .cog/ is the node's own ~/.cog/, the transport keys (etc) and the
// node identity cache (node).
var cogdocSecretCogDirs = map[string]bool{"keys": true, "etc": true, "node": true}

// cogdocLedgerCogSeqs are the runs directly under .cog/ that hold
// ledger-class content, each with what is there:
//
//   - ledger: the hash-chained ledger, every bucket (conversation turns,
//     tool calls, approvals, identity grants);
//   - run: turn records, tool-call and kernel logs, session state, the bus;
//   - state/conversations: the conversation index (_meta.json) and the
//     transcripts it holds (internal/conversations);
//   - observatory: transcript ingest and its quarantine (raw transcript
//     lines), the ontology built from them, and the host vitals series;
//   - var: the kernel's own logs (var/logs), the observer's cycle traces
//     (var/observer) and the Stage MCP event store (var/stage);
//   - approvals: imported approval holds (stageimportop);
//   - sync: bridge envelopes dropped into sync/inbox.
//
// The rest of .cog/state (eval baselines and dispatch triggers, the
// projection compiler's state, the ingest watermarks) holds no content and
// stays ordinary, as do .cog/reviews and .cog/reviews-shadow (PR review
// records), .cog/handoffs, .cog/work and the other document directories.
var cogdocLedgerCogSeqs = [][]string{
	{"ledger"}, {"run"}, {"state", "conversations"}, {"observatory"}, {"var"},
	{"approvals"}, {"sync"},
}

// cogdocBlocksCogSeqs are the runs directly under .cog/ that hold the block
// store: the blobs themselves (blobstore.go: stored Responses API items,
// conversations and every other blob) and the asset index over them
// (.cog/state/assets/index.jsonl, internal/providers/assets), which
// cog_assets_list serves behind blocks:read.
var cogdocBlocksCogSeqs = [][]string{{"blobs"}, {"state", "assets"}}

// cogdocAdminClass reports whether rest, the (folded) components below a
// .cog/ directory, names the kernel's own config or logs, which
// GET /v1/config?include_raw_yaml and GET /v1/kernel-log serve behind admin:
//
//   - config/kernel.yaml, and the files written beside it under that name
//     (kernel.yaml.bak-<timestamp> from a config rollback, candidates);
//   - run/kernel.log.jsonl, the kernel's slog sink at its default path
//     (log_capture.go), and its rotations (kernel.log.jsonl.1 ...).
//
// Both are files, so a directory (isDir, a search root) never matches; a
// search judges each file it opens. The rest of .cog/run and .cog/var keeps
// its ledger class (ledger:read), as before.
func cogdocAdminClass(rest []string, isDir bool) bool {
	if isDir || len(rest) != 2 {
		return false
	}
	name := rest[1]
	switch rest[0] {
	case "config":
		return name == "kernel.yaml" || strings.HasPrefix(name, "kernel.yaml.")
	case "run":
		return name == "kernel.log.jsonl" || strings.HasPrefix(name, "kernel.log.jsonl.")
	}
	return false
}

// cogdocSecretFileNames are file names that carry a secret wherever they sit.
var cogdocSecretFileNames = map[string]bool{
	nodeRootVaultFileName: true, ".env": true, ".envrc": true, ".netrc": true, ".npmrc": true,
	".pypirc": true, ".pgpass": true, ".git-credentials": true, "credentials": true,
	".credentials.json": true, "credentials.json": true, "secret-reveals.json": true,
	".mcp.json": true, ".vault-token": true, ".claude.json": true, ".s3cfg": true, ".boto": true,
	"api_key": true, "deploy_key": true,
	// Git configuration: credential helpers, url.insteadOf rewrites with
	// tokens, http.extraHeader.
	".gitconfig": true,
	"id_rsa":     true, "id_dsa": true, "id_ecdsa": true, "id_ed25519": true,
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
	{".config", "git", "config"},
	{".config", "git", "credentials"},
	{".docker", "config.json"},
	// Relay and bot configs under .cog/config carry tokens and webhooks.
	{".cog", "config", "mail-relay.yaml"},
	{".cog", "config", "slack-relay.yaml"},
	{".cog", "config", "discord", "server.yaml"},
}

// cogdocSecretFileSuffixes are extensions that mark key material, keystores
// and env files. .pem is judged by name and content instead
// (cogdocPEMIsKeyName, holdsPrivateKey): a certificate bundle is public.
// Other names that suggest a key without settling it are judged by content
// too (contentKeySniffKind).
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

// contentPathClass reports what rel (relative to a workspace root) holds,
// as the union of every class a rule gives it. isDir says rel names a
// directory (a search root), so its last component is judged as a directory
// too. Components are folded (foldPathComponent), so a case-insensitive
// filesystem cannot be used to step round a rule.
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
	underCogConfig, inCog, inDot, inGit := false, false, false, false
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
			if part == "config" {
				underCogConfig = true
			}
		}
		if part == ".cog" {
			inCog = true
		}
		if part == ".git" {
			inGit = true
		}
		if strings.HasPrefix(part, ".") {
			inDot = true
		}
	}
	// Ledger-class content and the block store, wherever a .cog/ sits in the
	// path. Every match counts: .cog/run/x/.cog/blobs/y is both.
	for i := 1; i < len(parts); i++ {
		if parts[i-1] != ".cog" {
			continue
		}
		for _, seq := range cogdocLedgerCogSeqs {
			if i+len(seq) <= len(parts) && componentsMatch(parts[i:i+len(seq)], seq) {
				class |= contentLedger
			}
		}
		for _, seq := range cogdocBlocksCogSeqs {
			if i+len(seq) <= len(parts) && componentsMatch(parts[i:i+len(seq)], seq) {
				class |= contentBlocks
			}
		}
		if cogdocAdminClass(parts[i:], isDir) {
			class |= contentAdmin
		}
	}
	if file != "" {
		if cogdocSecretFileName(file, underCogConfig) {
			return contentSecret
		}
		// Any config of a repository's git directory: .git/config, a
		// submodule's .git/modules/<name>/config, a worktree's
		// config.worktree.
		if inGit && (file == "config" || file == "config.worktree") {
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

// keySniffKind says whether a file's content decides if it holds a key, and
// whether it is PEM-family (holdsPrivateKey refuses an over-cap one).
type keySniffKind uint8

const (
	sniffNone keySniffKind = 0
	sniffAny  keySniffKind = 1 << iota
	sniffPEM
)

// cogdocKeySniffPEMSuffixes are the PEM-family extensions sniffed when the
// name doesn't already mark a key: certificates and bundles, which may carry
// a key block too.
var cogdocKeySniffPEMSuffixes = []string{".pem", ".crt", ".cer"}

// cogdocKeySniffSuffixes are the other extensions sniffed: service-account
// and other credential .json (the key sits in a "private_key" string), and
// armored PGP files (.asc, .pgp), which can be a secret key block.
var cogdocKeySniffSuffixes = []string{".json", ".asc", ".pgp"}

// contentKeySniffKind reports whether the file at p must be judged by its
// content (holdsPrivateKey): a PEM-family file not named as a key, a .json,
// an armored PGP file, or an extensionless name ending in "key" (my_key,
// server-key, deploy-key, privkey). Names that already mark a key (.key,
// key-named .pem, deploy_key, id_*) are refused by name before this.
func contentKeySniffKind(p string) keySniffKind {
	name := foldPathComponent(filepath.Base(p))
	for _, ext := range cogdocKeySniffPEMSuffixes {
		if strings.HasSuffix(name, ext) {
			return sniffAny | sniffPEM
		}
	}
	for _, ext := range cogdocKeySniffSuffixes {
		if strings.HasSuffix(name, ext) {
			return sniffAny
		}
	}
	if !strings.Contains(strings.TrimPrefix(name, "."), ".") && strings.HasSuffix(name, "key") {
		return sniffAny
	}
	return sniffNone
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
