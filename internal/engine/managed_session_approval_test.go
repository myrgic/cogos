package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/myrgic/cogos/internal/approval"
)

// The Hermes driver's session/request_permission is a broker hold when the
// typed approval surface is on, and nothing but the owner's typed Response
// can select an option. When it is off, nothing can: the request denies on
// cancel or timeout.

var approvalTestOwner = approval.Principal{Kind: approval.PrincipalPerson, ID: oauthActor, Role: "owner"}

func typedApprovalDriver(t *testing.T, permTO time.Duration) (*HermesACPDriver, *approval.Broker) {
	t.Helper()
	b := approval.NewBroker(approval.Config{Owner: approvalTestOwner})
	d := fakeHermesDriver(t, func(c *HermesACPDriverConfig) {
		c.Approvals = b
		if permTO > 0 {
			c.PermissionTimeout = permTO
		}
	})
	return d, b
}

type parkedPerm struct {
	RequestID   string `json:"request_id"`
	HoldID      string `json:"hold_id"`
	ContentHash string `json:"content_hash"`
	AnswerAt    string `json:"answer_at"`
}

func promptForPermission(t *testing.T, d *HermesACPDriver) (*HermesACPSession, ManagedSessionEvent, parkedPerm) {
	t.Helper()
	s, err := d.Create(context.Background(), HermesACPOpts{Cwd: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Prompt(json.RawMessage(`"permission to write"`)); err != nil {
		t.Fatal(err)
	}
	ev := waitEvent(t, s, 0, kind(MSEventPermissionRequest))
	var p parkedPerm
	_ = json.Unmarshal(ev.Data, &p)
	return s, ev, p
}

func TestHermesACPDriver_TypedApprovalResolvesHold(t *testing.T) {
	d, b := typedApprovalDriver(t, 0)
	s, req, p := promptForPermission(t, d)
	if p.HoldID == "" || p.ContentHash == "" || p.AnswerAt != "/v1/approvals/"+p.HoldID {
		t.Fatalf("permission request event = %s", req.Data)
	}
	h, ok := b.Get(approval.HoldID(p.HoldID))
	if !ok || h.State != approval.StateHeld || h.ContentHash != p.ContentHash || h.Title != "write file" {
		t.Fatalf("broker hold = %+v %v", h, ok)
	}
	if info := s.Info(); len(info.PendingPermissions) != 1 || info.PendingPermissions[0].HoldID != p.HoldID {
		t.Fatalf("info = %+v", info.PendingPermissions)
	}
	// The untyped route refuses the allow and names the typed path.
	err := s.ResolvePermission(p.RequestID, "allow")
	var te *PermissionTypedOnlyError
	if !errors.As(err, &te) || te.HoldID != p.HoldID || !strings.Contains(err.Error(), "/v1/approvals/"+p.HoldID) {
		t.Fatalf("untyped allow: %v", err)
	}
	if st, _ := managedSessionStatus(err); st != http.StatusForbidden {
		t.Fatalf("untyped allow maps to %d", st)
	}
	// A non-owner answer is refused and changes nothing.
	if _, err := b.Answer(approval.Response{HoldID: h.ID, ContentHash: h.ContentHash, OptionID: "allow",
		Principal: approval.Principal{Kind: approval.PrincipalAgent, ID: "cog"}, Source: approval.SourcePairedDevicePage}); !errors.Is(err, approval.ErrNotOwner) {
		t.Fatalf("agent answer: %v", err)
	}
	// The owner's typed answer resolves the agent's request with that option.
	if _, err := b.Answer(approval.Response{HoldID: h.ID, ContentHash: h.ContentHash, OptionID: "allow",
		Principal: approvalTestOwner, Source: approval.SourcePairedDevicePage}); err != nil {
		t.Fatal(err)
	}
	res := waitEvent(t, s, req.Seq, kind(MSEventPermissionResolved))
	if !strings.Contains(string(res.Data), `"by":"owner"`) || !strings.Contains(string(res.Data), `"option_id":"allow"`) {
		t.Fatalf("resolved = %s", res.Data)
	}
	up := waitEvent(t, s, req.Seq, func(ev ManagedSessionEvent) bool {
		return ev.Kind == MSEventSessionUpdate && strings.Contains(string(ev.Data), "permission:selected:allow")
	})
	waitEvent(t, s, up.Seq, kind(MSEventTurnEnd))
	if len(s.Info().PendingPermissions) != 0 {
		t.Fatal("answered request still pending")
	}
}

func TestHermesACPDriver_TypedApprovalCancelEndsHold(t *testing.T) {
	d, b := typedApprovalDriver(t, 0)
	s, req, p := promptForPermission(t, d)
	if err := s.ResolvePermission(p.RequestID, ""); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, s, req.Seq, func(ev ManagedSessionEvent) bool {
		return ev.Kind == MSEventSessionUpdate && strings.Contains(string(ev.Data), "permission:cancelled:")
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if h, _ := b.Get(approval.HoldID(p.HoldID)); h.State == approval.StateCancelled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the hold outlived its cancelled request")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := b.Answer(approval.Response{HoldID: approval.HoldID(p.HoldID), ContentHash: p.ContentHash, OptionID: "allow",
		Principal: approvalTestOwner, Source: approval.SourcePairedDevicePage}); !errors.Is(err, approval.ErrExpiredHold) {
		t.Fatalf("answer after cancel: %v", err)
	}
}

func TestHermesACPDriver_TypedApprovalTimeoutDenies(t *testing.T) {
	d, b := typedApprovalDriver(t, 50*time.Millisecond)
	s, req, p := promptForPermission(t, d)
	waitEvent(t, s, req.Seq, func(ev ManagedSessionEvent) bool {
		return ev.Kind == MSEventSessionUpdate && strings.Contains(string(ev.Data), "permission:cancelled:")
	})
	if h, _ := b.Get(approval.HoldID(p.HoldID)); h.State != approval.StateExpired {
		t.Fatalf("hold after timeout = %s", h.State)
	}
}

// approval.native off: no broker, no hold, and nothing can allow. The request
// denies (resolves cancelled) at the timeout; it neither hangs nor allows.
func TestHermesACPDriver_NoBrokerDeniesOnTimeout(t *testing.T) {
	d := fakeHermesDriver(t, func(c *HermesACPDriverConfig) { c.PermissionTimeout = 80 * time.Millisecond })
	s, req, p := promptForPermission(t, d)
	if p.HoldID != "" {
		t.Fatalf("a hold with no broker: %s", req.Data)
	}
	err := s.ResolvePermission(p.RequestID, "allow")
	if !errors.Is(err, ErrPermissionTypedOnly) || !strings.Contains(err.Error(), "approval.native is off") {
		t.Fatalf("untyped allow with no broker: %v", err)
	}
	res := waitEvent(t, s, req.Seq, kind(MSEventPermissionResolved))
	if !strings.Contains(string(res.Data), `"outcome":"cancelled"`) || !strings.Contains(string(res.Data), `"by":"timeout"`) {
		t.Fatalf("resolved = %s", res.Data)
	}
	waitEvent(t, s, req.Seq, func(ev ManagedSessionEvent) bool {
		return ev.Kind == MSEventSessionUpdate && strings.Contains(string(ev.Data), "permission:cancelled:")
	})
}

// The kernel hands its broker to the managed-session driver exactly when the
// surface is on.
func TestApprovalNative_ManagedSessionDriverUsesBroker(t *testing.T) {
	on := newApprovalEnv(t, true)
	if on.srv.managedSessions.cfg.Approvals == nil || on.srv.managedSessions.cfg.Approvals != on.srv.ApprovalBroker() {
		t.Fatal("approval.native on: the driver does not park in the kernel's broker")
	}
	off := newApprovalEnv(t, false)
	if off.srv.managedSessions.cfg.Approvals != nil {
		t.Fatal("approval.native off: the driver has a broker")
	}
}

// OnHeld sees each hold once raised; an answer it gives through the broker
// releases the agent like an owner's, and the ring names who answered.
// WaitFromHold makes the hold's own deadline the wait.
func TestHermesACPDriver_OnHeldAndWaitFromHold(t *testing.T) {
	b := approval.NewBroker(approval.Config{Owner: approvalTestOwner, TTL: 40 * time.Millisecond,
		Allowed: []approval.Source{approval.SourcePairedDevicePage, approval.SourceStandingYOLO}})
	var seen []approval.HoldID
	d := fakeHermesDriver(t, func(c *HermesACPDriverConfig) {
		c.Approvals, c.PermissionTimeout, c.WaitFromHold = b, time.Hour, true
		c.OnHeld = func(_, room string, h approval.Hold) string {
			seen = append(seen, h.ID)
			return ""
		}
	})
	// Not answered: the hold's 40ms deadline, not the hour, ends it.
	s, req, p := promptForPermission(t, d)
	waitEvent(t, s, req.Seq, func(ev ManagedSessionEvent) bool {
		return ev.Kind == MSEventSessionUpdate && strings.Contains(string(ev.Data), "permission:cancelled:")
	})
	if len(seen) != 1 || string(seen[0]) != p.HoldID {
		t.Fatalf("OnHeld saw %v, want %s", seen, p.HoldID)
	}

	// Answered by the hook under a standing grant.
	b2 := approval.NewBroker(approval.Config{Owner: approvalTestOwner,
		Allowed: []approval.Source{approval.SourcePairedDevicePage, approval.SourceStandingYOLO}})
	d2 := fakeHermesDriver(t, func(c *HermesACPDriverConfig) {
		c.Approvals, c.WaitFromHold = b2, true
		c.OnHeld = func(_, room string, h approval.Hold) string {
			if _, err := b2.Answer(approval.Response{HoldID: h.ID, ContentHash: h.ContentHash, OptionID: h.Options[0].OptionId,
				Principal: approvalTestOwner, Source: approval.SourceStandingYOLO, Standing: "yolo-test"}); err != nil {
				t.Errorf("standing answer: %v", err)
				return ""
			}
			return "standing:yolo-test"
		}
	})
	s2, req2, _ := promptForPermission(t, d2)
	res := waitEvent(t, s2, req2.Seq, kind(MSEventPermissionResolved))
	if !strings.Contains(string(res.Data), `"outcome":"selected"`) || !strings.Contains(string(res.Data), `"by":"standing:yolo-test"`) {
		t.Fatalf("resolved = %s", res.Data)
	}
}
