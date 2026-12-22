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
//     (work, home and tmp directories and a tool canary file) under its
//     Workdir or the system temp folder, removed afterwards, and the
//     command itself writes whatever it writes into a configured Home.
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
//     together with a configured home, and env_allow still refuses it).
//     With that option the command's argv must visibly turn the Claude
//     Code CLI's tools off (--tools followed by an empty argument "", and
//     --strict-mcp-config, with none of --mcp-config, --allowedTools,
//     --allowed-tools, --dangerously-skip-permissions, --permission-mode or
//     --add-dir), refused at config load otherwise. That is a check of the
//     flags written in the config, not a sandbox.
//   - The HTTP grant path must not be configured yet. A reviewer sending a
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
//     to the pull request's text, so the reviewer is not fully blind. A
//     separate kernel change is needed before a grant reviewer is safe;
//     until it is live, leave grant_env unset. The grant must never be a
//     node-root one. Requests carrying a grant dial loopback addresses
//     only, after name resolution, use no proxy, and cannot be given a
//     caller's own HTTP client. Records stay local.
//   - A config file with a credential option (claude_oauth_token_from_env
//     or grant_env) must be owned by this user and writable by no one else
//     (unix; Windows is not checked).
//   - No env_allow may name a reviewer's grant variable or any name
//     containing GRANT, and a CLI reviewer refuses at review time any
//     env_allow name that is a guarded credential and any variable it would
//     pass whose value is a guarded credential's value.
//   - Config names credential variables, never their values. A reviewer's
//     output, error text and verdict are checked for the exact value of
//     every configured credential (the kernel grant, and the login token
//     whenever the runner's environment holds it, configured or not), as it
//     is and as %q and JSON would escape it, before anything leaves the
//     reviewer; a match refuses the review with an error naming only the
//     variable, so neither value reaches a record, a step report or an
//     error in those forms. Other encodings (base64, or a value the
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
// The CLI reviewer is not a sandbox. It gets an allowlisted environment
// (PATH, locale and terminal settings and the config's env_allow names,
// which a best-effort denylist screens for credential-looking names and
// pointers at the operator's config), a fresh working directory, HOME and
// TMPDIR per review (or a dedicated, checked login profile as HOME), and
// its own process group (unix) or Job Object (Windows), killed when the
// review ends. That keeps the operator's own CLI config, memory and session
// transcripts out of its view only if the command does not go and read
// them: the command still runs as the operator's user, with the operator's
// files and network, and on macOS it may still reach the login Keychain.
// The group kill does not reach a descendant that calls setsid, and on
// Linux Pdeathsig kills only the direct child if the runner dies. So the
// command must run with its tools disabled. The runner cannot enforce that;
// before each review it runs a tool canary (a request to read a random
// token from a file in the working directory) and refuses the review if
// the token comes back, which catches a command that will use a file tool
// when asked and nothing more. This is weaker than the live gate's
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
// Only this package may import internal/reviewshadow, and only
// cmd/cog-review-shadow may import this package
// (reviewshadow.TestNothingImportsReviewShadow enforces both).
package runner
