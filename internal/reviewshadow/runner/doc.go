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
//     header and follows no redirect. The CLI reviewer runs a configured
//     command and relies on whatever login that command already has.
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
