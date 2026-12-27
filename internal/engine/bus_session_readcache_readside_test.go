package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeSyntheticBusFile writes n minimal event lines (seq 1..n) straight to
// the bus's events.jsonl. ReadEventsSince only needs parseable lines with
// distinct Seq, and going through AppendEvent 60k times would make the test
// slow for no added coverage.
func writeSyntheticBusFile(t *testing.T, mgr *BusSessionManager, busID string, from, to int) {
	t.Helper()
	p := mgr.EventsPath(busID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	for i := from; i <= to; i++ {
		fmt.Fprintf(w, `{"v":2,"id":"b%d","seq":%d,"ts":"2026-11-30T00:00:00Z","from":"t","type":"m","hash":"h%d","payload":{"i":%d}}`+"\n", i, i, i, i)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
}

// The read cache must never be smaller than what rotation lets a bus grow to.
func TestReadCacheCapsExceedRotationThreshold(t *testing.T) {
	// Bytes: strictly above rotation, with at least 25% headroom (the file
	// can exceed the threshold by one event before it rotates).
	if maxReadCacheBytesPerBus < eventsFileMaxBytes+eventsFileMaxBytes/4 {
		t.Errorf("maxReadCacheBytesPerBus=%d lacks headroom over eventsFileMaxBytes=%d", maxReadCacheBytesPerBus, eventsFileMaxBytes)
	}
	// Events: a rotation-sized file of ~200-byte lines (near-minimal; the
	// live hot buses average 490-690 B) must fit.
	const minRealisticLine = 200
	if maxEvents := int(eventsFileMaxBytes / minRealisticLine); maxReadCacheEventsPerBus < maxEvents {
		t.Errorf("maxReadCacheEventsPerBus=%d below the %d events a %d-byte file of %d-byte lines can hold",
			maxReadCacheEventsPerBus, maxEvents, eventsFileMaxBytes, minRealisticLine)
	}
	// The global budget must hold several maxed-out hot buses (the live
	// working set is ~5 hot buses near rotation) without LRU thrash.
	if maxReadCacheTotalBytes < 5*eventsFileMaxBytes+eventsFileMaxBytes/2 {
		t.Errorf("maxReadCacheTotalBytes=%d cannot hold 5 near-rotation buses of %d bytes", maxReadCacheTotalBytes, eventsFileMaxBytes)
	}
	if maxReadCacheBytesPerBus > maxReadCacheTotalBytes {
		t.Errorf("per-bus byte cap %d exceeds global budget %d", maxReadCacheBytesPerBus, maxReadCacheTotalBytes)
	}
}

// A poller walking a bus past the old 50k-event cap receives every event
// exactly once, and the cache is never reset.
func TestReadEventsSince_PollerPastOldCapDeliversEachEventOnce(t *testing.T) {
	mgr := NewBusSessionManager(t.TempDir())
	const busID = "hot-bus"
	const total = 52_000

	seen := make(map[int]int, total)
	cursor := 0
	deliver := func() {
		evs, err := mgr.ReadEventsSince(busID, cursor)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range evs {
			seen[e.Seq]++
			if e.Seq > cursor {
				cursor = e.Seq
			}
		}
	}
	// Grow in chunks across and beyond the old 50_000 mark, polling between.
	for hi := 10_000; ; hi += 10_000 {
		if hi > total {
			hi = total
		}
		writeSyntheticBusFile(t, mgr, busID, cursor+1, hi)
		deliver()
		if hi == total {
			break
		}
	}
	deliver() // an extra poll at the tip must deliver nothing new
	if len(seen) != total {
		t.Fatalf("delivered %d distinct seqs, want %d", len(seen), total)
	}
	for s := 1; s <= total; s++ {
		if seen[s] != 1 {
			t.Fatalf("seq %d delivered %d times, want exactly 1", s, seen[s])
		}
	}
	if n := mgr.ReadCachePerBusResets(); n != 0 {
		t.Errorf("per-bus cache resets = %d, want 0 (cache must retain a bus past the old 50k cap)", n)
	}
	mgr.readCacheMetaMu.Lock()
	cached := len(mgr.readCache[busID].events)
	mgr.readCacheMetaMu.Unlock()
	if cached != total {
		t.Errorf("cache retains %d events, want %d", cached, total)
	}
	if tip, err := mgr.LastSeq(busID); err != nil || tip != total {
		t.Errorf("LastSeq = %d, %v; want %d", tip, err, total)
	}
}

// The cap trip counter fires when a cap really is exceeded.
func TestReadEventsSince_CapTripIsCounted(t *testing.T) {
	orig := maxReadCacheEventsPerBus
	maxReadCacheEventsPerBus = 5
	t.Cleanup(func() { maxReadCacheEventsPerBus = orig })
	mgr := NewBusSessionManager(t.TempDir())
	writeSyntheticBusFile(t, mgr, "b", 1, 8)
	evs, err := mgr.ReadEventsSince("b", 0)
	if err != nil || len(evs) != 8 {
		t.Fatalf("got %d events, err %v; want 8", len(evs), err)
	}
	if n := mgr.ReadCachePerBusResets(); n != 1 {
		t.Errorf("resets = %d, want 1", n)
	}
}

func TestLastSeq(t *testing.T) {
	mgr := NewBusSessionManager(t.TempDir())
	if tip, err := mgr.LastSeq("nope"); err != nil || tip != 0 {
		t.Fatalf("missing bus: tip=%d err=%v, want 0,nil", tip, err)
	}
	writeSyntheticBusFile(t, mgr, "b", 1, 3)
	if tip, _ := mgr.LastSeq("b"); tip != 3 {
		t.Fatalf("tip=%d want 3", tip)
	}
	writeSyntheticBusFile(t, mgr, "b", 4, 7)
	if tip, _ := mgr.LastSeq("b"); tip != 7 {
		t.Fatalf("tip after append=%d want 7", tip)
	}
}

// Rotation behaviour must be unchanged: the fresh file restarts at seq 1 and
// a poll after rotation delivers exactly the fresh file's events. Uses only
// APIs present on origin/main (ReadEventsSince, AppendEvent) so it passes there.
func TestReadEventsSince_RotationDeliveryUnchanged(t *testing.T) {
	original := eventsFileMaxBytes
	eventsFileMaxBytes = 1024
	t.Cleanup(func() { eventsFileMaxBytes = original })

	mgr := NewBusSessionManager(t.TempDir())
	const busID = "rot-bus"
	archives := func() int {
		n := 0
		entries, _ := os.ReadDir(filepath.Join(mgr.BusesDir(), busID))
		for _, e := range entries {
			if e.Name() != "events.jsonl" && strings.HasPrefix(e.Name(), "events.") {
				n++
			}
		}
		return n
	}
	for i := 0; archives() == 0; i++ {
		if i > 500 {
			t.Fatal("no rotation occurred")
		}
		if _, err := mgr.AppendEvent(busID, "m", "t", map[string]interface{}{"data": strings.Repeat("x", 40)}); err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.ReadEventsSince(busID, 0); err != nil { // keep the cache warm
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if _, err := mgr.AppendEvent(busID, "m", "t", map[string]interface{}{"i": i}); err != nil {
			t.Fatal(err)
		}
	}
	evs, err := mgr.ReadEventsSince(busID, 0)
	if err != nil {
		t.Fatal(err)
	}
	var seqs []int
	for _, e := range evs {
		seqs = append(seqs, e.Seq)
	}
	if fmt.Sprint(seqs) != "[1 2 3]" {
		t.Errorf("post-rotation delivery seqs = %v, want [1 2 3] (fresh file only)", seqs)
	}
}

// Stream connect with since=N replays exactly seq>N, 416s past the tip, and
// the SSE frames carry the same envelope as before.
func TestBusStream_SinceReplaysExactlyNewerEvents(t *testing.T) {
	root := t.TempDir()
	cfg := &Config{WorkspaceRoot: root, CogDir: root + "/.cog", Port: 0, WriteRouteGrantAuthDisabled: true}
	nucleus := &Nucleus{Name: "test"}
	proc := NewProcess(cfg, nucleus)
	srv := NewServer(cfg, nucleus, proc)
	t.Cleanup(func() { _ = proc.Broker().Close() })
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	const busID = "stream-since-bus"
	writeSyntheticBusFile(t, srv.busSessions, busID, 1, 60)

	replay := func(since string) ([]int, int) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/v1/bus/"+busID+"/stream"+since, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, resp.StatusCode
		}
		var got []int
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		want := 0
		switch since {
		case "?since=57":
			want = 3
		case "?since=60":
			want = 0
		default:
			want = 60
		}
		deadline := time.Now().Add(2 * time.Second)
		for (len(got) < want || want == 0) && time.Now().Before(deadline) && sc.Scan() {
			line := sc.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var env struct {
				ID   string          `json:"id"`
				Data json.RawMessage `json:"data"`
			}
			if json.Unmarshal([]byte(line[6:]), &env) != nil || !strings.HasPrefix(env.ID, "replay_") {
				continue
			}
			var d struct {
				Seq  int    `json:"seq"`
				Hash string `json:"hash"`
			}
			_ = json.Unmarshal(env.Data, &d)
			if env.ID != "replay_"+d.Hash {
				t.Errorf("frame id %q != replay_%s", env.ID, d.Hash)
			}
			got = append(got, d.Seq)
			if want == 0 {
				break
			}
		}
		return got, 200
	}

	if got, code := replay("?since=57"); code != 200 || fmt.Sprint(got) != "[58 59 60]" {
		t.Errorf("since=57: code=%d seqs=%v, want [58 59 60]", code, got)
	}
	if got, _ := replay("?since=60"); len(got) != 0 {
		t.Errorf("since=tip replayed %v, want none", got)
	}
	if _, code := replay("?since=61"); code != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("since=61 code=%d, want 416", code)
	}
	if got, _ := replay(""); len(got) != 60 || got[0] != 1 || got[59] != 60 {
		t.Errorf("no since: replayed %d events, want 60 (seq 1..60)", len(got))
	}
}
