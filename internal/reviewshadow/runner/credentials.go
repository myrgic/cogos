package runner

import (
	"runtime"
)

// ClaudeOAuthEnv is the one variable a CLI reviewer with
// claude_oauth_token_from_env gets from the runner's environment: the
// subscription login token the Claude Code CLI reads. PROTOTYPE.
const ClaudeOAuthEnv = "CLAUDE_CODE_OAUTH_TOKEN"

// cliFixedHome is a directory the Claude Code CLI reads files from
// whatever HOME is: .claude/remote/.api_key and
// .claude/remote/.session_ingress_token under it (cliFixedFiles). A
// planted .api_key makes the CLI send that key instead of the login token,
// so whoever can write there chooses the account a review runs as. A
// variable so tests can point it elsewhere.
var cliFixedHome = "/home/claude"

// cliFixedFiles are the files below cliFixedHome that checkCLIFixedFiles
// checks.
var cliFixedFiles = []string{".claude/remote/.api_key", ".claude/remote/.session_ingress_token"}

// cliManagedDirs are the directories the Claude Code CLI reads its managed
// (policy) configuration from whatever HOME and --setting-sources say:
// managed-settings.json, managed-settings.d/*, managed-mcp.json, CLAUDE.md
// and .claude/{rules,skills,agents,commands,output-styles}. Managed
// settings are applied over everything else: an env block there (such as
// ANTHROPIC_BASE_URL) sends the login token wherever it names, and hooks
// there run commands that can read the runner's environment.
// checkCLIFixedFiles checks each directory, everything below it and every
// directory above it. A variable so tests can point it elsewhere.
var cliManagedDirs = func() []string {
	if runtime.GOOS == "darwin" {
		return []string{"/Library/Application Support/ClaudeCode"}
	}
	return []string{"/etc/claude-code"}
}()

// cliSystemFiles are further files a program the CLI runs reads whatever
// HOME is: git's system configuration (a safe.directory=* there makes git
// trust a repository another user planted above the review folder).
// checkCLIFixedFiles checks each one and every directory above it; what a
// file includes (include.path) is not followed. A variable so tests can
// point it elsewhere.
var cliSystemFiles = []string{"/etc/gitconfig"}

// stickyAncestorsAllowed lists sticky directories checkPrivateAncestors
// lets be writable by others. Empty outside tests, which set it to the
// system temp directory so that workdirs made with t.TempDir pass.
var stickyAncestorsAllowed []string

// maxManagedEntries bounds how many files checkCLIFixedFiles looks at below
// one of cliManagedDirs; more is refused.
const maxManagedEntries = 10000
