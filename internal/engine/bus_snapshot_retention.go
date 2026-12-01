// bus_snapshot_retention.go — what a rotation snapshot keeps.
//
// A snapshot carries live state, not history. Session rows are never deleted
// from the in-memory registry (the only delete is the channel-session path in
// serve_sessions_channel.go), so without pruning a snapshot grows with every
// session ever seen and eventually exceeds the snapshot size guard
// (eventsFileMaxBytes/2), at which point rotation proceeds without state.
//
// The rules below are applied ONLY when a snapshot is built. The live
// in-memory registries are not touched between rotations.
//
// All clocks are relative to `now`, the timestamp of the event whose append
// triggered the rotation, so a snapshot is a pure function of the file being
// retired. Rows whose clock cannot be determined (zero time) are kept:
// unknown is not old.
//
// Evidence per reader (who needs what from ended or expired rows):
//
//	Sessions (SessionRegistry rows)
//	  - Presence listings (GET /v1/sessions/presence, MCP list_sessions) skip
//	    ended rows unless include_ended is set; the active window is 10 min
//	    (defaultActiveWithinSeconds). include_ended is a debugging view.
//	  - The TTL reaper (cogos#423, defaultSessionReapTTL) force-ends any
//	    unended row idle for 24h, so an unended row idle far past that is a
//	    dead row the reaper would end on the next sweep; it is treated the
//	    same as an ended row.
//	  - Heartbeat and end on an unknown id answer 404 and write no event;
//	    on an ended row they answer 409 and write no event. Neither mutates
//	    state, so dropping an old ended row only changes the status code of a
//	    request that was already rejected.
//	  - Re-register of an ended id starts a fresh lifecycle (ApplyRegister
//	    clears the ended fields), so a dropped row is indistinguishable from
//	    a never-seen id there.
//	  Rule: keep a row iff its last contact (LastSeen, which end and reap
//	  set to the end time) is within Sessions of now.
//
//	Fork lineage (ForkRegistry)
//	  - ForkChildren and GCRootExpiry already ignore entries whose
//	    expiresAt has passed (7 days from the fork point, or PinnedUntil).
//	  - ForkAncestors walks byChild ignoring expiry, so lineage of a session
//	    that still exists must survive even when its own fork entry expired.
//	  Rule: children[parent] keeps unexpired entries. byChild keeps an entry
//	  iff it is unexpired OR its child session row is kept, plus every
//	  ancestor entry on the chain above a kept child, so ForkAncestors of any
//	  retained session returns the same chain it did before pruning.
//
//	Handoffs (HandoffRegistry rows)
//	  - ApplyClaim answers already_claimed for claimed/completed rows,
//	    ttl_expired for an expired open row, offer_not_found when absent.
//	    ApplyComplete needs the row to be claimed. Claim and complete both
//	    arrive within a handoff's TTL (default 3600s) in practice.
//	  - List views (HTTP and MCP) and the peer-awareness OPEN HANDOFFS
//	    section only surface rows touched inside the query window (minutes).
//	  - An open offer with no TTL never expires and stays claimable, so it
//	    is live state and is always kept.
//	  Rule: keep a row iff open-without-expiry, or its latest of created,
//	  claimed, completed and expires time is within Handoffs of now.
//
//	Peer echo-risk memory (bus_peer_awareness render set)
//	  - echoRiskPeersForSid reads the set of peers ever rendered to a sid and
//	    only sets a boolean echo_risk flag on peer-overlap sources; the
//	    query's own window is 15 minutes (DefaultPeerAwarenessWindow).
//	  - A sid that has not rendered for longer than session retention is not
//	    a live receiver (its session row is gone too).
//	  Rule: keep a sid's peer set iff its latest render beacon is within
//	  PeerRender of now.
//
// Restart-after-rotation versus no-restart: between rotations the in-memory
// registries still hold every row. After a rotation plus restart, rows
// outside the windows above are gone. The listed differences are confined to
// include_ended listings, 404 versus 409 on writes that were rejected
// anyway, and the heuristic echo_risk flag for sids dormant past PeerRender.
package engine

import (
	"sort"
	"time"
)

// BusSnapshotRetention declares how long each kind of state survives in a
// rotation snapshot. It is the single place to tune snapshot pruning.
type BusSnapshotRetention struct {
	// Sessions is how long a session row (ended or not) survives after its
	// last contact. Twice the default fork retention (7 days) so a fork
	// child outlives its fork entry, and far past the 24h reaper TTL.
	Sessions time.Duration
	// Handoffs is how long a closed, claimed-and-abandoned or expired
	// handoff survives after its latest activity.
	Handoffs time.Duration
	// PeerRender is how long a receiving sid's echo-risk peer set survives
	// after its latest render beacon.
	PeerRender time.Duration
}

// DefaultBusSnapshotRetention is the production retention policy.
var DefaultBusSnapshotRetention = BusSnapshotRetention{
	Sessions:   14 * 24 * time.Hour,
	Handoffs:   30 * 24 * time.Hour,
	PeerRender: 14 * 24 * time.Hour,
}

// busSnapshotRetention is the policy snapshot builders apply. Tests override
// it; nothing else writes it.
var busSnapshotRetention = DefaultBusSnapshotRetention

// busNow is the clock stamped on appended events (and hence the pruning
// reference time of a snapshot). Tests override it to age history.
var busNow = time.Now

// sessionLastContact is the retention clock of a session row.
func sessionLastContact(s *SessionState) time.Time {
	t := s.LastSeen
	if s.EndedAt.After(t) {
		t = s.EndedAt
	}
	if t.IsZero() {
		t = s.RegisteredAt
	}
	return t
}

// pruneSessionRows returns the rows kept under the Sessions window and the
// set of their ids.
func pruneSessionRows(rows []SessionState, now time.Time, keepFor time.Duration) ([]SessionState, map[string]bool) {
	cutoff := now.Add(-keepFor)
	kept := make([]SessionState, 0, len(rows))
	ids := make(map[string]bool, len(rows))
	for i := range rows {
		if t := sessionLastContact(&rows[i]); !t.IsZero() && t.Before(cutoff) {
			continue
		}
		kept = append(kept, rows[i])
		ids[rows[i].SessionID] = true
	}
	return kept, ids
}

// pruneForkSnapshot applies the fork rules (see file header) given the set of
// retained session ids.
func pruneForkSnapshot(fs forkSnapshot, keepSessions map[string]bool, now time.Time) forkSnapshot {
	live := func(e forkSnapshotEntry) bool {
		exp, err := parseBusTS(e.ExpiresAt)
		return err != nil || now.Before(exp)
	}
	out := forkSnapshot{
		Children: map[string][]forkSnapshotEntry{},
		ByChild:  map[string]forkSnapshotEntry{},
	}
	parents := make([]string, 0, len(fs.Children))
	for p := range fs.Children {
		parents = append(parents, p)
	}
	sort.Strings(parents)
	for _, p := range parents {
		for _, e := range fs.Children[p] {
			if live(e) {
				out.Children[p] = append(out.Children[p], e)
			}
		}
	}
	// byChild: unexpired, or child retained, then the ancestor chain above
	// every kept entry (ForkAncestors walks to the root regardless of expiry).
	const maxDepth = 100 // ForkAncestors' own bound
	for c, e := range fs.ByChild {
		if !live(e) && !keepSessions[c] {
			continue
		}
		cur := c
		for depth := 0; depth < maxDepth; depth++ {
			ent, ok := fs.ByChild[cur]
			if !ok {
				break
			}
			if _, done := out.ByChild[cur]; done {
				break
			}
			out.ByChild[cur] = ent
			cur = ent.Body.ParentSessionID
		}
	}
	return out
}

// handoffClock is the retention clock of a handoff: its latest recorded
// activity or expiry.
//
// Expiry is CreatedAt+TTL when ExpiresAt is unset: offers rebuilt by replay
// carry created_at in their payload and so come back with ExpiresAt zero.
func handoffClock(h *HandoffState) time.Time {
	t := h.CreatedAt
	exp := h.ExpiresAt
	if exp.IsZero() && h.TTLSeconds > 0 {
		exp = h.CreatedAt.Add(time.Duration(h.TTLSeconds) * time.Second)
	}
	for _, c := range []time.Time{h.ClaimedAt, h.CompletedAt, exp} {
		if c.After(t) {
			t = c
		}
	}
	return t
}

// pruneHandoffRows applies the handoff rule (see file header).
func pruneHandoffRows(rows []HandoffState, now time.Time, keepFor time.Duration) []HandoffState {
	cutoff := now.Add(-keepFor)
	kept := make([]HandoffState, 0, len(rows))
	for i := range rows {
		h := &rows[i]
		if h.State == HandoffStateOpen && h.TTLSeconds <= 0 {
			kept = append(kept, *h)
			continue
		}
		if t := handoffClock(h); !t.IsZero() && t.Before(cutoff) {
			continue
		}
		kept = append(kept, *h)
	}
	return kept
}
