package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

const testTick = 30 * time.Second

// polledFixture is a directory of n idle .cog.md files whose own mtime is idle
// too, and the polledDir watching it. Time is simulated: each tick advances now.
type polledFixture struct {
	t   testing.TB
	dir string
	d   *polledDir
	now time.Time
}

func newPolledFixture(t testing.TB, n int, age time.Duration) *polledFixture {
	t.Helper()
	f := &polledFixture{t: t, dir: t.TempDir(), now: time.Now()}
	for i := range n {
		f.write(fmt.Sprintf("f%06d.cog.md", i), "x", f.now.Add(-age))
	}
	f.write("ignored.txt", "x", f.now.Add(-age))
	f.setDirTime(f.now.Add(-age))
	f.d = newPolledDir(f.dir, f.now)
	return f
}

func (f *polledFixture) write(name, body string, mtime time.Time) {
	f.t.Helper()
	p := filepath.Join(f.dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		f.t.Fatal(err)
	}
}

func (f *polledFixture) setDirTime(mtime time.Time) {
	f.t.Helper()
	if err := os.Chtimes(f.dir, mtime, mtime); err != nil {
		f.t.Fatal(err)
	}
}

// tick advances one poll interval and returns the changed names and the
// filesystem work the scan did.
func (f *polledFixture) tick() ([]string, polledStats) {
	f.t.Helper()
	f.now = f.now.Add(testTick)
	before := f.d.stats
	changed, ok := f.d.scan(f.now)
	if !ok {
		f.t.Fatal("scan reported the directory gone")
	}
	names := []string{}
	for _, e := range changed {
		names = append(names, e.name)
	}
	return names, polledStats{f.d.stats.listings - before.listings, f.d.stats.lstats - before.lstats}
}

func (f *polledFixture) wantChanged(want ...string) {
	f.t.Helper()
	if got, _ := f.tick(); !slices.Equal(got, want) {
		f.t.Fatalf("changed = %v, want %v", got, want)
	}
}

// ticksUntil runs ticks until name is reported and returns how many it took.
func (f *polledFixture) ticksUntil(name string, limit int) int {
	f.t.Helper()
	for i := 1; i <= limit; i++ {
		if got, _ := f.tick(); slices.Contains(got, name) {
			return i
		}
	}
	f.t.Fatalf("%s not reported within %d ticks", name, limit)
	return 0
}

// An idle directory costs one stat plus its share of the sweep. The re-list it
// replaces cost one listing and one lstat per entry, every tick.
func TestPolledDir_IdleCost(t *testing.T) {
	const month = 30 * 24 * time.Hour
	for _, tc := range []struct {
		name       string
		n          int
		age        time.Duration
		wantLstats int
	}{
		{"small", 400, month, 200},              // half per 30 s tick: 60 s sweep
		{"large idle", 2000, month, 100},        // a twentieth: 10 min sweep
		{"large active", 2000, time.Hour, 1000}, // changed this week: 60 s sweep
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPolledFixture(t, tc.n, tc.age)
			for range 25 {
				got, cost := f.tick()
				if len(got) != 0 {
					t.Fatalf("idle directory reported %v", got)
				}
				if want := (polledStats{listings: 0, lstats: tc.wantLstats}); cost != want {
					t.Fatalf("cost per tick = %+v, want %+v (re-list: 1 listing, %d lstats)", cost, want, tc.n+1)
				}
			}
		})
	}
}

func TestPolledDir_EntryChanges(t *testing.T) {
	const month = 30 * 24 * time.Hour
	old := time.Now().Add(-month)

	t.Run("new file", func(t *testing.T) {
		f := newPolledFixture(t, 2000, month)
		f.write("new.cog.md", "x", old)
		f.wantChanged("new.cog.md")
		f.wantChanged()
	})
	t.Run("new subdirectory", func(t *testing.T) {
		f := newPolledFixture(t, 300, month)
		if err := os.Mkdir(filepath.Join(f.dir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		f.now = f.now.Add(testTick)
		got, _ := f.d.scan(f.now)
		if len(got) != 1 || got[0].name != "sub" || !got[0].dir {
			t.Fatalf("changed = %+v, want the new subdirectory", got)
		}
		f.wantChanged()
	})
	t.Run("irrelevant file", func(t *testing.T) {
		f := newPolledFixture(t, 300, month)
		f.write("notes.txt", "x", old)
		f.wantChanged()
	})
	t.Run("atomic save over an idle file", func(t *testing.T) {
		f := newPolledFixture(t, 2000, month)
		f.write("tmp", "changed", f.now)
		target := "f001999.cog.md"
		if err := os.Rename(filepath.Join(f.dir, "tmp"), filepath.Join(f.dir, target)); err != nil {
			t.Fatal(err)
		}
		f.wantChanged(target)
	})
	t.Run("removed file", func(t *testing.T) {
		f := newPolledFixture(t, 300, month)
		if err := os.Remove(filepath.Join(f.dir, "f000007.cog.md")); err != nil {
			t.Fatal(err)
		}
		f.wantChanged()
		if len(f.d.entries) != 299 {
			t.Fatalf("%d entries after a removal, want 299", len(f.d.entries))
		}
		f.write("f000007.cog.md", "x", old)
		f.wantChanged("f000007.cog.md")
	})
	t.Run("directory removed", func(t *testing.T) {
		f := newPolledFixture(t, 1, month)
		if err := os.RemoveAll(f.dir); err != nil {
			t.Fatal(err)
		}
		if _, ok := f.d.scan(f.now); ok {
			t.Fatal("scan of a removed directory reported it present")
		}
	})
}

// In-place writes leave the directory mtime alone, so they depend on the hot
// set and the sweep.
func TestPolledDir_InPlaceWrites(t *testing.T) {
	const month = 30 * 24 * time.Hour

	t.Run("recently modified file, next tick", func(t *testing.T) {
		f := newPolledFixture(t, 2000, month)
		f.write("f001500.cog.md", "a", f.now)
		f.setDirTime(f.now.Add(-month))
		f.ticksUntil("f001500.cog.md", 20)
		for i := range 5 {
			f.write("f001500.cog.md", fmt.Sprint("edit ", i), f.now)
			f.wantChanged("f001500.cog.md")
		}
	})
	t.Run("idle file, within one sweep", func(t *testing.T) {
		for _, tc := range []struct{ n, ticks int }{{400, 3}, {2000, 21}} {
			for _, i := range []int{0, tc.n / 2, tc.n - 1} {
				f := newPolledFixture(t, tc.n, month)
				f.tick()
				name := fmt.Sprintf("f%06d.cog.md", i)
				f.write(name, "edited", f.now)
				f.ticksUntil(name, tc.ticks)
			}
		}
	})
	t.Run("future mtime is not permanently hot", func(t *testing.T) {
		f := newPolledFixture(t, 2000, month)
		f.write("f000000.cog.md", "x", f.now.Add(1000*time.Hour))
		f.setDirTime(f.now.Add(-month))
		f.ticksUntil("f000000.cog.md", 21)
		for range 25 {
			if e := f.d.entries[0]; !e.mtime.After(f.now) {
				t.Fatalf("fixture mtime %v is not in the future", e.mtime)
			}
			sweep := (len(f.d.entries)*int(testTick) + int(f.d.sweep) - 1) / int(f.d.sweep)
			if _, cost := f.tick(); cost.lstats != sweep {
				t.Fatalf("lstats = %d, want the sweep alone (%d)", cost.lstats, sweep)
			}
		}
	})
	t.Run("each file checked at most once per tick", func(t *testing.T) {
		f := newPolledFixture(t, 300, time.Minute) // all hot, all also swept
		if _, cost := f.tick(); cost.lstats != 300 {
			t.Fatalf("lstats = %d, want 300", cost.lstats)
		}
	})
}

// A replacement that keeps name, size and mtime is only visible by inode.
func TestPolledDir_SameTimestampReplacement(t *testing.T) {
	f := newPolledFixture(t, 300, 30*24*time.Hour)
	target := filepath.Join(f.dir, "f000100.cog.md")
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if fileIno(info) == 0 {
		t.Skip("no inode numbers on this platform")
	}
	f.write("tmp", "y", info.ModTime())
	if err := os.Rename(filepath.Join(f.dir, "tmp"), target); err != nil {
		t.Fatal(err)
	}
	f.wantChanged("f000100.cog.md")
}

// A change that lands in the same timestamp granule as a listing leaves the
// directory mtime unmoved, so a listing of a just-modified directory is redone.
func TestPolledDir_RelistsUntilSettled(t *testing.T) {
	f := newPolledFixture(t, 300, 30*24*time.Hour)
	granule := f.now.Add(testTick) // the instant of the next scan
	f.write("first.cog.md", "x", f.now)
	f.setDirTime(granule)
	f.wantChanged("first.cog.md")

	f.write("second.cog.md", "x", f.now)
	f.setDirTime(granule)
	f.wantChanged("second.cog.md")
	if _, cost := f.tick(); cost.listings != 0 {
		t.Fatal("still re-listing once the directory has settled")
	}
}

// Replacing the whole directory with one that looks the same from outside must
// not leave the old listing in place.
func TestPolledDir_RecreatedDirectory(t *testing.T) {
	f := newPolledFixture(t, 300, 30*24*time.Hour)
	info, err := os.Stat(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	if fileIno(info) == 0 {
		t.Skip("no inode numbers on this platform")
	}
	if err := os.Rename(f.dir, f.dir+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.write("f000001.cog.md", "x", info.ModTime())
	f.setDirTime(info.ModTime())
	f.wantChanged("f000001.cog.md")
	if len(f.d.entries) != 1 {
		t.Fatalf("%d entries, want 1", len(f.d.entries))
	}
}

func TestPolledDir_SweepTiers(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		n    int
		age  time.Duration
		want time.Duration
	}{
		{polledSmallEntries, 365 * 24 * time.Hour, polledFastSweep},
		{polledSmallEntries + 1, 365 * 24 * time.Hour, polledSlowSweep},
		{polledSmallEntries + 1, time.Hour, polledFastSweep},
		{polledFastMaxEntries, time.Hour, polledFastSweep},
		{polledFastMaxEntries + 1, time.Hour, polledSlowSweep},
	} {
		d := &polledDir{entries: make([]polledEntry, tc.n), newest: now.Add(-tc.age)}
		d.chooseSweep(now)
		if d.sweep != tc.want {
			t.Errorf("%d entries, newest %v old: sweep = %v, want %v", tc.n, tc.age, d.sweep, tc.want)
		}
	}
}

// BenchmarkPolledDir_IdleTick compares one tick over an idle directory with the
// full re-list it replaces.
func BenchmarkPolledDir_IdleTick(b *testing.B) {
	for _, n := range []int{1000, 10000} {
		f := newPolledFixture(b, n, 30*24*time.Hour)
		b.Run(fmt.Sprintf("relist/%d", n), func(b *testing.B) {
			for b.Loop() {
				entries, err := os.ReadDir(f.dir)
				if err != nil {
					b.Fatal(err)
				}
				seen := make(map[string]polledFile, len(entries))
				for _, e := range entries {
					info, err := e.Info()
					if err != nil {
						b.Fatal(err)
					}
					seen[e.Name()] = polledFile{mtime: info.ModTime(), size: info.Size(), dir: e.IsDir()}
				}
			}
		})
		b.Run(fmt.Sprintf("scan/%d", n), func(b *testing.B) {
			for b.Loop() {
				f.tick()
			}
		})
	}
}
