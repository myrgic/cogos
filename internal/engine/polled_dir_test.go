package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

const (
	testTick  = 30 * time.Second
	testMonth = 30 * 24 * time.Hour
)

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

// An idle directory costs one stat per tick, and a full re-list once per
// interval. Before, every tick was a full re-list.
func TestPolledDir_IdleCost(t *testing.T) {
	for _, tc := range []struct {
		name     string
		n        int
		age      time.Duration
		interval time.Duration
	}{
		{"small", 400, testMonth, polledFastRelist},
		{"large idle", 2000, testMonth, polledSlowRelist},
		{"large active", 2000, time.Hour, polledFastRelist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPolledFixture(t, tc.n, tc.age)
			ticks := int(tc.interval / testTick)
			for i := 1; i <= 3*ticks; i++ {
				got, cost := f.tick()
				if len(got) != 0 {
					t.Fatalf("idle directory reported %v", got)
				}
				want := polledStats{}
				if i%ticks == 0 {
					want = polledStats{listings: 1, lstats: tc.n}
				}
				if cost != want {
					t.Fatalf("tick %d cost %+v, want %+v", i, cost, want)
				}
			}
		})
	}
}

func TestPolledDir_EntryChanges(t *testing.T) {
	old := time.Now().Add(-testMonth)

	t.Run("new file", func(t *testing.T) {
		f := newPolledFixture(t, 2000, testMonth)
		f.write("new.cog.md", "x", old)
		f.wantChanged("new.cog.md")
		f.wantChanged()
	})
	t.Run("new subdirectory", func(t *testing.T) {
		f := newPolledFixture(t, 300, testMonth)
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
		f := newPolledFixture(t, 300, testMonth)
		f.write("notes.txt", "x", old)
		f.wantChanged()
	})
	t.Run("atomic save over an idle file", func(t *testing.T) {
		f := newPolledFixture(t, 2000, testMonth)
		f.write("tmp", "changed", f.now)
		target := "f001999.cog.md"
		if err := os.Rename(filepath.Join(f.dir, "tmp"), filepath.Join(f.dir, target)); err != nil {
			t.Fatal(err)
		}
		f.wantChanged(target)
	})
	t.Run("removed file", func(t *testing.T) {
		f := newPolledFixture(t, 300, testMonth)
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
		f := newPolledFixture(t, 1, testMonth)
		if err := os.RemoveAll(f.dir); err != nil {
			t.Fatal(err)
		}
		if _, ok := f.d.scan(f.now); ok {
			t.Fatal("scan of a removed directory reported it present")
		}
	})
}

// In-place writes leave the directory mtime alone.
func TestPolledDir_InPlaceWrites(t *testing.T) {
	t.Run("recently modified file, next tick", func(t *testing.T) {
		f := newPolledFixture(t, 2000, testMonth)
		f.write("hot.cog.md", "x", f.now)
		f.setDirTime(f.now.Add(-testMonth / 2))
		f.wantChanged("hot.cog.md")
		f.write("hot.cog.md", "edit", f.now)
		got, cost := f.tick()
		if want := (polledStats{lstats: 1}); !slices.Equal(got, []string{"hot.cog.md"}) || cost != want {
			t.Fatalf("changed = %v at cost %+v, want the one hot file at %+v", got, cost, want)
		}
		f.wantChanged()
		for i := range 5 {
			f.write("hot.cog.md", fmt.Sprint("edit ", i), f.now)
			f.wantChanged("hot.cog.md")
		}
	})
	t.Run("idle files, within one interval", func(t *testing.T) {
		f := newPolledFixture(t, 1500, testMonth)
		f.tick()
		for i := range 1500 {
			f.write(fmt.Sprintf("f%06d.cog.md", i), "edited", f.now.Add(-time.Hour))
		}
		var got []string
		for range int(polledSlowRelist / testTick) {
			names, _ := f.tick()
			got = append(got, names...)
		}
		if len(got) != 1500 || !slices.IsSorted(got) {
			t.Fatalf("%d of 1500 edited files reported, want each once", len(got))
		}
	})
	t.Run("size alone", func(t *testing.T) {
		f := newPolledFixture(t, 300, testMonth)
		f.write("f000001.cog.md", "longer", f.d.entries[1].mtime)
		if n := f.ticksUntil("f000001.cog.md", 2); n != 2 {
			t.Fatalf("reported after %d ticks, want 2", n)
		}
	})
	t.Run("future mtime is neither hot nor active", func(t *testing.T) {
		f := newPolledFixture(t, 2000, testMonth)
		f.write("f000000.cog.md", "x", f.now.Add(1000*time.Hour))
		f.setDirTime(f.now.Add(-testMonth / 2))
		f.wantChanged("f000000.cog.md")
		if f.d.interval != polledSlowRelist {
			t.Fatalf("interval = %v, want %v", f.d.interval, polledSlowRelist)
		}
		if _, cost := f.tick(); cost != (polledStats{}) {
			t.Fatalf("cost = %+v, want none", cost)
		}
	})
}

// Tools that restore times (tar, rsync -t) can add a file and leave the
// directory mtime where it was.
func TestPolledDir_NewFileUnderRestoredDirTime(t *testing.T) {
	f := newPolledFixture(t, 2000, testMonth)
	f.write("late.cog.md", "x", f.now.Add(-testMonth))
	f.setDirTime(f.d.mtime)
	want := int(polledSlowRelist / testTick)
	if got := f.ticksUntil("late.cog.md", want); got != want {
		t.Fatalf("reported after %d ticks, want %d", got, want)
	}
}

// A failed read keeps the old listing, so recovery does not report every file.
func TestPolledDir_UnreadableDirectory(t *testing.T) {
	f := newPolledFixture(t, 300, testMonth)
	if err := os.Chmod(f.dir, 0o300); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(f.dir, 0o755) })
	if _, err := os.ReadDir(f.dir); err == nil {
		t.Skip("permissions do not stop this user from reading the directory")
	}
	f.write("new.cog.md", "x", f.now)
	f.wantChanged()
	if err := os.Chmod(f.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.wantChanged("new.cog.md")
}

// A replacement that keeps name, size and mtime is only visible by inode.
func TestPolledDir_SameTimestampReplacement(t *testing.T) {
	f := newPolledFixture(t, 300, testMonth)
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
	f := newPolledFixture(t, 300, testMonth)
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
	f := newPolledFixture(t, 300, testMonth)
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

// An entry that cannot be read is kept as it was and tried again.
func TestPolledDir_UnreadableEntries(t *testing.T) {
	f := newPolledFixture(t, 300, testMonth)
	if err := os.Chmod(f.dir, 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(f.dir, 0o755) })
	if _, err := os.Lstat(filepath.Join(f.dir, "f000000.cog.md")); err == nil {
		t.Skip("permissions do not stop this user from reading the entries")
	}
	for range 4 { // past the interval
		f.wantChanged()
	}
	if err := os.Chmod(f.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.write("f000007.cog.md", "edited", f.now)
	f.wantChanged("f000007.cog.md")
}

func TestPolledDir_Intervals(t *testing.T) {
	for _, tc := range []struct {
		n      int
		active bool
		want   time.Duration
	}{
		{polledSmallEntries, false, polledFastRelist},
		{polledSmallEntries + 1, false, polledSlowRelist},
		{polledSmallEntries + 1, true, polledFastRelist},
		{polledFastMaxEntries, true, polledFastRelist},
		{polledFastMaxEntries + 1, true, polledSlowRelist},
	} {
		d := &polledDir{entries: make([]polledEntry, tc.n)}
		d.setInterval(tc.active)
		if d.interval != tc.want {
			t.Errorf("%d entries, active %v: interval = %v, want %v", tc.n, tc.active, d.interval, tc.want)
		}
	}
}

// Either the directory or a file in it counts as activity.
func TestPolledDir_ActivitySources(t *testing.T) {
	f := newPolledFixture(t, 1500, testMonth)
	f.setDirTime(f.now.Add(-time.Hour))
	if d := newPolledDir(f.dir, f.now); d.interval != polledFastRelist {
		t.Errorf("recent directory mtime: interval = %v, want %v", d.interval, polledFastRelist)
	}
	f.write("f000000.cog.md", "x", f.now.Add(-time.Hour))
	f.setDirTime(f.now.Add(-testMonth))
	if d := newPolledDir(f.dir, f.now); d.interval != polledFastRelist {
		t.Errorf("recent file mtime: interval = %v, want %v", d.interval, polledFastRelist)
	}
}

// The interval follows activity both ways while the directory is polled.
func TestPolledDir_IntervalFollowsActivity(t *testing.T) {
	f := newPolledFixture(t, 1500, testMonth)
	if f.d.interval != polledSlowRelist {
		t.Fatalf("idle interval = %v, want %v", f.d.interval, polledSlowRelist)
	}
	f.write("new.cog.md", "x", f.now)
	f.wantChanged("new.cog.md")
	if f.d.interval != polledFastRelist {
		t.Fatalf("interval after a change = %v, want %v", f.d.interval, polledFastRelist)
	}
	f.now = f.now.Add(polledActiveWindow)
	f.wantChanged()
	if f.d.interval != polledSlowRelist {
		t.Fatalf("interval after a quiet week = %v, want %v", f.d.interval, polledSlowRelist)
	}
}

// BenchmarkPolledDir_IdleTick compares one tick over an idle directory with the
// full re-list it replaces.
func BenchmarkPolledDir_IdleTick(b *testing.B) {
	for _, n := range []int{1000, 10000} {
		f := newPolledFixture(b, n, testMonth)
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
