# PROTOTYPE, shadow only. Approved by the operator on Dec 8, 2026 as a prototype.
#
# One blind review that any runner can execute: the CogOS kernel on the operator node
# first, GitHub Actions second. While status is "prototype" it gates nothing:
# it delivers only to the local shadow store, posts no check run and no review
# to GitHub, and is not a required check. internal/reviewshadow reads this file
# and refuses it unless status is "prototype" and delivery is local only.

workflow "blind-review" {
  version = 1
  status  = "prototype"
  on      = ["pr.opened", "pr.updated", "worker.branch_done"]

  input "head" {
    type = "commit"
  }
  input "base" {
    type = "commit"
  }

  runs_on {
    prefer  = ["kernel", "github-actions"]
    require = ["git", "reviewer:sonnet|local"]
  }

  step "mechanical" {
    uses = "review/mechanical"
  }
  step "gates" {
    uses     = "review/gates"
    baseline = true
  }
  step "blind_a" {
    uses     = "review/ai"
    reviewer = "sonnet|local"
  }
  step "blind_b" {
    uses     = "review/ai"
    reviewer = "sonnet|local"
  }
  step "combine" {
    uses  = "review/combine"
    needs = ["mechanical", "gates", "blind_a", "blind_b"]
  }
  step "escalate" {
    uses     = "review/escalate"
    needs    = ["combine"]
    when     = "combine.flagged"
    reviewer = "opus"
  }

  output "verdict" {
    schema = "cog.review.verdict/v1"
  }

  # Shadow delivery only. GitHub delivery is added when the prototype graduates.
  deliver "local" {
    path = ".cog/reviews-shadow"
  }
}
