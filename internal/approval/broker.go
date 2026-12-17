package approval

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"
)

// DefaultTTL is how long a hold stays answerable when Config.TTL is zero. It
// matches the kernel's managed-session PermissionTimeout default, and the
// owner's ruling (2026-12-17): "one minute is way too short, let's default to
// 5m". kernel.yaml approval.wait overrides both together.
const DefaultTTL = 5 * time.Minute

// keepTerminal is how long a finished hold stays in memory (so a late answer
// is refused as consumed or expired rather than unknown). The Recorder keeps
// the permanent record.
const keepTerminal = 24 * time.Hour

// Config configures a Broker.
type Config struct {
	// Owner is the one principal whose Response can release a hold. Kind must
	// be PrincipalPerson; an empty ID refuses every answer.
	Owner Principal
	// Allowed lists the sources that may answer. Empty means
	// {SourcePairedDevicePage}. SourceConnectorText and SourceMCPTool are
	// refused even if listed.
	Allowed []Source
	// TTL is how long a hold waits for an answer. Zero means DefaultTTL.
	TTL time.Duration
	// Recorder records every event. Nil records nothing (tests only).
	Recorder Recorder
	// Now is the clock. Nil means time.Now.
	Now func() time.Time
	// Log receives one line per refusal. Nil means slog.Default().
	Log *slog.Logger
}

// Hold is a snapshot of one held request, safe to show on the owner's page.
type Hold struct {
	ID        HoldID
	SessionID string
	Title     string
	// Request is the canonical JSON of the ACP session/request_permission
	// params as the agent sent them; ContentHash is "sha256:" + hex of it.
	Request     json.RawMessage
	ContentHash string
	Options     []acp.PermissionOption
	CreatedAt   time.Time
	ExpiresAt   time.Time
	State       State
	// Imported is true for a hold carried over from the Python Stage; Class
	// and Line are only set for those (and Line for a kernel hold that
	// expired).
	Imported bool
	Class    string
	Line     string
}

type hold struct {
	Hold
	answer chan acp.RequestPermissionResponse // buffered 1; written once
	ended  time.Time
	// unreleased: NoteUnreleased already recorded for this consumed hold.
	unreleased bool
}

// Broker holds permission requests and resolves them from typed Responses.
type Broker struct {
	cfg     Config
	allowed map[Source]bool
	// ttl is the wait new holds get; cfg.TTL at start, changed by SetTTL.
	ttl atomic.Int64

	mu    sync.Mutex
	holds map[HoldID]*hold
}

// NewBroker builds a Broker.
func NewBroker(cfg Config) *Broker {
	if cfg.TTL <= 0 {
		cfg.TTL = DefaultTTL
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	allowed := map[Source]bool{}
	if len(cfg.Allowed) == 0 {
		allowed[SourcePairedDevicePage] = true
	}
	for _, s := range cfg.Allowed {
		if s == SourceConnectorText || s == SourceMCPTool || s == "" {
			continue // never a human capture surface, whatever the config says
		}
		allowed[s] = true
	}
	b := &Broker{cfg: cfg, allowed: allowed, holds: map[HoldID]*hold{}}
	b.ttl.Store(int64(cfg.TTL))
	return b
}

// TTL is the wait a newly raised hold gets.
func (b *Broker) TTL() time.Duration { return time.Duration(b.ttl.Load()) }

// SetTTL changes the wait for holds raised from now on (a hold already held
// keeps its own deadline). Zero or negative restores the configured TTL.
func (b *Broker) SetTTL(d time.Duration) {
	if d <= 0 {
		d = b.cfg.TTL
	}
	b.ttl.Store(int64(d))
}

// Owner returns the configured owner principal.
func (b *Broker) Owner() Principal { return b.cfg.Owner }

// CanonicalRequest returns the canonical form of an ACP request (JSON with
// object keys sorted, no insignificant whitespace, numbers as written, no HTML
// escaping) and its content hash ("sha256:" + lowercase hex).
func CanonicalRequest(raw json.RawMessage) ([]byte, string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, "", fmt.Errorf("approval: request is not JSON: %w", err)
	}
	if dec.More() {
		return nil, "", errors.New("approval: request has data after the JSON value")
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil { // map keys are emitted sorted
		return nil, "", err
	}
	out := bytes.TrimRight(buf.Bytes(), "\n")
	sum := sha256.Sum256(out)
	return out, "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Raise parks an ACP session/request_permission (its raw params). The request
// must offer at least one option, every option id non-empty and distinct.
func (b *Broker) Raise(raw json.RawMessage) (Hold, error) {
	var req acp.RequestPermissionRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return Hold{}, fmt.Errorf("approval: not a request_permission: %w", err)
	}
	if len(req.Options) == 0 {
		return Hold{}, errors.New("approval: request offers no options")
	}
	seen := map[acp.PermissionOptionId]bool{}
	for _, o := range req.Options {
		if o.OptionId == "" || seen[o.OptionId] {
			return Hold{}, errors.New("approval: option ids must be non-empty and distinct")
		}
		seen[o.OptionId] = true
	}
	canon, sum, err := CanonicalRequest(raw)
	if err != nil {
		return Hold{}, err
	}
	title := ""
	if req.ToolCall.Title != nil {
		title = *req.ToolCall.Title
	}
	now := b.cfg.Now().UTC()

	b.mu.Lock()
	defer b.mu.Unlock()
	b.pruneLocked(now)
	id, err := b.newIDLocked()
	if err != nil {
		return Hold{}, err
	}
	h := &hold{Hold: Hold{
		ID: id, SessionID: string(req.SessionId), Title: title, Request: canon, ContentHash: sum,
		Options: append([]acp.PermissionOption(nil), req.Options...), CreatedAt: now, ExpiresAt: now.Add(b.TTL()),
		State: StateHeld,
	}, answer: make(chan acp.RequestPermissionResponse, 1)}
	b.holds[id] = h
	b.recordLocked(Event{At: now, HoldID: id, ContentHash: sum, Outcome: OutcomeRaised, SessionID: h.SessionID})
	return h.snapshot(), nil
}

func (b *Broker) newIDLocked() (HoldID, error) {
	for i := 0; i < 64; i++ {
		var r [3]byte
		if _, err := rand.Read(r[:]); err != nil {
			return "", err
		}
		id := HoldID("ap-" + hex.EncodeToString(r[:]))
		if _, taken := b.holds[id]; !taken {
			return id, nil
		}
	}
	return "", errors.New("approval: hold id space exhausted")
}

// Await blocks until the hold is answered, expires, or ctx ends. It returns
// the ACP response to send back: Selected{OptionId} for an accepted typed
// Response, Cancelled otherwise.
func (b *Broker) Await(ctx context.Context, id HoldID) acp.RequestPermissionResponse {
	b.mu.Lock()
	h := b.holds[id]
	b.mu.Unlock()
	if h == nil {
		return cancelled()
	}
	wait := h.ExpiresAt.Sub(b.cfg.Now())
	if wait < 0 {
		wait = 0
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case resp := <-h.answer:
		return resp
	case <-timer.C:
		b.end(id, StateExpired, OutcomeExpired, "unanswered past its expiry; treated as denied")
	case <-ctx.Done():
		b.end(id, StateCancelled, OutcomeCancelled, "the request was withdrawn")
	}
	// An answer may have landed between the timer and the lock.
	select {
	case resp := <-h.answer:
		return resp
	default:
		return cancelled()
	}
}

// RequestPermission raises and awaits in one call: the ACP client side of
// session/request_permission.
func (b *Broker) RequestPermission(ctx context.Context, raw json.RawMessage) acp.RequestPermissionResponse {
	h, err := b.Raise(raw)
	if err != nil {
		b.cfg.Log.Warn("approval: request not held; answering cancelled", "err", err)
		return cancelled()
	}
	return b.Await(ctx, h.ID)
}

// Expire ends a held request as expired (its waiter's own deadline passed):
// a deny.
func (b *Broker) Expire(id HoldID) {
	b.end(id, StateExpired, OutcomeExpired, "unanswered past its expiry; treated as denied")
}

// Cancel ends a held request as cancelled (its turn or session went away).
func (b *Broker) Cancel(id HoldID) {
	b.end(id, StateCancelled, OutcomeCancelled, "the request was withdrawn")
}

func (b *Broker) end(id HoldID, st State, outcome, line string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	h := b.holds[id]
	if h == nil || h.State != StateHeld {
		return
	}
	b.endLocked(h, st, outcome, line)
}

func (b *Broker) endLocked(h *hold, st State, outcome, line string) {
	now := b.cfg.Now().UTC()
	h.State, h.Line, h.ended = st, line, now
	b.recordLocked(Event{At: now, HoldID: h.ID, ContentHash: h.ContentHash, Outcome: outcome, Reason: line, SessionID: h.SessionID})
	select {
	case h.answer <- cancelled():
	default:
	}
}

// Get returns a snapshot of one hold.
func (b *Broker) Get(id HoldID) (Hold, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	h := b.holds[id]
	if h == nil {
		return Hold{}, false
	}
	b.expireIfDueLocked(h)
	return h.snapshot(), true
}

// Pending returns the held (answerable) requests, oldest first.
func (b *Broker) Pending() []Hold {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Hold
	for _, h := range b.holds {
		b.expireIfDueLocked(h)
		if h.State == StateHeld {
			out = append(out, h.snapshot())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// Held returns a snapshot of one hold only while it is answerable: held, not
// imported, and not past its expiry. Unlike Get and Pending it changes
// nothing: a hold found past its expiry is reported as not held, but is NOT
// marked expired and no event is recorded. It is for read-only views (the
// Stage connector's list_pending) that must write nothing.
func (b *Broker) Held(id HoldID) (Hold, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	h := b.holds[id]
	if h == nil || h.Imported || h.State != StateHeld || b.cfg.Now().After(h.ExpiresAt) {
		return Hold{}, false
	}
	return h.snapshot(), true
}

func (b *Broker) expireIfDueLocked(h *hold) bool {
	if h.State == StateHeld && b.cfg.Now().After(h.ExpiresAt) {
		b.endLocked(h, StateExpired, OutcomeExpired, "unanswered past its expiry; treated as denied")
		return true
	}
	return false
}

// Answer applies a typed Response. On success the waiting ACP request is
// resolved as Selected{OptionId} and the hold is consumed. Every refusal is a
// *RefusalError, is logged, and is recorded; a refusal changes no state
// (beyond marking a hold found past its expiry as expired).
func (b *Broker) Answer(r Response) (Hold, error) {
	b.mu.Lock()
	h, refusal, err := b.answerLocked(r)
	b.mu.Unlock()
	// A refusal is recorded outside the lock: a slow ledger write (fsync) must
	// not stall every other hold. An acceptance is recorded under it, before
	// the release, so it stays single use.
	if refusal != nil {
		b.cfg.Log.Warn("approval: refused", "code", string(refusal.Code), "hold", string(refusal.HoldID),
			"principal", refusal.Principal, "source", refusal.Source, "reason", refusal.Reason)
		b.record(*refusal)
	}
	return h, err
}

func (b *Broker) answerLocked(raw Response) (Hold, *Event, error) {
	now := b.cfg.Now().UTC()
	r := raw
	shown := boundResponse(raw) // what a refusal records and says: bounded, never the raw input
	refuse := func(code Code, reason string) (Hold, *Event, error) {
		ev := b.event(shown, now, OutcomeRefused, code, reason)
		return Hold{}, &ev, &RefusalError{Code: code, HoldID: shown.HoldID, Reason: reason}
	}

	// Authority first: a caller that may not answer learns nothing about the
	// hold, not even whether it exists.
	if !b.allowed[r.Source] {
		return refuse(CodeSourceNotAllowed, fmt.Sprintf("%q is not an allowed human capture surface", shown.Source))
	}
	if !b.isOwner(r.Principal) {
		return refuse(CodeNotOwner, fmt.Sprintf("%q is not the owner; no agent or other person approves", shown.Principal))
	}
	h := b.holds[r.HoldID]
	if h == nil {
		return refuse(CodeUnknownHold, "no such request; nothing happened")
	}
	if h.Imported {
		return refuse(CodeExpiredHold, h.Line)
	}
	if b.expireIfDueLocked(h) || h.State == StateExpired || h.State == StateCancelled {
		return refuse(CodeExpiredHold, fmt.Sprintf("%s is %s; it stays denied. The agent must ask again.", h.ID, h.State))
	}
	if h.State != StateHeld {
		return refuse(CodeConsumedHold, fmt.Sprintf("%s was already answered (%s); an answer is single use", h.ID, h.State))
	}
	if subtle.ConstantTimeCompare([]byte(r.ContentHash), []byte(h.ContentHash)) != 1 {
		return refuse(CodeHashMismatch, "the answer is for a different request than the one held")
	}
	var picked *acp.PermissionOption
	for i, o := range h.Options {
		if o.OptionId == r.OptionID {
			picked = &h.Options[i]
			break
		}
	}
	if picked == nil {
		return refuse(CodeOptionNotOffered, fmt.Sprintf("option %q was not offered by %s", shown.OptionID, h.ID))
	}
	// A standing grant answers allow_once and nothing else: it can never
	// pick "always" (which would outlive the grant) or speak for a reject.
	if r.Source == SourceStandingYOLO {
		if r.Standing == "" {
			return refuse(CodeSourceNotAllowed, "a standing answer must name the grant it was given under")
		}
		if picked.Kind != acp.PermissionOptionKindAllowOnce {
			return refuse(CodeOptionNotOffered, fmt.Sprintf("a standing grant answers allow_once only, not %q", picked.Kind))
		}
	}
	// Record before release: an approval the ledger does not hold did not happen.
	ev := b.event(r, now, OutcomeSelected, "", "")
	ev.SessionID = h.SessionID
	if b.cfg.Recorder != nil {
		if err := b.cfg.Recorder.RecordApproval(ev); err != nil {
			b.cfg.Log.Error("approval: refused, record failed", "hold", r.HoldID, "err", err)
			return Hold{}, nil, &RefusalError{Code: CodeRecordFailed, HoldID: r.HoldID, Reason: "the answer could not be recorded; nothing was approved"}
		}
	}
	h.State, h.ended = StateConsumed, now
	h.answer <- acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{
		Selected: &acp.RequestPermissionOutcomeSelected{OptionId: r.OptionID},
	}}
	return h.snapshot(), nil, nil
}

// NoteUnreleased records that a consumed (accepted) hold's answer never
// reached the agent: the waiting request was cancelled or timed out first, so
// the agent was told cancelled. The event carries released=false. It is
// recorded once per hold; a hold that is not consumed is left alone.
func (b *Broker) NoteUnreleased(id HoldID, why string) {
	b.mu.Lock()
	h := b.holds[id]
	if h == nil || h.State != StateConsumed || h.unreleased {
		b.mu.Unlock()
		return
	}
	h.unreleased = true
	released := false
	ev := Event{At: b.cfg.Now().UTC(), HoldID: h.ID, ContentHash: h.ContentHash, Outcome: OutcomeUnreleased,
		Reason: why, SessionID: h.SessionID, Released: &released}
	b.mu.Unlock()
	b.cfg.Log.Warn("approval: accepted answer not released to the agent", "hold", string(id), "why", why)
	b.record(ev)
}

// maxShown bounds a caller-supplied string a refusal records or quotes.
const maxShown = 128

// bounded returns s if it is short, valid UTF-8; otherwise its first 64 bytes
// (cut at a rune boundary) and a digest of the whole, so a refusal can never
// write an attacker-sized value to the ledger.
func bounded(s string) string {
	if len(s) <= maxShown && utf8.ValidString(s) {
		return s
	}
	sum := sha256.Sum256([]byte(s))
	keep := strings.ToValidUTF8(s[:min(len(s), 64)], "")
	for len(keep) > 0 && !utf8.ValidString(keep) {
		keep = keep[:len(keep)-1]
	}
	return fmt.Sprintf("%s…(%d bytes, sha256:%s)", keep, len(s), hex.EncodeToString(sum[:8]))
}

func boundResponse(r Response) Response {
	r.HoldID = HoldID(bounded(string(r.HoldID)))
	r.ContentHash = bounded(r.ContentHash)
	r.OptionID = acp.PermissionOptionId(bounded(string(r.OptionID)))
	r.Source = Source(bounded(string(r.Source)))
	r.Standing = bounded(r.Standing)
	r.Principal = Principal{Kind: PrincipalKind(bounded(string(r.Principal.Kind))), ID: bounded(r.Principal.ID), Role: bounded(r.Principal.Role)}
	return r
}

func (b *Broker) isOwner(p Principal) bool {
	o := b.cfg.Owner
	if o.ID == "" || o.Kind != PrincipalPerson {
		return false
	}
	if p.Kind != PrincipalPerson || p.ID != o.ID {
		return false
	}
	return o.Role == "" || p.Role == o.Role
}

func (b *Broker) event(r Response, now time.Time, outcome string, code Code, reason string) Event {
	return Event{At: now, HoldID: r.HoldID, ContentHash: r.ContentHash, OptionID: string(r.OptionID),
		Principal: r.Principal.String(), Source: string(r.Source), Standing: r.Standing, Outcome: outcome, Code: code, Reason: reason}
}

// recordLocked records with the lock held (raise, expiry, cancel: events whose
// order with the state change matters). record is the same call without it.
func (b *Broker) recordLocked(e Event) { b.record(e) }

func (b *Broker) record(e Event) {
	if b.cfg.Recorder == nil {
		return
	}
	if err := b.cfg.Recorder.RecordApproval(e); err != nil {
		b.cfg.Log.Error("approval: record failed", "hold", string(e.HoldID), "outcome", e.Outcome, "err", err)
	}
}

func (b *Broker) pruneLocked(now time.Time) {
	for id, h := range b.holds {
		if !h.Imported && h.State.Terminal() && now.Sub(h.ended) > keepTerminal {
			delete(b.holds, id)
		}
	}
}

func (h *hold) snapshot() Hold {
	s := h.Hold
	s.Request = append(json.RawMessage(nil), h.Request...)
	s.Options = append([]acp.PermissionOption(nil), h.Options...)
	return s
}

func cancelled() acp.RequestPermissionResponse {
	return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{Cancelled: &acp.RequestPermissionOutcomeCancelled{}}}
}
