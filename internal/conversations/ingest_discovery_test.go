package conversations

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// discoveryFixture is a workspace root with one ingest root whose files and
// dirs are backdated, so nothing is "hot" and every dir mtime is settled.
type discoveryFixture struct {
	t          *testing.T
	p          *Provider
	root       string
	ingestRoot string
	clock      time.Time
	old        time.Time
}

func newDiscoveryFixture(t *testing.T) *discoveryFixture {
	t.Helper()
	p, root := newTestProvider(t)
	ingestRoot := t.TempDir()
	writeObservatoryConfigFull(t, root, nil, []string{ingestRoot})
	f := &discoveryFixture{
		t:          t,
		p:          p,
		root:       root,
		ingestRoot: ingestRoot,
		clock:      time.Now(),
	}
	f.old = f.clock.Add(-2 * time.Hour)
	p.ingestDiscovery.now = func() time.Time { return f.clock }
	return f
}

// write creates or replaces <ingestRoot>/<source>/<name>.jsonl and backdates
// the file, its source dir and the ingest root to mtime.
func (f *discoveryFixture) write(source, name, content string, mtime time.Time) string {
	f.t.Helper()
	dir := filepath.Join(f.ingestRoot, source)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	path := filepath.Join(dir, name+".jsonl")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
	f.touch(path, mtime)
	f.touch(dir, mtime)
	f.touch(f.ingestRoot, mtime)
	return path
}

func (f *discoveryFixture) touch(path string, mtime time.Time) {
	f.t.Helper()
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		f.t.Fatal(err)
	}
}

func (f *discoveryFixture) tick() []ingestSourceInfo {
	f.t.Helper()
	cfgAny, err := f.p.LoadConfig(f.root)
	if err != nil {
		f.t.Fatalf("LoadConfig: %v", err)
	}
	return cfgAny.(*providerConfig).IngestSources
}

func findSource(srcs []ingestSourceInfo, name string) *ingestSourceInfo {
	for i := range srcs {
		if srcs[i].Source == name {
			return &srcs[i]
		}
	}
	return nil
}

// TestIngestDiscovery_SecondTickNoWalk: with nothing changed, the second
// reconcile tick neither re-lists a directory nor stats a file. It only
// stats the ingest root and the source dirs.
func TestIngestDiscovery_SecondTickNoWalk(t *testing.T) {
	f := newDiscoveryFixture(t)
	f.write("hermes", "run-1", "a\n", f.old)
	f.write("hermes", "run-2", "bb\n", f.old)
	f.write("lmstudio", "run-1", "ccc\n", f.old)

	first := f.tick()
	after1 := f.p.ingestDiscovery.Stats()
	if after1.FullWalks != 1 || after1.FileStats != 3 {
		t.Fatalf("first tick stats = %+v, want 1 full walk and 3 file stats", after1)
	}

	f.clock = f.clock.Add(30 * time.Second)
	second := f.tick()
	after2 := f.p.ingestDiscovery.Stats()
	if after2 != after1 {
		t.Fatalf("second tick did filesystem work: before %+v, after %+v", after1, after2)
	}
	if len(second) != len(first) || len(second) != 2 {
		t.Fatalf("sources changed across an idle tick: %d → %d", len(first), len(second))
	}
	h := findSource(second, "hermes")
	if h == nil || len(h.Files) != 2 || h.TotalSize != 5 || len(h.Sizes) != 2 {
		t.Fatalf("hermes source = %+v, want 2 files, 5 bytes, aligned sizes", h)
	}
}

// TestIngestDiscovery_NewSourceAfterChangeSignal: a new source dir and a new
// file in a known dir are both picked up on the next tick through the dir
// mtime signal, without a full walk.
func TestIngestDiscovery_NewSourceAfterChangeSignal(t *testing.T) {
	f := newDiscoveryFixture(t)
	f.write("hermes", "run-1", "a\n", f.old)
	f.tick()

	newer := f.old.Add(time.Hour) // still cold relative to the clock
	f.write("discord", "export-1", "dd\n", newer)
	f.write("hermes", "run-2", "eee\n", newer)

	f.clock = f.clock.Add(30 * time.Second)
	srcs := f.tick()
	if d := findSource(srcs, "discord"); d == nil || len(d.Files) != 1 {
		t.Fatalf("new source not discovered: %+v", srcs)
	}
	if h := findSource(srcs, "hermes"); h == nil || len(h.Files) != 2 || h.TotalSize != 6 {
		t.Fatalf("new file in known source not discovered: %+v", h)
	}
	if st := f.p.ingestDiscovery.Stats(); st.FullWalks != 1 {
		t.Fatalf("change signal caused a full walk: %+v", st)
	}
}

// TestIngestDiscovery_NewSourceAfterInterval: even with no change signal at
// all (dir mtimes restored), the long interval rediscovers the tree.
func TestIngestDiscovery_NewSourceAfterInterval(t *testing.T) {
	f := newDiscoveryFixture(t)
	f.p.ingestDiscovery.fullInterval = 5 * time.Minute
	f.write("hermes", "run-1", "a\n", f.old)
	f.tick()

	// A new source whose arrival leaves no mtime trace on the root.
	f.write("silent", "run-1", "zz\n", f.old)

	f.clock = f.clock.Add(time.Minute)
	if srcs := f.tick(); findSource(srcs, "silent") != nil {
		t.Fatalf("source with no change signal seen before the interval: %+v", srcs)
	}
	f.clock = f.clock.Add(5 * time.Minute)
	srcs := f.tick()
	if findSource(srcs, "silent") == nil {
		t.Fatalf("source not rediscovered after the interval: %+v", srcs)
	}
	if st := f.p.ingestDiscovery.Stats(); st.FullWalks != 2 {
		t.Fatalf("FullWalks = %d, want 2", st.FullWalks)
	}
}

// TestIngestDiscovery_HotAppendEachTick: an append to a recently written file
// does not move its dir mtime, yet the next tick sees the new size.
func TestIngestDiscovery_HotAppendEachTick(t *testing.T) {
	f := newDiscoveryFixture(t)
	path := f.write("hermes", "live", "a\n", f.clock.Add(-time.Minute))
	f.touch(filepath.Join(f.ingestRoot, "hermes"), f.old)
	f.touch(f.ingestRoot, f.old)
	f.tick()

	fh, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.WriteString("bcd\n"); err != nil {
		t.Fatal(err)
	}
	fh.Close()
	f.touch(path, f.clock)

	f.clock = f.clock.Add(30 * time.Second)
	h := findSource(f.tick(), "hermes")
	if h == nil || h.TotalSize != 6 || h.Sizes[0] != 6 {
		t.Fatalf("hot append not seen: %+v", h)
	}
	if st := f.p.ingestDiscovery.Stats(); st.FullWalks != 1 || st.DirLists != 2 {
		t.Fatalf("hot append needed a walk or re-list: %+v", st)
	}
}

// TestIngestDiscovery_ColdAppendAfterInterval: an append to a long-idle file
// that leaves no hot mtime is bounded by the full interval.
func TestIngestDiscovery_ColdAppendAfterInterval(t *testing.T) {
	f := newDiscoveryFixture(t)
	f.p.ingestDiscovery.fullInterval = 5 * time.Minute
	path := f.write("hermes", "run-1", "a\n", f.old)
	f.tick()

	if err := os.WriteFile(path, []byte("a\nlater\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.touch(path, f.old)

	f.clock = f.clock.Add(6 * time.Minute)
	if h := findSource(f.tick(), "hermes"); h == nil || h.TotalSize != 8 {
		t.Fatalf("cold append not seen after interval: %+v", h)
	}
}

// TestIngestDiscovery_RemovedFileDropped: deleting a file moves the dir mtime
// and the file leaves the source.
func TestIngestDiscovery_RemovedFileDropped(t *testing.T) {
	f := newDiscoveryFixture(t)
	f.write("hermes", "run-1", "a\n", f.old)
	gone := f.write("hermes", "run-2", "b\n", f.old)
	f.tick()

	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	f.touch(filepath.Join(f.ingestRoot, "hermes"), f.old.Add(time.Minute))

	f.clock = f.clock.Add(30 * time.Second)
	if h := findSource(f.tick(), "hermes"); h == nil || len(h.Files) != 1 {
		t.Fatalf("removed file still listed: %+v", h)
	}
}

// TestIngestDiscovery_MergesRootsAndDedupes: one source under two roots is
// one entry; a root listed twice is counted once.
func TestIngestDiscovery_MergesRootsAndDedupes(t *testing.T) {
	r1, r2 := t.TempDir(), t.TempDir()
	for _, r := range []string{r1, r2} {
		if err := os.MkdirAll(filepath.Join(r, "hermes"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(r1, "hermes", "a.jsonl"), []byte("1\n"), 0o644)
	os.WriteFile(filepath.Join(r2, "hermes", "b.jsonl"), []byte("22\n"), 0o644)
	os.WriteFile(filepath.Join(r2, "hermes", "notes.txt"), []byte("x"), 0o644)

	srcs, err := discoverIngestSources(ObservatoryConfig{IngestDirs: []string{r1, r2, r1}})
	if err != nil {
		t.Fatal(err)
	}
	if len(srcs) != 1 || len(srcs[0].Files) != 2 || srcs[0].TotalSize != 5 {
		t.Fatalf("merge/dedupe wrong: %+v", srcs)
	}
	for i, p := range srcs[0].Files {
		fi, _ := os.Stat(p)
		if srcs[0].Sizes[i] != fi.Size() {
			t.Fatalf("Sizes not aligned with Files at %d", i)
		}
	}
}

// TestWatermarkDrift_UsesDiscoveredSizes: with Sizes present, drift is
// decided from them, with no stat of the file.
func TestWatermarkDrift_UsesDiscoveredSizes(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "never-written.jsonl")
	wm := &sourceWatermark{Files: map[string]fileMark{"never-written.jsonl": {Size: 10}}}
	if watermarkDrift(wm, ingestSourceInfo{Files: []string{missing}, Sizes: []int64{10}}) {
		t.Fatal("matching discovered size reported drift")
	}
	if !watermarkDrift(wm, ingestSourceInfo{Files: []string{missing}, Sizes: []int64{11}}) {
		t.Fatal("grown discovered size not reported as drift")
	}
	if !watermarkDrift(wm, ingestSourceInfo{Files: []string{missing}}) {
		t.Fatal("without Sizes, a missing file must still drift via stat")
	}
}

// BenchmarkIngestDiscovery_Tick measures one LoadConfig-equivalent discovery
// tick against a real ingest tree, set by COGOS_BENCH_INGEST_DIR (read-only).
// "uncached" is the pre-cache behavior (full walk every tick); "cached" is a
// steady-state tick.
func BenchmarkIngestDiscovery_Tick(b *testing.B) {
	dir := os.Getenv("COGOS_BENCH_INGEST_DIR")
	if dir == "" {
		b.Skip("set COGOS_BENCH_INGEST_DIR to an ingest root")
	}
	obs := ObservatoryConfig{IngestDirs: []string{dir}}
	b.Run("uncached", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := discoverIngestSources(obs); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("cached", func(b *testing.B) {
		var d ingestDiscovery
		if _, err := d.discover(obs); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if _, err := d.discover(obs); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// TestIngestDiscovery_SymlinkSizeMatchesStat: a symlinked *.jsonl must be
// sized like os.Stat sizes it (the target), because ingest watermarks record
// os.Stat sizes. With lstat sizes, watermarkDrift would see drift every tick.
func TestIngestDiscovery_SymlinkSizeMatchesStat(t *testing.T) {
	f := newDiscoveryFixture(t)
	f.write("hermes", "plain", "a\n", f.old)
	target := filepath.Join(t.TempDir(), "target.jsonl")
	content := strings.Repeat("x", 4096) + "\n"
	if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(f.ingestRoot, "hermes", "linked.jsonl")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	f.touch(target, f.old)
	f.touch(filepath.Join(f.ingestRoot, "hermes"), f.old)
	f.touch(f.ingestRoot, f.old)

	for tick := 0; tick < 2; tick++ {
		src := findSource(f.tick(), "hermes")
		if src == nil {
			t.Fatal("hermes source not discovered")
		}
		want, err := os.Stat(link)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for i, file := range src.Files {
			if filepath.Base(file) == "linked.jsonl" {
				found = true
				if src.Sizes[i] != want.Size() {
					t.Fatalf("tick %d: linked.jsonl size = %d, want os.Stat size %d", tick, src.Sizes[i], want.Size())
				}
			}
		}
		if !found {
			t.Fatalf("tick %d: linked.jsonl not in %v", tick, src.Files)
		}
		f.clock = f.clock.Add(30 * time.Second)
	}
}

// TestIngestDiscovery_AtomicReplaceOfColdFileSeen: replacing a cold file by
// write-temp-then-rename moves the dir mtime but leaves an old file mtime.
// The next tick must see the new size, not the cached one.
func TestIngestDiscovery_AtomicReplaceOfColdFileSeen(t *testing.T) {
	f := newDiscoveryFixture(t)
	path := f.write("hermes", "run-1", "a\n", f.old)
	first := findSource(f.tick(), "hermes")
	if first == nil || first.TotalSize != 2 {
		t.Fatalf("first tick source = %+v, want TotalSize 2", first)
	}

	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte("replaced content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.touch(tmp, f.old) // cold: file mtime stays old
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	f.clock = f.clock.Add(30 * time.Second)
	f.touch(filepath.Join(f.ingestRoot, "hermes"), f.clock) // rename moved the dir

	second := findSource(f.tick(), "hermes")
	if second == nil || second.TotalSize != int64(len("replaced content\n")) {
		t.Fatalf("after atomic replace source = %+v, want TotalSize %d", second, len("replaced content\n"))
	}
}
