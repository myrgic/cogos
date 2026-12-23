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
// not hand it to a write-only grant.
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
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// cogdocReadRefusedMessage is what a refused read answers. It names the rule,
// not the path, so a caller learns nothing about what is there.
const cogdocReadRefusedMessage = "this path holds secrets or leaves the workspace; cogdoc reads refuse it"

// contentReadLedgerMessage is what a read of ledger-class content answers to
// a caller without ledger:read.
const contentReadLedgerMessage = "this path holds ledger-class content (.cog/ledger, .cog/run); reading it needs a grant with " + ScopeLedgerRead

var (
	errContentReadRefused     = errors.New(cogdocReadRefusedMessage)
	errContentReadNeedsLedger = errors.New(contentReadLedgerMessage)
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

// contentClass orders what a path holds: a read of a higher class needs more.
type contentClass int

const (
	contentOrdinary contentClass = iota
	contentLedger
	contentSecret
)

// contentRoot is one workspace root in both its given and its real form.
type contentRoot struct{ abs, real string }

// contentReadRoots returns the serving workspace root and every workspace
// registered in the node's global.yaml (the roots cross-workspace cog://
// URIs resolve into, uri_registry.go).
func contentReadRoots(servingRoot string) []contentRoot {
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
// returns the highest class any of them gives. found is false when no root
// contains p: the bytes would come from outside every workspace.
func classifyInRoots(roots []contentRoot, p string, isDir bool) (class contentClass, found bool) {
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
			if c := contentPathClass(rel, isDir); c > class {
				class = c
			}
		}
	}
	return class, found
}

// judgeContentPath turns a classification into the refusal it calls for.
func judgeContentPath(roots []contentRoot, p string, isDir, ledgerRead bool) error {
	class, found := classifyInRoots(roots, p, isDir)
	switch {
	case !found || class == contentSecret:
		return errContentReadRefused
	case class == contentLedger && !ledgerRead:
		return errContentReadNeedsLedger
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
// ledgerRead says whether the caller holds ledger:read. The returned file is
// a regular file whose real location was judged after it was opened.
// A missing file answers an error satisfying errors.Is(err, fs.ErrNotExist).
func openGuardedContent(servingRoot, path string, ledgerRead bool) (*os.File, error) {
	if path == "" {
		return nil, errContentReadRefused
	}
	p, err := filepath.Abs(path)
	if err != nil {
		return nil, errContentReadRefused
	}
	p = filepath.Clean(p)
	roots := contentReadRoots(servingRoot)

	// The names the caller asked for.
	if err := judgeContentPath(roots, p, false, ledgerRead); err != nil {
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
	if err := judgeContentPath(roots, pre, false, ledgerRead); err != nil {
		return nil, err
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
	if err := judgeContentPath(roots, filepath.Clean(real), false, ledgerRead); err != nil {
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
	f, err := root.Open(rel)
	if err == nil {
		return f, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if !openedFilePathSupported {
		return nil, errContentReadRefused
	}
	f, err = os.Open(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return nil, errContentReadRefused
	}
	return f, nil
}

// readGuardedContent is openGuardedContent plus a full read.
func readGuardedContent(servingRoot, path string, ledgerRead bool) ([]byte, error) {
	f, err := openGuardedContent(servingRoot, path, ledgerRead)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// guardedSearchRoot judges a directory (or file) a search starts from and
// returns its real path. A search may not start inside a secret location, or
// inside ledger-class content without ledger:read; what it then visits is
// judged directory by directory (guardedSearchSkipsDir) and file by file
// (openGuardedContent).
func guardedSearchRoot(servingRoot, path string, ledgerRead bool) (string, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return "", errContentReadRefused
	}
	p = filepath.Clean(p)
	roots := contentReadRoots(servingRoot)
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
		if err := judgeContentPath(roots, q, info.IsDir(), ledgerRead); err != nil {
			return "", err
		}
	}
	return filepath.Clean(real), nil
}

// guardedSearchSkipsDir reports whether a search walk must not descend into
// dir (a path found while walking).
func guardedSearchSkipsDir(roots []contentRoot, dir string, ledgerRead bool) bool {
	return judgeContentPath(roots, dir, true, ledgerRead) != nil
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
// the names memory_read refuses (stageCogdocPrivate), and the usual
// key-material and cloud-credential homes a home-rooted workspace contains.
var cogdocSecretDirs = map[string]bool{
	"vault": true, "secrets": true, "credentials": true, ".ssh": true, ".gnupg": true,
	".aws": true, ".azure": true, ".password-store": true,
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

// cogdocSecretFileNames are file names that carry a secret wherever they sit.
var cogdocSecretFileNames = map[string]bool{
	nodeRootVaultFileName: true, ".env": true, ".netrc": true, ".npmrc": true, ".pypirc": true,
	".pgpass": true, ".git-credentials": true, "credentials": true, ".credentials.json": true,
	"credentials.json": true, "secret-reveals.json": true,
	"id_rsa": true, "id_dsa": true, "id_ecdsa": true, "id_ed25519": true,
	"id_ecdsa_sk": true, "id_ed25519_sk": true, "id_xmss": true,
}

// cogdocSecretFileSuffixes are extensions that mark key material, keystores
// and env files.
var cogdocSecretFileSuffixes = []string{".pem", ".key", ".p12", ".pfx", ".kdbx", ".jks", ".keystore", ".env"}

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
		parts = append(parts, foldPathComponent(part))
	}
	if len(parts) == 0 {
		return contentOrdinary
	}
	dirs, file := parts[:len(parts)-1], parts[len(parts)-1]
	if isDir {
		dirs, file = parts, ""
	}
	last := len(parts) - 1
	class := contentOrdinary
	underCogConfig := false
	for i, part := range dirs {
		if cogdocSecretDirs[part] {
			return contentSecret
		}
		next := ""
		if i+1 < len(parts) {
			next = parts[i+1]
		}
		switch {
		case part == ".config" && next == "gcloud":
			return contentSecret
		case !isDir && part == ".config" && next == "gh" && i+2 == last && parts[last] == "hosts.yml":
			return contentSecret
		case !isDir && part == ".kube" && next == "config" && i+1 == last:
			return contentSecret
		case !isDir && part == ".docker" && next == "config.json" && i+1 == last:
			return contentSecret
		}
		if i > 0 && parts[i-1] == ".cog" {
			if cogdocSecretCogDirs[part] {
				return contentSecret
			}
			if cogdocLedgerCogDirs[part] {
				class = contentLedger
			}
			if part == "config" {
				underCogConfig = true
			}
		}
	}
	if file != "" && cogdocSecretFileName(file, underCogConfig) {
		return contentSecret
	}
	return class
}

// cogdocSecretFileName reports whether a (folded) file name carries a secret:
// the node-root grant, key, keystore and certificate-bundle files, env files,
// credential files and, anywhere under .cog/config/, provider auth files
// (auth.*, token*, *secret*, *credential*, so secrets.* too) and the
// node-local *.local.yaml overrides that hold provider API keys.
func cogdocSecretFileName(name string, underCogConfig bool) bool {
	if cogdocSecretFileNames[name] {
		return true
	}
	for _, ext := range cogdocSecretFileSuffixes {
		if strings.HasSuffix(name, ext) {
			return true
		}
	}
	if strings.HasPrefix(name, ".env.") {
		return true
	}
	if underCogConfig {
		switch {
		case strings.HasPrefix(name, "auth."), strings.HasPrefix(name, "token"),
			strings.Contains(name, "secret"), strings.Contains(name, "credential"),
			strings.HasSuffix(name, ".local.yaml"), strings.HasSuffix(name, ".local.yml"):
			return true
		}
	}
	return false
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
