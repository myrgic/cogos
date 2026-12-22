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
//   - It holds no paid API key. The CLI reviewer runs a configured command
//     with an allowlisted environment (PATH, HOME, locale settings and the
//     config's env_allow names, never a token or key), in a fresh temporary
//     directory of its own and its own process group, so it relies on
//     whatever login that command keeps on disk; the HTTP reviewer sends no
//     Authorization header and follows no redirect.
//   - The prompt frames the goal and the diff with markers carrying a fresh
//     random nonce per run; input containing the nonce, a diff GitHub may
//     have cut (file count mismatch, or at the compare file limit) and a
//     diff over the size cap are never reviewed.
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
