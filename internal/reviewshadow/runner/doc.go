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
//   - It writes only under <root>/.cog/reviews-shadow, through
//     reviewshadow.WriteShadow and reviewshadow.WriteComparison.
//   - It never reads or touches .github/workflows/pr-review.yml, branch
//     protection or any merge path.
//   - It holds no paid API key. The HTTP reviewer sends no Authorization
//     header and follows no redirect. The CLI reviewer runs a configured
//     command and relies on whatever login that command already has.
//   - It reads the workflow declaration and .github/workflows/ci.yml at the
//     pull request's base commit through the contents API, never from a
//     local checkout, and requires every ci.yml job to succeed in the
//     ci.yml pull_request run on the head; it never counts the live gate's
//     own checks (cog-review, review-agent, mechanical), and a change under
//     .github/workflows/ is a blocking mechanical finding.
//   - The prompt frames the goal and the diff with markers carrying a fresh
//     random nonce per run; input containing the nonce, a diff GitHub may
//     have cut (file count mismatch, or at the compare file limit) and a
//     diff over the size cap are never reviewed.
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
