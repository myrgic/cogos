// bus_session.go — per-bus session manager + hash-chained event log.
//
// Track 5 Phase 3: this is where the `/v1/bus/*` HTTP surface lives in
// engine. Storage layout:
//
//	{workspace}/.cog/.state/buses/
//	  registry.json                     — bus metadata catalogue
//	  {bus_id}/events.jsonl             — append-only hash chain (one CogBlock/line)
//
// Bus events use pkg/cogfield.Block as the wire type; the hash chain is
// per-bus (distinct from the ledger chain in ledger.go — do NOT merge).
//
// Byte-compat matters here: the canonical form used for hash computation and
// the event JSON shape must stay identical across releases, since the bridge
// at cog-sandbox-mcp/src/cog_sandbox_mcp/tools/cogos_bridge.py reads:
//
//	{v: 2, bus_id, seq, ts, from, type, payload, prev_hash?, prev?, hash}
package engine

import (
	"bufio"
	"bytes"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/myrgic/cogos/pkg/filelock"
	"github.com/myrgic/cogos/pkg/pathsafe"
	"github.com/myrgic/cogos/pkg/substrate/cogfield"
)

// eventsFileMaxBytes is the size threshold that triggers a size-based rotation
// of events.jsonl.  When an append causes the file to reach or exceed this
// limit the file is renamed to events.<timestamp>.jsonl and a fresh
// events.jsonl is opened.  Exposed as a var (not const) so tests can override
// it without build-tag gymnastics; reset to the default in t.Cleanup.
var eventsFileMaxBytes int64 = 64 * 1024 * 1024 // 64 MB

// maxReadCacheBuses bounds how many buses' busReadCache entries
// ReadEventsSince keeps resident at once. Without a cap, readCache grows
// with the number of distinct buses ever read — one fully-parsed event
// history plus a seen map[int]bool each — and never shrinks; on a node with
// hundreds of buses that is an unbounded-memory trade for the unbounded-CPU
// bug this cache exists to fix (#561). Least-recently-*touched* bus is
// evicted once the count would exceed this. Exposed as a var so tests can
// shrink it without needing hundreds of buses to exercise eviction.
//
// Kept alongside maxReadCacheTotalBytes below, not superseded by it:
// maxReadCacheTotalBytes is what actually bounds retained memory now, but a
// large number of buses each holding only a small busReadCache still costs
// real per-entry overhead the byte accounting doesn't model — a map entry,
// a *sync.Mutex, a seen map header, an LRU list element — so this remains a
// cheap O(1) guard against unbounded entry COUNT even when every individual
// entry is tiny (myrgic/cogos#561 follow-up review).
var maxReadCacheBuses = 256

// maxReadCacheEventsPerBus bounds how many parsed events a single bus's
// busReadCache entry may retain. A bus is normally bounded by
// eventsFileMaxBytes (rotation clears its cache), but a very high volume of
// small events can still accumulate a large in-memory parsed slice before
// rotation triggers on byte size. Once a bus's cache would exceed this,
// the entry is dropped after answering the current call — see
// ReadEventsSince. Exposed as a var for the same reason as
// maxReadCacheBuses.
//
// This is a COUNT bound, not a memory bound, and does not by itself prevent
// unbounded cache growth: a single oversized event is count=1, sits far
// under this cap, and stays resident indefinitely (myrgic/cogos#561 review).
// Kept anyway, alongside maxReadCacheBytesPerBus below, as a cheap guard on
// the seen map's growth under high EVENT VOLUME (many small events), which
// the byte cap doesn't directly limit — a large number of tiny events could
// stay under the byte cap while still growing seen unboundedly. The byte cap
// is what actually bounds retained memory; this one bounds entry count in
// the dedup map. Nothing on the write path bounds a single event's payload
// size — that's myrgic/cogos#565, not this cache.
//
// Sizing (measured 2026-11-30 on the live buses, sizes/counts only): average
// line sizes run ~490-690 bytes on the hot buses (bus_peer_awareness 494,
// presence 621, bus_traces 614, bus_sessions 607), and they carried 59k-99k
// events while still under the 64 MB rotation threshold. The old 50_000 cap
// therefore tripped on every read and forced a full re-parse from offset 0.
// The cap must sit above the most events a rotation-sized file can hold:
// 64 MiB / ~200 B (a near-minimal event line) is ~335k, so 400_000 leaves
// headroom. The byte cap, not this count, is the memory bound.
// Enforced by TestReadCacheCapsExceedRotationThreshold.
var maxReadCacheEventsPerBus = 400_000

// maxReadCacheBytesPerBus bounds the approximate retained size, in bytes, of
// a single bus's busReadCache.events. maxReadCacheEventsPerBus above counts
// EVENTS, not bytes: a single event with an oversized payload is count=1,
// far under that cap, and would sit resident in the cache indefinitely with
// no path ever reclaiming it (myrgic/cogos#561 review). This cap closes that
// gap by tracking the sum of each retained line's raw byte length (the
// length already in hand during the scan in ReadEventsSince, not a deep
// measurement of the parsed struct's heap footprint) as events are folded
// into the cache, and resetting the entry — same as the count cap — once the
// running total would exceed this bound.
//
// Default is 1.5x eventsFileMaxBytes (96 MiB). The cache counts raw line
// bytes, and rotation fires only after an append pushes the file to
// eventsFileMaxBytes, so a bus can briefly hold eventsFileMaxBytes plus one
// event. With the cap equal to the rotation threshold (the previous setting)
// a bus at ~64 MB tripped the cap on every read; the cap must be strictly
// above the threshold so a bus rotates before it can outgrow its cache. It
// still bounds a single pathological oversized event. Exposed as a var for
// the same reason as maxReadCacheBuses.
//
// Ingress-side bounding of a single event's payload size is deliberately out
// of scope here — that is myrgic/cogos#565. This cap only bounds what the
// READ cache retains after the fact.
//
// Kept alongside maxReadCacheTotalBytes below, not superseded by it: the
// global budget bounds the sum across all buses, but without a per-bus
// ceiling too, one pathological bus could alone consume the entire global
// budget and starve every other bus's cache via LRU eviction. This cap
// keeps that failure localized to one bus no matter how the global budget
// is sized.
var maxReadCacheBytesPerBus int64 = 96 * 1024 * 1024

// maxReadCacheTotalBytes bounds the sum of busReadCache.bytes across EVERY
// cached bus combined, and is enforced by evicting least-recently-used
// buses (via evictReadCacheLocked, the same path maxReadCacheBuses uses),
// not by resetting one bus's own entry.
//
// The three bounds above this one are each individually defensible but
// compose MULTIPLICATIVELY: maxReadCacheBuses (256) times
// maxReadCacheBytesPerBus (64 MiB) is a 16 GiB worst case, on a kernel
// whose actual RSS runs a few GB and sawtooths under normal operation. A
// ceiling nobody would ever want to actually reach isn't doing protective
// work — it's a bound in name only (myrgic/cogos#561 review). This field
// closes that gap by capping the total directly, so the real worst case is
// this number, full stop, regardless of how many buses are involved or how
// the per-bus caps are configured.
//
// Default: 768 MiB (raised from 512 MiB with the per-bus caps). The live
// working set of hot buses, just under rotation, is ~63 MB (bus_traces),
// ~58 MB (bus_sessions), ~40 MB (bus_chat_system_capabilities), ~37 MB
// (presence), ~63 MB (bus_chat_http), plus ~30 MB of smaller buses: about
// 290 MB raw at steady state and ~350 MB when all five are near rotation.
// At 512 MiB that is under budget but with little margin, and a single
// extra hot bus would make the global LRU evict a hot bus on every read,
// reproducing the same re-parse thrash one level up. 768 MiB keeps >2x
// margin over the measured working set. The rest of this comment is the
// original justification for the previous 512 MiB figure. Chosen against the kernel's actual working set, not as
// a round theoretical number: the #561 issue's own pprof evidence describes
// a 1.3 GB on-disk bus store under ~30 concurrent pollers, and a kernel RSS
// in the low-single-digit GB range. 512 MiB is a small, real fraction of
// that RSS (so it cannot itself become the sawtooth's next driver) while
// still being generous relative to typical per-bus cache size: at the
// 64 MiB per-bus cap, 8 simultaneously-maxed-out buses exhaust it, which is
// headroom enough for the observed ~30-poller concurrency (most buses in
// practice run far smaller than the pathological per-bus cap; only a
// minority approach it at once). If this number needs raising later, that
// should be a deliberate call against a fresh RSS measurement, not a guess.
//
// Exposed as a var (not const) so tests can shrink it without needing
// hundreds of MB of fixture data to exercise eviction.
var maxReadCacheTotalBytes int64 = 768 * 1024 * 1024

// busArchiveRetention declares, per bus, how many rotated events.<ts>.jsonl
// archives to keep.  Rotation without retention grows without bound: on one
// long-running node the `traces` bus reached 11.2 GB across 173 archives with
// nothing ever reclaiming them, and the accumulated bus directory was the
// largest writer on the machine.
//
// Retention is deliberately declared PER BUS rather than as a global default,
// because different buses stand in different relationships to the substrate.
// Trace and telemetry buses are disposable instrumentation — the current window
// is the only part anyone reads.  Chat and MCP buses carry conversation
// content, which is ground truth and must never be reclaimed on a timer.  A
// global default would have to pick one of those and be wrong for the other.
//
// "chat" and "mcp" are listed here with the busArchiveKeepAll sentinel rather
// than being left out of the map. Before myrgic/cogos#562, an absent entry
// meant "keep everything" — the map's only fallback — so chat/MCP's
// never-prune guarantee was true only as an accident of every OTHER
// undeclared bus also defaulting to unlimited. #562 tightened that fallback
// to defaultArchiveRetention below (undeclared buses were the actual growth
// driver: 691 buses on one node, all but three families falling through to
// "keep forever"), which means "must never be reclaimed on a timer" can no
// longer be true by default — it has to be a DECLARATION, same as every
// other bus's retention, or these would start getting pruned like everything
// else. Any other bus family with the same ground-truth property must be
// added here explicitly; the fallback below is deliberately not safe for
// that case.
//
// Exposed as a var (not const) so tests can override it without build-tag
// gymnastics; reset to the default in t.Cleanup.
var busArchiveRetention = map[string]int{
	"traces":         8,
	"kernel_proprio": 8,
	"peer_awareness": 8,
	"chat":           busArchiveKeepAll,
	"mcp":            busArchiveKeepAll,
}

// busArchiveKeepAll is the sentinel a bus family declares (see
// busArchiveRetention's "chat"/"mcp" entries) to opt OUT of pruning
// entirely. It is no longer archiveRetentionFor's fallback for undeclared
// buses — see defaultArchiveRetention.
const busArchiveKeepAll = -1

// defaultArchiveRetention is archiveRetentionFor's fallback for any bus with
// no entry in busArchiveRetention (myrgic/cogos#562). Before this, an
// undeclared bus kept every archive forever; on one node that meant 691
// buses, all but three families undeclared, accumulating 960 MB across 15
// archives with nothing ever reclaiming the excess and no bound on how much
// further it could grow.
//
// The design constraint this satisfies (per the #562 issue and operator
// ruling it cites) is retention DECLARED PER WRITER, not imposed globally —
// this is not a global override of busArchiveRetention, it is what applies
// specifically to a bus that declared nothing. A bus with real reason to
// keep everything (conversation content, ground truth — see "chat"/"mcp"
// above) still can, by adding an explicit busArchiveKeepAll entry; silence
// is no longer read as that choice.
//
// 8 matches the value already vetted for traces/kernel_proprio/
// peer_awareness — not a new number invented for this fallback, the same
// order of magnitude already judged acceptable for disposable-instrumentation
// buses, which is the more likely shape of an undeclared bus (the deliberately
// unbounded families are now explicit opt-outs, not silent fallthrough). At
// the 64 MB rotation threshold (eventsFileMaxBytes) that bounds any one
// undeclared bus's archive footprint at 512 MB — conservative relative to
// "unlimited", not aggressive relative to "delete promptly": a bus has to
// actually rotate 9 times past new content before this ever removes a byte.
//
// Exposed as a var for the same reason as busArchiveRetention.
var defaultArchiveRetention = 8

// archiveRetentionFor reports how many rotated archives to keep for busID:
// an explicit busArchiveRetention entry (including busArchiveKeepAll, "keep
// everything," for a bus that declared that) if one matches, otherwise
// defaultArchiveRetention.
//
// Bus IDs reaching this function are prefixed by producer ("bus_traces",
// "bus_chat_<uuid>"), so the lookup matches on the prefix-stripped name and
// then on the leading segment, letting one entry cover a whole family
// ("chat" would cover every per-conversation chat bus) without enumerating
// instance IDs.
func archiveRetentionFor(busID string) int {
	name := strings.TrimPrefix(busID, "bus_")
	if n, ok := busArchiveRetention[name]; ok {
		return n
	}
	if idx := strings.IndexByte(name, '_'); idx > 0 {
		if n, ok := busArchiveRetention[name[:idx]]; ok {
			return n
		}
	}
	return defaultArchiveRetention
}

// listBusArchiveFiles returns busDir's rotated events.<ts>.jsonl archive
// filenames (never the live events.jsonl), sorted lexically — which is also
// chronological order for the RFC3339-ish-UTC timestamp format the rotation
// path names them with, so no stat calls are needed to order them. Shared by
// pruneBusArchives and SweepBusArchives so the two can never disagree about
// what counts as a prunable archive.
func listBusArchiveFiles(busDir string) ([]string, error) {
	entries, err := os.ReadDir(busDir)
	if err != nil {
		return nil, err
	}
	var archives []string
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || n == "events.jsonl" {
			continue
		}
		if strings.HasPrefix(n, "events.") && strings.HasSuffix(n, ".jsonl") {
			archives = append(archives, n)
		}
	}
	sort.Strings(archives)
	return archives, nil
}

// pruneBusArchives removes the oldest rotated archives for busID, keeping the
// newest keep of them.  The live events.jsonl is never a candidate (excluded
// by listBusArchiveFiles).
//
// Callers must NOT hold m.mu: this does directory I/O and unlinks, and holding
// the bus lock across it would stall every unrelated bus operation.  Errors are
// logged and swallowed — failing to reclaim disk must never fail an append that
// has already been durably written.
func (m *BusSessionManager) pruneBusArchives(busID string, keep int) {
	if keep < 0 {
		return
	}
	busDir := filepath.Join(m.BusesDir(), pathsafe.SanitizeComponent(busID))
	archives, err := listBusArchiveFiles(busDir)
	if err != nil {
		slog.Warn("bus: archive prune could not read bus dir", "err", err, "bus_id", busID)
		return
	}
	if len(archives) <= keep {
		return
	}
	for _, n := range archives[:len(archives)-keep] {
		if err := os.Remove(filepath.Join(busDir, n)); err != nil {
			slog.Warn("bus: archive prune failed", "err", err, "bus_id", busID, "file", n)
			continue
		}
		slog.Info("bus: pruned rotated archive", "bus_id", busID, "file", n, "keep", keep)
	}
}

// ArchiveSweepEntry reports one bus's archive-retention state from a single
// SweepBusArchives pass.
type ArchiveSweepEntry struct {
	// BusID is the bus directory name under BusesDir() (== the sanitized
	// busID; see pathsafe.SanitizeComponent's idempotence, which is what
	// makes it safe to feed this straight back into pruneBusArchives /
	// archiveRetentionFor without re-deriving the original raw busID).
	BusID string
	// Declared is archiveRetentionFor(BusID)'s result: the number of
	// archives this bus is allowed to keep, or busArchiveKeepAll (-1) if it
	// has explicitly opted out of pruning entirely.
	Declared int
	// Archives is how many rotated events.<ts>.jsonl files existed for this
	// bus BEFORE this pass ran (or would still exist, in dry-run mode).
	Archives int
	// Pruned is how many archives this pass removed — or, when dryRun is
	// true, how many it WOULD have removed had dryRun been false. Always the
	// oldest Pruned of Archives, per pruneBusArchives' selection order.
	Pruned int
}

// SweepBusArchives walks every bus directory under BusesDir() and applies
// (dryRun=false) or only reports (dryRun=true) archive-retention pruning,
// using the exact same per-bus declaration (archiveRetentionFor) and
// selection order (listBusArchiveFiles, oldest-first) as the automatic prune
// AppendEvent already runs on every rotation.
//
// Exists to close two gaps the automatic per-rotation prune cannot, by
// construction, reach on its own:
//   - BACKLOG: a bus that already holds more archives than its declared
//     retention only sheds the excess the next time IT rotates. Tightening
//     defaultArchiveRetention (#562) does not, by itself, touch a single
//     byte already on disk for a previously-undeclared bus — it only
//     changes what happens at that bus's NEXT rotation.
//   - COVERAGE: a bus can go quiet (its writer deregisters, its session
//     ends) while still sitting on an archive pile that exceeds its
//     retention. Nothing calls pruneBusArchives for it again if it never
//     rotates again.
//
// dryRun=true performs no filesystem mutation whatsoever — it only counts
// what pruneBusArchives would remove. Deletion is irreversible and this can
// run across an entire, possibly-unfamiliar bus store (691 buses on the
// node that motivated #562); computing and returning the report before ever
// unlinking anything is what makes a live run something a caller can choose
// to do only after inspecting a dry run first, not a leap of faith.
//
// Deliberately NOT wired to run on any timer, tick, or request path by this
// change — every other bus operation in this file is caller-invoked or
// fires off an already-observable action (an append, a rotation); a sweep
// that walks and possibly deletes across the ENTIRE bus store is exactly the
// kind of mechanism that should not become a wire the operator did not
// choose to run. It is exported so an explicit, observable caller (an
// operator tool, a one-off maintenance invocation) can use it; adding that
// invocation is left to whoever decides the store needs a backlog sweep now,
// with the dry-run report available to check first.
func (m *BusSessionManager) SweepBusArchives(dryRun bool) ([]ArchiveSweepEntry, error) {
	dirEntries, err := os.ReadDir(m.BusesDir())
	if err != nil {
		return nil, fmt.Errorf("read buses dir: %w", err)
	}
	var report []ArchiveSweepEntry
	for _, de := range dirEntries {
		if !de.IsDir() {
			continue // registry.json and any stray files live beside the per-bus dirs
		}
		busID := de.Name()
		keep := archiveRetentionFor(busID)
		archives, err := listBusArchiveFiles(filepath.Join(m.BusesDir(), busID))
		if err != nil {
			slog.Warn("bus: archive sweep could not read bus dir", "err", err, "bus_id", busID)
			continue
		}
		pruned := 0
		if keep >= 0 && len(archives) > keep {
			pruned = len(archives) - keep
		}
		if pruned > 0 && !dryRun {
			m.pruneBusArchives(busID, keep)
		}
		report = append(report, ArchiveSweepEntry{
			BusID:    busID,
			Declared: keep,
			Archives: len(archives),
			Pruned:   pruned,
		})
	}
	return report, nil
}

// BusBlock is the wire format for bus events. Alias to the canonical
// pkg/cogfield.Block so the byte-compat JSON shape is guaranteed.
type BusBlock = cogfield.Block

// BusRegistryEntry matches registry.json shape — aliased for the same reason.
type BusRegistryEntry = cogfield.BusRegistryEntry

// busEventHandler is a named handler for bus events.
type busEventHandler struct {
	name    string
	handler func(busID string, block *BusBlock)
}

// BusSessionManager manages CogBus operations: bus creation, event appending,
// and reading event history.
type BusSessionManager struct {
	mu            sync.Mutex
	workspaceRoot string
	eventHandlers []busEventHandler
	// lastSeq and lastHash cache the most-recently written seq and hash per
	// busID so that getLastEvent can return without scanning events.jsonl on
	// every AppendEvent call.  Both maps are populated on the first successful
	// AppendEvent for a bus and on every subsequent write; they are reset to
	// zero-values on rotation (seq semantics are per-file — AppendEvent's
	// rotation branch below resets LastEventSeq/EventCount to 0 after the
	// rename).  AppendEvent's rotation path mirrors this reset into the
	// registry via resetRegistrySeq, so the in-memory cache and the on-disk
	// registry entry reset in lockstep — see resetRegistrySeq's doc comment
	// for why a plain updateRegistrySeqIfNewer call is not sufficient here.
	// Protected by m.mu.
	lastSeq  map[string]int64
	lastHash map[string]string

	// generation counts size-based rotations of busID's events.jsonl, and
	// fences registry seq writes against reordering across a rotation
	// boundary — see currentGenerationLocked and the doc comments on
	// updateRegistrySeqIfNewer / resetRegistrySeq for the race this closes
	// (a non-rotating append's registry advance landing AFTER a later
	// rotating append's registry reset, reinstating the pre-rotation seq and
	// silently freezing the registry again).
	//
	// Primed from the persisted registry entry's Generation field on first
	// touch per busID this process (see currentGenerationLocked) so a
	// process restart doesn't reset the counter to 0 while the persisted
	// value is already ahead — that would make every subsequent write's
	// generation permanently mismatch the persisted one and never apply.
	// Incremented only on a successful rotation, under m.mu, so the
	// generation captured by any two AppendEvent calls reflects their true
	// m.mu-serialized order — the ordering question this fixes is decided
	// here, at the one point in AppendEvent where ordering is already
	// serialized, not later where the two write paths run concurrently and
	// unordered. Protected by m.mu.
	generation map[string]int64

	// registryFileMu single-flights this PROCESS's attempts at the
	// cross-process registry filelock (RegisterBus's correctness path and
	// updateRegistrySeqIfNewer's best-effort path). Without it, N concurrent
	// AppendEvent/RegisterBus callers in the same process each independently
	// call filelock.Acquire — a real flock(2) syscall, retried on a 50ms
	// poll — and Go's runtime pins one OS thread per goroutine currently
	// inside that syscall. Under request-storm concurrency (#505: every HTTP
	// handler span-emission re-registers and re-appends to bus_traces, see
	// handler_span.go) that turned into hundreds of concurrently live retry
	// loops and a monotonically growing thread count — Go never returns
	// created OS threads to the kernel, so the count only ratchets upward.
	// Serializing in-process access through this mutex means at most one
	// goroutine per process is ever inside the real flock(2) retry loop at a
	// time; every other contender blocks on this mutex instead, which parks
	// on the Go scheduler and costs no OS thread. Cross-process behavior
	// (a daemon and a `cogos mcp serve` subprocess sharing a workspace) is
	// unaffected — the underlying filelock.Acquire calls and their timeouts
	// are unchanged, just no longer raced against each other from within a
	// single process.
	registryFileMu sync.Mutex

	// registeredActive caches busIDs this process has already registered as
	// "active" in registry.json. RegisterBus is idempotent by contract, but
	// before this cache every call — regardless of whether state actually
	// changed — paid the full cross-process lock + load + save cycle.
	// Callers like handler_span.go call RegisterBus on every single HTTP
	// request; with the cache, only the first call per busID per process
	// pays that cost, and every repeat is a m.mu-guarded map lookup. No code
	// path in this package ever demotes a bus out of "active", so the cache
	// cannot go stale for the lifetime of this manager. Guarded by m.mu.
	registeredActive map[string]bool

	// registrySeqSkipCount counts every best-effort seq update skipped —
	// either because another goroutine already holds registryFileMu, or
	// because the cross-process filelock itself timed out. Logged at a rate
	// limit (registrySeqSkipLogEvery) instead of once per skip, so the skip
	// path itself cannot become a log-volume amplifier under sustained
	// contention (the original #505 symptom: a continuous storm of
	// "skipping registry seq update" lines).
	registrySeqSkipCount atomic.Int64

	// readCacheMetaMu guards readCache, readCacheLocks, readCacheLRU, and
	// readCacheLRUIdx (the maps/list themselves), PLUS one *busReadCache
	// field specifically: bytes — see settleReadCacheBytes and
	// evictReadCacheLocked, the ONLY two functions that ever read or write
	// that field; nothing else in this file touches cache.bytes directly,
	// including ReadEventsSince itself (its per-bus cap check uses
	// settleReadCacheBytes's return value instead — myrgic/cogos#561
	// review). Every other *busReadCache field (offset, events, seen, fi) is
	// guarded solely by that bus's own per-bus lock (acquireReadCache),
	// never by this one — see ReadEventsSince's Concurrency doc comment for
	// why bytes is the odd one out (eviction needs to read it without taking
	// the per-bus lock of every entry it might evict). Held only for
	// map/list bookkeeping plus that one field, never across file I/O.
	readCacheMetaMu sync.Mutex
	// readCache holds, per bus, the incrementally-extended parse state
	// ReadEventsSince uses to avoid re-scanning a bus's entire history on
	// every call. See busReadCache and ReadEventsSince's doc comment (#561).
	// Bounded to maxReadCacheBuses entries via readCacheLRU (LRU eviction)
	// — see ReadEventsSince.
	readCache map[string]*busReadCache
	// readCacheLocks holds one *sync.Mutex per bus, serializing concurrent
	// ReadEventsSince/ReadEvents calls against the SAME bus's cache (so two
	// pollers hitting the same busy bus at once don't double-scan the same
	// delta) without serializing reads across DIFFERENT buses. Entries are
	// evicted in lockstep with readCache — see ReadEventsSince.
	readCacheLocks map[string]*sync.Mutex
	// readCacheLRU tracks bus-cache recency, most-recently-touched at the
	// front, for the eviction maxReadCacheBuses enforces. readCacheLRUIdx is
	// the busID -> element index into it. Both are readCache/readCacheLocks
	// bookkeeping, guarded by readCacheMetaMu exactly like those maps.
	readCacheLRU    *list.List
	readCacheLRUIdx map[string]*list.Element

	// readCacheTotalBytes is the running sum of busReadCache.bytes across
	// every cached bus combined — the value maxReadCacheTotalBytes bounds.
	// Maintained INCREMENTALLY: every site that changes a per-bus
	// cache.bytes (settleReadCacheBytes for growth/reset, and
	// evictReadCacheLocked for eviction) applies the same delta here, so
	// enforcing the global budget never requires walking every live entry
	// and re-summing (that would reintroduce an O(cached buses) cost on the
	// read path this whole cache exists to avoid).
	//
	// atomic.Int64 rather than plain int64: the CHEAP OVER-BUDGET CHECK in
	// ReadEventsSince (`if m.readCacheTotalBytes.Load() > ...`) reads this
	// lock-free, on every call, specifically so the common under-budget
	// path never pays for readCacheMetaMu. Every WRITE to it, however — in
	// settleReadCacheBytes and evictReadCacheLocked — happens while
	// readCacheMetaMu IS held; the atomic type is about letting the cheap
	// pre-check skip the lock on read, not about letting cache.bytes
	// mutations skip it on write (an earlier version of this cache did
	// exactly that — mutated cache.bytes under only the per-bus lock — and
	// that's precisely what raced against evictReadCacheLocked's read under
	// only readCacheMetaMu; myrgic/cogos#564 review). See
	// settleReadCacheBytes's doc comment for the fix and the full lock
	// discipline.
	readCacheTotalBytes atomic.Int64

	// readCachePerBusResets counts per-bus cap trips (event count or bytes)
	// that dropped a bus's read cache. Healthy steady state is 0; nonzero and
	// growing means a bus is outgrowing its cache before rotation and every
	// read re-parses it. readCacheResetWarnNanos rate-limits the WARN.
	readCachePerBusResets   atomic.Int64
	readCacheResetWarnNanos atomic.Int64
}

// busReadCache is one bus's incremental ReadEventsSince state: everything
// parsed from events.jsonl so far, plus the byte offset that content ends
// at, so the next call can Seek there and parse only what's new instead of
// re-reading the file from byte 0.
//
// events is de-duped by Seq and kept in the order encountered (== Seq
// order for a well-formed file, since AppendEvent hands out strictly
// increasing per-file Seq values) — the exact contract ReadEvents has
// always had, just built up across calls instead of rebuilt on every one.
type busReadCache struct {
	offset int64 // bytes of events.jsonl already folded into events; always a line boundary
	events []BusBlock
	seen   map[int]bool // seq -> true, same dedup semantics ReadEvents documents

	// bytes is the running sum of raw line length (pre-JSON-Unmarshal, the
	// length already in hand during ReadEventsSince's scan) for every event
	// currently folded into events. An approximation of retained memory, not
	// an exact heap measurement of the parsed BusBlock — see
	// maxReadCacheBytesPerBus's doc comment for why that's the deliberately
	// simple, correct-enough source. Reset to 0 wherever events/seen/offset
	// are reset (rotation, missing file, or the bound check in
	// ReadEventsSince), so it never drifts from what events actually holds.
	//
	// UNLIKE every other field on this struct: guarded by readCacheMetaMu,
	// not by this bus's per-bus lock — see settleReadCacheBytes and
	// evictReadCacheLocked, the ONLY two places anywhere in this file that
	// read or write it, and BusSessionManager's readCacheMetaMu doc comment
	// for why (evictReadCacheLocked reads it without taking a per-bus lock;
	// myrgic/cogos#564 review). No other line — not even inside
	// ReadEventsSince itself — reads or writes this field directly: the one
	// place ReadEventsSince needs the current value (its per-bus cap check)
	// gets it from settleReadCacheBytes's return value instead, captured
	// under readCacheMetaMu the same as every other access
	// (myrgic/cogos#561 review, the follow-up that closed this exact gap —
	// a prior revision of this fix DID read cache.bytes directly there,
	// under only the per-bus lock, which is precisely the discipline this
	// comment claims never happens; see settleReadCacheBytes's doc comment
	// for the return-value contract that replaced it).
	//
	// Every WRITE additionally happens nested inside the writer's own
	// per-bus lock: settleReadCacheBytes, the only writer, is only ever
	// called from within ReadEventsSince while it holds that bus's per-bus
	// lock across the whole call. That nesting isn't what makes writes
	// safe — readCacheMetaMu alone already fully serializes every access to
	// this field, writes and reads alike, against every other access
	// including evictReadCacheLocked's cross-bus reads — it's simply also
	// true of every write site today, so a future writer that somehow
	// dropped the per-bus lock would still be safe, but one that dropped
	// readCacheMetaMu would not be.
	bytes int64

	// fi is the os.FileInfo captured from the last events.jsonl this cache
	// was built against — the file-identity check ReadEventsSince uses to
	// detect rotation (see os.SameFile there). nil means "no known prior
	// identity" (a fresh cache, or the file didn't exist last time), which
	// os.SameFile safely treats as "not the same file" without panicking.
	fi os.FileInfo
}

// NewBusSessionManager constructs a manager rooted at workspaceRoot.
// Events and registry live under {workspaceRoot}/.cog/.state/buses/.
func NewBusSessionManager(workspaceRoot string) *BusSessionManager {
	m := &BusSessionManager{
		workspaceRoot:    workspaceRoot,
		lastSeq:          make(map[string]int64),
		lastHash:         make(map[string]string),
		generation:       make(map[string]int64),
		registeredActive: make(map[string]bool),
		readCache:        make(map[string]*busReadCache),
		readCacheLocks:   make(map[string]*sync.Mutex),
		readCacheLRU:     list.New(),
		readCacheLRUIdx:  make(map[string]*list.Element),
	}
	// Start-up: finish any rotation a crash interrupted, then make state loss
	// visible (bus_snapshot_crash.go).
	m.recoverOrphanedSnapshots()
	m.auditAllSnapshotBuses()
	return m
}

// RegistrySeqSkipCount reports how many best-effort registry seq updates have
// been skipped (in-process or cross-process contention) since this manager
// was constructed. Exposed for tests and diagnostics — see #505.
func (m *BusSessionManager) RegistrySeqSkipCount() int64 {
	return m.registrySeqSkipCount.Load()
}

// WorkspaceRoot returns the workspace path the manager is bound to.
func (m *BusSessionManager) WorkspaceRoot() string {
	return m.workspaceRoot
}

// AddEventHandler registers a named handler for bus events.
// Handlers are called in registration order when a bus event is appended.
func (m *BusSessionManager) AddEventHandler(name string, fn func(busID string, block *BusBlock)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.eventHandlers = append(m.eventHandlers, busEventHandler{name: name, handler: fn})
}

// RemoveEventHandler removes a named handler by name.
func (m *BusSessionManager) RemoveEventHandler(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, h := range m.eventHandlers {
		if h.name == name {
			m.eventHandlers = append(m.eventHandlers[:i], m.eventHandlers[i+1:]...)
			return
		}
	}
}

// BusesDir returns the path to the buses state directory.
func (m *BusSessionManager) BusesDir() string {
	return filepath.Join(m.workspaceRoot, ".cog", ".state", "buses")
}

// RegistryPath returns the path to the bus registry file.
func (m *BusSessionManager) RegistryPath() string {
	return filepath.Join(m.BusesDir(), "registry.json")
}

// EventsPath returns the path to a bus's events JSONL file. busID is
// sanitized via pathsafe.SanitizeComponent before joining: bus_id is a
// caller-supplied free-form string (POST /v1/bus/open, POST /v1/bus/send)
// that is structurally identical to a session key — the same whole-class
// defect this file's package fixes for session keys (myrgic/cogos#489)
// applies here, since validPathComponent alone permits colons and other
// NTFS-illegal characters through. All internal readers/writers of the
// events file route through this method, so sanitizing here is the single
// seam that makes EnsureBus, AppendEvent, getLastEvent, and ReadEvents safe.
func (m *BusSessionManager) EventsPath(busID string) string {
	return filepath.Join(m.BusesDir(), pathsafe.SanitizeComponent(busID), "events.jsonl")
}

// computeBusBlockHash computes the V2 content-addressed hash for a bus block.
// Hashes the full canonical envelope (all fields except hash and sig). The
// field set and order MUST stay identical release-to-release — the hash is
// byte-compat observable by cog-sandbox-mcp's bridge (see the file header).
func computeBusBlockHash(block *BusBlock) string {
	canonical := struct {
		V       int                    `json:"v"`
		BusID   string                 `json:"bus_id,omitempty"`
		Seq     int                    `json:"seq,omitempty"`
		Ts      string                 `json:"ts"`
		From    string                 `json:"from"`
		To      string                 `json:"to,omitempty"`
		Type    string                 `json:"type"`
		Payload map[string]interface{} `json:"payload"`
		Prev    []string               `json:"prev,omitempty"`
		Merkle  string                 `json:"merkle,omitempty"`
		Size    int                    `json:"size,omitempty"`
	}{
		V: block.V, BusID: block.BusID, Seq: block.Seq,
		Ts: block.Ts, From: block.From, To: block.To,
		Type: block.Type, Payload: block.Payload,
		Prev: block.Prev, Merkle: block.Merkle, Size: block.Size,
	}
	data, _ := json.Marshal(canonical)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// EnsureBus creates the bus directory + events.jsonl if they don't exist.
// Safe to call multiple times.
//
// validPathComponent rejects the degenerate cases (empty, ".", "..",
// embedded separators/NUL) with a clear "invalid bus_id" error up front —
// those are inputs with no sane on-disk representation, not ones we want to
// silently escape. Everything validPathComponent accepts still needs
// NTFS-illegal-character escaping (colons, etc.), which EventsPath now
// applies via pathsafe.SanitizeComponent — see that method's doc comment.
func (m *BusSessionManager) EnsureBus(busID string) error {
	if !validPathComponent(busID) {
		return fmt.Errorf("invalid bus_id %q", busID)
	}
	eventsFile := m.EventsPath(busID)
	busDir := filepath.Dir(eventsFile)
	if err := os.MkdirAll(busDir, 0755); err != nil {
		return fmt.Errorf("create bus dir: %w", err)
	}
	if _, err := os.Stat(eventsFile); os.IsNotExist(err) {
		// Cold path. Take m.mu so a rotation between its two renames (no live
		// file yet, stage waiting) is never mistaken for a missing bus.
		m.mu.Lock()
		defer m.mu.Unlock()
		if _, err := os.Stat(eventsFile); os.IsNotExist(err) {
			if recoverSnapshotStage(eventsFile, busID, false) {
				return nil
			}
			f, err := os.Create(eventsFile)
			if err != nil {
				return fmt.Errorf("create events file: %w", err)
			}
			f.Close()
		}
	}
	return nil
}

// RegisterBus adds or updates a bus entry in the registry. Idempotent: a
// repeat call for a busID already known-active IN THIS PROCESS is a cache
// hit (see registeredActive) and never touches the cross-process lock at
// all — the fast path for callers like handler_span.go that call this on
// every request.
//
// Lock ordering: registryFileMu (in-process single-flight) BEFORE the
// registry filelock (cross-process) BEFORE m.mu, never the reverse —
// acquiring an outer lock while holding an inner one would let one
// contended peer process/goroutine stall every unrelated bus operation in
// this process.
func (m *BusSessionManager) RegisterBus(busID, sessionID, origin string) error {
	m.mu.Lock()
	alreadyActive := m.registeredActive[busID]
	m.mu.Unlock()
	if alreadyActive {
		return nil
	}

	// Single-flight this process's attempts at the cross-process lock (see
	// registryFileMu doc comment). This path is correctness-critical, so it
	// blocks for its turn rather than skipping.
	m.registryFileMu.Lock()
	defer m.registryFileMu.Unlock()

	lock, err := m.acquireRegistryLock()
	if err != nil {
		return fmt.Errorf("acquire registry lock: %w", err)
	}
	defer lock.Release()

	m.mu.Lock()
	err = m.registerBusLocked(busID, sessionID, origin)
	if err == nil {
		m.registeredActive[busID] = true
	}
	m.mu.Unlock()
	return err
}

// registryLockTimeout bounds how long a registry writer waits for the
// cross-process advisory lock before failing the operation (registration:
// correctness-critical, cold path).
const registryLockTimeout = 5 * time.Second

// registrySeqLockTimeout bounds the best-effort seq-metadata update on the
// append hot path — short, because a skipped update self-heals on the next
// append and a long wait would delay the AppendEvent caller.
const registrySeqLockTimeout = 500 * time.Millisecond

// acquireRegistryLock takes the cross-process advisory lock guarding the
// load-modify-save cycle on registry.json. Any other process pointed at the
// same workspace root — notably a `cogos mcp serve` subprocess, which
// constructs its own independent BusSessionManager (see cli_mcp.go) — takes
// the SAME lock, so a running daemon and concurrent CLI/MCP invocations
// serialize instead of last-writer-wins silently dropping each other's
// entries. Lock ordering: registryFileMu, then m.mu, are always taken
// outside this filelock by this manager's own callers; a peer process has
// no equivalent to registryFileMu and simply contends at the OS level.
func (m *BusSessionManager) acquireRegistryLock() (*filelock.FileLock, error) {
	if err := os.MkdirAll(m.BusesDir(), 0755); err != nil {
		return nil, err
	}
	return filelock.Acquire(m.RegistryPath()+".lock", registryLockTimeout)
}

// registerBusLocked is the locked-variant helper. Caller must hold BOTH the
// registry filelock (see acquireRegistryLock) and m.mu, acquired in that
// order.
func (m *BusSessionManager) registerBusLocked(busID, sessionID, origin string) error {
	registry := m.loadRegistry()

	for i, entry := range registry {
		if entry.BusID == busID {
			registry[i].State = "active"
			return m.saveRegistry(registry)
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	entry := BusRegistryEntry{
		BusID:        busID,
		State:        "active",
		Participants: []string{fmt.Sprintf("%s:session:%s", origin, sessionID), "kernel:cogos"},
		Transport:    "file",
		// Sanitized to match the actual on-disk directory name (see
		// EventsPath) — an unsanitized Endpoint here would record metadata
		// that doesn't match where EnsureBus actually wrote the bus.
		Endpoint:     filepath.Join(".cog", ".state", "buses", pathsafe.SanitizeComponent(busID)),
		CreatedAt:    now,
		LastEventSeq: 0,
		LastEventAt:  now,
		EventCount:   0,
	}
	registry = append(registry, entry)
	return m.saveRegistry(registry)
}

// loadRegistry reads the bus registry from disk. Returns empty slice on error.
// Caller must hold m.mu.
func (m *BusSessionManager) loadRegistry() []BusRegistryEntry {
	data, err := os.ReadFile(m.RegistryPath())
	if err != nil {
		return []BusRegistryEntry{}
	}
	var entries []BusRegistryEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return []BusRegistryEntry{}
	}
	return entries
}

// LoadRegistry is the public, lock-acquiring variant. Returns a copy of the
// current registry snapshot.
func (m *BusSessionManager) LoadRegistry() []BusRegistryEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	entries := m.loadRegistry()
	out := make([]BusRegistryEntry, len(entries))
	copy(out, entries)
	return out
}

// saveRegistry writes the bus registry to disk. Caller must hold m.mu.
//
// The write is atomic (tmp + rename): a plain truncate-before-write left
// registry.json empty if the process was killed mid-write, and loadRegistry
// swallows the resulting parse error and returns an empty registry — dropping
// all bus-to-session metadata until sessions re-register. Same pattern as
// WriteState / saveSignalField.
func (m *BusSessionManager) saveRegistry(entries []BusRegistryEntry) error {
	if err := os.MkdirAll(m.BusesDir(), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.RegistryPath() + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	if err := os.Rename(tmp, m.RegistryPath()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// AppendEvent appends a new BusBlock to a bus's event chain.
// V2 blocks hash the full canonical envelope (all fields except hash and sig).
// Both prev ([]string) and prev_hash (string) are written for V1 compat.
// Handlers are dispatched synchronously after the lock is released.
//
// The bus directory + events.jsonl are created on demand if they don't yet
// exist, so downstream callers (e.g. the chat pipeline) don't have to
// pre-create them before their first append.
func (m *BusSessionManager) AppendEvent(busID, eventType, from string, payload map[string]interface{}) (*BusBlock, error) {
	// EnsureBus is idempotent and takes its own lock-free path; do it
	// before acquiring m.mu to keep the critical section small.
	if err := m.EnsureBus(busID); err != nil {
		return nil, fmt.Errorf("ensure bus: %w", err)
	}

	m.mu.Lock()

	lastSeq, lastHash := m.getLastEvent(busID)
	newSeq := lastSeq + 1

	// Capture the generation this append belongs to HERE, under m.mu, at the
	// same point newSeq is decided — see the generation field's doc comment.
	// writeGen is what actually gets passed to the registry write below;
	// it only changes (to gen+1) if THIS append is the one that rotates.
	gen := m.currentGenerationLocked(busID)
	writeGen := gen

	var prev []string
	if lastHash != "" {
		prev = []string{lastHash}
	}

	evt := BusBlock{
		V:        2,
		BusID:    busID,
		Seq:      newSeq,
		Ts:       busNow().UTC().Format(time.RFC3339Nano),
		From:     from,
		Type:     eventType,
		Payload:  payload,
		Prev:     prev,
		PrevHash: lastHash, // V1 compat — written alongside Prev during transition
	}
	evt.Hash = computeBusBlockHash(&evt)

	line, err := json.Marshal(evt)
	if err != nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("marshal event: %w", err)
	}

	eventsFile := m.EventsPath(busID)
	f, err := os.OpenFile(eventsFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("open events file: %w", err)
	}
	if _, err := f.WriteString(string(line) + "\n"); err != nil {
		f.Close()
		m.mu.Unlock()
		return nil, fmt.Errorf("write event: %w", err)
	}
	f.Close()

	// Update the in-memory cache so subsequent getLastEvent calls skip the
	// file scan.  Only update after a confirmed successful write.
	m.lastSeq[busID] = int64(newSeq)
	m.lastHash[busID] = evt.Hash

	// Size-based rotation: if events.jsonl has grown past the threshold,
	// rename it to a timestamped archive and start a fresh file.
	// Cache is cleared for this busID so the next getLastEvent call starts
	// from a known-empty file — seq semantics are per-file, so LastEventSeq
	// and EventCount reset to 0 for the fresh file (mirrored into the
	// registry below via resetRegistrySeq).
	rotated := false
	rotatedSeq := 0 // seq of the snapshot opening the fresh file, 0 when none
	if fi, statErr := os.Stat(eventsFile); statErr == nil && fi.Size() >= eventsFileMaxBytes {
		ts := time.Now().UTC().Format("2006-01-02T150405Z")
		archivePath := filepath.Join(m.BusesDir(), pathsafe.SanitizeComponent(busID), "events."+ts+".jsonl")
		// State-bearing buses (busSnapshotBuilders) open the fresh file with a
		// snapshot of the state their replayers rebuild, so a restart after
		// this rotation does not start from an empty file. The snapshot is
		// staged in a side file BEFORE the live file moves, so the only
		// window with no live file is between the two renames below.
		// The cross-process rotation lock is held until the block ends, so
		// another process's recovery never mistakes this rotation's stage or
		// its between-renames window for a crash.
		releaseRotateLock, _ := acquireRotateLock(filepath.Dir(eventsFile), busID, true)
		snap := m.buildRotationSnapshotLocked(busID, &evt)
		stagePath := eventsFile + ".snapshot.tmp"
		staged := false
		if snap != nil {
			if snapLine, mErr := json.Marshal(snap); mErr != nil || int64(len(snapLine)) > eventsFileMaxBytes/2 {
				// A snapshot over half the threshold would make the fresh file
				// rotate again after a handful of appends (thrash), so carry
				// nothing and say so loudly. Real snapshots are ~1 MB against a
				// 64 MiB threshold.
				slog.Error("bus: rotation snapshot unusable; rotating without snapshot",
					"bus_id", busID, "bytes", len(snapLine), "err", mErr)
			} else {
				if wErr := writeFileSynced(stagePath, append(snapLine, '\n')); wErr == nil {
					staged = true
				} else {
					slog.Error("bus: rotation snapshot stage failed; rotating without snapshot", "err", wErr, "bus_id", busID)
				}
			}
		}
		if renameErr := os.Rename(eventsFile, archivePath); renameErr == nil {
			// Install the fresh events.jsonl for subsequent appends. Only
			// reset the seq/hash cache once the new file actually exists — if
			// it cannot be created (e.g. disk full) the events.jsonl is now absent, and
			// zeroing the cache would make a concurrent ReadEvents see an empty
			// bus until the next append's EnsureBus recreates the file.
			installed := false
			if staged {
				if err := os.Rename(stagePath, eventsFile); err == nil {
					installed = true
					syncDirBestEffort(filepath.Dir(eventsFile), busID)
				} else {
					slog.Error("bus: rotation snapshot install failed; rotating without snapshot", "err", err, "bus_id", busID)
					_ = os.Remove(stagePath)
					staged = false
				}
			}
			createErr := error(nil)
			if !installed {
				var nf *os.File
				if nf, createErr = os.Create(eventsFile); createErr == nil {
					nf.Close()
				}
			}
			if createErr == nil {
				m.lastSeq[busID] = 0
				m.lastHash[busID] = ""
				rotatedSeq = 0
				if staged {
					m.lastSeq[busID] = int64(snap.Seq)
					m.lastHash[busID] = snap.Hash
					rotatedSeq = snap.Seq
				}
				m.generation[busID] = gen + 1
				writeGen = gen + 1
				rotated = true
			} else {
				slog.Warn("bus: size-rotation create failed, retaining seq cache", "err", createErr, "bus_id", busID)
			}
		} else {
			if staged {
				_ = os.Remove(stagePath)
			}
			slog.Warn("bus: size-rotation rename failed", "err", renameErr, "bus_id", busID)
		}
		releaseRotateLock()
	}

	// Snapshot handlers while locked, then dispatch OUTSIDE the lock.
	handlers := make([]busEventHandler, len(m.eventHandlers))
	copy(handlers, m.eventHandlers)
	m.mu.Unlock()

	// Test-only synchronization seam — always nil in production. See its
	// doc comment for what it's for.
	if appendEventPostUnlockHook != nil {
		appendEventPostUnlockHook(busID, rotated, writeGen)
	}

	// Archive retention runs OUTSIDE m.mu: it lists a directory and unlinks
	// files, and holding the bus lock across that would stall every unrelated
	// bus operation.  Only runs on the append that actually rotated, so the
	// cost is amortised across a whole events file.
	//
	// Both registry writes below run outside m.mu for the same reason
	// (documented in detail on updateRegistrySeqIfNewer): putting the
	// load-modify-save-plus-cross-process-flock cycle under the per-bus hot
	// mutex would serialize every unrelated bus operation in this process
	// behind disk I/O and flock(2) retries — exactly the #505 thread-storm
	// this package already had to fix once. Running outside m.mu instead
	// means these two writes can race each other, which is what
	// writeGen/gen (captured above, under m.mu, where their relative order
	// IS decided) exist to fence.
	if rotated {
		m.pruneBusArchives(busID, archiveRetentionFor(busID))

		// Reset the registry entry in lockstep with the in-memory cache
		// reset above (m.lastSeq[busID] = 0). The event just appended
		// (newSeq) now lives in the archived file, not the fresh one, so
		// the registry should reflect the fresh file's true state — zero
		// events — rather than record the archived file's terminal seq via
		// the normal advance-only path. See resetRegistrySeq's doc comment
		// for why this must be an unconditional-on-seq (but generation-
		// fenced) reset, not updateRegistrySeqIfNewer(busID, newSeq, ...):
		// the latter would write newSeq (the old file's terminal value)
		// into the registry, after which every following append's small
		// per-file seq (1, 2, 3, …) would trip the monotonic guard and be
		// dropped forever — exactly the staleness bug this method fixes.
		m.resetRegistrySeq(busID, evt.Ts, writeGen, rotatedSeq)
	} else {
		// Registry seq update runs OUTSIDE m.mu: it blocks (briefly) on the
		// cross-process filelock, and must never stall unrelated bus operations.
		m.updateRegistrySeqIfNewer(busID, newSeq, writeGen, evt.Ts)
	}

	for _, h := range handlers {
		h.handler(busID, &evt)
	}

	return &evt, nil
}

// getLastEvent returns the seq and hash of the most-recently appended event.
// Caller must hold m.mu.
//
// Fast path: if the in-memory cache has an entry for busID (populated by every
// successful AppendEvent), return immediately — no file I/O.
//
// Slow path (cache miss): scan events.jsonl to find the last line and populate
// the cache.  This only happens on the very first AppendEvent after process
// start, or after a size-based rotation clears the cache entry.
func (m *BusSessionManager) getLastEvent(busID string) (int, string) {
	// Cache hit — return without touching the filesystem.
	if seq, ok := m.lastSeq[busID]; ok {
		return int(seq), m.lastHash[busID]
	}

	// Cache miss — scan the file and prime the cache.
	eventsFile := m.EventsPath(busID)
	f, err := os.Open(eventsFile)
	if err != nil {
		return 0, ""
	}
	defer f.Close()

	// Read only the last non-empty line, backwards from EOF, with no line
	// length cap. A bufio.Scanner with a fixed max line silently stopped at
	// any line over its cap, and a rotation snapshot (seq 1 of a rotated
	// state-bearing bus) is one line of MiBs, so the first append after a
	// restart would re-prime seq 0 and reuse seq 1 (cog-review on #736).
	lastLine, _ := readLastNonEmptyLine(f)

	if lastLine == "" {
		// Prime the cache so subsequent calls skip the file open entirely.
		m.lastSeq[busID] = 0
		m.lastHash[busID] = ""
		return 0, ""
	}

	var block BusBlock
	if err := json.Unmarshal([]byte(lastLine), &block); err != nil {
		return 0, ""
	}
	m.lastSeq[busID] = int64(block.Seq)
	m.lastHash[busID] = block.Hash
	return block.Seq, block.Hash
}

// currentGenerationLocked returns busID's in-memory rotation generation,
// priming it from the persisted registry entry the first time this process
// touches busID (same one-time-cost-then-cached shape as getLastEvent's
// cache-miss file scan above — including doing that one-time file I/O while
// holding m.mu, which is the existing precedent for this file, not new
// practice this change introduces). After priming, the value lives purely
// in-memory and is only ever advanced by this process's own rotations
// (see the generation field's doc comment), so every subsequent call is a
// map lookup.
//
// The registry read here is intentionally lock-free (no registryFileMu, no
// cross-process filelock) — it's a best-effort seed, not a correctness-
// critical read: if it races a concurrent writer and sees a slightly stale
// value, the persisted Generation this process seeds from was itself either
// written by this same process in a prior run, or (in the narrower,
// pre-existing cross-process-same-bus-writer case that this fix does not
// newly create — see resetRegistrySeq's doc comment) by a peer process,
// and worst case this process's first generation-fenced write for busID is
// skipped as a mismatch and self-heals on the next append, same as any
// other best-effort skip on this path.
//
// Caller must hold m.mu.
func (m *BusSessionManager) currentGenerationLocked(busID string) int64 {
	if g, ok := m.generation[busID]; ok {
		return g
	}
	var g int64
	for _, entry := range m.loadRegistry() {
		if entry.BusID == busID {
			g = entry.Generation
			break
		}
	}
	m.generation[busID] = g
	return g
}

// LatestEventHash returns the seq and content-addressed hash of the latest
// event written to busID, without appending. Returns ("", 0) if no event has
// been written yet. Acquires the bus mutex for a moment, then releases it.
func (m *BusSessionManager) LatestEventHash(busID string) (hash string, seq int64, err error) {
	m.mu.Lock()
	s, h := m.getLastEvent(busID)
	m.mu.Unlock()
	return h, int64(s), nil
}

// registrySeqSkipLogEvery rate-limits the skip warning below so sustained
// contention logs a sample instead of one line per AppendEvent — the
// original #505 symptom was a continuous storm of these exact log lines.
const registrySeqSkipLogEvery = 100

// updateRegistrySeqIfNewer updates the last event seq/timestamp in the
// registry. Caller must NOT hold m.mu — this method may briefly touch the
// cross-process registry filelock, and holding the in-process mutex across
// that wait would let one contended peer stall every unrelated bus operation
// in this process (the exact hazard this PR fixes elsewhere).
//
// Best-effort + monotonic: the seq update is derivable metadata that
// self-heals on the next append, so on ANY contention — in-process
// (registryFileMu already held by another goroutine, see its doc comment)
// or cross-process (the filelock itself times out) — this skips immediately
// rather than joining a retry loop. Because callers run without m.mu their
// updates can arrive out of order — the IfNewer guard makes a stale update a
// harmless no-op instead of a seq regression.
//
// registryFileMu uses TryLock (not Lock) here deliberately: this is the
// AppendEvent hot path, potentially called at high frequency (every HTTP
// handler span, every bus message). Blocking for a turn would still be
// correct, but skipping outright when another goroutine is already inside
// the cross-process lock attempt keeps this path from ever queuing, which is
// what "best-effort" means for metadata that self-heals on the next append.
//
// gen fences this write against a rotation that has ALREADY completed for
// this bus by the time this call reaches the lock: this call and
// resetRegistrySeq both run outside m.mu with no other ordering between
// them, so a call like this one — computed for the generation that was
// current when its seq was assigned — can be delayed (GC pause, scheduler
// preemption, or simply losing a race against a rotating append's much
// heavier resetRegistrySeq path) long enough for a LATER rotation's reset to
// land first. Without the gen check, the `entry.LastEventSeq >= seq` guard
// alone doesn't catch this: a fresh reset sets LastEventSeq to 0, so any
// positive seq from the stale pre-rotation generation now looks newer and
// overwrites it — silently reinstating the pre-rotation terminal seq and
// freezing every post-rotation append's small seq (1, 2, 3, …) behind that
// guard forever, exactly the bug resetRegistrySeq exists to fix, just
// reached by a race instead of a deterministic gap. Requiring gen to match
// the persisted entry.Generation exactly makes that reordering impossible to
// apply, not merely unlikely: a write for a generation the registry has
// already moved past (or hasn't reached yet, which "≠" also catches, though
// that direction shouldn't arise given gen is only ever captured from a
// monotonically-advancing in-process counter) is rejected outright.
func (m *BusSessionManager) updateRegistrySeqIfNewer(busID string, seq int, gen int64, ts string) {
	if !m.registryFileMu.TryLock() {
		m.recordRegistrySeqSkip(busID, "in-process contention")
		return
	}
	defer m.registryFileMu.Unlock()

	if err := os.MkdirAll(m.BusesDir(), 0755); err != nil {
		m.recordRegistrySeqSkip(busID, "mkdir: "+err.Error())
		return
	}
	lock, err := filelock.Acquire(m.RegistryPath()+".lock", registrySeqLockTimeout)
	if err != nil {
		m.recordRegistrySeqSkip(busID, "cross-process lock contended")
		return
	}
	defer lock.Release()

	registry := m.loadRegistry()
	for i, entry := range registry {
		if entry.BusID == busID {
			if entry.Generation != gen {
				// This write belongs to a generation the registry has since
				// moved past (a rotation's reset landed first) or has not
				// yet caught up to — either way, applying LastEventSeq/seq
				// here would relate two different files' seq spaces. Skip;
				// best-effort, self-heals once a write for the registry's
				// actual current generation arrives.
				return
			}
			if entry.LastEventSeq >= seq {
				return // stale out-of-order update; newer one already landed
			}
			registry[i].LastEventSeq = seq
			registry[i].LastEventAt = ts
			registry[i].EventCount = seq
			break
		}
	}
	if err := m.saveRegistry(registry); err != nil {
		slog.Warn("bus: failed to update registry seq", "err", err, "bus_id", busID)
	}
}

// resetRegistrySeq resets busID's registry entry to reflect the fresh
// events.jsonl a size-based rotation just created: LastEventSeq and
// EventCount return to 0, Generation advances to gen, LastEventAt is
// stamped with ts. This completes the symmetry AppendEvent's rotation path
// starts by resetting the in-memory cache (m.lastSeq[busID] = 0,
// m.lastHash[busID] = "").
//
// Before this method existed only the in-memory half of that reset ever
// happened on the automatic size-rotation path: the registry kept the old
// file's terminal seq (e.g. 109619) while the in-memory cursor restarted at
// 0, so every following append's seq (1, 2, 3, …) tripped
// updateRegistrySeqIfNewer's `entry.LastEventSeq >= seq` monotonic guard and
// was silently dropped — forever, since the cache never returns to a value
// large enough to pass the guard again. The registry entry's LastEventAt
// froze at the moment of the bus's first rotation even though the bus kept
// being written to.
//
// Unlike updateRegistrySeqIfNewer, this BLOCKS on the registry lock (like
// RegisterBus) instead of skipping under contention — deliberately, not by
// oversight. Rotation is rare (once per eventsFileMaxBytes of writes, not
// once per event), so blocking here is cheap and does not reintroduce the
// #505 thread-storm updateRegistrySeqIfNewer's TryLock exists to avoid. It
// also matters more here than on the per-event path: a skipped *advance*
// self-heals on the very next append (later, larger seq values still pass
// the guard), but a skipped *reset* would leave the registry pinned to the
// old file's terminal seq while the in-memory cursor has already restarted
// at 0 — reproducing this exact bug for every append until the NEXT
// rotation attempts another reset.
//
// gen must be strictly greater than the persisted entry.Generation to apply
// — NOT unconditional, unlike the pre-generation-fencing version of this
// method. Two rotations of the same bus can themselves race (this method
// always blocks rather than skipping, so nothing here prevents a second,
// later-captured rotation's reset from reaching the lock before an earlier
// one that got descheduled); accepting an out-of-order reset would let a
// stale gen clobber Generation backward, which would then make every
// legitimate advance captured under the true (already-higher) in-memory
// generation permanently mismatch the regressed persisted value — the same
// frozen-registry failure mode, reached through the reset path instead of
// the advance path. Requiring strict-greater makes a stale reset a no-op
// instead of a regression, symmetric with updateRegistrySeqIfNewer's exact-
// match guard.
func (m *BusSessionManager) resetRegistrySeq(busID, ts string, gen int64, seq int) {
	m.registryFileMu.Lock()
	defer m.registryFileMu.Unlock()

	if err := os.MkdirAll(m.BusesDir(), 0755); err != nil {
		slog.Warn("bus: registry seq reset mkdir failed", "err", err, "bus_id", busID)
		return
	}
	lock, err := filelock.Acquire(m.RegistryPath()+".lock", registryLockTimeout)
	if err != nil {
		slog.Warn("bus: registry seq reset could not acquire lock", "err", err, "bus_id", busID)
		return
	}
	defer lock.Release()

	registry := m.loadRegistry()
	for i, entry := range registry {
		if entry.BusID == busID {
			if gen <= entry.Generation {
				// A newer generation's reset already landed (or somehow
				// this bus's persisted generation is already ahead) —
				// applying this one would regress Generation and freeze
				// the registry against the actual current generation's
				// future advances. Skip.
				return
			}
			registry[i].Generation = gen
			// seq is 1 when the fresh file opens with a rotation snapshot
			// (bus_snapshot.go), else 0 for a truly empty file.
			registry[i].LastEventSeq = seq
			registry[i].LastEventAt = ts
			registry[i].EventCount = seq
			break
		}
	}
	if err := m.saveRegistry(registry); err != nil {
		slog.Warn("bus: failed to reset registry seq after rotation", "err", err, "bus_id", busID)
	}
}

// appendEventPostUnlockHook, when non-nil, is invoked by AppendEvent
// immediately after releasing m.mu and before the registry seq write
// (resetRegistrySeq / updateRegistrySeqIfNewer), with the generation that
// write is about to use. Always nil in production — this is a
// synchronization seam for deterministically reproducing the ordering race
// generation fencing closes: tests use it to pause a non-rotating append
// right after it releases m.mu (mirroring "goroutine A" in the reviewer
// finding this fixes) until a separately-driven rotating append's reset has
// already landed (mirroring "goroutine B"), then let the paused append's
// stale-generation write proceed and assert it was rejected. Same spirit as
// eventsFileMaxBytes above being a var instead of a const for test control.
var appendEventPostUnlockHook func(busID string, rotated bool, gen int64)

// recordRegistrySeqSkip increments the skip counter and logs at a rate
// limit — see registrySeqSkipLogEvery.
func (m *BusSessionManager) recordRegistrySeqSkip(busID, reason string) {
	n := m.registrySeqSkipCount.Add(1)
	if n == 1 || n%registrySeqSkipLogEvery == 0 {
		slog.Warn("bus: skipping registry seq update (lock contended)",
			"bus_id", busID, "reason", reason, "skip_count", n)
	}
}

// acquireReadCache returns busID's per-bus lock, ALREADY LOCKED, together
// with the *busReadCache that lock now guards — fetching or creating both
// as one indivisible unit, and retrying if eviction raced the acquisition.
//
// Why this can't just be "fetch/create the lock, lock.Lock(), THEN
// fetch/create the cache entry" as two independent trips through
// readCacheMetaMu (an earlier version of this cache did exactly that, via
// a since-removed readCacheLockFor helper): there is an UNBOUNDED gap
// between those two steps — lock.Lock() can block for as long as the
// previous holder takes. If eviction runs during that gap
// (evictReadCacheLocked deletes both readCacheLocks[busID] and
// readCache[busID] together), a caller that already fetched the OLD lock
// reference and is now just waiting to acquire it ends up, once it finally
// does, creating a fresh cache entry under a lock that is no longer
// registered in readCacheLocks. A THIRD caller arriving after eviction then
// fetches the lock fresh, finds no entry, and gets handed a DIFFERENT new
// lock — which it can acquire immediately, uncontended, and then fetch the
// SAME fresh cache entry the first caller is still using. Two goroutines
// now mutate one *busReadCache under two different mutexes: no actual
// exclusion. (Caught by
// TestReadEventsSince_ConcurrentAcrossBusesUnderEvictionPressure under
// -race while validating the myrgic/cogos#564 review fix — a different
// manifestation of the same root cause, eviction desynchronizing per-bus
// lock identity from cache identity, not a new unrelated defect.)
//
// The fix: after acquiring a candidate lock, re-verify — under
// readCacheMetaMu, atomically with the cache fetch/create — that this lock
// is STILL the one registered for busID. If eviction replaced it while we
// were blocked, our lock is stale: release it and retry, which will either
// find the newly-registered canonical lock (installed by whoever raced us)
// or install one itself. Whoever's verification succeeds fetches/creates
// the cache entry in that SAME critical section, so no third party can
// register yet another competing lock in between. Bounded retries in
// practice: eviction is rare relative to reads, and each retry either wins
// or converges on a lock everyone else agrees is canonical.
func (m *BusSessionManager) acquireReadCache(busID string) (*sync.Mutex, *busReadCache) {
	for {
		m.readCacheMetaMu.Lock()
		lock, ok := m.readCacheLocks[busID]
		if !ok {
			lock = &sync.Mutex{}
			m.readCacheLocks[busID] = lock
		}
		m.readCacheMetaMu.Unlock()

		lock.Lock()

		m.readCacheMetaMu.Lock()
		if m.readCacheLocks[busID] != lock {
			// Evicted (and possibly already replaced by a competing
			// acquirer) while we were blocked acquiring it — stale; retry
			// against whatever is canonical now.
			m.readCacheMetaMu.Unlock()
			lock.Unlock()
			continue
		}
		cache := m.readCache[busID]
		if cache == nil {
			cache = &busReadCache{seen: make(map[int]bool)}
			m.readCache[busID] = cache
		}
		m.touchReadCacheLRU(busID)
		m.readCacheMetaMu.Unlock()
		return lock, cache
	}
}

// touchReadCacheLRU marks busID most-recently-used and evicts the
// least-recently-used bus cache(s) if that pushes the tracked set past
// maxReadCacheBuses. Must be called with readCacheMetaMu held.
//
// Bounds readCache (#561 follow-up): without this, readCache retains one
// fully-parsed event history plus a seen map[int]bool per bus FOREVER —
// across hundreds of buses that never stop being polled even after they go
// quiet, that is an unbounded-memory trade for the unbounded-CPU bug this
// cache exists to fix. An LRU cap on bus COUNT is the simplest mechanism
// that actually bounds the failure mode observed in practice (many buses,
// each individually cache-bounded already by rotation — see
// maxReadCacheEventsPerBus below for the case rotation doesn't cover): it
// needs no TTL clock, no background sweep, and eviction is driven by the
// same call path that would otherwise grow the map, so it can't fall behind.
func (m *BusSessionManager) touchReadCacheLRU(busID string) {
	if el, ok := m.readCacheLRUIdx[busID]; ok {
		m.readCacheLRU.MoveToFront(el)
		return
	}
	m.readCacheLRUIdx[busID] = m.readCacheLRU.PushFront(busID)

	for m.readCacheLRU.Len() > maxReadCacheBuses {
		back := m.readCacheLRU.Back()
		if back == nil {
			break
		}
		oldest := back.Value.(string)
		if oldest == busID {
			// maxReadCacheBuses < 1 (misconfigured); never evict the entry
			// we were just asked to touch.
			break
		}
		m.evictReadCacheLocked(oldest)
	}
}

// evictReadCacheLocked drops busID's cache entry, per-bus lock, and LRU
// bookkeeping. Must be called with readCacheMetaMu held.
//
// Safe at any moment: busReadCache is purely a derived memoization of
// events.jsonl, never its own source of truth. Dropping an entry costs the
// next reader of busID a full re-parse from offset 0 — same cost the
// pre-#561 implementation always paid — but produces byte-identical results,
// because ReadEventsSince rebuilds a nil/zero-value cache exactly the way it
// rebuilds one after a detected rotation. If another goroutine is
// concurrently mid-read for busID (holding the lock this deletes from
// readCacheLocks via its own already-fetched pointer), eviction here doesn't
// disturb it: it finishes against its own private lock and cache objects,
// and any future caller for busID simply gets a freshly created lock+cache
// pair. No shared mutable state crosses that split, so this cannot race.
func (m *BusSessionManager) evictReadCacheLocked(busID string) {
	// Decrement the global total BEFORE deleting the entry — this is the
	// only place readCacheTotalBytes and readCache/readCacheLRU bookkeeping
	// are guaranteed to change together, so it's where accounting drift
	// would first show up if this line were ever dropped (see the
	// accounting test in bus_session_test.go).
	if c, ok := m.readCache[busID]; ok {
		m.readCacheTotalBytes.Add(-c.bytes)
	}
	delete(m.readCache, busID)
	delete(m.readCacheLocks, busID)
	if el, ok := m.readCacheLRUIdx[busID]; ok {
		m.readCacheLRU.Remove(el)
		delete(m.readCacheLRUIdx, busID)
	}
}

// enforceReadCacheTotalBudgetLocked evicts least-recently-used bus caches
// (via evictReadCacheLocked, so cache/lock/LRU bookkeeping and the global
// byte total all move together) until readCacheTotalBytes fits within
// maxReadCacheTotalBytes, or until there is nothing left to evict. Must be
// called with readCacheMetaMu held.
//
// Unlike touchReadCacheLRU, this does NOT special-case "never evict the
// entry we were just asked to touch": if a single bus's own growth is what
// pushed the total over budget, evicting that bus (freeing it back to a
// clean, offset-0 state for its next read) is the correct outcome, not a
// degenerate one — it's the same self-reset behavior the per-bus caps in
// ReadEventsSince already apply, just decided here for the global total
// instead of a single bus's local bound.
func (m *BusSessionManager) enforceReadCacheTotalBudgetLocked() {
	for m.readCacheTotalBytes.Load() > maxReadCacheTotalBytes {
		back := m.readCacheLRU.Back()
		if back == nil {
			break
		}
		m.evictReadCacheLocked(back.Value.(string))
	}
}

// settleReadCacheBytes is the ONLY place ANY code touches a busReadCache's
// bytes field or m.readCacheTotalBytes — it takes readCacheMetaMu itself,
// briefly, rather than requiring the caller to (contrast the *Locked
// helpers above, which assume it's already held). No other line in this
// file reads or writes cache.bytes directly; a caller that needs its
// current value — the per-bus cap check in ReadEventsSince is the only one
// — uses this method's return value instead of touching the field itself.
// See that return-value contract below.
//
// This closes the race myrgic/cogos#564's review confirmed: ReadEventsSince
// used to mutate cache.bytes (in the parse loop, and in each of the
// rotation / file-not-exist / per-bus-cap reset branches) while holding
// only the per-bus lock, while evictReadCacheLocked reads that same field
// while holding only readCacheMetaMu — two non-overlapping lock domains
// over the same memory, an unsynchronized concurrent read/write. Every
// mutation of cache.bytes now happens here, under readCacheMetaMu, the same
// lock evictReadCacheLocked already holds when it reads c.bytes — so the
// two can no longer race, by construction. cache.offset/.events/.seen/.fi
// are NOT covered by this helper and don't need to be: evictReadCacheLocked
// never reads them, only .bytes, so they're safe exactly as before, guarded
// solely by the per-bus lock (acquireReadCache) ReadEventsSince already
// holds across the whole call.
//
// Liveness check, i.e. the "generation" mechanism: eviction never mutates a
// *busReadCache in place, it only unlinks busID from m.readCache (see
// evictReadCacheLocked) — so `m.readCache[busID] == cache` is exactly "is
// this still the live entry a future caller would see," with no separate
// epoch counter needed: every fresh busReadCache{} allocation is its own
// generation, and pointer identity distinguishes it from both a prior
// (evicted) and a later (recreated) generation for the same busID. If
// cache was evicted out from under an in-flight parse, this helper is a
// no-op: it does NOT credit newBytes to m.readCacheTotalBytes, and does NOT
// double-subtract on a reset (evictReadCacheLocked already did the one true
// subtraction for this instance at eviction time — this instance can never
// be evicted again, since nothing reachable from m.readCache points to it).
// Discarding here, rather than committing anyway, is what prevents the
// second-order bug the review also flagged: an evicted-but-still-parsing
// cache crediting m.readCacheTotalBytes for bytes that can never be
// subtracted back out, drifting the global budget upward forever under
// sustained concurrent polling.
//
// reset=true clears cache's parsed content back to empty (the rotation /
// file-not-exist / per-bus-cap paths); reset=false commits newBytes as
// growth (the parse loop, called once per ReadEventsSince call with the
// total bytes newly folded in, not once per line — keeping this critical
// section O(1) per call, not O(events), so concurrent parses of different
// buses stay concurrent: the expensive file I/O and JSON unmarshal work
// above happens entirely outside readCacheMetaMu, exactly as before).
//
// Return value (myrgic/cogos#561 review, the follow-up to #564): the
// post-commit cache.bytes for cache's CURRENT generation, still read under
// readCacheMetaMu before it's released — so ReadEventsSince's per-bus cap
// check can compare against it without a second, out-of-discipline read of
// the field itself. If cache was evicted out from under the caller (the
// liveness check above found `m.readCache[busID] != cache`), this returns
// -1 instead of cache's stale, never-credited field value: -1 is not a
// value cache.bytes can ever legitimately hold (it only ever holds
// non-negative sums), so it's an unambiguous "this generation is no longer
// live, its cap can't be usefully checked or re-tripped" signal, and the
// caller treats it as "skip the cap check entirely" rather than, say,
// clamping to 0 (which would read as "under budget" and mask real growth,
// or worse invite re-deriving a bytes figure from a struct nothing can
// reach again). An evicted cache is already unreachable from m.readCache —
// no future caller will ever see it — so resetting it again would only
// waste cycles zeroing fields nobody will read; -1 lets the caller skip
// that redundant reset outright instead of performing it and discarding
// the result.
func (m *BusSessionManager) settleReadCacheBytes(busID string, cache *busReadCache, newBytes int64, reset bool) int64 {
	m.readCacheMetaMu.Lock()
	committed := int64(-1)
	if m.readCache[busID] == cache {
		if reset {
			m.readCacheTotalBytes.Add(-cache.bytes)
			cache.bytes = 0
		} else if newBytes != 0 {
			cache.bytes += newBytes
			m.readCacheTotalBytes.Add(newBytes)
		}
		committed = cache.bytes
	}
	m.readCacheMetaMu.Unlock()

	if reset {
		// Not covered by the lock above (evictReadCacheLocked never reads
		// these) — safe under the per-bus lock alone, same as always. Reset
		// unconditionally, even if the entry above was already evicted: a
		// still-in-flight caller (e.g. mid-rotation-handling) keeps using
		// this same *busReadCache locally for the rest of its own call —
		// see ReadEventsSince — and needs offset/events/seen to reflect a
		// clean slate regardless of whether this instance is still reachable
		// from m.readCache.
		cache.offset = 0
		cache.events = nil
		cache.seen = make(map[int]bool)
	}
	return committed
}

// ReadEventsSince returns busID's events with Seq > afterSeq, de-duped by
// Seq, in Seq-ascending order. afterSeq <= 0 returns the full history —
// the same contract ReadEvents(busID) has always had (it is now a thin
// wrapper: ReadEventsSince(busID, 0)). A cursor at or beyond the bus's
// current tip returns an empty, non-nil-error slice rather than erroring.
//
// Fixes #561: the naive implementation this replaced re-opened
// events.jsonl and re-Unmarshal'd every line on every call — O(entire bus
// history) per poll, measured at ~50% of kernel CPU against a 1.3 GB bus
// store with ~30 live pollers (see the issue's pprof evidence). This
// method instead maintains a per-bus busReadCache: the byte offset through
// which the file has already been parsed, plus the de-duped events parsed
// so far. Each call Seeks to that offset and only reads/Unmarshal's the
// bytes appended since the LAST call against this manager for this bus —
// so a steady-state poller pays for the handful of new events since its
// last poll, not the whole file, regardless of which caller (or which
// cursor value) triggers the read: ReadEvents(busID) and every
// ReadEventsSince(busID, N) for this bus all share the same cache, so the
// full-history callers benefit too, not just the cursor-aware ones.
//
// Concurrency: a per-bus lock (acquireReadCache) serializes cache access
// for the SAME bus without serializing reads across different buses, and
// is held across the incremental file read — safe because it's a strict
// subset of a single bus's read path, never nested with m.mu (the append
// lock), so it cannot introduce a new deadlock ordering with AppendEvent.
// The file I/O and JSON unmarshal work — the expensive part — runs
// entirely under just this per-bus lock, so concurrent parses of DIFFERENT
// buses stay genuinely concurrent; nothing here serializes them on each
// other.
//
// Lock discipline (myrgic/cogos#564 review; this is the fix for the race
// that PR's review confirmed, tightened again by the myrgic/cogos#561
// review): busReadCache.bytes is the ONE field on the cache struct that
// eviction (evictReadCacheLocked) also touches, so it's the one field
// guarded by readCacheMetaMu instead of the per-bus lock — every read or
// write of it, on either side, happens under readCacheMetaMu, and ONLY
// inside settleReadCacheBytes or evictReadCacheLocked; this method itself
// never reads or writes cache.bytes directly, not even in its own per-bus
// cap check below, which instead uses settleReadCacheBytes's return value
// (a prior revision of this fix read the field directly there, under only
// the per-bus lock — the #561 review is what closed that gap; see
// settleReadCacheBytes's doc comment for the return-value contract).
// Writes are additionally always nested inside the writer's own per-bus
// lock too, since settleReadCacheBytes is only ever called from within this
// method while it holds that lock — true of every write site today, but
// incidental to correctness: readCacheMetaMu alone is what actually
// serializes every access. Every other field (offset, events, seen, fi)
// stays guarded solely by the per-bus lock, exactly as before, since
// eviction never reads them. Ordering when both locks are held: the
// per-bus lock is always OUTER (held for the whole call), readCacheMetaMu
// always INNER and brief (a handful of field/map operations, never file
// I/O) — this method already established that order for the initial
// fetch+touchLRU below; settleReadCacheBytes's internal locking follows
// the same order. touchReadCacheLRU / evictReadCacheLocked /
// enforceReadCacheTotalBudgetLocked are NEVER called while holding a
// per-bus lock that isn't this call's own, so readCacheMetaMu never waits
// on a per-bus lock — only the reverse — which is what makes this
// ordering deadlock-free.
//
// Generation / liveness: settleReadCacheBytes distinguishes "my cache
// entry is still the one a future caller would see" from "it was evicted
// out from under me while I was parsing" by pointer identity
// (m.readCache[busID] == cache) rather than a separate counter field —
// eviction never mutates a *busReadCache in place, only unlinks it from
// m.readCache, so each fresh allocation is its own generation. If evicted,
// settleReadCacheBytes discards the accumulated byte delta instead of
// crediting it to m.readCacheTotalBytes: this call still returns the
// correct result (computed from cache.events, which IS still valid/complete
// for this call), it just isn't persisted for reuse — see
// settleReadCacheBytes's doc comment for why crediting it anyway would
// drift the global budget upward forever (the object becomes unreachable
// from m.readCache, so nothing can ever evict — and thus decrement — it
// again).
//
// Rotation: detected by FILE IDENTITY (os.SameFile, i.e. device+inode on
// Darwin/Linux), not by size. An earlier version of this cache compared
// fi.Size() < cache.offset, which is a false negative whenever the fresh
// post-rotation file has already grown back to or past the stale cached
// offset before the next read for that bus — the code would then Seek to a
// meaningless byte offset in the brand-new file and silently discard every
// event before it, with cache.offset re-syncing afterward so the loss was
// never surfaced (#561 review). Identity survives growth: AppendEvent's
// rotation path renames the old file away and os.Create's a genuinely new
// one, so the inode always changes at rotation regardless of how much the
// fresh file has grown by the time this next reads it. os.SameFile returns
// false (never panics) whenever either side's identity can't be determined
// — including cache.fi's zero value on a bus's very first read — so an
// unknown identity is conservatively treated as "assume rotation, do a full
// re-read" rather than trusting a stale offset. The old size-shrink check
// is kept as a cheap secondary signal, not the primary one.
//
// Bounding: readCache is capped at maxReadCacheBuses distinct buses (LRU
// eviction, touchReadCacheLRU), at maxReadCacheEventsPerBus parsed events
// per bus, at maxReadCacheBytesPerBus retained bytes per bus, and at
// maxReadCacheTotalBytes retained bytes SUMMED ACROSS EVERY BUS COMBINED
// (all checked below) — see maxReadCacheBuses's doc comment for why an
// unbounded cache is the same class of bug #561 fixes, just in memory
// instead of CPU, and maxReadCacheBytesPerBus's doc comment for why the
// count cap alone doesn't close it (a single oversized event is count=1).
// The global total exists because the three per-dimension bounds above
// compose MULTIPLICATIVELY (maxReadCacheBuses x maxReadCacheBytesPerBus is
// a worst case in the tens of GB) — see maxReadCacheTotalBytes's doc
// comment for the budget figure and its justification. Evicting a cache
// entry is always safe: see evictReadCacheLocked.
//
// Aliasing (deliberately NOT deep-copied, see #561 review's unverified
// note): the returned []BusBlock is a fresh slice (copy() below), but each
// element's Payload (a map) and Prev (a slice) are shallow-copied struct
// fields, so every caller's returned events alias the SAME Payload map /
// Prev backing array held in cache.events — and thus each other, across
// every past and future caller of this bus. A real deep copy here would
// mean re-walking and re-allocating every returned event's Payload map on
// every call, which for a full-history caller (ReadEvents == afterSeq 0)
// is exactly the O(entire bus history)-per-call cost class #561 exists to
// eliminate — it would erode the fix for the callers most likely to invoke
// it repeatedly (sessions.go, peer_awareness_query.go, session_fork.go all
// call ReadEvents to recompute full state). Deferred rather than fixed:
// audited as of this PR, no caller mutates a returned event's Payload or
// Prev in place. THE INVARIANT ANY FUTURE CALLER MUST HOLD: treat returned
// BusBlock.Payload/.Prev as read-only. Mutating either in place corrupts
// the shared cache for every other past/future reader of this bus without
// holding acquireReadCache's lock — i.e. a data race plus cross-caller
// state leakage. A caller that needs to mutate must copy Payload/Prev
// itself first.
func (m *BusSessionManager) ReadEventsSince(busID string, afterSeq int) ([]BusBlock, error) {
	result, _, err := m.readEventsSince(busID, afterSeq, false)
	return result, err
}

// LastSeq returns the Seq of the last event in the bus's events.jsonl (the
// same value ReadEvents(busID)[len-1].Seq yields; 0 for an empty or missing
// bus) without materialising a copy of the bus: it catches the read cache up
// incrementally (parsing only bytes appended since the last read) and reads
// the tail entry in place.
func (m *BusSessionManager) LastSeq(busID string) (int, error) {
	_, tip, err := m.readEventsSince(busID, 0, true)
	return tip, err
}

// readEventsSince is the shared body of ReadEventsSince and LastSeq. With
// tipOnly it skips building the result slice and returns the last cached
// event's Seq as the second value.
func (m *BusSessionManager) readEventsSince(busID string, afterSeq int, tipOnly bool) ([]BusBlock, int, error) {
	if !validPathComponent(busID) {
		return nil, 0, fmt.Errorf("invalid bus_id %q", busID)
	}
	eventsFile := m.EventsPath(busID)

	lock, cache := m.acquireReadCache(busID)
	defer lock.Unlock()

	f, err := os.Open(eventsFile)
	if err != nil {
		if os.IsNotExist(err) {
			// No file yet — nothing to cache either (a stale cache here
			// would mean the bus's events.jsonl was removed out from under
			// us, which EnsureBus/AppendEvent never do apart from the
			// rotation rename+recreate handled below).
			m.settleReadCacheBytes(busID, cache, 0, true)
			cache.fi = nil
			return nil, 0, nil
		}
		return nil, 0, fmt.Errorf("open events file: %w", err)
	}
	defer f.Close()

	fi, statErr := f.Stat()
	if statErr != nil {
		return nil, 0, fmt.Errorf("stat events file: %w", statErr)
	}

	// File-identity check is primary: a rotation always swaps in a new
	// inode (see the doc comment above), and unlike a size comparison this
	// isn't fooled by the fresh file growing past the stale offset before
	// we get here. os.SameFile safely returns false — it never panics —
	// when cache.fi is nil (no prior identity recorded yet), which is
	// exactly the conservative "unknown means treat as rotated" behavior
	// wanted; on a genuinely fresh cache this is a costless no-op since
	// cache.offset is already 0.
	rotated := !os.SameFile(cache.fi, fi)

	// Cheap secondary signal, kept as a backstop: a file that has SHRUNK
	// relative to what we've already parsed cannot be a pure continuation
	// of the cache even in the (implausible) case identity matched.
	if !rotated && fi.Size() < cache.offset {
		rotated = true
	}

	if rotated {
		m.settleReadCacheBytes(busID, cache, 0, true)
	}
	cache.fi = fi

	var newBytes int64
	if fi.Size() > cache.offset {
		if _, err := f.Seek(cache.offset, io.SeekStart); err != nil {
			return nil, 0, fmt.Errorf("seek events file: %w", err)
		}
		reader := bufio.NewReaderSize(f, 256*1024)
		var consumed int64
		for {
			lineBytes, readErr := reader.ReadBytes('\n')
			if n := len(lineBytes); n > 0 && lineBytes[n-1] == '\n' {
				consumed += int64(n)
				if line := lineBytes[:n-1]; len(line) > 0 {
					var block BusBlock
					if err := json.Unmarshal(line, &block); err == nil {
						if !cache.seen[block.Seq] {
							cache.seen[block.Seq] = true
							cache.events = append(cache.events, block)
							// Accumulated locally, not committed to
							// cache.bytes/m.readCacheTotalBytes here — see
							// settleReadCacheBytes below and its doc comment
							// (myrgic/cogos#564 review).
							newBytes += int64(len(line))
						}
					}
					// Malformed lines are silently skipped — same as the
					// scanner-based implementation this replaced.
				}
			}
			if readErr != nil {
				// EOF (almost always io.EOF) with no trailing newline on
				// the final chunk means a concurrent AppendEvent's write is
				// either in flight or was torn. Deliberately do NOT count
				// those trailing bytes as consumed: the next call re-reads
				// from the same offset and picks up the completed line
				// once the writer finishes, exactly as a fresh full scan
				// starting from byte 0 would have.
				break
			}
		}
		cache.offset += consumed
	}

	// result's elements alias cache.events' Payload maps / Prev slices —
	// read-only for every caller; see the aliasing paragraph in this
	// method's doc comment.
	var result []BusBlock
	tip := 0
	if tipOnly {
		if n := len(cache.events); n > 0 {
			tip = cache.events[n-1].Seq
		}
	} else if afterSeq <= 0 {
		result = make([]BusBlock, len(cache.events))
		copy(result, cache.events)
	} else {
		// cache.events is Seq-ascending, so the wanted suffix starts at the
		// first entry past afterSeq. Linear scan, not binary search: the
		// steady-state caller (a poller) supplies a cursor near the tail, so
		// this is typically a handful of comparisons, not a real search cost.
		start := len(cache.events)
		for i, e := range cache.events {
			if e.Seq > afterSeq {
				start = i
				break
			}
		}
		result = make([]BusBlock, len(cache.events)-start)
		copy(result, cache.events[start:])
	}

	// Commit this call's newly parsed bytes (myrgic/cogos#564 review fix).
	// See settleReadCacheBytes's doc comment for the full argument: this is
	// the ONLY place cache.bytes/m.readCacheTotalBytes are mutated for
	// growth, it takes readCacheMetaMu itself (briefly, O(1) — not once per
	// line), and it silently discards newBytes instead of crediting it if
	// this bus's entry was evicted while we were parsing above, which is
	// what stops the global budget from drifting upward for an entry
	// nothing can ever evict (and thus decrement) again.
	//
	// committedBytes captures the post-commit total settleReadCacheBytes
	// just read under readCacheMetaMu, so the per-bus cap check right below
	// can use THIS value instead of re-reading cache.bytes itself outside
	// that lock (myrgic/cogos#561 review, the follow-up to #564: an earlier
	// version of this fix committed growth here but then read cache.bytes
	// directly in the cap check below, under only the per-bus lock —
	// contradicting the very discipline settleReadCacheBytes exists to
	// enforce). -1 means "no fresh commit to check against this call": either
	// newBytes was 0 (nothing grew, so cache.bytes can't have newly crossed
	// the cap — see the growth/cap-check pairing note below), or the entry
	// was evicted out from under this call (see settleReadCacheBytes's
	// return-value doc comment) — the cap check below treats both the same
	// way, by skipping.
	committedBytes := int64(-1)
	if newBytes != 0 {
		committedBytes = m.settleReadCacheBytes(busID, cache, newBytes, false)
	}

	// Per-bus event-count and byte bounds (#561 follow-up). A bus normally
	// stays bounded by eventsFileMaxBytes (rotation clears its cache — see
	// the identity check above), but two failure modes slip past that:
	//
	//   - a very high volume of small events can accumulate a large parsed
	//     slice (and a large seen map) before the byte-size threshold is
	//     ever crossed on the underlying file — bounded by
	//     maxReadCacheEventsPerBus, a cheap guard on entry/seen-map count.
	//   - a single oversized event's payload sits at count=1, far under the
	//     count cap, and would otherwise stay resident indefinitely — this
	//     is what maxReadCacheBytesPerBus closes (myrgic/cogos#561 review).
	//     Ingress-side bounding of a single event's payload size is a
	//     separate concern, not fixed here — see myrgic/cogos#565.
	//
	// Either bound tripping drops the entry so the NEXT read starts clean
	// and re-parses from offset 0. Safe to do after result is already
	// computed: this call's answer was built from the cache as it stood a
	// moment ago, so resetting it now cannot change what's returned here
	// (see evictReadCacheLocked's doc comment for the same argument in the
	// LRU case — this is the identical invariant, applied per-bus instead
	// of across buses).
	//
	// Gated on committedBytes >= 0, i.e. this call actually committed a
	// fresh cache.bytes value above: len(cache.events) can only grow in the
	// same parse loop that accumulates newBytes (the append and the
	// newBytes += are the same branch — see the loop above), so if newBytes
	// was 0 this call, neither len(cache.events) nor cache.bytes changed and
	// nothing new could have crossed either cap; if the entry was evicted,
	// it's already unreachable from m.readCache and resetting it again would
	// only spend cycles zeroing fields nothing will ever read.
	if committedBytes >= 0 && (len(cache.events) > maxReadCacheEventsPerBus || committedBytes > maxReadCacheBytesPerBus) {
		trippedEvents := len(cache.events)
		m.settleReadCacheBytes(busID, cache, 0, true)
		m.noteReadCachePerBusReset(busID, trippedEvents, committedBytes)
	}

	// Global byte budget (#561 follow-up: composition ceiling — see
	// maxReadCacheTotalBytes's doc comment). Checked after result is
	// already computed, same as the per-bus caps just above: whatever gets
	// evicted here, including possibly THIS bus's own entry, cannot change
	// what this call returns, only what the next read of an affected bus
	// has to re-parse. Cheap-check the atomic total before taking
	// readCacheMetaMu so the common (under-budget) path never pays for the
	// lock.
	if m.readCacheTotalBytes.Load() > maxReadCacheTotalBytes {
		m.readCacheMetaMu.Lock()
		m.enforceReadCacheTotalBudgetLocked()
		m.readCacheMetaMu.Unlock()
	}

	return result, tip, nil
}

// ReadCachePerBusResets reports how many times a per-bus read-cache cap
// dropped an entry since process start. Healthy steady state is 0.
func (m *BusSessionManager) ReadCachePerBusResets() int64 {
	return m.readCachePerBusResets.Load()
}

// noteReadCachePerBusReset records a per-bus cap reset and emits a WARN at
// most once a minute. events/bytes are the values that tripped the cap.
func (m *BusSessionManager) noteReadCachePerBusReset(busID string, events int, bytes int64) {
	total := m.readCachePerBusResets.Add(1)
	now := time.Now().UnixNano()
	last := m.readCacheResetWarnNanos.Load()
	if now-last < int64(time.Minute) || !m.readCacheResetWarnNanos.CompareAndSwap(last, now) {
		return
	}
	slog.Warn("bus: read cache cap tripped, bus outgrew its cache before rotating; next read re-parses from offset 0",
		"bus_id", busID, "events", events, "bytes", bytes,
		"max_events", maxReadCacheEventsPerBus, "max_bytes", maxReadCacheBytesPerBus,
		"resets_total", total)
}

// ReadEvents reads all events from a bus. De-dups by seq (file may have
// duplicates from crash recovery). Equivalent to ReadEventsSince(busID, 0)
// — kept as its own name because most callers want "everything", and that
// reads better at those call sites than a literal 0 cursor would. See
// ReadEventsSince for the caching behaviour this now shares.
func (m *BusSessionManager) ReadEvents(busID string) ([]BusBlock, error) {
	return m.ReadEventsSince(busID, 0)
}

// readLastNonEmptyLine returns the last non-empty line of f (without its
// trailing newline), reading backwards from EOF in fixed chunks so the cost
// is proportional to the last line's length, not the file's, and no line is
// too long to read.
func readLastNonEmptyLine(f *os.File) (string, error) {
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	const chunk = 64 * 1024
	end := fi.Size()
	var tail []byte // bytes from the current scan position to end
	for end > 0 || len(tail) > 0 {
		// Trim trailing newlines / CRs: we want the last NON-EMPTY line.
		for len(tail) > 0 && (tail[len(tail)-1] == '\n' || tail[len(tail)-1] == '\r') {
			tail = tail[:len(tail)-1]
		}
		if i := bytes.LastIndexByte(tail, '\n'); i >= 0 {
			return string(tail[i+1:]), nil
		}
		if end == 0 {
			return string(tail), nil
		}
		n := int64(chunk)
		if end < n {
			n = end
		}
		end -= n
		buf := make([]byte, n)
		if _, err := f.ReadAt(buf, end); err != nil && err != io.EOF {
			return "", err
		}
		tail = append(buf, tail...)
	}
	return "", nil
}
