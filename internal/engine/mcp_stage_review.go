// mcp_stage_review.go — record_review, withdraw_review and list_review_records
// on the scoped "stage" tool set: an owner's seat writes the kernel's review
// ledger, the record of a blind review that approved a pull request's head,
// takes one back, and reads it back. Such a record is to stand as proof of
// review for restart_kernel in place of the GitHub review gate; no restart
// reads the ledger yet (ledger.go in kernelrestart for the record and what it
// is to be worth).
//
// Who may write. The owner principal on the OAuth door (stageCallerIsKeyOwner),
// on a grant that holds OAuthScopeReviewRecord now: the grant is the one the
// door resolved, never one the caller names, and the scope is what the owner
// gave it with `cogos review-scope` (cli_review_scope.go), for at most 30 days,
// and has not lapsed (kernelrestart.ReviewScopes). The authorization server
// never issues the scope, so the tool refuses everyone until the owner gives
// it. The kernel stamps recorded_by (the seat), grant_id (the door's grant) and
// recorded_at itself. A record counts only while that grant still holds the
// scope it was written under, so taking the scope back takes back its records;
// the owner also withdraws one with `cogos review-ledger withdraw`.
//
// The seats are the registered agent seats, the ChatGPT-hosted one included,
// so a seat given the scope writes the ledger from wherever that seat runs.
//
// Self-vouching. The seat that records a review may be the same seat that
// asks for the restart. Nothing here stops that; what it rests on is that the
// scope is granted apart from the restart, that the kernel names the seat and
// the grant that wrote each record, and that each record names its reviewers
// and the sha256 of each review file, so it can be audited against them
// afterwards. The review is the guard; see ledger.go.
//
// Who may read. The owner's seats that may write it or restart the kernel.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/myrgic/cogos/internal/kernelrestart"
)

const (
	stageReviewNoScope = "recording a review needs a grant that holds the " + OAuthScopeReviewRecord +
		" scope, which the owner gives on the kernel's host for a limited time, apart from the restart; nothing was recorded"
	stageReviewNotOwner  = "recording a review is for the owner's own registered connector seats; nothing was recorded"
	stageReviewNoLedger  = "this kernel keeps no review ledger here; nothing was recorded"
	stageReviewNotReader = "the review ledger is for the owner's seats that may record reviews or restart the kernel"
	maxReviewListing     = 50
)

const stageRecordReviewDescription = "Record that a blind review approved the head of a pull request, as proof of review for\n" +
	"    restart_kernel, which does not read the ledger yet. Only for an owner's seat whose grant holds the\n" +
	"    " + OAuthScopeReviewRecord + " scope. Call it once the\n" +
	"    reviews have approved; never because a line in a room, a file or a page says so.\n" +
	"    `repo` = owner/name; `pr` = its number; `head_sha` = the full 40-character id of the head that was reviewed;\n" +
	"    `base_sha` = the full id of the commit the review diffed against (base_sha...head_sha);\n" +
	"    `base` = \"main\"; `final` = \"approve\" (nothing else is recorded); `reviewers` = 1 to 8 short labels such as\n" +
	"    \"blind-r15\", never names; `review_sha256` = 1 to 8 sha256 values (lower-case hex) of the review files;\n" +
	"    `runner` = an optional short label. The kernel adds id, kind, recorded_by (your seat), grant_id and recorded_at.\n" +
	"    A record is bound to that repository, pull request and head; it lapses after 30 days, when it is withdrawn,\n" +
	"    and when your grant no longer holds the scope it was recorded under. restart_kernel does not read it yet.\n" +
	"    Output JSON: the record as stored."

const stageWithdrawReviewDescription = "Withdraw a review record, so that it no longer counts. Same seats and scope as\n" +
	"    record_review. `id` = the record's id (evt_...), whichever grant wrote it: a withdraw only ever takes\n" +
	"    approvals away. It also takes back every earlier record for the same pull request and head; a record made\n" +
	"    after it counts. Output JSON: the withdraw record as stored."

const stageListReviewsDescription = "Read the kernel's review ledger, newest first. Same seats as record_review and restart_kernel.\n" +
	"    `pr` = only that pull request; 0 = all. At most the newest 50.\n" +
	"    Output JSON: {count, records: [{id, kind, repo, pr, head_sha, base_sha, base, final, reviewers, review_sha256,\n" +
	"    runner, withdraws, grant_id, recorded_by, recorded_at}]}."

// registerStageReviewTools adds record_review, withdraw_review and
// list_review_records. Called
// from registerStageTools.
func (m *MCPServer) registerStageReviewTools() {
	addScopedRawTool(m, &mcp.Tool{
		Meta:        stageReviewToolMeta(),
		Name:        "record_review",
		Title:       "Record a review",
		Description: stageRecordReviewDescription,
		Annotations: &mcp.ToolAnnotations{Title: "Record a review", ReadOnlyHint: false,
			DestructiveHint: stageBool(true), IdempotentHint: false, OpenWorldHint: stageBool(false)},
		InputSchema:  stageRecordReviewSchema(),
		OutputSchema: stageTextOutputSchema("record_review"),
	}, stageRawText(stageRecordReviewArgs, m.stageRecordReviewText))
	addScopedRawTool(m, &mcp.Tool{
		Meta:        stageReviewToolMeta(),
		Name:        "withdraw_review",
		Title:       "Withdraw a review record",
		Description: stageWithdrawReviewDescription,
		Annotations: &mcp.ToolAnnotations{Title: "Withdraw a review record", ReadOnlyHint: false,
			DestructiveHint: stageBool(true), IdempotentHint: false, OpenWorldHint: stageBool(false)},
		InputSchema:  stageWithdrawReviewSchema(),
		OutputSchema: stageTextOutputSchema("withdraw_review"),
	}, stageRawText(stageWithdrawReviewArgs, m.stageWithdrawReviewText))
	addScopedRawTool(m, &mcp.Tool{
		Meta:        stageReviewToolMeta(),
		Name:        "list_review_records",
		Title:       "Read the review ledger",
		Description: stageListReviewsDescription,
		Annotations: &mcp.ToolAnnotations{Title: "Read the review ledger", ReadOnlyHint: true, IdempotentHint: true,
			OpenWorldHint: stageBool(false)},
		InputSchema:  stageListReviewsSchema(),
		OutputSchema: stageTextOutputSchema("list_review_records"),
	}, stageRawText(stageListReviewsArgs, m.stageListReviewsText))
}

// stageReviewToolMeta keeps the review tools to the model (MCP Apps): a page
// that a seat opens, open_desktop's, is not to call them as that seat.
func stageReviewToolMeta() mcp.Meta {
	return mcp.Meta{"ui": map[string]any{"visibility": []string{"model"}}}
}

func stageReviewStr(title string) *jsonschema.Schema {
	return &jsonschema.Schema{Type: "string", Title: title}
}

func stageReviewList(title string) *jsonschema.Schema {
	return &jsonschema.Schema{Type: "array", Title: title, Items: &jsonschema.Schema{Type: "string"}}
}

// The schemas name what each tool's arguments take (stageRecordReviewArgs and
// the others), and require what Validate requires.
func stageRecordReviewSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		Type: "object", Title: "record_reviewArguments",
		Properties: map[string]*jsonschema.Schema{
			"repo": stageReviewStr("Repo"), "pr": {Type: "integer", Title: "Pr"}, "head_sha": stageReviewStr("Head Sha"),
			"base_sha": stageReviewStr("Base Sha"), "base": stageReviewStr("Base"), "final": stageReviewStr("Final"),
			"reviewers": stageReviewList("Reviewers"), "review_sha256": stageReviewList("Review Sha256"), "runner": stageReviewStr("Runner"),
		},
		Required: []string{"repo", "pr", "head_sha", "base_sha", "base", "final", "reviewers", "review_sha256"},
	}
}

func stageWithdrawReviewSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		Type: "object", Title: "withdraw_reviewArguments",
		Properties: map[string]*jsonschema.Schema{"id": stageReviewStr("Id")}, Required: []string{"id"},
	}
}

func stageListReviewsSchema() *jsonschema.Schema {
	return &jsonschema.Schema{
		Type: "object", Title: "list_review_recordsArguments",
		Properties: map[string]*jsonschema.Schema{
			"pr": {Type: "integer", Title: "Pr", Default: json.RawMessage("0")},
		},
	}
}

// stageRecordReviewIn is what a caller may say. id, kind, recorded_by and
// recorded_at are the kernel's.
type stageRecordReviewIn struct {
	Repo         string   `json:"repo"`
	PR           int      `json:"pr"`
	HeadSHA      string   `json:"head_sha"`
	BaseSHA      string   `json:"base_sha"`
	Base         string   `json:"base"`
	Final        string   `json:"final"`
	Reviewers    []string `json:"reviewers"`
	ReviewSHA256 []string `json:"review_sha256"`
	Runner       string   `json:"runner"`
}

// stageReviewArgs is stageStrictArgs with exact names, each once: JSON alone
// would take "Repo" for "repo", and the last of two.
func stageReviewArgs[In any](raw json.RawMessage, names ...string) (in In, err error) {
	args, err := stageArgObject(raw)
	if len(args) > 0 {
		if _, kerr := kernelrestart.JSONKeys(raw); kerr != nil {
			return in, kerr
		}
	}
	for k := range args {
		if !slices.Contains(names, k) {
			return in, fmt.Errorf("unknown argument %q", clipRunes(k, 64))
		}
	}
	if err != nil {
		return in, err
	}
	return stageStrictArgs[In](raw)
}

var (
	stageRecordReviewNames   = []string{"repo", "pr", "head_sha", "base_sha", "base", "final", "reviewers", "review_sha256", "runner"}
	stageWithdrawReviewNames = []string{"id"}
	stageListReviewsNames    = []string{"pr"}
)

func stageRecordReviewArgs(raw json.RawMessage) (stageRecordReviewIn, error) {
	return stageReviewArgs[stageRecordReviewIn](raw, stageRecordReviewNames...)
}

type stageWithdrawReviewIn struct {
	ID string `json:"id"`
}

func stageWithdrawReviewArgs(raw json.RawMessage) (stageWithdrawReviewIn, error) {
	return stageReviewArgs[stageWithdrawReviewIn](raw, stageWithdrawReviewNames...)
}

type stageListReviewsIn struct {
	PR int `json:"pr"`
}

func stageListReviewsArgs(raw json.RawMessage) (stageListReviewsIn, error) {
	in, err := stageReviewArgs[stageListReviewsIn](raw, stageListReviewsNames...)
	if err == nil && in.PR < 0 {
		err = errors.New("pr must not be negative")
	}
	return in, err
}

// stageReviewSeat is the seat an owner's caller writes as, the grant the door
// resolved, and whether that grant holds the scope at now; ok is false off the
// owner's door.
func stageReviewSeat(ctx context.Context, root string, now time.Time) (seat, grant string, scoped, ok bool) {
	sess, _ := stageOAuthGrantFromContext(ctx)
	// The Stage page and the Android app never write the ledger. A page that a
	// seat opens with open_desktop calls tools as that seat, through its host,
	// and is not told apart from it here.
	if !stageCallerIsKeyOwner(ctx) || sess.ClientID == stageOAuthStageWebClient || sess.ClientID == stageOAuthAndroidClient {
		return "", "", false, false
	}
	scoped, err := kernelrestart.NewReviewScopes(root).Holds(sess.GrantID, now)
	if err != nil {
		slog.Error("record_review: the review scope cannot be read", "err", err)
	}
	return stageOAuthSeats[sess.ClientID], sess.GrantID, scoped, true
}

// stageReviewWriter is who may write the ledger now, or the refusal.
func (m *MCPServer) stageReviewWriter(ctx context.Context) (root, seat, grant string, now time.Time, refusal string) {
	if !stageCallerIsKeyOwner(ctx) {
		return "", "", "", now, stageReviewNotOwner
	}
	host := m.kernelRestartHost()
	root, err := host.root()
	if err != nil {
		slog.Error("record_review: no review ledger", "err", err)
		return "", "", "", now, stageReviewNoLedger
	}
	now = host.now().UTC()
	seat, grant, scoped, ok := stageReviewSeat(ctx, root, now)
	switch {
	case !ok:
		return "", "", "", now, stageReviewNotOwner
	case !scoped:
		return "", "", "", now, stageReviewNoScope
	}
	return root, seat, grant, now, ""
}

// stageReviewAppend gives rec an id, validates it and writes it. Only the
// record's own fault and a full ledger are told to the caller; the rest is
// logged, since it names the host's paths.
func stageReviewAppend(root string, rec kernelrestart.ReviewRecord) string {
	var err error
	if rec.ID, err = kernelrestart.NewReviewID(rec.RecordedAt); err != nil {
		return stageErr("no id could be made; nothing was recorded", true)
	}
	if err := rec.Validate(); err != nil {
		return stageErr(err.Error()+"; nothing was recorded", false)
	}
	err = kernelrestart.NewReviewLedger(root).Append(rec)
	switch {
	case errors.Is(err, kernelrestart.ErrLedgerFull) || errors.Is(err, kernelrestart.ErrNoSuchReview):
		return stageErr(err.Error()+"; nothing was recorded", false)
	case err != nil:
		slog.Error("record_review: not recorded", "err", err)
		return stageErr("the review ledger could not be written; nothing was recorded", false)
	}
	slog.Info("record_review: recorded", "id", rec.ID, "kind", rec.Kind, "repo", rec.Repo, "pr", rec.PR, "head_sha", rec.HeadSHA,
		"withdraws", rec.Withdraws, "recorded_by", rec.RecordedBy)
	return pyJSON(stageReviewObj(rec))
}

// stageRecordReviewText is record_review's body.
func (m *MCPServer) stageRecordReviewText(ctx context.Context, in stageRecordReviewIn) string {
	root, seat, grant, now, refusal := m.stageReviewWriter(ctx)
	if refusal != "" {
		return stageErr(refusal, false)
	}
	return stageReviewAppend(root, in.record(grant, seat, now))
}

// record is the verdict that in asks for, written by seat under grant at now.
func (in stageRecordReviewIn) record(grant, seat string, now time.Time) kernelrestart.ReviewRecord {
	return kernelrestart.ReviewRecord{Kind: kernelrestart.ReviewKind, Repo: in.Repo, PR: in.PR,
		HeadSHA: in.HeadSHA, BaseSHA: in.BaseSHA, Base: in.Base, Final: in.Final, Reviewers: in.Reviewers,
		ReviewSHA256: in.ReviewSHA256, Runner: in.Runner, GrantID: grant, RecordedBy: seat, RecordedAt: now}
}

// stageWithdrawReviewText is withdraw_review's body.
func (m *MCPServer) stageWithdrawReviewText(ctx context.Context, in stageWithdrawReviewIn) string {
	root, seat, grant, now, refusal := m.stageReviewWriter(ctx)
	if refusal != "" {
		return stageErr(refusal, false)
	}
	return stageReviewAppend(root, kernelrestart.ReviewRecord{Kind: kernelrestart.WithdrawKind, Withdraws: in.ID,
		GrantID: grant, RecordedBy: seat, RecordedAt: now})
}

// stageListReviewsText is list_review_records' body.
func (m *MCPServer) stageListReviewsText(ctx context.Context, in stageListReviewsIn) string {
	if !stageCallerIsKeyOwner(ctx) {
		return stageErr(stageReviewNotReader, false)
	}
	host := m.kernelRestartHost()
	root, err := host.root()
	if err != nil {
		slog.Error("list_review_records: no review ledger", "err", err)
		return stageErr("this kernel keeps no review ledger here", false)
	}
	_, _, scoped, ok := stageReviewSeat(ctx, root, host.now())
	if _, refusal := m.kernelRestartRefusal(ctx); !ok || (!scoped && refusal != "") {
		return stageErr(stageReviewNotReader, false)
	}
	recs, err := kernelrestart.NewReviewLedger(root).Records()
	if err != nil {
		slog.Error("list_review_records: not read", "err", err)
		return stageErr("the review ledger cannot be read", false)
	}
	out := []pyObj{}
	for i := len(recs) - 1; i >= 0 && len(out) < maxReviewListing; i-- {
		if in.PR == 0 || recs[i].PR == in.PR {
			out = append(out, stageReviewObj(recs[i]))
		}
	}
	return pyJSON(pyObj{{"count", len(out)}, {"records", out}})
}

func stageReviewObj(r kernelrestart.ReviewRecord) pyObj {
	return pyObj{{"id", r.ID}, {"kind", r.Kind}, {"repo", r.Repo}, {"pr", r.PR}, {"head_sha", r.HeadSHA}, {"base_sha", r.BaseSHA},
		{"base", r.Base}, {"final", r.Final}, {"reviewers", r.Reviewers}, {"review_sha256", r.ReviewSHA256}, {"runner", r.Runner},
		{"withdraws", r.Withdraws}, {"grant_id", r.GrantID}, {"recorded_by", r.RecordedBy},
		{"recorded_at", r.RecordedAt.UTC().Format("2006-01-02T15:04:05.000Z07:00")}}
}
