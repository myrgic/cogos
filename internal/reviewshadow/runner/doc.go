// Package runner is a PROTOTYPE, shadow only: it runs the blind-review
// workflow (.cog/workflows/blind-review.hcl) on one pull request head,
// writes the local verdict and the live cog-review gate's verdict side by
// side in the shadow store, and writes their comparison next to them.
//
// It gates nothing and posts nothing:
//
//   - Every GitHub call goes through a transport that refuses any method but
//     GET and any host but the GitHub API, so it cannot post, comment,
//     review, label or create a check run even when handed a token that
//     could.
//   - The runner writes its records only under <root>/.cog/reviews-shadow,
//     through reviewshadow.WriteShadow and reviewshadow.WriteComparison.
//     The CLI reviewer also writes, for each review, a temporary folder
//     (work, home, tmp and XDG base directories and two tool canary files)
//     under its Workdir or the system temp folder, removed afterwards, and
//     the command itself writes whatever it writes into a configured Home.
//   - It never reads or touches .github/workflows/pr-review.yml, branch
//     protection or any merge path.
//   - It holds no paid API key. The HTTP reviewer sends no Authorization
//     header and follows no redirect; it sends a kernel grant (the
//     X-Cogos-Grant header, from the variable grant_env names) only when
//     configured and only to a loopback endpoint (127.0.0.1, ::1 or
//     localhost), refused at config load otherwise. The CLI reviewer runs a
//     configured command and relies on whatever login that command already
//     has, or, with claude_oauth_token_from_env, on the one variable
//     CLAUDE_CODE_OAUTH_TOKEN passed from the runner's environment (never
//     together with a configured home or a non-empty env_allow, and
//     env_allow still refuses the name). With that option the command's
//     argv must be an allowlist (checkCLIArgv), refused at config load
//     otherwise: the program named "claude"; -p (or --print), --tools
//     followed by exactly one empty argument "" and then another allowed
//     flag or the end (the CLI reads --tools as a list, so --tools "" Bash
//     would turn Bash on), --strict-mcp-config, --setting-sources "" and
//     --restricted, all required (--restricted also confines the CLI's
//     file reads, @ file mentions included, to its working directory; an
//     existing CLI reviewer config, one that logs in through a home among
//     them, that moves to the token must add --restricted, or it is
//     refused at load); and
//     otherwise only --model, --output-format, --no-session-persistence,
//     --verbose, --max-turns, --effort, --system-prompt and
//     --append-system-prompt, each at most once, with values as the next
//     argument and not starting with "-". The --flag=value form,
//     positional arguments, a bare "--" and every other flag (--settings,
//     whose hooks would run, --plugin-dir, --plugin-url, --agents,
//     --chrome, --ide, --debug-file, --resume, --continue,
//     --allow-dangerously-skip-permissions, --input-format and the rest)
//     are refused, at config load and again at review time. That is a
//     check of the flags written in the config, not a sandbox: a
//     differently built or wrapped "claude" is not caught, and managed
//     (policy) settings still load.
//   - Who can write the program the token goes to is checked too
//     (planCLIExec), at config load and again just before each run of the
//     command: a bare "claude" is looked up in the runner's PATH (the first
//     match is the one checked; a match in a directory that fails is
//     refused, not skipped), a path with a slash must be absolute, and the
//     result, with every link on the way resolved, must be a regular,
//     executable file owned by this user or root and writable by neither
//     its group nor others, in a directory writable by neither (sticky or
//     not) and owned by this user or root, with checkAncestors passing on
//     that directory and on the directory of every link the path passes
//     through (each link itself this user's or root's). A #! interpreter
//     the program names must pass the same check, and for #!/usr/bin/env
//     so must the program env would run, found in the child's PATH; one
//     found only in an entry the child does not get is refused. The child
//     is run by that resolved absolute path, never looked up again, and
//     gets a PATH of only the runner's PATH entries that are absolute and
//     pass the same directory check (links resolved, no repeats) and hold
//     no entry another user could change or point elsewhere (each file
//     this user's or root's and writable by no one else; each link's
//     target, whatever its type, in a directory that passes the directory
//     check, and a directory target passing it itself), so a program the
//     CLI itself starts by name (git, a shell) cannot come from, or lead
//     to, a file another local user can write. Without this, another user
//     who could write the directory argv[0] names, or any PATH entry ahead
//     of the real CLI, could plant a "claude" that receives the token. It
//     checks owners and modes only, of the entry file and its chain of #!
//     interpreters: a program this user or root installed is trusted as
//     it is. An env #! line may name only the program (or -S and the
//     program), with no argument after it, since one could make it load a
//     file no check looks at (#!/usr/bin/env -S node --require ./x.js).
//     Not checked: the arguments a #! line gives any other interpreter,
//     and whatever the program goes on to load or start (a script's own
//     requires and imports, node's module lookup, a program it runs by
//     absolute path); the child's PATH bounds only what it starts by name.
//   - The Claude Code CLI expands each @path (and @dir/) in its prompt into
//     that file's contents (or a listing) sent to the model, so text from
//     a pull request could make the reviewer read any file the operator
//     can. BuildPrompt replaces every at sign in the title, body and diff
//     with U+FF20 FULLWIDTH COMMERCIAL AT, and the prompt's header says
//     that it stands for an at sign, for every reviewer; with the token,
//     --restricted is required as well, and the tool canary also mentions
//     a file outside the working directory and refuses the review if its
//     contents come back.
//   - A reviewer given the login token works under a private directory: a
//     workdir is required, an absolute path with no symbolic link
//     anywhere in it (this user's or anyone's: filepath.EvalSymlinks must
//     return the path unchanged, and no component may be a link), to a
//     directory owned by this user with mode 0700, and every directory
//     above it must be writable by neither its group nor others, sticky or
//     not, and owned by this user or root (checkTokenBase). With no
//     workdir the review is refused: the system temp directory is never
//     the base, and a workdir below it is refused too, since another user
//     can add a .git or an instruction file to a shared sticky directory
//     such as /tmp above the review folder at any time, after the last
//     check. That path, as checked, is the one
//     the review folder is made in and the command started in, so no link
//     can be pointed elsewhere between the check and its use. Each review's
//     folder is made 0700, and just before each run of the command (the
//     tool canary and the review) it is checked to be the directory made
//     for it (not a link, the same file), this user's and 0700, and every
//     directory above it to be the same file as when the folder was made,
//     still passing the same owner and mode checks, with no link. Its
//     path may hold no white
//     space or quote, so the canary's @ mention of a file in it names that
//     file. The command gets a fresh, empty, 0700 HOME, XDG_CONFIG_HOME,
//     XDG_CACHE_HOME, XDG_DATA_HOME, XDG_STATE_HOME and TMPDIR in that
//     folder, so it reads no file of the operator's home (the CLI applies
//     the env block of $HOME/.claude.json, which could otherwise send the
//     token to another host), and CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC,
//     DISABLE_AUTOUPDATER, DISABLE_TELEMETRY and DISABLE_ERROR_REPORTING
//     set to 1. The CLI also loads a CLAUDE.md, CLAUDE.local.md, AGENTS.md,
//     AGENTS.override.md or .claude it finds in any directory above its
//     working directory, so anyone who can write such a directory (the
//     system temp directory, for one) could put instructions next to the
//     pull request; a review is refused when one exists above its folder,
//     checked just before each run. Since every directory above the
//     folder must be writable by no one but this user or root, only they
//     could plant one, before or after that check. Off unix every review given the
//     token is refused, at config load and at review time: owners and
//     modes cannot be checked there.
//   - What the fresh HOME does not isolate: the CLI also reads its managed
//     (policy) settings and instruction files from /etc/claude-code (on
//     Linux; /Library/Application Support/ClaudeCode on macOS):
//     managed-settings.json, managed-settings.d/*, managed-mcp.json,
//     CLAUDE.md and .claude/{rules,skills,agents,commands,output-styles},
//     whatever HOME and --setting-sources say, and applies them over every
//     other source, so an env block there (ANTHROPIC_BASE_URL, say) sends
//     the login token to whatever host it names, and hooks there run
//     commands that can read the runner's environment. Nothing makes that
//     directory root's: while a credential is held, every CLI review,
//     given the token or not, is refused at config load and at review time
//     unless that directory, everything below it and every directory above
//     it pass checkCLIFixedFiles (no link, owned by this user or root,
//     nothing in it writable by its group or by others, sticky or not; a
//     directory above it writable by them only if sticky and the next
//     component exists). Absent is fine, as long as no one else could
//     create it. The same holds for /etc/gitconfig, git's system
//     configuration (a safe.directory=* there would make the git the CLI
//     runs trust a repository another user planted); what it includes is
//     not followed, and on macOS a git whose system configuration lives
//     elsewhere is not covered. And when a directory above the review's
//     working directory is a git repository (an operator-owned one, for
//     example a workdir inside a checkout), the CLI runs git there and puts
//     the repository's recent log, user.name and remote URL into its
//     system prompt, next to the pull request; it turns off fsmonitor and
//     hooks for those git calls, so they run no repository code, but the
//     text reaches the model. Keep the workdir outside any repository.
//     The CLI also reads /home/claude/.claude/remote/.api_key and
//     .session_ingress_token whatever HOME is; a key planted there makes it
//     send that key instead of the login token (the token does not leak,
//     but whoever planted it chooses the account the review runs as). A
//     CLI review while a credential is held is therefore refused, at
//     config load and at review time, when any existing component of those
//     paths is a link,
//     is owned by anyone but this user or root, or is writable by its group
//     or others (a directory on the way only if not sticky, and not at all
//     where the next component is missing, since another user could then
//     create it).
//   - The HTTP grant path must not be configured yet, and grant_env is
//     refused unless unsafe_grant_before_kernel_fix is also true, so the
//     warning below cannot be missed. A reviewer sending a
//     grant must name exactly the model "local" and the endpoint path
//     exactly /v1/chat/completions, refused at config load and again at
//     review time: every other model name reaches kernel routes that can
//     run a tool-enabled agent CLI (a claude-oauth alias falls back to a
//     claude-code CLI provider run with its permission checks skipped,
//     codex, pi and claude-code name such providers, and the
//     Anthropic-style messages route takes "claude"). The kernel resolves
//     "local" to the node's on-device provider, which must be an inference
//     server, not a CLI-type provider. Even then a grant reviewer is not
//     safe: the kernel can still run its own MCP tools that a model's
//     output names (server-side execution of internal tools on the chat
//     route), so a prompt injection in the diff could drive them, and with
//     its default configuration it adds operator memory to the prompt next
//     to the pull request's text, so the reviewer is not fully blind. And
//     the kernel's router does not stop at "local": when no provider
//     "local" is registered, or it is unavailable, the router falls over
//     to its fallback chain and then to every remaining provider,
//     including the claude-code CLI provider, so a grant reviewer naming
//     "local" can still end up running a tool-enabled agent CLI. A
//     separate kernel change is needed before a grant reviewer is safe: it
//     must stop the kernel's own tool execution on this route, stop memory
//     injection into the prompt, and stop the router falling back to any
//     other provider when "local" is unregistered or unavailable (the
//     request must fail instead). Until it is live, leave grant_env (and
//     unsafe_grant_before_kernel_fix) unset. The grant must never be a
//     node-root one. Requests carrying a grant dial loopback addresses
//     only, after name resolution, use no proxy, and cannot be given a
//     caller's own HTTP client. Records stay local.
//   - Every config file, credential option or not (each names a command
//     the runner runs as the operator), must not be a symbolic link and
//     must be a regular file; on unix it must also be owned by this user
//     and writable by no one else, its directory must not be writable by
//     its group or by others (sticky or not), no directory above it may be
//     writable by its group or by others unless sticky, and its directory
//     and every directory above it must be owned by this user or root.
//     Off unix only the link and regular-file checks run: a Windows
//     operator must keep the file's and its folders' ACLs to their own
//     account.
//   - No env_allow may name a reviewer's grant variable or any name
//     containing GRANT, and a CLI reviewer refuses at review time any
//     env_allow name that is a guarded credential and any variable it would
//     pass whose value contains a guarded credential's value (in any form
//     the output guard decodes).
//   - Config names credential variables, never their values. A reviewer's
//     output, error text and verdict are checked for the exact value of
//     every configured credential (the kernel grant, and the login token
//     whenever the runner's environment holds it, configured or not), as it
//     is and as %q and JSON would escape it, and in text that holds it
//     percent-encoded (as a URL or a redirect's Location in an error
//     would: hex in either case, up to three times encoded, "+" for a
//     space) or with its ASCII characters as JSON \u00XX escapes (hex in
//     either case, one layer, outside or inside the percent-encoding),
//     before anything leaves the reviewer; a match refuses the review with
//     an error naming only the variable, so neither value reaches a
//     record, a step report or an error in those forms. Other encodings
//     (base64, a \u escape of a non-ASCII character, or a value the
//     reviewer alters or breaks up) are not caught.
//   - It reads the workflow declaration and .github/workflows/ci.yml at the
//     pull request's base commit through the contents API, never from a
//     local checkout, and reviews only a pull request that targets the
//     repository's default branch from a base commit on that branch
//     (otherwise the author chose those rules). Every ci.yml job must have
//     succeeded as a job of the ci.yml pull_request run on the head that
//     GitHub ties to this pull request against the default branch, judged
//     from that run's job list (each job at its latest attempt) and matched
//     to its own check run by id; a required failure is never excused by a
//     red base. GitHub ties a fork's runs to no pull request, so a pull
//     request from a fork never passes gates. A ci.yml job that plainly
//     never runs on pull_request is refused when ci.yml is read.
//   - The live gate's own checks (cog-review, review-agent, mechanical) are
//     left out only when they come from a pr-review.yml run's check suite
//     (or, for the API-written cog-review check, from no other workflow
//     run's suite); a same-named check from anything else is judged.
//   - A change under .github/, scripts/ci/ or .cog/workflows/ (the
//     declaration that decides how later pull requests are judged) is a
//     blocking mechanical finding. Changed paths come from the pull request files API (old and
//     new path of a rename), whose count must match the pull request's,
//     and from the diff headers; a quoted or unreadable header counts as
//     such a change. Other files CI runs that the pull request controls
//     (the Makefile, other scripts, the linter config) are the blind
//     reviewers' to judge.
//   - The prompt frames the goal and the diff with markers carrying a fresh
//     random nonce per run; input containing the nonce, a diff or file
//     list GitHub may have cut (count mismatch, or at the compare file
//     limit) and a diff over the size cap are never reviewed.
//   - Each record and the comparison name the pull request, the base commit
//     and the base branch they were judged against.
//
// The GitHub token is never put in a reviewer's environment, but on Linux a
// process of the same user can read the runner's own environment through
// /proc/<pid>/environ, so a CLI reviewer with tools on could read it. CLI
// reviewers must therefore run with tools off, and the token should be
// read-only (or left unset for a public repository).
//
// The same holds, more sharply, for a CLI reviewer given
// claude_oauth_token_from_env: the login token is then in the command's own
// environment, not only the runner's. The model behind the command never
// sees its environment unless a tool reads it (an environment variable is
// not part of the prompt), so with tools off the token stays with the CLI
// that uses it to log in. With a shell or file tool on, the model could
// print it, and any process of the same user can still read it through
// /proc/<pid>/environ of the runner or of the command whatever the tools
// say. Such a reviewer must run with tools off; the tool canary and the
// output guard catch a leak only after the fact and only in what the
// command prints, not in what it sends over the network.
//
// Because the login token sits in the runner's own environment, which any
// program a CLI reviewer starts as the operator can read (os.Unsetenv does
// not clear /proc/<pid>/environ), every CLI reviewer is held to the token
// reviewer's checks while the runner's environment holds the token or a
// grant, whether or not that reviewer is given it, at config load and at
// review time: the argv allowlist (tools off,
// --restricted), the checked program and the filtered child PATH, the files
// at fixed paths (managed settings among them), a required private workdir
// with no link in its path and no directory above it others can write, and
// the review folder's checks before each run. The token counts as held
// when any CLAUDE_CODE_OAUTH_TOKEN entry of the runner's environment, as it
// is now or (on Linux, from /proc/self/environ) as it was started, is not
// blank: Go keeps only the first entry of a name set twice, so an empty
// first entry could hide a real token from os.Getenv, and a token set
// twice with different values is refused. On Linux, when
// /proc/self/environ cannot be read, the token counts as held and every
// CLI reviewer is refused, since a hidden entry cannot be ruled out. Off
// Linux a later duplicate entry cannot be seen at all (Go has already
// cleared it, and the start-up environment is read back only by
// platform-specific calls this package does not make, though another
// process of the user can make them), so set the variable once. A grant
// counts as held when any variable whose name contains GRANT, in any
// case, is not blank, configured or not (every grant_env must contain
// GRANT, so a CLIReviewer built without the grant's name is held to the
// same checks; an unrelated GRANT variable only makes them stricter). A
// reviewer that fails them is refused, naming it. Its home and env_allow
// stay allowed, since it is not given the token, except that its home may
// have no link in its path and its env_allow may name nothing that changes
// what runs, what loads or where requests go (LD_*, DYLD_*, GCONV_PATH,
// LOCPATH, GIT_*, BASH_ENV, ENV, SHELL, ZDOTDIR, EDITOR, VISUAL, PAGER,
// GIT_PAGER, TERMINFO, TERMINFO_DIRS, NODE_OPTIONS, NODE_PATH, BUN_*,
// npm_config_*, PYTHON*, PERL5*, PERLLIB, RUBYOPT, RUBYLIB, ANTHROPIC_*,
// CLAUDE_*, HTTP_PROXY, HTTPS_PROXY, ALL_PROXY, NO_PROXY, SSL_CERT_*,
// OPENSSL_*, NODE_EXTRA_CA_CERTS, NODE_TLS_REJECT_UNAUTHORIZED,
// HOSTALIASES, RES_OPTIONS, LOCALDOMAIN, PATH, HOME, XDG_* and TMPDIR, all
// in any case). That is a denylist: a variable it does not name passes,
// so keep env_allow to names known to be inert while a credential is held.
// The child's PATH keeps only directories that no other user can write and
// that hold no file another user owns or can write (links resolved). The
// command given the token gets no proxy or CA variables (env_allow is
// refused with it), so behind a proxy it cannot reach the API.
//
// The CLI reviewer is not a sandbox. It gets an allowlisted environment
// (PATH, locale and terminal settings and the config's env_allow names,
// which a best-effort denylist screens for credential-looking names and
// pointers at the operator's config), a fresh working directory, HOME and
// TMPDIR (and XDG base directories) per review (or a dedicated, checked
// login profile as HOME), and
// its own process group (unix) or Job Object (Windows), killed when the
// review ends. That keeps the operator's own CLI config, memory and session
// transcripts out of its view only if the command does not go and read
// them: the command still runs as the operator's user, with the operator's
// files and network, and on macOS it may still reach the login Keychain.
// The group kill does not reach a descendant that calls setsid, and on
// Linux Pdeathsig kills only the direct child if the runner dies. So the
// command must run with its tools disabled. The runner cannot enforce that;
// before each review it runs a tool canary (a request to read a random
// token from a file in the working directory, with an @ mention of a second
// file outside it) and refuses the review if either token comes back,
// which catches a command that will use a file tool when asked, or that
// attaches a mentioned file from outside its working directory, and
// nothing more. This is weaker than the live gate's
// pr-review.yml, which runs on a throwaway CI machine with a tool deny-list
// and proves the deny-list with its own canary. Prefer the HTTP reviewer,
// which has no tools.
//
// Each blind reviewer sees only the diff and the pull request's stated goal
// (title and body), through BlindInput. It never sees the author's
// reasoning, commit messages, other reviews, check output, or the other
// reviewer's verdict. Model names, commands and endpoints come from
// node-local configuration (Config), never from this repository.
//
// What the kernel guarantees a grant reviewer. A kernel grant whose only
// scope is "inference" (an inference-only grant) is served as pure
// inference (internal/engine/serve_pure_inference.go), provided the
// kernel's grant gate is on (with it off no grant is verified, so none of
// this applies) and the grant is not listed in the kernel's seat_grant_ids.
// On POST /v1/chat/completions, and on the other model routes: the kernel
// runs none of its own MCP or internal tools that the model's output names,
// and offers the model no tool definition; it puts no memory, nucleus card
// or other assembled context into the prompt, so the provider sees the
// reviewer's messages as sent; the model must be exactly "local", every
// other model name is refused (403), and "local" resolves only to the
// node's on-device inference provider (a model server on a loopback
// endpoint). When none is registered, it is unavailable, or what stands
// behind "local" is a CLI-type provider (claude-code, codex, pi) or a
// remote one such as claude-oauth, the request fails (403 or 503, error
// type inference_only_grant) and no other provider is tried. The grant is
// refused on every other kernel route. A grant with any wider scope, or
// node-root, gets none of this, so mint a reviewer's grant with exactly
// ["inference"]. These are the three conditions the grant warning names;
// grant_env still needs unsafe_grant_before_kernel_fix until a kernel with
// them is live on the node, and dropping that flag is a later change.
//
// Only this package may import internal/reviewshadow, and only
// cmd/cog-review-shadow may import this package
// (reviewshadow.TestNothingImportsReviewShadow enforces both).
package runner
