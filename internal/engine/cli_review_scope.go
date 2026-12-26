// cli_review_scope.go — `cogos review-scope`: the owner gives one OAuth grant
// the review:record scope that record_review needs, for a limited time, or
// takes it back; `cogos review-ledger withdraw`, which takes back one review
// record; and `cogos review-proof`, which says which proofs of review a restart
// is to take (no restart reads it yet). It is the only way to give that scope or set that. It runs on the kernel's
// host, from the installed kernel's own program, as the kernel's user, and
// writes beside the builds (kernelrestart.ReviewScopes); no tool and no route
// reaches it. The grant itself, and its mcp:connector scope, stay as they are.
// It prints the grant id, the scope and the expiry, and never a token.
package engine

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/myrgic/cogos/internal/kernelrestart"
)

const reviewScopeUsage = `usage:
  <root>/current/cogos review-scope grant --grant ID --for DURATION [--workspace PATH]
  <root>/current/cogos review-scope revoke --grant ID

grant   gives the OAuth grant ID (oag-...) the review:record scope for DURATION,
        such as 72h or 7d, at most 30d. The scope lapses then by itself. The
        grant must be live, and an owner's agent seat. It prints the client and
        seat the grant belongs to. Giving it again voids what the grant
        recorded before.
revoke  takes the scope back from grant ID at once, and with it every record
        the grant wrote.

A grant is every session of its client: each chat, thread and subagent that
connects as that seat, the ones that read pull requests and review them
included. Each of them can record a review while the grant holds the scope,
and a record names only the seat. Give the scope to a client whose sessions
do not read the changes they would vouch for.

Run it as the kernel's user, with the installed kernel's own program.
`

// runReviewScopeCmd is `cogos review-scope`.
func runReviewScopeCmd(args []string, workspace string, stdout, stderr io.Writer) int {
	_, root, err := kernelInstallRoot()
	if err != nil {
		fmt.Fprintln(stderr, "review-scope: run the installed kernel's own program, <root>/current/cogos:", err)
		return 1
	}
	return reviewScopeCmd(args, workspace, root, time.Now(), stdout, stderr)
}

func reviewScopeCmd(args []string, defaultWorkspace, root string, now time.Time, stdout, stderr io.Writer) int {
	if len(args) == 0 || (args[0] != "grant" && args[0] != "revoke") {
		fmt.Fprint(stderr, reviewScopeUsage)
		return 2
	}
	verb := args[0]
	fs := flag.NewFlagSet("review-scope "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	workspace := fs.String("workspace", defaultWorkspace, "Workspace root path (auto-detected from cwd if empty)")
	grant := fs.String("grant", "", "the OAuth grant's id, oag-...")
	until := fs.String("for", "", "how long the scope holds: 72h, 7d, at most 30d")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || (verb == "revoke" && *until != "") {
		fmt.Fprint(stderr, reviewScopeUsage)
		return 2
	}
	scopes := kernelrestart.NewReviewScopes(root)
	if verb == "revoke" {
		held, err := scopes.Take(*grant)
		if err != nil {
			fmt.Fprintln(stderr, "review-scope:", err)
			return 1
		}
		if !held {
			fmt.Fprintf(stdout, "grant %s held no %s scope\n", *grant, OAuthScopeReviewRecord)
			return 0
		}
		fmt.Fprintf(stdout, "revoked %s from grant %s\n", OAuthScopeReviewRecord, *grant)
		return 0
	}
	d, err := parseReviewScopeFor(*until)
	var client, seat string
	if err == nil {
		client, seat, err = reviewScopeGrantSeat(*workspace, *grant)
	}
	var g kernelrestart.ScopeGrant
	if err == nil {
		g, err = scopes.Give(*grant, d, now)
	}
	if err != nil {
		fmt.Fprintln(stderr, "review-scope:", err)
		return 1
	}
	fmt.Fprintf(stdout, "grant %s is client %s, seat %s: every session of that client can now record reviews\n", g.GrantID, client, seat)
	fmt.Fprintf(stdout, "granted %s to grant %s until %s\n", g.Scope, g.GrantID, g.ExpiresAt.Format(time.RFC3339))
	return 0
}

// parseReviewScopeFor reads 72h, 90m or 7d, more than nothing and at most 30d.
func parseReviewScopeFor(s string) (time.Duration, error) {
	var d time.Duration
	var err error
	if n, ok := strings.CutSuffix(s, "d"); ok {
		var days int
		// Bounded before it is multiplied, so that it cannot wrap around.
		if days, err = strconv.Atoi(n); err == nil && days > 0 && days <= int(kernelrestart.MaxReviewScopeFor/(24*time.Hour)) {
			d = time.Duration(days) * 24 * time.Hour
		}
	} else {
		d, err = time.ParseDuration(s)
	}
	switch {
	case s == "":
		return 0, errors.New("--for is required: how long the scope holds, at most 30d")
	case err != nil:
		return 0, errors.New("--for must be a duration such as 72h or 7d")
	case d <= 0 || d > kernelrestart.MaxReviewScopeFor:
		return 0, errors.New("--for must be more than nothing and at most 30d")
	}
	return d, nil
}

// reviewScopeGrantSeat is the client and the seat of grant id, when it is a
// live grant of an owner's agent seat, as the OAuth store's ledger has it. It
// only reads the ledger.
func reviewScopeGrantSeat(workspace, id string) (client, seat string, err error) {
	ws, err := maintenanceWorkspace(workspace)
	if err != nil {
		return "", "", err
	}
	st, err := RebuildOAuthStoreFromLedger(ws)
	if err != nil {
		return "", "", errors.New("the OAuth store could not be read")
	}
	g, ok := st.Grant(id)
	if !ok {
		return "", "", errors.New("there is no live OAuth grant with that id")
	}
	seat, isSeat := stageOAuthSeats[g.ClientID]
	if !isSeat || g.Actor != oauthActor || g.ClientID == stageOAuthStageWebClient || g.ClientID == stageOAuthAndroidClient {
		return "", "", errors.New("that grant is not an owner's agent seat")
	}
	return g.ClientID, seat, nil
}

const reviewLedgerUsage = `usage:
  <root>/current/cogos review-ledger withdraw --id evt_...

withdraw  takes back the review record ID, so that it no longer counts.

Run it as the kernel's user, with the installed kernel's own program.
`

// runReviewLedgerCmd is `cogos review-ledger`.
func runReviewLedgerCmd(args []string, stdout, stderr io.Writer) int {
	_, root, err := kernelInstallRoot()
	if err != nil {
		fmt.Fprintln(stderr, "review-ledger: run the installed kernel's own program, <root>/current/cogos:", err)
		return 1
	}
	return reviewLedgerCmd(args, root, time.Now(), stdout, stderr)
}

func reviewLedgerCmd(args []string, root string, now time.Time, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "withdraw" {
		fmt.Fprint(stderr, reviewLedgerUsage)
		return 2
	}
	fs := flag.NewFlagSet("review-ledger withdraw", flag.ContinueOnError)
	fs.SetOutput(stderr)
	of := fs.String("id", "", "the review record's id, evt_...")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprint(stderr, reviewLedgerUsage)
		return 2
	}
	id, err := kernelrestart.NewReviewID(now)
	if err == nil {
		err = kernelrestart.NewReviewLedger(root).Append(kernelrestart.ReviewRecord{ID: id, Kind: kernelrestart.WithdrawKind,
			Withdraws: *of, RecordedBy: "owner-host", RecordedAt: now.UTC()})
	}
	if err != nil {
		fmt.Fprintln(stderr, "review-ledger:", err)
		return 1
	}
	fmt.Fprintf(stdout, "withdrew review %s\n", *of)
	return 0
}

const reviewProofUsage = `usage:
  <root>/current/cogos review-proof set both|ledger|github
  <root>/current/cogos review-proof show

set   says which proofs of review a restart is to take: both, the review
      ledger's alone, or the review gate's on GitHub alone. With none set, both
      count. No restart reads it yet: a restart takes the review gate's proof.
show  prints the setting.

Run it as the kernel's user, with the installed kernel's own program.
`

// runReviewProofCmd is `cogos review-proof`.
func runReviewProofCmd(args []string, stdout, stderr io.Writer) int {
	_, root, err := kernelInstallRoot()
	if err != nil {
		fmt.Fprintln(stderr, "review-proof: run the installed kernel's own program, <root>/current/cogos:", err)
		return 1
	}
	return reviewProofCmd(args, root, stdout, stderr)
}

func reviewProofCmd(args []string, root string, stdout, stderr io.Writer) int {
	l := kernelrestart.NewReviewLedger(root)
	switch {
	case len(args) == 1 && args[0] == "show":
		p, err := l.Proof()
		if err != nil {
			fmt.Fprintln(stderr, "review-proof: the setting cannot be read; set it again:", err)
			return 1
		}
		fmt.Fprintln(stdout, p)
		return 0
	case len(args) == 2 && args[0] == "set" && kernelrestart.ValidProof(args[1]):
		if err := l.SetProof(args[1]); err != nil {
			fmt.Fprintln(stderr, "review-proof:", err)
			return 1
		}
		fmt.Fprintf(stdout, "the proof of review is set to: %s\n", args[1])
		return 0
	}
	fmt.Fprint(stderr, reviewProofUsage)
	return 2
}
