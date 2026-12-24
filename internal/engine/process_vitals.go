// process_vitals.go — the kernel observing its own process, once per tick.
//
// RFC-040 S0 samples the HOST (disk, memory, load, uptime). This samples the
// KERNEL PROCESS in the same tick and the same soft-degrade way, so the
// vitals-retention recorder keeps a history of the kernel's own cost without
// a new loop, daemon or schedule:
//
//   - CPU: cumulative user+system CPU seconds from getrusage(RUSAGE_SELF),
//     and CPU percent as the delta between consuming ticks over wall time.
//     Never `ps %cpu`, which is a decaying average and misread the
//     2026-11-30 bus re-parse incident.
//   - RSS: current resident set (Linux /proc/self/statm, macOS task_info);
//     omitted where the platform has no cheap reading.
//   - Go runtime via runtime/metrics (no stop-the-world): heap object bytes,
//     allocation rate, GC cycles per minute, goroutines.
//   - Bus read-cache per-bus resets (BusSessionManager.ReadCachePerBusResets),
//     the counter that shows the read cache thrashing again.
//
// Rates need a previous sample. Only the CONSUMING snapshot path (the
// autonomic ticker) advances the stored previous sample; the Peek path used
// by /metrics and other informational callers computes against it without
// moving it, so a scrape can never shorten the ticker's delta window — the
// same rule buildKernelHealthSnapshotPeek follows for #432.
package engine

import (
	"runtime/metrics"
	"sync"
	"sync/atomic"
	"time"
)

// ProcessVitals is the snapshot's "process_vitals" block. Every field is
// optional: absent means "not measurable here", never a fabricated zero.
type ProcessVitals struct {
	CPUSecondsTotal         *float64 `json:"cpu_seconds_total,omitempty"`
	CPUPct                  *float64 `json:"cpu_pct,omitempty"`
	RSSBytes                *uint64  `json:"rss_bytes,omitempty"`
	GoHeapBytes             *uint64  `json:"go_heap_bytes,omitempty"`
	GoAllocBytesPerSec      *float64 `json:"go_alloc_bytes_per_sec,omitempty"`
	GoGCPerMin              *float64 `json:"go_gc_per_min,omitempty"`
	Goroutines              *int64   `json:"goroutines,omitempty"`
	BusReadCacheResetsTotal *int64   `json:"bus_read_cache_resets_total,omitempty"`
}

// processCounters is one reading of the cumulative counters rates derive from.
type processCounters struct {
	at          time.Time
	cpuSeconds  float64
	cpuOK       bool
	allocBytes  uint64
	gcCycles    uint64
	heapObjects uint64
	goroutines  int64
}

var (
	processVitalsMu   sync.Mutex
	processVitalsPrev *processCounters // last CONSUMING sample

	// processVitalsBus is the bus manager whose read-cache counter is
	// reported. Set by NewServer; nil (field omitted) in CLI paths.
	processVitalsBus atomic.Pointer[BusSessionManager]

	// processCPUSeconds and processRSSBytes are platform seams
	// (process_vitals_*.go), swappable in tests.
	processCPUSeconds = cpuSecondsSelf
	processRSSBytes   = rssBytesSelf
	processNow        = time.Now
)

var runtimeMetricNames = []string{
	"/gc/heap/allocs:bytes",
	"/gc/cycles/total:gc-cycles",
	"/memory/classes/heap/objects:bytes",
	"/sched/goroutines:goroutines",
}

func readProcessCounters() processCounters {
	c := processCounters{at: processNow()}
	if s, err := processCPUSeconds(); err == nil {
		c.cpuSeconds, c.cpuOK = s, true
	}
	samples := make([]metrics.Sample, len(runtimeMetricNames))
	for i, n := range runtimeMetricNames {
		samples[i].Name = n
	}
	metrics.Read(samples)
	u := func(i int) uint64 {
		if samples[i].Value.Kind() == metrics.KindUint64 {
			return samples[i].Value.Uint64()
		}
		return 0
	}
	c.allocBytes, c.gcCycles, c.heapObjects = u(0), u(1), u(2)
	c.goroutines = int64(u(3))
	return c
}

// sampleProcessVitals reads the process counters and derives rates against
// the previous consuming sample. consume=true (the autonomic ticker only)
// stores this reading as the new previous sample.
func sampleProcessVitals(consume bool) ProcessVitals {
	cur := readProcessCounters()
	var pv ProcessVitals

	if cur.cpuOK {
		v := cur.cpuSeconds
		pv.CPUSecondsTotal = &v
	}
	if rss, err := processRSSBytes(); err == nil {
		pv.RSSBytes = &rss
	}
	heap := cur.heapObjects
	pv.GoHeapBytes = &heap
	g := cur.goroutines
	pv.Goroutines = &g
	if m := processVitalsBus.Load(); m != nil {
		r := m.ReadCachePerBusResets()
		pv.BusReadCacheResetsTotal = &r
	}

	processVitalsMu.Lock()
	prev := processVitalsPrev
	if consume {
		c := cur
		processVitalsPrev = &c
	}
	processVitalsMu.Unlock()

	if prev != nil {
		if wall := cur.at.Sub(prev.at).Seconds(); wall > 0 {
			if cur.cpuOK && prev.cpuOK && cur.cpuSeconds >= prev.cpuSeconds {
				pct := 100 * (cur.cpuSeconds - prev.cpuSeconds) / wall
				pv.CPUPct = &pct
			}
			if cur.allocBytes >= prev.allocBytes {
				rate := float64(cur.allocBytes-prev.allocBytes) / wall
				pv.GoAllocBytesPerSec = &rate
			}
			if cur.gcCycles >= prev.gcCycles {
				perMin := float64(cur.gcCycles-prev.gcCycles) * 60 / wall
				pv.GoGCPerMin = &perMin
			}
		}
	}
	return pv
}

// setProcessVitalsBus points the read-cache counter at m (NewServer).
func setProcessVitalsBus(m *BusSessionManager) { processVitalsBus.Store(m) }
