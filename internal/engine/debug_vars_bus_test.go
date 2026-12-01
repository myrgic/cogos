package engine

import (
	"encoding/json"
	"expvar"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The expvar must publish once, read through the latest manager, and render
// the reset counter that noteReadCachePerBusReset bumps.
func TestPublishBusDebugVars_ReportsResets(t *testing.T) {
	m := NewBusSessionManager(t.TempDir())
	publishBusDebugVars(m)
	publishBusDebugVars(m) // second call must not panic on duplicate Publish

	m.noteReadCachePerBusReset("bus_test", 10, 100)
	m.noteReadCachePerBusReset("bus_test", 10, 100)

	rec := httptest.NewRecorder()
	expvar.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/vars", nil))
	var vars map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &vars); err != nil {
		t.Fatalf("decode /debug/vars: %v", err)
	}
	raw, ok := vars[debugVarsBusName]
	if !ok {
		t.Fatalf("/debug/vars missing %q", debugVarsBusName)
	}
	var got busReadCacheVars
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decode %s: %v", debugVarsBusName, err)
	}
	if got.PerBusResets != 2 {
		t.Errorf("per_bus_resets = %d; want 2", got.PerBusResets)
	}

	// Repointing to a fresh manager (a second Server in the same process)
	// must switch the reading, not keep the old one.
	publishBusDebugVars(NewBusSessionManager(t.TempDir()))
	if s := snapshotBusReadCacheVars(debugVarsBus.Load()); s.PerBusResets != 0 {
		t.Errorf("after repoint per_bus_resets = %d; want 0", s.PerBusResets)
	}
}

func TestSnapshotBusReadCacheVars_NilManager(t *testing.T) {
	if got := snapshotBusReadCacheVars(nil); got != (busReadCacheVars{}) {
		t.Errorf("nil manager snapshot = %+v; want zero", got)
	}
}
