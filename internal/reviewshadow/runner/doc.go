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
//     with every *_API_KEY and GitHub token variable removed from its
//     environment, so it relies on whatever login that command already has;
//     the HTTP reviewer sends no Authorization header.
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
