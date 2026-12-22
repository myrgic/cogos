package reviewshadow

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// The live gate's names, as .github/workflows/pr-review.yml publishes them.
const (
	CogReviewCheck  = "cog-review"
	CogReviewAuthor = "github-actions[bot]"
	cogReviewMarker = "<!-- cog-review:v1"
)

// CheckRun is the part of a GitHub check run this reader uses, in the shape
// GET /repos/{owner}/{repo}/commits/{sha}/check-runs returns.
type CheckRun struct {
	Name        string    `json:"name"`
	HeadSHA     string    `json:"head_sha"`
	Status      string    `json:"status"`
	Conclusion  string    `json:"conclusion"`
	CompletedAt time.Time `json:"completed_at"`
}

// Review is the part of a GitHub pull request review this reader uses, in
// the shape GET /repos/{owner}/{repo}/pulls/{n}/reviews returns.
type Review struct {
	User        struct{ Login string } `json:"user"`
	State       string                 `json:"state"`
	CommitID    string                 `json:"commit_id"`
	Body        string                 `json:"body"`
	SubmittedAt time.Time              `json:"submitted_at"`
}

// GitHubInput is everything FromGitHub needs about one head.
type GitHubInput struct {
	Head      string
	CheckRuns []CheckRun
	Reviews   []Review
	// Model is the reviewer model the gate is configured with
	// (vars.COG_REVIEW_MODEL). The gate's own output does not name it.
	Model string
	// AuthorFamily is the model family that wrote the change, if known.
	AuthorFamily string
}

// FromGitHub reads the live cog-review gate's verdict on exactly in.Head.
//
// It trusts only what pr-review.yml says is unforgeable: the cog-review check
// run on that head, and reviews by github-actions[bot] pinned to that head.
// The marker JSON in a review body is display data and is used for evidence
// only, never for the verdict. Anything inconsistent or missing reads as
// COMMENT with provenance unreviewed, never as APPROVE.
func FromGitHub(in GitHubInput) Record {
	head := NormalizeHead(in.Head)
	rec := Record{
		Schema:         Schema,
		Status:         Status,
		Workflow:       Workflow,
		Source:         SourceGitHub,
		Runner:         "github-actions",
		Head:           head,
		Verdict:        Comment,
		Evidence:       []Finding{},
		Harness:        "github-actions/cog-review",
		Scope:          "pr",
		Provenance:     Unreviewed,
		AuthorFamily:   in.AuthorFamily,
		ReviewerFamily: family(in.Model),
	}

	check, ok := latestCheck(in.CheckRuns, head)
	if !ok {
		rec.At = time.Unix(0, 0).UTC()
		return rec
	}
	rec.At = check.CompletedAt.UTC()
	if rec.At.IsZero() {
		rec.At = time.Unix(0, 0).UTC()
	}
	review, hasReview := latestReview(in.Reviews, head)
	if hasReview {
		rec.Evidence = markerFindings(review.Body)
		if review.SubmittedAt.After(rec.At) {
			rec.At = review.SubmittedAt.UTC()
		}
	}

	model := strings.TrimSpace(in.Model)
	switch {
	case check.Conclusion == "success" && hasReview && review.State == "APPROVED" && model != "":
		rec.Verdict, rec.Provenance, rec.Model = Approve, FromReviewer, model
	case check.Conclusion == "failure" && hasReview && review.State == "CHANGES_REQUESTED" && model != "":
		rec.Verdict, rec.Provenance, rec.Model = RequestChanges, FromReviewer, model
	case check.Conclusion == "failure" && hasReview && review.State == "COMMENTED" && model != "":
		rec.Verdict, rec.Provenance, rec.Model = Comment, FromReviewer, model
	case check.Conclusion == "failure" && !hasReview:
		// An infra error: the gate blocks, but nobody judged the code.
		rec.Verdict, rec.Provenance = Comment, Unreviewed
	default:
		// Any other pairing (success without an approving review, a review
		// that disagrees with the check, an unnamed model) proves nothing.
		rec.Verdict, rec.Provenance = Comment, Unreviewed
	}
	if model != "" && rec.Provenance == FromReviewer {
		rec.Reviewers = []string{model}
	}
	return rec.Normalize()
}

func latestCheck(runs []CheckRun, head string) (CheckRun, bool) {
	var best CheckRun
	found := false
	for _, c := range runs {
		if c.Name != CogReviewCheck || NormalizeHead(c.HeadSHA) != head || c.Status != "completed" {
			continue
		}
		if !found || c.CompletedAt.After(best.CompletedAt) {
			best, found = c, true
		}
	}
	return best, found
}

func latestReview(reviews []Review, head string) (Review, bool) {
	var best Review
	found := false
	for _, r := range reviews {
		if r.User.Login != CogReviewAuthor || NormalizeHead(r.CommitID) != head {
			continue
		}
		switch r.State {
		case "APPROVED", "CHANGES_REQUESTED", "COMMENTED":
		default:
			continue
		}
		if !found || r.SubmittedAt.After(best.SubmittedAt) {
			best, found = r, true
		}
	}
	return best, found
}

// markerFindings reads the findings from the cog-review marker at the end of
// a review body. A missing or malformed marker gives no findings.
func markerFindings(body string) []Finding {
	i := strings.LastIndex(body, cogReviewMarker)
	if i < 0 {
		return []Finding{}
	}
	rest := strings.TrimSpace(body[i+len(cogReviewMarker):])
	j := strings.LastIndex(rest, "-->")
	if j < 0 {
		return []Finding{}
	}
	var m struct {
		Findings []struct {
			File     any    `json:"file"`
			Line     any    `json:"line"`
			Issue    string `json:"issue"`
			Scenario string `json:"scenario"`
		} `json:"findings"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(rest[:j])), &m) != nil {
		return []Finding{}
	}
	out := make([]Finding, 0, len(m.Findings))
	for _, f := range m.Findings {
		out = append(out, Finding{File: str(f.File), Line: str(f.Line), Issue: f.Issue, Scenario: f.Scenario})
	}
	return out
}

func str(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	}
	return ""
}

// family names the model family of a model id: claude-sonnet-5-5 is
// "claude", a node-local model id like local-7b is "local". An empty id has no family.
func family(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return ""
	}
	if k := strings.IndexAny(m, "-/:"); k > 0 {
		return m[:k]
	}
	return m
}
