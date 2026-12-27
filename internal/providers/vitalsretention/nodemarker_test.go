package vitalsretention

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// plantRow writes one raw row for metric under <base>/<dir>, optionally with a
// .node marker naming owner (owner "" = an unmarked, pre-node_id directory).
func plantRow(t *testing.T, base, dir, owner, metric string, ts time.Time, v float64) {
	t.Helper()
	if err := appendRow(base, dir, tierRaw, metric, ts, row{Ts: ts.Format(time.RFC3339Nano), V: v}); err != nil {
		t.Fatal(err)
	}
	if owner != "" {
		if err := os.WriteFile(filepath.Join(base, dir, nodeMarkerFile), []byte(owner+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// The 2026-11-30 laptop layout: one machine's history split across the
// hostnames it had over time, plus a peer's marked directory. A query for this
// node must return every legacy point and the new node_id point as one series,
// and never the peer's.
func TestWindow_FoldsLegacyHostnameDirsIntoOneNode(t *testing.T) {
	const self = "3e264177-983d-4c2c-8775-72dd6d6813d7"
	root := withWorkspace(t, self)
	base := vitalsBaseDir(root)
	now := time.Now().UTC().Truncate(time.Second)

	plantRow(t, base, "laptop.local", "", metricLoad1, now.Add(-50*time.Minute), 1)
	plantRow(t, base, "Mac", "", metricLoad1, now.Add(-40*time.Minute), 2)
	plantRow(t, base, "Mac.localdomain", "", metricLoad1, now.Add(-30*time.Minute), 3)
	plantRow(t, base, "peer-node", "peer-node", metricLoad1, now.Add(-20*time.Minute), 99)

	// A tick through the recorder writes the canonical dir and its markers.
	HandleBusEvent(ProprioBusID, &Block{BusID: ProprioBusID, Type: ProprioEventType,
		Ts:      now.Add(-10 * time.Minute).Format(time.RFC3339Nano),
		Payload: map[string]any{"host_vitals": map[string]any{"load1": float64(4)}}})

	pts, err := Window(metricLoad1, now.Add(-2*time.Hour), tierRaw)
	if err != nil {
		t.Fatal(err)
	}
	var got []float64
	for _, p := range pts {
		got = append(got, p.Value)
	}
	want := []float64{1, 2, 3, 4}
	if len(got) != len(want) {
		t.Fatalf("points = %v; want %v (legacy dirs folded in, peer excluded)", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("points = %v; want %v", got, want)
		}
	}
	if m := readMarker(filepath.Join(base, self, nodeMarkerFile)); m != self {
		t.Errorf(".node marker = %q; want %q", m, self)
	}
	if m := readMarker(filepath.Join(base, localMarkerFile)); m != self {
		t.Errorf(".local-node marker = %q; want %q", m, self)
	}
}

func TestWindow_LegacyDirsIgnoredWhenConfigured(t *testing.T) {
	root := withWorkspace(t, "node-a")
	cfgDir := filepath.Join(root, ".cog", "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, configFileName), []byte("legacy_dirs: ignore\nnode_aliases: [Mac]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ReloadConfig(root)
	base := vitalsBaseDir(root)
	now := time.Now().UTC().Truncate(time.Second)
	plantRow(t, base, "laptop.local", "", metricLoad1, now.Add(-30*time.Minute), 1)
	plantRow(t, base, "Mac", "", metricLoad1, now.Add(-20*time.Minute), 2)
	plantRow(t, base, "node-a", "node-a", metricLoad1, now.Add(-10*time.Minute), 3)

	pts, err := Window(metricLoad1, now.Add(-time.Hour), tierRaw)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 2 || pts[0].Value != 2 || pts[1].Value != 3 {
		t.Fatalf("points = %+v; want Mac (explicit alias) + node-a only", pts)
	}
}

// CLI read paths never wire a key source; they must resolve the node the
// daemon last wrote under, not today's hostname.
func TestCurrentNodeKey_UnwiredReadsLocalNodeMarker(t *testing.T) {
	const self = "node-from-daemon"
	root := withWorkspace(t, self)
	HandleBusEvent(ProprioBusID, &Block{BusID: ProprioBusID, Type: ProprioEventType,
		Ts: time.Now().UTC().Format(time.RFC3339Nano), Payload: map[string]any{"anomalies": float64(0)}})

	SetNodeKeySource(nil) // as in `cog health`
	if got := currentNodeKey(); got != self {
		t.Fatalf("unwired currentNodeKey = %q; want %q from %s", got, self, filepath.Join(vitalsBaseDir(root), localMarkerFile))
	}
}

func TestExtractMetrics_ProcessVitals(t *testing.T) {
	got := extractMetrics(map[string]any{"process_vitals": map[string]any{
		"cpu_pct": 7.5, "cpu_seconds_total": 120.0, "rss_bytes": 3.6e9, "go_heap_bytes": 6.4e8,
		"go_alloc_bytes_per_sec": 1.9e7, "go_gc_per_min": 3.0, "goroutines": 69.0, "bus_read_cache_resets_total": 0.0,
	}})
	for name, want := range map[string]float64{
		metricProcessCPUPct: 7.5, metricProcessRSSBytes: 3.6e9, metricGoroutines: 69, metricBusReadCacheResets: 0,
		metricGoAllocBytesPerSec: 1.9e7, metricGoGCPerMin: 3, metricGoHeapBytes: 6.4e8, metricProcessCPUSecondsTotal: 120,
	} {
		if got[name] != want {
			t.Errorf("%s = %v; want %v", name, got[name], want)
		}
	}
}

// A hostname change inside one 5m bucket leaves an aggregate for the same
// bucket in two directories. Window must merge them (counts add, mean is
// count-weighted, min/max span both), not keep the first and drop the rest.
// Found by the post-merge blind review of #739.
func TestWindow_MergesSameBucketAggregatesAcrossAliasDirs(t *testing.T) {
	const self = "3e264177-983d-4c2c-8775-72dd6d6813d7"
	root := withWorkspace(t, self)
	base := vitalsBaseDir(root)
	bucket := time.Now().UTC().Add(-time.Hour).Truncate(5 * time.Minute)

	plantRow(t, base, "Mac", "", metricLoad1, bucket.Add(1*time.Minute), 10)
	plantRow(t, base, "Mac.localdomain", "", metricLoad1, bucket.Add(3*time.Minute), 30)
	plantRow(t, base, "Mac.localdomain", "", metricLoad1, bucket.Add(4*time.Minute), 50)
	day := bucket.Truncate(24 * time.Hour)
	for _, dir := range []string{"Mac", "Mac.localdomain"} {
		if err := downsampleOneDay(base, dir, metricLoad1, tierRaw, tier5m, day); err != nil {
			t.Fatal(err)
		}
	}

	pts, err := Window(metricLoad1, bucket.Add(-time.Minute), tier5m)
	if err != nil {
		t.Fatal(err)
	}
	if len(pts) != 1 {
		t.Fatalf("points = %+v; want one merged bucket", pts)
	}
	p := pts[0]
	if !p.Ts.Equal(bucket) || p.Count != 3 || p.Value != 30 {
		t.Fatalf("bucket = ts %s value %v count %d; want ts %s value 30 count 3",
			p.Ts, p.Value, p.Count, bucket)
	}
	if p.Min == nil || p.Max == nil || *p.Min != 10 || *p.Max != 50 {
		t.Fatalf("min/max = %v/%v; want 10/50", p.Min, p.Max)
	}
}
