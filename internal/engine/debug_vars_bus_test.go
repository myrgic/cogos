package engine

import (
	"encoding/json"
	"expvar"
	"net/http"
	"net/http/httptest"
	"testing"
)

// readPublishedBusVars fetches /debug/vars through the real expvar handler
// and decodes the published entry into a plain map, so the test checks the
// wire keys literally instead of round-tripping through the production
// struct's own JSON tags.
func readPublishedBusVars(t *testing.T) map[string]float64 {
	t.Helper()
	rec := httptest.NewRecorder()
	expvar.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/vars", nil))
	var vars map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &vars); err != nil {
		t.Fatalf("decode /debug/vars: %v", err)
	}
	raw, ok := vars["cogos_bus_read_cache"] // literal: kernel-perf reads this key
	if !ok {
		t.Fatalf("/debug/vars missing %q", "cogos_bus_read_cache")
	}
	var got map[string]float64
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("decode cogos_bus_read_cache: %v", err)
	}
	for _, k := range []string{"per_bus_resets", "resident_bytes", "cached_buses"} {
		if _, ok := got[k]; !ok {
			t.Fatalf("cogos_bus_read_cache missing key %q; got %v", k, got)
		}
	}
	if len(got) != 3 {
		t.Errorf("cogos_bus_read_cache has %d keys, want exactly 3: %v", len(got), got)
	}
	return got
}

// The expvar must publish once, read through the latest manager, and render
// live values for every field.
func TestPublishBusDebugVars_ReportsLiveValues(t *testing.T) {
	m := NewBusSessionManager(t.TempDir())
	publishBusDebugVars(m)
	publishBusDebugVars(m) // second call must not panic on duplicate Publish

	// Populate the read cache for two buses through the real read path.
	for _, bus := range []string{"bus_a", "bus_b"} {
		writeSyntheticBusFile(t, m, bus, 1, 50)
		evs, err := m.ReadEventsSince(bus, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) != 50 {
			t.Fatalf("%s: read %d events, want 50", bus, len(evs))
		}
	}
	m.noteReadCachePerBusReset("bus_a", 10, 100)
	m.noteReadCachePerBusReset("bus_a", 10, 100)

	got := readPublishedBusVars(t)
	if got["per_bus_resets"] != 2 {
		t.Errorf("per_bus_resets = %v; want 2", got["per_bus_resets"])
	}
	if got["cached_buses"] != 2 {
		t.Errorf("cached_buses = %v; want 2", got["cached_buses"])
	}
	if want := float64(m.readCacheTotalBytes.Load()); got["resident_bytes"] <= 0 || got["resident_bytes"] != want {
		t.Errorf("resident_bytes = %v; want %v (> 0)", got["resident_bytes"], want)
	}

	// Repointing to a fresh manager (a second Server in the same process)
	// must switch what the published expvar reports, not keep the old one.
	publishBusDebugVars(NewBusSessionManager(t.TempDir()))
	after := readPublishedBusVars(t)
	for k, v := range after {
		if v != 0 {
			t.Errorf("after repoint %s = %v; want 0", k, v)
		}
	}
}

func TestSnapshotBusReadCacheVars_NilManager(t *testing.T) {
	if got := snapshotBusReadCacheVars(nil); got != (busReadCacheVars{}) {
		t.Errorf("nil manager snapshot = %+v; want zero", got)
	}
}
