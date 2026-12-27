package engine

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Issue #743: a handoff rebuilt from the bus (plain replay or a rotation
// snapshot) must expire at created_at + ttl_seconds, exactly as the live
// offer path computes it. Before the fix, replay left ExpiresAt zero
// whenever the payload carried created_at, so an expired open offer came
// back listable and claimable after a kernel restart.

// offerPayload is the payload shape both live offer paths put on the bus.
func offerPayload(id string, createdAt time.Time, ttl int) map[string]interface{} {
	return map[string]interface{}{
		"handoff_id":   id,
		"from_session": "offerer",
		"reason":       "r",
		"ttl_seconds":  ttl,
		"created_at":   createdAt.UTC().Format(time.RFC3339Nano),
		"task":         map[string]interface{}{"title": "T", "goal": "G", "next_steps": []interface{}{"s"}},
	}
}

const (
	expiredOfferID = "ho-expired"
	freshOfferID   = "ho-fresh"
)

// appendExpiryOffers writes one offer whose TTL lapsed ten minutes ago and
// one that is good for another hour.
func appendExpiryOffers(t *testing.T, m *BusSessionManager) {
	t.Helper()
	now := time.Now()
	for _, o := range []struct {
		id      string
		created time.Time
		ttl     int
	}{
		{expiredOfferID, now.Add(-11 * time.Minute), 60},
		{freshOfferID, now, 3600},
	} {
		if _, err := m.AppendEvent(BusHandoffs, EvtHandoffOffer, "offerer", offerPayload(o.id, o.created, o.ttl)); err != nil {
			t.Fatalf("append offer %s: %v", o.id, err)
		}
	}
}

// restartHandoffs swaps the server's registry for one rebuilt from its bus,
// as a restarted kernel (or a fresh `cog mcp` process) would.
func restartHandoffs(t *testing.T, srv *Server) {
	t.Helper()
	reg := NewHandoffRegistry()
	if err := ReplayHandoffRegistry(srv.busSessions, reg); err != nil {
		t.Fatalf("replay: %v", err)
	}
	srv.handoffRegistry = reg
}

// assertReplayedExpiry checks expiry, the open list and claimability through
// the HTTP surface.
func assertReplayedExpiry(t *testing.T, srv *Server, ts *httptest.Server) {
	t.Helper()
	for _, id := range []string{expiredOfferID, freshOfferID} {
		row, ok := srv.handoffRegistry.Get(id)
		if !ok {
			t.Fatalf("%s missing after replay", id)
		}
		if want := handoffExpiry(row.CreatedAt, row.TTLSeconds); !row.ExpiresAt.Equal(want) || want.IsZero() {
			t.Errorf("%s ExpiresAt = %v, want created_at+ttl = %v", id, row.ExpiresAt, want)
		}
	}

	resp, err := http.Get(ts.URL + "/v1/handoffs?state=open")
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Handoffs []HandoffState `json:"handoffs"`
	}
	decodeJSON(t, resp, &list)
	open := map[string]bool{}
	for _, h := range list.Handoffs {
		open[h.HandoffID] = true
	}
	if open[expiredOfferID] {
		t.Errorf("expired offer listed as open after replay")
	}
	if !open[freshOfferID] {
		t.Errorf("unexpired offer not listed as open after replay: %v", open)
	}

	expired := postJSON(t, ts.URL+"/v1/handoffs/"+expiredOfferID+"/claim",
		map[string]any{"claiming_session": "replay-claimant-session"})
	body, _ := jsonReadAll(expired)
	expired.Body.Close()
	if expired.StatusCode != http.StatusConflict || !strings.Contains(body, "ttl_expired") {
		t.Errorf("claim expired: status = %d, want 409 ttl_expired (%s)", expired.StatusCode, body)
	}

	fresh := postJSON(t, ts.URL+"/v1/handoffs/"+freshOfferID+"/claim",
		map[string]any{"claiming_session": "replay-claimant-session"})
	body, _ = jsonReadAll(fresh)
	fresh.Body.Close()
	if fresh.StatusCode != http.StatusOK {
		t.Errorf("claim fresh: status = %d, want 200 (%s)", fresh.StatusCode, body)
	}
}

func TestHandoffReplay_ExpiryFromCreatedAt(t *testing.T) {
	srv, ts := newSessionsTestServer(t)
	appendExpiryOffers(t, srv.busSessions)
	restartHandoffs(t, srv)
	assertReplayedExpiry(t, srv, ts)
}

func TestHandoffReplay_ExpiryAcrossRotationSnapshot(t *testing.T) {
	setRotationThreshold(t, 64*1024)
	srv, ts := newSessionsTestServer(t)
	appendExpiryOffers(t, srv.busSessions)
	// Push the offers out of the live file so replay has only the snapshot.
	driveUntilRotations(t, srv.busSessions, BusHandoffs, 1, 0, func(int) genEvent {
		return genEvent{"handoff.note", "offerer", map[string]interface{}{"filler": fillerText}}
	})
	events, err := srv.busSessions.ReadEvents(BusHandoffs)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Type == EvtHandoffOffer {
			t.Fatalf("offer still in the live file; snapshot path not exercised")
		}
	}
	restartHandoffs(t, srv)
	assertReplayedExpiry(t, srv, ts)
}

// Snapshots written by kernels before the fix carry rows with ExpiresAt
// zero; restoring one must still derive expiry.
func TestHandoffReplay_ExpiryFromLegacySnapshot(t *testing.T) {
	srv, ts := newSessionsTestServer(t)
	now := time.Now().UTC()
	rows := []HandoffState{
		{HandoffID: expiredOfferID, FromSession: "offerer", State: HandoffStateOpen,
			CreatedAt: now.Add(-11 * time.Minute), TTLSeconds: 60},
		{HandoffID: freshOfferID, FromSession: "offerer", State: HandoffStateOpen,
			CreatedAt: now, TTLSeconds: 3600},
	}
	state, err := toStateMap(handoffsSnapshotState{Handoffs: rows})
	if err != nil {
		t.Fatal(err)
	}
	snap := BusBlock{Type: EvtBusSnapshot, Payload: map[string]interface{}{
		"kind":             snapshotKindHandoffsV1,
		"snapshot_version": float64(BusSnapshotVersion),
		"state":            state,
	}}
	reg := NewHandoffRegistry()
	applyHandoffEvents(reg, []BusBlock{snap})
	srv.handoffRegistry = reg
	assertReplayedExpiry(t, srv, ts)
}
