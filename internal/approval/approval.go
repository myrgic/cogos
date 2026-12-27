// Package approval is the typed answer to an ACP permission request.
//
// The owner's ruling (2026-12-14): approval is a type, not prose. An agent that
// wants to do something guarded asks through ACP session/request_permission;
// the kernel parks the request as a Hold, and the only thing that can release
// it with an allow is a Response: a typed record carrying
//
//   - HoldID:      which hold it answers;
//   - ContentHash: sha256 of the canonical held request, so the answer is bound
//     to exactly what was asked (a request that changed is a different hold);
//   - OptionID:    one of the options the hold offered (ACP PermissionOption);
//   - Principal:   who answered, resolved by the surface from authentication,
//     never read from the request body or a tool argument;
//   - Source:      which human-facing surface captured it.
//
// A Response is captured from the owner's own input on an owner-authenticated
// surface BEFORE any relay. It is never produced by an agent or a model and is
// never parsed from chat text: the kernel's post_message keeps refusing
// "approve ap-…" lines. No agent approves another agent (RFC §7): a principal
// that is not the owner person is refused.
//
// On acceptance the waiting ACP request is resolved as
// RequestPermissionResponse{Outcome: Selected{OptionId}}. Every other path
// refuses with a *RefusalError (unknown, expired or consumed hold; content
// hash mismatch; option not offered; principal not the owner; source not an
// allowed human surface), logs it, and records it to the Recorder. Acceptance
// is single use and is recorded before the waiter is released: if the record
// cannot be written, nothing is approved.
//
// This package knows nothing about HTTP, MCP or the kernel ledger; the
// kernel's surface (internal/engine/serve_approval_native.go) supplies the
// authenticated principal, the source, and a Recorder that writes the ledger.
package approval

import (
	"fmt"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

// HoldID names one held permission request: "ap-" and six lowercase hex
// digits, the shape the Python Stage used and the room lines show.
type HoldID string

// PrincipalKind is what kind of actor a Principal is. Only a person can be the
// owner; an agent principal is always refused (no agent approves an agent).
type PrincipalKind string

const (
	PrincipalPerson PrincipalKind = "person"
	PrincipalAgent  PrincipalKind = "agent"
)

// Principal is who answered. The capture surface builds it from the
// credential it verified (for the kernel page: the paired-device link's actor
// and role); it is never a field of any request body.
type Principal struct {
	Kind PrincipalKind
	ID   string
	Role string
}

func (p Principal) String() string {
	if p.Kind == "" && p.ID == "" {
		return ""
	}
	s := string(p.Kind) + ":" + p.ID
	if p.Role != "" {
		s += "/" + p.Role
	}
	return s
}

// Source is the surface (door) that captured the owner's answer.
type Source string

const (
	// SourcePairedDevicePage is the kernel's owner-authenticated approval page
	// (GET /v1/approvals/{id}, POST /v1/approvals/{id}/answer), authenticated
	// by a live paired-device credential of the owner. It is the only source a
	// Broker allows by default.
	SourcePairedDevicePage Source = "kernel/approval-page/paired-device"

	// The sources below are named so they can be refused by name: none of them
	// is a human-facing capture surface. A connector's post_message carries a
	// model's (or a relayed) text; an MCP tool call is made by a model.
	SourceConnectorText Source = "connector/post_message-text"
	SourceMCPTool       Source = "mcp/tool-call"

	// SourceStandingYOLO is an answer the kernel gives under a standing grant
	// the owner set from the paired approval page (room autonomy, "YOLO").
	// It is typed, not text: the Response names the grant (Standing), and a
	// Broker accepts it only for an allow_once option, never allow_always or
	// a reject, so a standing grant can never widen itself.
	SourceStandingYOLO Source = "kernel/approval-page/standing-yolo"
)

// Response is the typed approval record. See the package doc for each field.
type Response struct {
	HoldID      HoldID
	ContentHash string
	OptionID    acp.PermissionOptionId
	Principal   Principal
	Source      Source
	// Standing names the standing grant an automatic answer was given under
	// (SourceStandingYOLO only; empty for a person's own answer).
	Standing string
}

// State is a hold's lifecycle state. A kernel hold is born StateHeld and ends
// in exactly one terminal state. Imported Python holds keep their own
// terminal states (denied, superseded, grant_expired) as data.
type State string

const (
	StateHeld         State = "held"
	StateConsumed     State = "consumed"  // answered with a typed Response (single use)
	StateExpired      State = "expired"   // nobody answered in time: a deny
	StateCancelled    State = "cancelled" // the turn or session went away
	StateDenied       State = "denied"
	StateSuperseded   State = "superseded"
	StateGrantExpired State = "grant_expired"
)

// Terminal reports whether s is not answerable.
func (s State) Terminal() bool { return s != StateHeld }

// Code is the machine-readable reason a Response was refused.
type Code string

const (
	CodeUnknownHold      Code = "unknown_hold"
	CodeExpiredHold      Code = "expired_hold"
	CodeConsumedHold     Code = "consumed_hold"
	CodeHashMismatch     Code = "content_hash_mismatch"
	CodeOptionNotOffered Code = "option_not_offered"
	CodeNotOwner         Code = "principal_not_owner"
	CodeSourceNotAllowed Code = "source_not_allowed"
	CodeRecordFailed     Code = "record_failed"
)

// RefusalError is the typed refusal. errors.Is matches on Code, so callers can
// test errors.Is(err, approval.ErrExpiredHold).
type RefusalError struct {
	Code   Code
	HoldID HoldID
	Reason string
}

func (e *RefusalError) Error() string {
	if e.HoldID != "" {
		return fmt.Sprintf("approval refused (%s) for %s: %s", e.Code, e.HoldID, e.Reason)
	}
	return fmt.Sprintf("approval refused (%s): %s", e.Code, e.Reason)
}

// Is matches any *RefusalError with the same Code.
func (e *RefusalError) Is(target error) bool {
	t, ok := target.(*RefusalError)
	return ok && t.Code == e.Code
}

// Sentinels for errors.Is.
var (
	ErrUnknownHold      = &RefusalError{Code: CodeUnknownHold}
	ErrExpiredHold      = &RefusalError{Code: CodeExpiredHold}
	ErrConsumedHold     = &RefusalError{Code: CodeConsumedHold}
	ErrHashMismatch     = &RefusalError{Code: CodeHashMismatch}
	ErrOptionNotOffered = &RefusalError{Code: CodeOptionNotOffered}
	ErrNotOwner         = &RefusalError{Code: CodeNotOwner}
	ErrSourceNotAllowed = &RefusalError{Code: CodeSourceNotAllowed}
	ErrRecordFailed     = &RefusalError{Code: CodeRecordFailed}
)

// Outcome values recorded on an Event.
const (
	OutcomeSelected  = "selected"
	OutcomeRefused   = "refused"
	OutcomeRaised    = "raised"
	OutcomeExpired   = "expired"
	OutcomeCancelled = "cancelled"
	// OutcomeUnreleased: an accepted answer that never reached the agent
	// (its request was cancelled or timed out first). Released is false.
	OutcomeUnreleased = "unreleased"
)

// Event is one record of what happened to a hold. For an answer it carries all
// five Response fields plus the outcome (and, for a refusal, the code).
type Event struct {
	At          time.Time
	HoldID      HoldID
	ContentHash string
	OptionID    string
	Principal   string
	Source      string
	Standing    string
	Outcome     string
	Code        Code
	Reason      string
	SessionID   string
	// Released is set (false) only on OutcomeUnreleased.
	Released *bool
}

// Recorder persists Events (the kernel's: the hash-chained ledger). Record is
// called with the broker's lock held, so it must not call back into the
// Broker. An error on an acceptance refuses it (CodeRecordFailed) and the hold
// stays held; an error on any other event is logged.
type Recorder interface {
	RecordApproval(Event) error
}

// RecorderFunc adapts a function to Recorder.
type RecorderFunc func(Event) error

func (f RecorderFunc) RecordApproval(e Event) error { return f(e) }
