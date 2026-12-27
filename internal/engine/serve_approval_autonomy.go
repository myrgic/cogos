// serve_approval_autonomy.go — room autonomy ("YOLO") and developer mode on
// the owner's approval page.
//
// The owner turns a standing grant on for one room from his paired approval
// screen. While it is on, the kernel answers that room's held permission
// requests itself, allow_once each, and the broker records every such answer
// with SourceStandingYOLO and the grant's id. Developer mode, also switched
// from that screen only, lets him set any value: any grant length (or none),
// any room or every room ("*"), and the approval wait.
//
// Fail safe, by construction:
//   - Grants and developer mode live in memory only: a kernel restart ends
//     them all.
//   - A grant ends at its time; turning developer mode off ends every grant
//     set under it and restores the configured wait.
//   - A standing answer is allow_once only (the broker refuses anything else),
//     so a grant never turns into an "always".
//   - A request whose text names a protected fragment (kernel config,
//     credentials, keys, the vault, the agent's own config,
//     approval.yolo_never), or whose command uses wildcards, expansion or
//     encoding, is not answered by a grant: it waits for the owner. This is
//     a seatbelt, not a sandbox: it catches text that names a listed
//     fragment, and cannot prove what a command will touch.
//   - Outside developer mode a grant covers only the room's agent sessions
//     running when it was turned on (a room is a label any session creator
//     can name, and a resume cannot move a session to another room). A
//     developer-mode grant follows the room label. No grant, not even "*",
//     covers a session with no room.
//   - Turning a grant on is refused if the ledger cannot record it; turning
//     one off always works.
//   - Only an approval-capable paired device of the owner, same-origin, with
//     the page's own settings token, can change any of it (the same checks as
//     answering). No body field names a principal.

package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/myrgic/cogos/internal/approval"
)

const (
	approvalAutonomyPath       = "/approvals/autonomy"
	approvalNativeAutonomyPath = "/v1/approvals/autonomy"
	approvalStandingEventType  = "approval.standing"
	// approvalAutonomyCSRFID is the settings token's subject; hold ids are
	// "ap-" + hex, so it can never name a hold.
	approvalAutonomyCSRFID = approval.HoldID("autonomy")
	// approvalAllRooms is developer mode's "every room" scope.
	approvalAllRooms = "*"

	approvalAutoRecent = 20
	// The furthest developer mode reaches: a year for a grant, thirty days
	// for a wait. Past that a value is a typo, and time.Duration overflows.
	approvalDevGrantMax = 365 * 24 * time.Hour
	approvalDevWaitMax  = 30 * 24 * time.Hour
)

// approvalPresetMinutes are the grant lengths offered outside developer mode.
var approvalPresetMinutes = []int{15, 30, 60}

// approvalRoomRe is what a room name typed in developer mode may look like.
var approvalRoomRe = regexp.MustCompile(`^[A-Za-z0-9_.:@/-]{1,128}$`)

// approvalYOLONever are path and text fragments no standing grant answers
// for. Matched case-insensitively anywhere in the held request.
var approvalYOLONever = []string{
	".cog/config", "kernel.yaml", ".hermes", ".env", ".ssh", ".gnupg", ".aws/", ".kube/config", ".netrc",
	"id_rsa", "id_ed25519", "authorized_keys", "credential", "secret", "password", "/etc/sudoers", "sudo ",
	".cog/vault", "vault", "grant", "private_key", "token", "api_key", "apikey",
	".npmrc", ".pypirc", ".pgpass", ".docker/", ".git-credentials",
	// Files that run later on their own: shell start-up files, git hooks and
	// config, scheduled jobs and service or login items.
	".bashrc", ".bash_profile", ".bash_login", ".profile", ".zshrc", ".zprofile", ".zshenv", ".zlogin",
	"/.config/fish", ".git/hooks", "hookspath", ".git/config", ".gitconfig",
	"crontab", "/cron", "systemd/", "autostart", "launchagents", "launchdaemons", "/etc/",
}

type approvalGrant struct {
	ID     string
	Room   string
	Until  time.Time // zero: until turned off (developer mode only)
	SetAt  time.Time
	Device string
	Dev    bool // set under developer mode (ends when it is turned off)
	Used   int
	// Sessions are the agent sessions the grant covers: those in the room
	// when it was turned on. A session started (or moved) into the room
	// later is not covered, because a room is only a label any session
	// creator can name. Nil (developer mode only) covers whatever session
	// names the room.
	Sessions map[string]bool
}

type approvalAutoRecord struct {
	At      time.Time
	Room    string
	HoldID  approval.HoldID
	Title   string
	Grant   string
	Summary *approvalSummary
}

// approvalAutonomy is the in-memory standing-grant state.
type approvalAutonomy struct {
	mu        sync.Mutex
	grants    map[string]*approvalGrant // by room; approvalAllRooms = every room
	developer bool
	devDevice string
	recent    []approvalAutoRecord // newest first
	skipped   map[approval.HoldID]string
	seq       uint64
}

// grantForLocked is the live grant covering room (its own, else "*"),
// dropping grants whose time is up.
// A session with no room (API or automation sessions) is never covered, not
// even by "*". The caller records what pruning ended (approvalRecordEnded).
func (a *approvalAutonomy) grantForLocked(room string, now time.Time) (*approvalGrant, []*approvalGrant) {
	ended := a.pruneLocked(now)
	if room == "" {
		return nil, ended
	}
	if g := a.grants[room]; g != nil {
		return g, ended
	}
	return a.grants[approvalAllRooms], ended
}

// pruneLocked removes grants past their time and returns them.
func (a *approvalAutonomy) pruneLocked(now time.Time) []*approvalGrant {
	var ended []*approvalGrant
	for room, g := range a.grants {
		if !g.Until.IsZero() && !now.Before(g.Until) {
			delete(a.grants, room)
			ended = append(ended, g)
			slog.Info("approval: standing grant ended at its time", "room", room, "grant", g.ID)
		}
	}
	return ended
}

// approvalRecordEnded writes an "off" ledger entry for each grant that ended
// at its time. Call it without the autonomy lock held.
func (s *Server) approvalRecordEnded(at time.Time, ended []*approvalGrant) {
	for _, g := range ended {
		if err := s.approvalRecordStanding(at, "off", g, "", "ended at its time"); err != nil {
			slog.Error("approval: standing grant ended, not recorded", "grant", g.ID, "err", err)
		}
	}
}

// approvalYOLOBlocked returns why a standing grant may not answer h, or "".
//
// It is a seatbelt, not a sandbox: a grant lets the room's agent act, and no
// text check can prove what a command touches. So it fails toward the owner:
//   - every string in the request (decoded, so JSON escapes hide nothing) is
//     lowercased and stripped of quotes and backslashes, whitespace, "/./"
//     and "//" collapse, and a protected fragment anywhere sends the request
//     to him;
//   - every string except known prose fields (file text, diffs, titles) is
//     also checked for wildcards, expansion, encoding, privilege escalation
//     and recursive copy or archive commands, any of which could reach a
//     protected path without spelling it.
//
// A developer-mode grant follows the room label (any session naming the
// room), and a session recorded before rooms were kept on its record can be
// resumed into a room: both are the developer-mode trade, said on the page.
//
// What it cannot catch: a command that reaches a protected file through a
// parent directory it does not name in a way listed here, or a script
// written in a prose field (file content) and run by a later request. The
// page says so.
func (s *Server) approvalYOLOBlocked(h approval.Hold) string {
	never := approvalYOLONever
	if s.cfg != nil && len(s.cfg.ApprovalYOLONever) > 0 {
		never = append(slices.Clone(never), s.cfg.ApprovalYOLONever...)
	}
	if len(h.Request) > approvalYOLOMaxRequest {
		return "YOLO is on for this room, but this request is too large to check, so it waits for you."
	}
	var all any
	if err := json.Unmarshal(h.Request, &all); err != nil {
		return "YOLO is on for this room, but this request could not be read, so it waits for you."
	}
	var why string
	// A field that carries code to run (execute_code and the like) is not
	// checkable by text at all: it always waits.
	if k := approvalYOLOCodeField(all); k != "" {
		return "YOLO is on for this room, but this request runs code (" + k + "), so it waits for you."
	}
	check := func(key, v string) bool {
		n := approvalYOLONormalize(v)
		for _, p := range never {
			if p = approvalYOLONormalize(strings.TrimSpace(p)); p != "" && strings.Contains(n, p) {
				why = "YOLO is on for this room, but this request touches a protected path (" + p + "), so it waits for you."
				return true
			}
		}
		if !approvalYOLOProseKeys[strings.ToLower(key)] && approvalYOLOIndirect(v) {
			why = "YOLO is on for this room, but this request uses wildcards, expansion, encoding, privilege or a recursive copy, so it waits for you."
			return true
		}
		return false
	}
	// An argv array is also read as one command line, so ["cp","-r"] reads
	// as "cp -r".
	if check("title", h.Title) || approvalYOLOWalk("", all, check) || approvalYOLOArgv(all, check) {
		return why
	}
	return ""
}

// approvalYOLOCodeKeys are fields whose value is code for an interpreter.
var approvalYOLOCodeKeys = map[string]bool{
	"code": true, "source": true, "source_code": true, "program": true, "script": true, "snippet": true,
	"expression": true, "expr": true, "sql": true, "query_code": true,
}

// approvalYOLOCodeField returns the first code-carrying key with a non-empty
// value anywhere in v, or "".
func approvalYOLOCodeField(v any) string {
	switch t := v.(type) {
	case []any:
		for _, x := range t {
			if k := approvalYOLOCodeField(x); k != "" {
				return k
			}
		}
	case map[string]any:
		for k, x := range t {
			if approvalYOLOCodeKeys[strings.ToLower(k)] {
				if str, ok := x.(string); !ok || strings.TrimSpace(str) != "" {
					return k
				}
			}
			if kk := approvalYOLOCodeField(x); kk != "" {
				return kk
			}
		}
	}
	return ""
}

// approvalYOLOArgv checks every array of strings in v, under a non-prose
// key, as one space-joined command line.
func approvalYOLOArgv(v any, f func(key, s string) bool) bool {
	var walk func(key string, v any) bool
	walk = func(key string, v any) bool {
		switch t := v.(type) {
		case []any:
			parts := make([]string, 0, len(t))
			for _, x := range t {
				if str, ok := x.(string); ok {
					parts = append(parts, str)
				} else if walk(key, x) {
					return true
				}
			}
			if len(parts) > 1 && !approvalYOLOProseKeys[strings.ToLower(key)] && f(key, strings.Join(parts, " ")) {
				return true
			}
		case map[string]any:
			for k, x := range t {
				if walk(k, x) {
					return true
				}
			}
		}
		return false
	}
	return walk("", v)
}

// approvalYOLOMaxRequest bounds the request the check reads; a larger one
// waits for the owner.
const approvalYOLOMaxRequest = 1 << 20

// approvalYOLOProseKeys are the request fields holding text that is written,
// not run or resolved: file contents, diffs, titles and descriptions. No
// tool runs these fields as a command or resolves them as a path (an edit
// writes them into a file the request names in a non-prose field, which is
// checked). They are checked for protected fragments only; every other
// field is also checked for indirection. A script written here and run by a
// later request is caught, if at all, when that later request is checked.
var approvalYOLOProseKeys = map[string]bool{
	"title": true, "description": true, "explanation": true, "reason": true, "summary": true, "message": true, "name": true,
	"content": true, "contents": true, "text": true, "diff": true, "patch": true,
	"oldtext": true, "newtext": true, "old_text": true, "new_text": true, "old_string": true, "new_string": true,
}

func approvalYOLONormalize(v string) string {
	v = strings.ToLower(v)
	v = strings.Map(func(r rune) rune {
		if approvalInvisible(r) {
			return -1
		}
		return r
	}, v)
	v = strings.NewReplacer(`"`, "", `'`, "", `\`, "").Replace(v)
	// Any run of whitespace reads as one space, so "sudo\t" is "sudo ".
	v = strings.Join(strings.Fields(v), " ")
	// Linear passes: "/./" runs and "//" runs each collapse in one regexp
	// pass; a few rounds settle any mix of the two.
	for i := 0; i < 4; i++ {
		w := approvalYOLOSlashRe.ReplaceAllString(approvalYOLODotRe.ReplaceAllString(v, "/"), "/")
		if w == v {
			break
		}
		v = w
	}
	return v
}

var (
	approvalYOLODotRe   = regexp.MustCompile(`/(\./)+`)
	approvalYOLOSlashRe = regexp.MustCompile(`/{2,}`)
)

// approvalYOLOIndirect reports whether a non-prose string could reach a
// file without spelling it, or carry files out or up: globs, variable or
// command expansion, braces, escapes, "..", "~", /proc, or (read word by
// word, after quotes and backslashes are stripped, by the command's base
// name so /bin/tar is tar) an interpreter, decoder, privilege tool, network
// tool, or a recursive copy, move or archive.
func approvalYOLOIndirect(v string) bool {
	if strings.ContainsAny(v, "*?[{$`\\%") || approvalYOLOParentRe.MatchString(v) {
		return true
	}
	n := approvalYOLONormalize(v)
	if strings.Contains(n, "~") || strings.Contains(n, "/proc/") {
		return true
	}
	for _, seg := range strings.FieldsFunc(n, func(r rune) bool { return strings.ContainsRune(";&|()<>\n", r) }) {
		words := strings.Fields(seg)
		for i, w := range words {
			base := w[strings.LastIndexByte(w, '/')+1:]
			if approvalYOLODenyWords[base] || (i == 0 && w == ".") {
				return true
			}
			for _, p := range approvalYOLODenyPrefixes {
				if strings.HasPrefix(base, p) {
					return true
				}
			}
			rest := words[i+1:]
			switch base {
			case "cp", "grep", "egrep", "fgrep", "diff", "ls", "chmod", "chown", "rm":
				// Recursive forms reach a whole tree without naming what is in it.
				short := "rR"
				if base == "cp" {
					short = "rRa"
				}
				for _, f := range rest {
					if approvalYOLOLongFlag(f, "--recursive") || (base == "cp" && approvalYOLOLongFlag(f, "--archive")) ||
						(base == "grep" && approvalYOLOLongFlag(f, "--dereference-recursive")) ||
						(strings.HasPrefix(f, "-") && !strings.HasPrefix(f, "--") && strings.ContainsAny(f, short)) {
						return true
					}
				}
			case "git":
				// Any later word, so git -C x archive or git -c k=v archive
				// cannot hide it; an alias can run anything.
				for _, f := range rest {
					if f == "archive" || f == "bundle" || f == "clone" || strings.HasPrefix(f, "alias.") || strings.Contains(f, "=!") {
						return true
					}
				}
			}
		}
	}
	return false
}

// approvalYOLOLongFlag reports whether f is long flag full or an
// abbreviation of it that GNU tools accept (at least "--" and three letters).
func approvalYOLOLongFlag(f, full string) bool {
	if i := strings.IndexByte(f, '='); i >= 0 {
		f = f[:i]
	}
	return len(f) >= 5 && strings.HasPrefix(full, f)
}

// approvalYOLODenyWords are command names (base names, lowercased) that make
// a request wait for the owner under a standing grant. Every word is read,
// not only the first, so a wrapper (nice, timeout, VAR=x) cannot hide one;
// a word that merely looks like one (a path ending in /env) also waits,
// which costs a tap, not a leak.
var approvalYOLODenyWords = map[string]bool{
	// privilege
	"sudo": true, "doas": true, "su": true, "pkexec": true, "runuser": true,
	// archive, recursive copy or move
	"tar": true, "gtar": true, "bsdtar": true, "star": true, "cpio": true, "pax": true, "ditto": true,
	"zip": true, "unzip": true, "7z": true, "7za": true, "7zr": true, "rar": true, "mv": true,
	"rsync": true, "scp": true, "sftp": true, "dd": true,
	// network
	"curl": true, "wget": true, "nc": true, "ncat": true, "netcat": true, "socat": true, "ssh": true, "ftp": true,
	// interpreters, decoders and indirection
	"node": true, "nodejs": true, "deno": true, "bun": true, "php": true, "lua": true, "luajit": true,
	"julia": true, "rscript": true, "tclsh": true, "osascript": true, "sed": true, "eval": true, "exec": true,
	"source": true, "env": true, "xargs": true, "find": true, "base64": true, "base32": true,
	"xxd": true, "openssl": true, "printf": true, "sh": true, "bash": true, "zsh": true, "dash": true, "fish": true,
	"ksh": true, "mksh": true, "csh": true, "tcsh": true, "ash": true, "busybox": true,
	"ipython": true, "irb": true, "jshell": true, "java": true, "jar": true, "groovy": true, "scala": true, "ghci": true,
	"gdb": true, "lldb": true, "strace": true, "expect": true, "script": true,
	"vi": true, "vim": true, "nvim": true, "view": true, "emacs": true, "ed": true, "ex": true, "nano": true,
	"gzip": true, "gunzip": true, "zstd": true, "xz": true, "bzip2": true, "lz4": true, "7zz": true,
	"rg": true, "ag": true, "ack": true, "crontab": true, "at": true, "systemctl": true, "launchctl": true,
}

// approvalYOLODenyPrefixes catch versioned names (python3.12, perl5, gawk).
var approvalYOLODenyPrefixes = []string{"python", "pypy", "perl", "ruby", "awk", "gawk", "mawk", "nawk", "pwsh", "powershell", "sqlite", "psql", "mysql"}

// approvalYOLOParentRe matches a ".." path segment (not Go's "./...").
var approvalYOLOParentRe = regexp.MustCompile(`(^|[/\s=])\.\.(/|\s|$)`)

// approvalYOLOWalk calls f on every string (and object key) in v, with the
// key it sits under; it stops when f returns true.
func approvalYOLOWalk(key string, v any, f func(key, s string) bool) bool {
	switch t := v.(type) {
	case string:
		return f(key, t)
	case []any:
		for _, x := range t {
			if approvalYOLOWalk(key, x, f) {
				return true
			}
		}
	case map[string]any:
		for k, x := range t {
			if f("", k) || approvalYOLOWalk(k, x, f) {
				return true
			}
		}
	}
	return false
}

// approvalOnHeld is the driver's OnHeld hook: answer h under the room's
// standing grant if there is one and the request is not protected. Returns
// the "by" the ring records, or "" (the hold waits for the owner).
func (s *Server) approvalOnHeld(sessionID, room string, h approval.Hold) string {
	if !s.approvalNativeOn() || h.ID == "" {
		return ""
	}
	st := s.approvalState()
	a := &st.autonomy
	now := st.now()
	a.mu.Lock()
	g, ended := a.grantForLocked(room, now)
	var grant approvalGrant
	if g != nil {
		grant = *g
	}
	a.mu.Unlock()
	s.approvalRecordEnded(now, ended)
	if g == nil {
		return ""
	}
	if grant.Sessions != nil && !grant.Sessions[sessionID] {
		s.approvalNoteSkip(h.ID, "YOLO is on for this room, but this agent session started after you turned it on, so it waits for you.")
		slog.Info("approval: standing grant held back for a session it does not cover", "hold", string(h.ID), "room", room, "session", sessionID)
		return ""
	}
	if why := s.approvalYOLOBlocked(h); why != "" {
		s.approvalNoteSkip(h.ID, why)
		slog.Info("approval: standing grant held back for a protected path", "hold", string(h.ID), "room", room)
		return ""
	}
	var opt acp.PermissionOptionId
	for _, o := range h.Options {
		if o.Kind == acp.PermissionOptionKindAllowOnce {
			opt = o.OptionId
			break
		}
	}
	if opt == "" {
		s.approvalNoteSkip(h.ID, "YOLO is on for this room, but this request offers no allow-once choice, so it waits for you.")
		return ""
	}
	if _, err := st.broker.Answer(approval.Response{
		HoldID: h.ID, ContentHash: h.ContentHash, OptionID: opt,
		Principal: st.broker.Owner(), Source: approval.SourceStandingYOLO, Standing: grant.ID,
	}); err != nil {
		slog.Warn("approval: standing grant could not answer; the request waits for the owner", "hold", string(h.ID), "err", err)
		s.approvalNoteSkip(h.ID, "YOLO is on for this room, but the automatic answer was refused ("+err.Error()+"), so it waits for you.")
		return ""
	}
	a.mu.Lock()
	if cur := a.grants[grant.Room]; cur != nil && cur.ID == grant.ID {
		cur.Used++
	}
	a.recent = append([]approvalAutoRecord{{At: now, Room: room, HoldID: h.ID, Title: oauthCleanText(h.Title, 200),
		Grant: grant.ID, Summary: approvalSummaryOf(h.Request)}}, a.recent...)
	if len(a.recent) > approvalAutoRecent {
		a.recent = a.recent[:approvalAutoRecent]
	}
	a.mu.Unlock()
	return "standing:" + grant.ID
}

func (s *Server) approvalNoteSkip(id approval.HoldID, why string) {
	a := &s.approvalState().autonomy
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.skipped == nil {
		a.skipped = map[approval.HoldID]string{}
	}
	a.skipped[id] = why
}

// approvalSkipNote is the note a held card carries when a grant held back.
func (s *Server) approvalSkipNote(id approval.HoldID) string {
	a := &s.approvalState().autonomy
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.skipped[id]
}

// approvalAutonomyView is the autonomy section of the pending body.
type approvalAutonomyView struct {
	Developer             bool                     `json:"developer"`
	WaitSeconds           int64                    `json:"wait_seconds"`
	ConfiguredWaitSeconds int64                    `json:"configured_wait_seconds"`
	Presets               []int                    `json:"presets"`
	Rooms                 []string                 `json:"rooms"`
	Grants                []approvalGrantView      `json:"grants"`
	Recent                []approvalAutoRecordView `json:"recent"`
	CSRF                  string                   `json:"csrf"`
}

type approvalGrantView struct {
	Room      string `json:"room"`
	UntilUnix int64  `json:"until_unix"` // 0: until turned off
	SetAtUnix int64  `json:"set_at_unix"`
	Dev       bool   `json:"dev"`
	Used      int    `json:"used"`
	// Sessions is how many agent sessions the grant covers; -1 means any
	// session that names the room (developer mode).
	Sessions int `json:"sessions"`
}

type approvalAutoRecordView struct {
	AtUnix  int64            `json:"at_unix"`
	Room    string           `json:"room"`
	HoldID  string           `json:"hold_id"`
	Title   string           `json:"title"`
	Summary *approvalSummary `json:"summary,omitempty"`
}

func (s *Server) approvalAutonomyViewFor(st *approvalNativeState, l *ShareLink) approvalAutonomyView {
	now := st.now()
	a := &st.autonomy
	rooms := map[string]bool{}
	if s.managedSessions != nil {
		for _, info := range s.managedSessions.List() {
			if info.Room != "" {
				rooms[info.Room] = true
			}
		}
	}
	a.mu.Lock()
	ended := a.pruneLocked(now)
	v := approvalAutonomyView{Developer: a.developer, WaitSeconds: int64(st.broker.TTL() / time.Second),
		ConfiguredWaitSeconds: int64(s.approvalWait() / time.Second), Presets: slices.Clone(approvalPresetMinutes),
		// Every list is empty, never null: the page iterates them.
		Rooms: []string{}, Grants: []approvalGrantView{}, Recent: []approvalAutoRecordView{}}
	for room, g := range a.grants {
		if room != approvalAllRooms {
			rooms[room] = true
		}
		gv := approvalGrantView{Room: room, SetAtUnix: g.SetAt.Unix(), Dev: g.Dev, Used: g.Used, Sessions: len(g.Sessions)}
		if g.Sessions == nil {
			gv.Sessions = -1
		}
		if !g.Until.IsZero() {
			gv.UntilUnix = g.Until.Unix()
		}
		v.Grants = append(v.Grants, gv)
	}
	for _, r := range a.recent {
		v.Recent = append(v.Recent, approvalAutoRecordView{AtUnix: r.At.Unix(), Room: r.Room, HoldID: string(r.HoldID), Title: r.Title, Summary: r.Summary})
	}
	// Forget skip notes for holds no longer held.
	for id := range a.skipped {
		if h, ok := st.broker.Held(id); !ok || h.State != approval.StateHeld {
			delete(a.skipped, id)
		}
	}
	a.mu.Unlock()
	s.approvalRecordEnded(now, ended)
	for r := range rooms {
		v.Rooms = append(v.Rooms, r)
	}
	slices.Sort(v.Rooms)
	slices.SortFunc(v.Grants, func(x, y approvalGrantView) int { return strings.Compare(x.Room, y.Room) })
	v.CSRF = st.csrf(approvalAutonomyCSRFID, "", l.LinkID, now.Add(approvalCSRFTTL))
	return v
}

// approvalAutonomyBody is a settings change from the page.
type approvalAutonomyBody struct {
	CSRF   string `json:"csrf"`
	Action string `json:"action"` // yolo_on, yolo_off, developer_on, developer_off, wait
	Room   string `json:"room,omitempty"`
	// Minutes is the grant length for yolo_on: a preset, or in developer
	// mode any length, 0 meaning until turned off.
	Minutes *float64 `json:"minutes,omitempty"`
	// WaitSeconds is the approval wait for "wait" (developer mode only); 0
	// restores the configured wait.
	WaitSeconds *float64 `json:"wait_seconds,omitempty"`
}

func (s *Server) handleApprovalPublicAutonomy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if reason := oauthConsentCrossSite(r); reason != "" {
		slog.Warn("approval: autonomy change refused as cross-site", "reason", reason)
		writeJSONError(w, http.StatusForbidden, "cross_site_refused", reason)
		return
	}
	l, p, ok := s.approvalPublicDevice(w, r)
	if !ok {
		return
	}
	s.approvalAutonomyAs(w, r, l, p)
}

func (s *Server) handleApprovalAutonomy(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if reason := oauthConsentCrossSite(r); reason != "" {
		slog.Warn("approval: autonomy change refused as cross-site", "reason", reason)
		writeJSONError(w, http.StatusForbidden, "cross_site_refused", reason)
		return
	}
	l, p, ok := s.approvalDevice(w, r)
	if !ok {
		return
	}
	s.approvalAutonomyAs(w, r, l, p)
}

// approvalAutonomyAs applies one settings change for the authenticated,
// approval-capable device l (principal p), with the same checks as an answer.
func (s *Server) approvalAutonomyAs(w http.ResponseWriter, r *http.Request, l *ShareLink, p approval.Principal) {
	st := s.approvalState()
	if !s.approvalOwnerView(w, st.broker, p) {
		return
	}
	if !st.lim.allow(l.IntegrityHash) {
		w.Header().Set("Retry-After", strconv.Itoa(int(oauthConsentAnswerWindow/time.Second)))
		writeJSONError(w, http.StatusTooManyRequests, "rate_limited", "too many changes from this device; try again shortly")
		return
	}
	var body approvalAutonomyBody
	dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		writeJSONError(w, http.StatusBadRequest, "invalid_request",
			`body must be one JSON object {"csrf", "action", "room", "minutes", "wait_seconds"}`)
		return
	}
	if !st.csrfOK(body.CSRF, approvalAutonomyCSRFID, "", l.LinkID) {
		slog.Warn("approval: autonomy change refused, csrf mismatch or expired", "device", l.LinkID)
		writeJSONError(w, http.StatusForbidden, "csrf_mismatch",
			"the change did not come from this device's approval page, or the page is more than five minutes old: reload it")
		return
	}
	if cur, ok := s.shareLinks.ResolveHash(l.IntegrityHash); !ok || cur.LinkID != l.LinkID || !s.approvalCapableDevice(cur) {
		writeJSONError(w, http.StatusUnauthorized, "invalid_device_credential",
			"the credential is not a live paired device (missing, expired or revoked)")
		return
	}
	code, msg, err := s.approvalApplyAutonomy(st, l, body)
	if err != nil {
		writeJSONError(w, code, msg, err.Error())
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"ok": true, "autonomy": s.approvalAutonomyViewFor(st, l)})
}

var errApprovalStanding = errors.New("standing grant")

// approvalApplyAutonomy validates and applies body. On refusal it returns an
// HTTP status, a code and the reason.
func (s *Server) approvalApplyAutonomy(st *approvalNativeState, l *ShareLink, body approvalAutonomyBody) (int, string, error) {
	a := &st.autonomy
	now := st.now()
	bad := func(code, why string) (int, string, error) {
		return http.StatusBadRequest, code, fmt.Errorf("%w: %s", errApprovalStanding, why)
	}
	a.mu.Lock()
	dev := a.developer
	a.mu.Unlock()

	switch body.Action {
	case "yolo_on":
		room := strings.TrimSpace(body.Room)
		if room == "" || (room != approvalAllRooms && !approvalRoomRe.MatchString(room)) {
			return bad("invalid_room", "name a room")
		}
		if room == approvalAllRooms && !dev {
			return bad("developer_mode_required", "every room at once is a developer-mode setting")
		}
		var sessions map[string]bool
		if !dev {
			if sessions = s.approvalRoomSessions(room); len(sessions) == 0 {
				return bad("unknown_room", "that room has no agent session on this kernel; developer mode can name any room")
			}
		}
		if body.Minutes == nil || math.IsNaN(*body.Minutes) || *body.Minutes < 0 {
			return bad("invalid_minutes", "minutes must be a number, 0 or more")
		}
		mins := *body.Minutes
		var until time.Time
		switch {
		case dev && mins == 0:
			// until turned off (still ends at a kernel restart)
		case dev:
			d := time.Duration(mins * float64(time.Minute))
			if d <= 0 || d > approvalDevGrantMax {
				return bad("invalid_minutes", "a grant runs at most a year")
			}
			until = now.Add(d)
		default:
			if !slices.Contains(approvalPresetMinutes, int(mins)) || float64(int(mins)) != mins {
				return bad("developer_mode_required", "outside developer mode a grant is 15, 30 or 60 minutes")
			}
			until = now.Add(time.Duration(mins) * time.Minute)
		}
		a.mu.Lock()
		a.seq++
		g := &approvalGrant{ID: fmt.Sprintf("yolo-%d-%d", now.Unix(), a.seq), Room: room, Until: until, SetAt: now, Device: l.LinkID, Dev: dev, Sessions: sessions}
		a.mu.Unlock()
		// Record first: a grant the ledger does not hold is not turned on.
		if err := s.approvalRecordStanding(now, "on", g, l.LinkID, ""); err != nil {
			slog.Error("approval: standing grant not turned on, record failed", "room", room, "err", err)
			return http.StatusInternalServerError, "record_failed", fmt.Errorf("%w: it could not be recorded, so it was not turned on", errApprovalStanding)
		}
		a.mu.Lock()
		if g.Dev && !a.developer {
			// Developer mode ended while this was being recorded: a
			// developer-mode grant must not outlive it.
			a.mu.Unlock()
			_ = s.approvalRecordStanding(now, "off", g, l.LinkID, "developer mode ended before it was turned on")
			return bad("developer_mode_required", "developer mode was turned off, so this grant was not turned on")
		}
		replaced := a.grants[room]
		a.grants[room] = g
		a.mu.Unlock()
		if replaced != nil {
			if err := s.approvalRecordStanding(now, "off", replaced, l.LinkID, "replaced by "+g.ID); err != nil {
				slog.Error("approval: replaced standing grant, not recorded", "grant", replaced.ID, "err", err)
			}
		}
		slog.Info("approval: standing grant on", "room", room, "grant", g.ID, "until", until, "device", l.LinkID, "developer", dev)
		return 0, "", nil

	case "yolo_off":
		room := strings.TrimSpace(body.Room)
		a.mu.Lock()
		g := a.grants[room]
		delete(a.grants, room)
		a.mu.Unlock()
		if g != nil {
			if err := s.approvalRecordStanding(now, "off", g, l.LinkID, "turned off"); err != nil {
				slog.Error("approval: standing grant off, not recorded", "room", room, "err", err)
			}
		}
		return 0, "", nil

	case "developer_on":
		if err := s.approvalRecordStanding(now, "developer_on", nil, l.LinkID, ""); err != nil {
			return http.StatusInternalServerError, "record_failed", fmt.Errorf("%w: it could not be recorded, so it was not turned on", errApprovalStanding)
		}
		a.mu.Lock()
		a.developer, a.devDevice = true, l.LinkID
		a.mu.Unlock()
		slog.Info("approval: developer mode on", "device", l.LinkID)
		return 0, "", nil

	case "developer_off":
		s.approvalDeveloperOff(st, l.LinkID, "turned off")
		return 0, "", nil

	case "wait":
		if !dev {
			return bad("developer_mode_required", "the approval wait is a developer-mode setting")
		}
		if body.WaitSeconds == nil || math.IsNaN(*body.WaitSeconds) || *body.WaitSeconds < 0 {
			return bad("invalid_wait", "wait_seconds must be a number, 0 or more")
		}
		d := time.Duration(*body.WaitSeconds * float64(time.Second))
		if *body.WaitSeconds != 0 && (d < time.Second || d > approvalDevWaitMax) {
			return bad("invalid_wait", "the wait runs from one second to thirty days (0 restores the configured wait)")
		}
		if err := s.approvalRecordStanding(now, "wait", nil, l.LinkID, d.String()); err != nil {
			return http.StatusInternalServerError, "record_failed", fmt.Errorf("%w: it could not be recorded, so it was not changed", errApprovalStanding)
		}
		a.mu.Lock()
		if !a.developer {
			a.mu.Unlock()
			return bad("developer_mode_required", "developer mode was turned off, so the wait was not changed")
		}
		if d == 0 {
			st.broker.SetTTL(s.approvalWait())
		} else {
			st.broker.SetTTL(d)
		}
		a.mu.Unlock()
		slog.Info("approval: wait changed in developer mode", "wait", st.broker.TTL(), "device", l.LinkID)
		return 0, "", nil
	}
	return bad("invalid_action", "action must be yolo_on, yolo_off, developer_on, developer_off or wait")
}

// approvalDeveloperOff ends developer mode: every grant set under it ends and
// the configured wait comes back. Always succeeds.
func (s *Server) approvalDeveloperOff(st *approvalNativeState, device, why string) {
	a := &st.autonomy
	now := st.now()
	a.mu.Lock()
	ended := []*approvalGrant{}
	for room, g := range a.grants {
		if g.Dev {
			ended = append(ended, g)
			delete(a.grants, room)
		}
	}
	a.developer, a.devDevice = false, ""
	st.broker.SetTTL(s.approvalWait())
	a.mu.Unlock()
	for _, g := range ended {
		_ = s.approvalRecordStanding(now, "off", g, device, "developer mode off")
	}
	if err := s.approvalRecordStanding(now, "developer_off", nil, device, why); err != nil {
		slog.Error("approval: developer mode off, not recorded", "err", err)
	}
	slog.Info("approval: developer mode off", "grants_ended", len(ended), "device", device)
}

// approvalRoomSessions lists the agent sessions in room right now.
func (s *Server) approvalRoomSessions(room string) map[string]bool {
	out := map[string]bool{}
	if s.managedSessions == nil || room == "" {
		return out
	}
	for _, info := range s.managedSessions.List() {
		if info.Room == room {
			out[info.SessionID] = true
		}
	}
	return out
}

// approvalRecordStanding records a settings change in the approvals ledger
// bucket (event type approval.standing).
func (s *Server) approvalRecordStanding(at time.Time, change string, g *approvalGrant, device, note string) error {
	root := ""
	if s.cfg != nil {
		root = s.cfg.WorkspaceRoot
	}
	if root == "" {
		return errors.New("no workspace root for the approval ledger")
	}
	data := map[string]interface{}{"change": change, "device": device}
	if g != nil {
		data["grant"], data["room"], data["developer"] = g.ID, g.Room, g.Dev
		if g.Sessions != nil {
			ids := make([]string, 0, len(g.Sessions))
			for id := range g.Sessions {
				ids = append(ids, id)
			}
			slices.Sort(ids)
			data["sessions"] = ids
		}
		if g.Until.IsZero() {
			data["until"] = "turned off"
		} else {
			data["until"] = g.Until.UTC().Format(time.RFC3339)
		}
		data["used"] = g.Used
	}
	if note != "" {
		data["note"] = note
	}
	env := &EventEnvelope{
		HashedPayload: EventPayload{Type: approvalStandingEventType, Timestamp: at.UTC().Format(time.RFC3339Nano),
			SessionID: ApprovalLedgerBucket, Data: data},
		Metadata: EventMetadata{Source: "kernel:approval"},
	}
	return AppendEvent(root, ApprovalLedgerBucket, env)
}
