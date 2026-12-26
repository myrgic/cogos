// cli_review_scope.go — `cogos review-scope`: the owner gives one OAuth grant
// the review:record scope that record_review needs, for a limited time, or
// takes it back; `cogos review-ledger withdraw`, which takes back one review
// record; and `cogos review-proof`, which says which proofs of review a restart
// takes. It is the only way to give that scope or set that. It runs on the kernel's
// host, from the installed kernel's own program, as the kernel's user, and
// writes beside the builds (kernelrestart.ReviewScopes); no tool and no route
// reaches it. The grant itself, and its mcp:connector scope, stay as they are.
// It prints the grant id, the scope and the expiry, and never a token.
package engine

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/myrgic/cogos/internal/kernelrestart"
)

const reviewScopeUsage = `usage:
  <root>/current/cogos review-scope grant --grant ID --for DURATION
  <root>/current/cogos review-scope revoke --grant ID

grant   gives the OAuth grant ID (oag-...) the review:record scope for DURATION,
        such as 72h or 7d, at most 30d. The scope lapses then by itself. The
        grant must be live in the running kernel's own OAuth store, and an
        owner's agent seat; it is looked up there, whatever directory this runs
        in. It prints the client, the seat and the workspace of the grant.
        Giving it again voids what the grant recorded before.
revoke  takes the scope back from grant ID at once, and with it every record
        the grant wrote.

The scope goes to a grant, and the grant is every session that connects with
it: each chat, thread and subagent of that connection, the ones that read pull
requests and review them included. Each of them can record a review while the
grant holds the scope; a record names the seat and the grant. Each consent
makes a grant of its own (oag-...), so give the scope to a grant made for
recording alone: connect once more, from a host whose sessions do not read the
changes they would vouch for, approve that consent, and give the scope to the
new grant's id.

Run it as the kernel's user, with the installed kernel's own program, while the
kernel runs.
`

// runReviewScopeCmd is `cogos review-scope`.
func runReviewScopeCmd(args []string, workspace string, stdout, stderr io.Writer) int {
	_, root, err := kernelInstallRoot()
	if err != nil {
		fmt.Fprintln(stderr, "review-scope: run the installed kernel's own program, <root>/current/cogos:", err)
		return 1
	}
	kernel := func() (string, error) { return kernelWorkspace("/proc", root, kernelHealthWorkspace) }
	return reviewScopeCmd(args, workspace, root, kernel, time.Now(), stdout, stderr)
}

// reviewScopeCmd is `cogos review-scope`; kernel says which workspace the
// running kernel has, whose OAuth store holds the grant.
func reviewScopeCmd(args []string, defaultWorkspace, root string, kernel func() (string, error), now time.Time, stdout, stderr io.Writer) int {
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
	var ws, client, seat string
	if err == nil {
		// The kernel's own store: a workspace that this runs in, or that it is
		// told, may hold any grant at all.
		if ws, err = kernel(); err == nil && *workspace != "" && filepath.Clean(*workspace) != filepath.Clean(ws) {
			err = fmt.Errorf("the kernel runs with the workspace %s, not %s", ws, *workspace)
		}
	}
	if err == nil {
		client, seat, err = reviewScopeGrantSeat(ws, *grant)
	}
	var g kernelrestart.ScopeGrant
	if err == nil {
		g, err = scopes.Give(*grant, d, now)
	}
	if err != nil {
		fmt.Fprintln(stderr, "review-scope:", err)
		return 1
	}
	fmt.Fprintf(stdout, "grant %s is client %s, seat %s, in the kernel's workspace %s: every session of that grant can now record reviews\n", g.GrantID, client, seat, ws)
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

// kernelWorkspace is the workspace of the kernel that runs from root, as it
// says itself: a process of this user, other than this one, whose program is a
// build under root, asked for /health on a socket it listens on itself, as
// proc (/proc) shows. No such kernel, or kernels that name different
// workspaces, cannot be told apart, and are an error. Both root and a
// program's installation are taken with their links resolved, and one that
// cannot be resolved counts as no match: a root that cannot is an error.
func kernelWorkspace(proc, root string, health func(addr string) (string, error)) (string, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", errors.New("the installation's directory cannot be resolved")
	}
	root = filepath.Clean(root)
	entries, err := os.ReadDir(proc)
	if err != nil {
		return "", errors.New("the running kernel cannot be looked for here")
	}
	self := strconv.Itoa(os.Getpid())
	found := map[string]bool{}
	for _, e := range entries {
		pid := e.Name()
		if pid == self || pid == "" || strings.Trim(pid, "0123456789") != "" {
			continue
		}
		dir := filepath.Join(proc, pid)
		fi, err := os.Lstat(dir)
		if err != nil || !kernelrestart.OwnedByMe(fi) {
			continue
		}
		exe, err := os.Readlink(filepath.Join(dir, "exe"))
		if err != nil || filepath.Base(exe) != "cogos" {
			continue
		}
		if install, err := filepath.EvalSymlinks(filepath.Dir(filepath.Dir(exe))); err != nil || filepath.Clean(install) != root {
			continue
		}
		for _, addr := range listeningAddrs(dir) {
			if ws, err := health(addr); err == nil && ws != "" {
				found[ws] = true
			}
		}
	}
	switch len(found) {
	case 0:
		return "", errors.New("no running kernel of this installation answered, so its OAuth store cannot be told; run it while the kernel runs")
	case 1:
		for ws := range found {
			return ws, nil
		}
	}
	return "", errors.New("the running kernels of this installation name more than one workspace, so the OAuth store cannot be told")
}

// listeningAddrs is where the process at dir listens on the loopback address,
// or on every address: its own sockets, found in its net/tcp and net/tcp6.
func listeningAddrs(dir string) []string {
	fds, err := os.ReadDir(filepath.Join(dir, "fd"))
	if err != nil {
		return nil
	}
	mine := map[string]bool{}
	for _, fd := range fds {
		if to, err := os.Readlink(filepath.Join(dir, "fd", fd.Name())); err == nil {
			if inode, ok := strings.CutPrefix(to, "socket:["); ok {
				mine[strings.TrimSuffix(inode, "]")] = true
			}
		}
	}
	var out []string
	for _, table := range []struct{ name, any, loop, host string }{
		{"tcp", "00000000", "0100007F", "127.0.0.1"},
		{"tcp6", "00000000000000000000000000000000", "00000000000000000000000001000000", "[::1]"},
	} {
		f, err := os.Open(filepath.Join(dir, "net", table.name))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fields := strings.Fields(sc.Text())
			if len(fields) < 10 || fields[3] != "0A" || !mine[fields[9]] { // 0A: listening
				continue
			}
			ip, port, ok := strings.Cut(fields[1], ":")
			n, err := strconv.ParseUint(port, 16, 16)
			if ok && err == nil && n > 0 && (ip == table.any || ip == table.loop) {
				out = append(out, table.host+":"+strconv.FormatUint(n, 10))
			}
		}
		_ = f.Close()
	}
	return out
}

// kernelHealthWorkspace is the workspace that /health at addr names.
func kernelHealthWorkspace(addr string) (string, error) {
	c := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}} // no proxy: loopback
	resp, err := c.Get("http://" + addr + "/health")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var h struct {
		Workspace string `json:"workspace"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&h); err != nil {
		return "", err
	}
	return h.Workspace, nil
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

withdraw  takes back the review record ID, so that a restart no longer takes it.

Run it as the user who owns <root>, the kernel's, with the installed kernel's
own program; as any other user it refuses.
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

set   says which proofs of review a restart takes: both, the review ledger's
      alone, or the review gate's on GitHub alone. Under both, either proof
      suffices for a merge, and the review gate's is tried first. With none
      set, both count.
show  prints the setting.

Run it as the user who owns <root>, the kernel's, with the installed kernel's
own program; as any other user it refuses.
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
			fmt.Fprintln(stderr, "review-proof: every restart is refused until it is set again:", err)
			return 1
		}
		fmt.Fprintln(stdout, p)
		return 0
	case len(args) == 2 && args[0] == "set" && kernelrestart.ValidProof(args[1]):
		if err := l.SetProof(args[1]); err != nil {
			fmt.Fprintln(stderr, "review-proof:", err)
			return 1
		}
		fmt.Fprintf(stdout, "a restart now takes the proof: %s\n", args[1])
		return 0
	}
	fmt.Fprint(stderr, reviewProofUsage)
	return 2
}
