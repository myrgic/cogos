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
//   - A request that touches a protected path (kernel config, credentials,
//     keys, the agent's own config, approval.yolo_never) is never answered by
//     a grant, developer mode or not: it waits for the owner as usual.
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
}

type approvalGrant struct {
	ID     string
	Room   string
	Until  time.Time // zero: until turned off (developer mode only)
	SetAt  time.Time
	Device string
	Dev    bool // set under developer mode (ends when it is turned off)
	Used   int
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
func (a *approvalAutonomy) grantForLocked(room string, now time.Time) *approvalGrant {
	a.pruneLocked(now)
	if g := a.grants[room]; g != nil && room != "" {
		return g
	}
	return a.grants[approvalAllRooms]
}

func (a *approvalAutonomy) pruneLocked(now time.Time) {
	for room, g := range a.grants {
		if !g.Until.IsZero() && !now.Before(g.Until) {
			delete(a.grants, room)
			slog.Info("approval: standing grant ended at its time", "room", room, "grant", g.ID)
		}
	}
}

// approvalYOLOBlocked returns why a standing grant may not answer h, or "".
func (s *Server) approvalYOLOBlocked(h approval.Hold) string {
	text := strings.ToLower(string(h.Request) + "\x00" + h.Title)
	never := approvalYOLONever
	if s.cfg != nil && len(s.cfg.ApprovalYOLONever) > 0 {
		never = append(slices.Clone(never), s.cfg.ApprovalYOLONever...)
	}
	for _, p := range never {
		p = strings.ToLower(strings.TrimSpace(p))
		if p != "" && strings.Contains(text, p) {
			return "YOLO is on for this room, but this request touches a protected path (" + p + "), so it waits for you."
		}
	}
	return ""
}

// approvalOnHeld is the driver's OnHeld hook: answer h under the room's
// standing grant if there is one and the request is not protected. Returns
// the "by" the ring records, or "" (the hold waits for the owner).
func (s *Server) approvalOnHeld(room string, h approval.Hold) string {
	if !s.approvalNativeOn() || h.ID == "" {
		return ""
	}
	st := s.approvalState()
	a := &st.autonomy
	now := st.now()
	a.mu.Lock()
	g := a.grantForLocked(room, now)
	var grant approvalGrant
	if g != nil {
		grant = *g
	}
	a.mu.Unlock()
	if g == nil {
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
	a.pruneLocked(now)
	v := approvalAutonomyView{Developer: a.developer, WaitSeconds: int64(st.broker.TTL() / time.Second),
		ConfiguredWaitSeconds: int64(s.approvalWait() / time.Second), Presets: approvalPresetMinutes,
		Grants: []approvalGrantView{}, Recent: []approvalAutoRecordView{}}
	for room, g := range a.grants {
		if room != approvalAllRooms {
			rooms[room] = true
		}
		gv := approvalGrantView{Room: room, SetAtUnix: g.SetAt.Unix(), Dev: g.Dev, Used: g.Used}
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
		if !dev && !s.approvalKnownRoom(room) {
			return bad("unknown_room", "that room has no agent session on this kernel; developer mode can name any room")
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
		g := &approvalGrant{ID: fmt.Sprintf("yolo-%d-%d", now.Unix(), a.seq), Room: room, Until: until, SetAt: now, Device: l.LinkID, Dev: dev}
		a.mu.Unlock()
		// Record first: a grant the ledger does not hold is not turned on.
		if err := s.approvalRecordStanding(now, "on", g, l.LinkID, ""); err != nil {
			slog.Error("approval: standing grant not turned on, record failed", "room", room, "err", err)
			return http.StatusInternalServerError, "record_failed", fmt.Errorf("%w: it could not be recorded, so it was not turned on", errApprovalStanding)
		}
		a.mu.Lock()
		a.grants[room] = g
		a.mu.Unlock()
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
		if d == 0 {
			st.broker.SetTTL(s.approvalWait())
		} else {
			st.broker.SetTTL(d)
		}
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
	a.mu.Unlock()
	st.broker.SetTTL(s.approvalWait())
	for _, g := range ended {
		_ = s.approvalRecordStanding(now, "off", g, device, "developer mode off")
	}
	if err := s.approvalRecordStanding(now, "developer_off", nil, device, why); err != nil {
		slog.Error("approval: developer mode off, not recorded", "err", err)
	}
	slog.Info("approval: developer mode off", "grants_ended", len(ended), "device", device)
}

func (s *Server) approvalKnownRoom(room string) bool {
	if s.managedSessions == nil {
		return false
	}
	for _, info := range s.managedSessions.List() {
		if info.Room == room {
			return true
		}
	}
	return false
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
