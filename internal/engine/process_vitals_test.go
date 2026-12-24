package engine

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/vitalsretention"
)

// withFakeProcessClock swaps the CPU-time and clock seams and resets the
// stored previous sample, restoring everything afterward.
func withFakeProcessClock(t *testing.T) (now *time.Time, cpu *float64) {
	t.Helper()
	n := time.Date(2026, 11, 30, 21, 0, 0, 0, time.UTC)
	c := 100.0
	origNow, origCPU := processNow, processCPUSeconds
	processNow = func() time.Time { return n }
	processCPUSeconds = func() (float64, error) { return c, nil }
	processVitalsMu.Lock()
	origPrev := processVitalsPrev
	processVitalsPrev = nil
	processVitalsMu.Unlock()
	t.Cleanup(func() {
		processNow, processCPUSeconds = origNow, origCPU
		processVitalsMu.Lock()
		processVitalsPrev = origPrev
		processVitalsMu.Unlock()
	})
	return &n, &c
}

// CPU percent comes from the CPU-time delta between CONSUMING samples; a peek
// (a /metrics scrape) reads against the last tick without moving it.
func TestSampleProcessVitals_RatesFromConsumingTicksOnly(t *testing.T) {
	now, cpu := withFakeProcessClock(t)

	first := sampleProcessVitals(true)
	if first.CPUPct != nil {
		t.Fatalf("first tick has no previous sample; cpu_pct = %v, want absent", *first.CPUPct)
	}
	if first.CPUSecondsTotal == nil || *first.CPUSecondsTotal != 100 {
		t.Fatalf("cpu_seconds_total = %v; want 100", first.CPUSecondsTotal)
	}

	*now = now.Add(30 * time.Second)
	*cpu += 3 // 3 CPU-seconds in 30 s = 10%
	peek := sampleProcessVitals(false)
	if peek.CPUPct == nil || *peek.CPUPct < 9.99 || *peek.CPUPct > 10.01 {
		t.Fatalf("peek cpu_pct = %v; want 10", peek.CPUPct)
	}

	*now = now.Add(30 * time.Second)
	*cpu += 15 // 18 CPU-seconds since the last CONSUMING tick, 60 s ago = 30%
	tick := sampleProcessVitals(true)
	if tick.CPUPct == nil || *tick.CPUPct < 29.99 || *tick.CPUPct > 30.01 {
		t.Fatalf("tick cpu_pct = %v; want 30 (the peek must not have advanced the window)", tick.CPUPct)
	}
	if tick.Goroutines == nil || *tick.Goroutines < 1 || tick.GoHeapBytes == nil || *tick.GoHeapBytes == 0 {
		t.Fatalf("runtime metrics missing: goroutines=%v heap=%v", tick.Goroutines, tick.GoHeapBytes)
	}
	if tick.GoAllocBytesPerSec == nil || tick.GoGCPerMin == nil {
		t.Fatalf("rates missing on second consuming tick: alloc=%v gc=%v", tick.GoAllocBytesPerSec, tick.GoGCPerMin)
	}
}

func TestSampleProcessVitals_ReportsReadCacheResets(t *testing.T) {
	withFakeProcessClock(t)
	m := NewBusSessionManager(t.TempDir())
	setProcessVitalsBus(m)
	t.Cleanup(func() { setProcessVitalsBus(nil) })
	m.noteReadCachePerBusReset("bus_x", 1, 1)
	pv := sampleProcessVitals(false)
	if pv.BusReadCacheResetsTotal == nil || *pv.BusReadCacheResetsTotal != 1 {
		t.Fatalf("bus_read_cache_resets_total = %v; want 1", pv.BusReadCacheResetsTotal)
	}
}

// End to end: two real tick snapshots, recorded the way the proprio bus
// handler records them, come back from GET /v1/vitals and cog_vitals_window.
func TestProcessVitals_RecordedAndQueryable(t *testing.T) {
	withVitalsWorkspace(t, "node-a")
	now, cpu := withFakeProcessClock(t)

	record := func() {
		snap := buildKernelHealthSnapshot(context.Background())
		payload, err := snapshotToPayload(snap)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := payload["process_vitals"].(map[string]any); !ok {
			t.Fatalf("snapshot payload has no process_vitals block: %v", payload)
		}
		vitalsretention.HandleBusEvent(vitalsretention.ProprioBusID, &vitalsretention.Block{
			BusID: vitalsretention.ProprioBusID, Type: vitalsretention.ProprioEventType,
			Ts: now.Format(time.RFC3339Nano), Payload: payload,
		})
	}
	*now = time.Now().UTC().Add(-2 * time.Minute)
	record()
	*now = now.Add(60 * time.Second)
	*cpu += 6 // 10% over the minute
	record()

	srv := &Server{}
	req := httptest.NewRequest(http.MethodGet, "/v1/vitals?metric=process_cpu_pct&since=1h&resolution=raw", nil)
	rec := httptest.NewRecorder()
	srv.handleVitals(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/vitals = %d: %s", rec.Code, rec.Body.String())
	}
	var resp vitalsWindowResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Points) != 1 || resp.Points[0].Value < 9.99 || resp.Points[0].Value > 10.01 {
		t.Fatalf("process_cpu_pct points = %+v; want one point at 10", resp.Points)
	}

	for _, metric := range []string{"goroutines", "go_heap_bytes", "process_cpu_seconds_total"} {
		m := &MCPServer{}
		res, _, err := m.toolVitalsWindow(context.Background(), &mcp.CallToolRequest{},
			vitalsWindowInput{Metric: metric, Since: "1h", Resolution: "raw"})
		if err != nil || res == nil || res.IsError {
			t.Fatalf("cog_vitals_window %s: err=%v res=%+v", metric, err, res)
		}
		body := res.Content[0].(*mcp.TextContent).Text
		var out vitalsWindowResponse
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatalf("decode %s: %v (%s)", metric, err, body)
		}
		if len(out.Points) != 2 {
			t.Fatalf("cog_vitals_window %s points = %d; want 2", metric, len(out.Points))
		}
	}
}
