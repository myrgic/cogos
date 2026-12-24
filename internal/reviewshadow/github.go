package reviewshadow

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"
)

// The live gate's names, as .github/workflows/pr-review.yml publishes them.
// Its publish step authenticates with GITHUB_TOKEN, so the review's author is
// github-actions[bot] and the check run's app is github-actions.
const (
	CogReviewCheck  = "cog-review"
	CogReviewAuthor = "github-actions[bot]"
	CogReviewApp    = "github-actions"
	cogReviewMarker = "<!-- cog-review:v1"
)

// PairWindow bounds how long after a review its check run may complete and
// still count as the same gate run. pr-review.yml's publish step submits the
// review first and creates the already-completed cog-review check run in the
// next API call, so in one run the review's submitted_at is at or before the
// check's completed_at, seconds apart. The window leaves room for a slow API
// call, and no more. The lower bound is strict on purpose: a check that
// completed before its review is not paired, clock skew or not, and the
// shadow data will show whether skew ever denies a real approval.
const PairWindow = 5 * time.Minute

// CheckRun is the part of a GitHub check run this reader uses, in the shape
// GET /repos/{owner}/{repo}/commits/{sha}/check-runs returns.
type CheckRun struct {
	Name        string    `json:"name"`
	HeadSHA     string    `json:"head_sha"`
	Status      string    `json:"status"`
	Conclusion  string    `json:"conclusion"`
	CompletedAt time.Time `json:"completed_at"`
	App         struct {
		Slug string `json:"slug"`
	} `json:"app"`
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
//
// The caller must paginate: GitHub returns check runs and reviews a page at a
// time, and a newer verdict can sit on a page the caller never fetched. The
// caller sets CheckRunsComplete and ReviewsComplete only once it has read
// every page of that list. FromGitHub cannot tell a short list from a cut one,
// so it reads anything not marked complete as unreviewed.
type GitHubInput struct {
	Head      string
	CheckRuns []CheckRun
	Reviews   []Review
	// CheckRunsComplete says CheckRuns holds every check run on Head.
	CheckRunsComplete bool
	// ReviewsComplete says Reviews holds every review on the pull request.
	ReviewsComplete bool
	// Model is the effective reviewer model of the gate run: the value of
	// vars.COG_REVIEW_MODEL, or the gate's default claude-sonnet-5-5 when
	// that variable is unset (pr-review.yml's COG_REVIEW_MODEL line). The
	// gate's own output does not name it, so the caller supplies it.
	Model string
	// AuthorFamily is the model family that wrote the change, if known.
	AuthorFamily string
}

// FromGitHub reads the live cog-review gate's verdict on exactly in.Head.
//
// It trusts only what pr-review.yml says is unforgeable: the cog-review check
// run that the github-actions app posted on that head, and reviews by
// github-actions[bot] pinned to that head. The latest such review and the
// latest such check must come from the same gate run: the review submitted
// at or before the check completed, within PairWindow, with the review's
// marker naming the same verdict and head. The pairing can only take a
// verdict away, never give one. The marker's findings are evidence only.
// Anything inconsistent, missing or incomplete reads as COMMENT with
// provenance unreviewed, never as APPROVE.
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
		At:             time.Unix(0, 0).UTC(),
		AuthorFamily:   in.AuthorFamily,
		ReviewerFamily: family(in.Model),
	}
	if !in.CheckRunsComplete || !in.ReviewsComplete {
		// A page the caller never read may hold a newer verdict.
		return rec.Normalize()
	}

	check, ok := latestCheck(in.CheckRuns, head)
	if !ok {
		return rec.Normalize()
	}
	if !check.CompletedAt.IsZero() {
		rec.At = check.CompletedAt.UTC()
	}
	review, hasReview := latestReview(in.Reviews, head)
	// A review that is not from the same run as the check says nothing
	// about the check's verdict; drop it, which can only deny.
	hasReview = hasReview && sameRun(review, check, head)
	if hasReview {
		rec.Evidence = markerFindings(review.Body)
		// Freshness runs from the older of the two times.
		if review.SubmittedAt.Before(check.CompletedAt) {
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

// sameRun reports whether review and check were published by one run of
// pr-review.yml's publish step: the review first, the check after it within
// PairWindow, and the review's marker naming the verdict its state stands
// for, on head.
func sameRun(r Review, c CheckRun, head string) bool {
	if r.SubmittedAt.IsZero() || c.CompletedAt.IsZero() {
		return false
	}
	gap := c.CompletedAt.Sub(r.SubmittedAt)
	if gap < 0 || gap > PairWindow {
		return false
	}
	verdict, markerHead, ok := markerVerdict(r.Body)
	if !ok || NormalizeHead(markerHead) != head {
		return false
	}
	want := map[string]string{"APPROVED": "approve", "CHANGES_REQUESTED": "request_changes", "COMMENTED": "comment"}[r.State]
	return want != "" && verdict == want
}

// latestCheck picks the newest completed cog-review check run the
// github-actions app posted on head. Input order means nothing (GitHub lists
// check runs newest first), so a tie at the newest time is settled only if
// every tied check has the same conclusion; otherwise there is no latest
// check and the reader denies.
func latestCheck(runs []CheckRun, head string) (CheckRun, bool) {
	var tied []CheckRun
	for _, c := range runs {
		if c.Name != CogReviewCheck || c.App.Slug != CogReviewApp || NormalizeHead(c.HeadSHA) != head || c.Status != "completed" {
			continue
		}
		switch {
		case len(tied) == 0 || c.CompletedAt.After(tied[0].CompletedAt):
			tied = []CheckRun{c}
		case c.CompletedAt.Equal(tied[0].CompletedAt):
			tied = append(tied, c)
		}
	}
	if len(tied) == 0 {
		return CheckRun{}, false
	}
	for _, c := range tied[1:] {
		if c.Conclusion != tied[0].Conclusion {
			return CheckRun{}, false
		}
	}
	return tied[0], true
}

// latestReview picks the newest github-actions[bot] review pinned to head,
// whatever its state. A DISMISSED (or any other) state is kept, not skipped:
// dismissing the newest approval must not let an older one stand in for it,
// and sameRun pairs no such state with a check. A tie at the newest time is
// settled only if every tied review has the same state and the same marker
// verdict and head; otherwise there is no latest review and the reader denies.
func latestReview(reviews []Review, head string) (Review, bool) {
	var tied []Review
	for _, r := range reviews {
		if r.User.Login != CogReviewAuthor || NormalizeHead(r.CommitID) != head {
			continue
		}
		switch {
		case len(tied) == 0 || r.SubmittedAt.After(tied[0].SubmittedAt):
			tied = []Review{r}
		case r.SubmittedAt.Equal(tied[0].SubmittedAt):
			tied = append(tied, r)
		}
	}
	if len(tied) == 0 {
		return Review{}, false
	}
	v0, h0, ok0 := markerVerdict(tied[0].Body)
	for _, r := range tied[1:] {
		v, h, ok := markerVerdict(r.Body)
		if r.State != tied[0].State || v != v0 || ok != ok0 || NormalizeHead(h) != NormalizeHead(h0) {
			return Review{}, false
		}
	}
	return tied[0], true
}

// markerJSON returns the JSON inside the cog-review marker at the end of a
// review body.
func markerJSON(body string) ([]byte, bool) {
	i := strings.LastIndex(body, cogReviewMarker)
	if i < 0 {
		return nil, false
	}
	rest := strings.TrimSpace(body[i+len(cogReviewMarker):])
	j := strings.LastIndex(rest, "-->")
	if j < 0 {
		return nil, false
	}
	return []byte(strings.TrimSpace(rest[:j])), true
}

// markerVerdict reads the verdict and head_sha from the cog-review marker.
func markerVerdict(body string) (verdict, head string, ok bool) {
	raw, ok := markerJSON(body)
	if !ok {
		return "", "", false
	}
	var m struct {
		Verdict string `json:"verdict"`
		HeadSHA string `json:"head_sha"`
	}
	if json.Unmarshal(raw, &m) != nil || m.Verdict == "" {
		return "", "", false
	}
	return m.Verdict, m.HeadSHA, true
}

// markerFindings reads the findings from the cog-review marker at the end of
// a review body. A missing or malformed marker gives no findings.
func markerFindings(body string) []Finding {
	raw, ok := markerJSON(body)
	if !ok {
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
	if json.Unmarshal(raw, &m) != nil {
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

// Family names the model family of a model id, as records carry it in
// AuthorFamily and ReviewerFamily. PROTOTYPE.
func Family(model string) string { return family(model) }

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
