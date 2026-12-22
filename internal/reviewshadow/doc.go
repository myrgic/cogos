// Package reviewshadow is a PROTOTYPE, shadow only: one verdict record for the
// blind-review workflow (.cog/workflows/blind-review.hcl), readers for the
// local kernel reviewer and for the live cog-review gate, and a comparison of
// the two on the same head.
//
// It gates nothing. No live code path imports it: its only importer is its
// PROTOTYPE runner, internal/reviewshadow/runner, whose only importer is the
// stand-alone cmd/cog-review-shadow tool (TestNothingImportsReviewShadow
// enforces both). It writes only to .cog/reviews-shadow/, and it never posts
// to GitHub. The live merge gate stays .github/workflows/pr-review.yml.
//
// Approved by the operator on Dec 8, 2026 as a prototype. It carries the design from
// the stage-python prototype (merged there as #60) into cogos, with the fixes
// that prototype's last review left open:
//
//   - Passes checks schema, status and source for every record, not only for
//     local ones.
//   - An escalated APPROVE is not an approval: Normalize turns it into COMMENT.
//   - Every reader fails closed: anything it cannot prove becomes COMMENT with
//     provenance "unreviewed", never APPROVE.
//
// Author and reviewer model families are recorded on each record so the shadow
// data can show whether same-family review differs; they do not gate.
package reviewshadow
