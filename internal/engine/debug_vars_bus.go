// debug_vars_bus.go — publishes bus read-cache counters on /debug/vars.
//
// ReadCachePerBusResets (bus_session.go) was added with the 2026-11-30
// read-side fix but had no reader outside tests: a regression that re-trips
// the per-bus cap shows up only as a rate-limited WARN in serve.log. This
// exposes it, plus the cache's resident size, under the expvar name
// "cogos_bus_read_cache" so an outside sampler (the workspace's kernel-perf
// watermark tool) can read it with the rest of the runtime stats in one GET.
package engine

import (
	"expvar"
	"sync"
	"sync/atomic"
)

// debugVarsBusName is the expvar key. Kept stable: kernel-perf reads it.
const debugVarsBusName = "cogos_bus_read_cache"

var (
	// debugVarsBus points at the BusSessionManager the most recently built
	// Server registered. expvar is process-global and Publish panics on a
	// duplicate name, so the var is published once and reads through this
	// pointer; tests that build several Servers just repoint it.
	debugVarsBus     atomic.Pointer[BusSessionManager]
	debugVarsBusOnce sync.Once
)

// busReadCacheVars is the JSON shape published under debugVarsBusName.
type busReadCacheVars struct {
	PerBusResets  int64 `json:"per_bus_resets"`
	ResidentBytes int64 `json:"resident_bytes"`
	CachedBuses   int   `json:"cached_buses"`
}

// snapshotBusReadCacheVars reads the counters from m. Nil-safe so the
// expvar renders zeros before any Server exists.
func snapshotBusReadCacheVars(m *BusSessionManager) busReadCacheVars {
	if m == nil {
		return busReadCacheVars{}
	}
	m.readCacheMetaMu.Lock()
	n := len(m.readCache)
	m.readCacheMetaMu.Unlock()
	return busReadCacheVars{
		PerBusResets:  m.ReadCachePerBusResets(),
		ResidentBytes: m.readCacheTotalBytes.Load(),
		CachedBuses:   n,
	}
}

// publishBusDebugVars points the expvar at m, publishing it on first call.
func publishBusDebugVars(m *BusSessionManager) {
	debugVarsBus.Store(m)
	debugVarsBusOnce.Do(func() {
		expvar.Publish(debugVarsBusName, expvar.Func(func() any {
			return snapshotBusReadCacheVars(debugVarsBus.Load())
		}))
	})
}
