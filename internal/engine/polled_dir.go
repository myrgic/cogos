// polled_dir.go — change detection for directories too large for fsnotify.
//
// Re-listing a directory and lstat'ing every entry on every tick costs
// O(corpus) syscalls even when nothing changed. polledDir re-lists only when
// there is a reason to:
//
//  1. The directory's own mtime moved. Creating, deleting or renaming an entry
//     moves it, including the rename-over of an atomic save.
//  2. The last listing is older than the re-list interval. This catches what
//     the directory mtime does not show: an in-place write to a file that was
//     idle, or a tool that restored the directory mtime after adding files
//     (tar, rsync -t). It bounds how late a change of size, mtime or inode is
//     noticed to one interval plus one tick.
//
// Between listings, only files modified within polledHotWindow are lstat'd, so
// that repeated in-place writes to a file in use are noticed on the next tick.
package engine

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// polledHotWindow is how recently a file must have been modified to be
	// checked on every tick.
	polledHotWindow = 30 * time.Minute

	// polledSettle is how old a directory's mtime must be when it is listed
	// for that listing to be trusted. A change inside the same timestamp
	// granule as the listing would otherwise leave the mtime looking unmoved.
	polledSettle = 2 * time.Second

	// polledFastRelist and polledSlowRelist are how old a listing may get
	// while the directory mtime stands still. The first tick past that age
	// re-lists.
	polledFastRelist = time.Minute
	polledSlowRelist = 10 * time.Minute

	// Directories with at most polledSmallEntries relevant entries always use
	// polledFastRelist. Up to polledFastMaxEntries they use it while something
	// in them changed within polledActiveWindow. Larger ones use
	// polledSlowRelist: there the cost of a listing outweighs earlier notice
	// of an in-place write. The cap sits below the largest corpus directory in
	// use when it was chosen (about 28,000 files).
	polledSmallEntries   = 1024
	polledFastMaxEntries = 24000
	polledActiveWindow   = 7 * 24 * time.Hour
)

// polledFile is the fingerprint used to diff a polled directory.
type polledFile struct {
	mtime time.Time
	size  int64
	// ino catches a replacement that kept size and mtime (rsync -t, or mv of a
	// cp -p copy). Zero where the platform does not expose it. A filesystem
	// that renumbers inodes would have its files re-indexed on every listing.
	ino uint64
	dir bool
}

func newPolledFile(info os.FileInfo) polledFile {
	return polledFile{mtime: info.ModTime(), size: info.Size(), ino: fileIno(info), dir: info.IsDir()}
}

// changedFrom reports whether an entry that was old is now f in a way that
// matters: file contents may differ, or a directory is a different directory.
func (f polledFile) changedFrom(old polledFile) bool {
	if f.dir != old.dir || f.ino != old.ino {
		return true
	}
	return !f.dir && (f.size != old.size || !f.mtime.Equal(old.mtime))
}

type polledEntry struct {
	name string
	polledFile
}

// polledDir is the last-seen state of one oversized directory. It is not safe
// for concurrent use.
type polledDir struct {
	path string

	ino     uint64
	mtime   time.Time // read before the listing, so a change during it shows next tick
	settled bool      // false forces a re-list on the next scan

	listedAt time.Time
	interval time.Duration // longest a listing is trusted

	entries []polledEntry // subdirectories and *.cog.md files, sorted by name

	stats polledStats
}

// polledStats counts the filesystem work done over the life of a polledDir.
type polledStats struct {
	listings int // full directory reads
	lstats   int // per-entry lstat calls
}

// newPolledDir seeds a polledDir with the directory's current contents.
func newPolledDir(path string, now time.Time) *polledDir {
	d := &polledDir{path: path}
	if info, err := os.Stat(path); err == nil {
		d.relist(info, now)
	}
	return d
}

// scan returns the entries that are new or changed since the last scan, and
// false once the directory no longer exists.
func (d *polledDir) scan(now time.Time) ([]polledEntry, bool) {
	info, err := os.Stat(d.path)
	if err != nil {
		return nil, false
	}
	if !d.settled || fileIno(info) != d.ino || !info.ModTime().Equal(d.mtime) ||
		now.Sub(d.listedAt) >= d.interval {
		return d.relist(info, now), true
	}
	return d.recheckHot(now), true
}

// relist re-reads the directory and lstats every relevant entry. info is the
// directory's own FileInfo, taken before the read.
func (d *polledDir) relist(info os.FileInfo, now time.Time) []polledEntry {
	d.stats.listings++
	listing, err := os.ReadDir(d.path)
	if err != nil {
		return nil // the reason for this listing stands, so the next scan retries
	}

	var changed []polledEntry
	complete := true
	entries := make([]polledEntry, 0, len(d.entries))
	old := d.entries
	active := within(info.ModTime(), now, polledActiveWindow)
	for _, e := range listing {
		if !e.IsDir() && !strings.HasSuffix(e.Name(), ".cog.md") {
			continue
		}
		// Both lists are sorted by name, so they are diffed in one pass.
		for len(old) > 0 && old[0].name < e.Name() {
			old = old[1:]
		}
		seen := len(old) > 0 && old[0].name == e.Name()

		// Not e.Info: on Windows it returns times cached in the directory,
		// which can lag the ones recheckHot reads.
		d.stats.lstats++
		fi, err := os.Lstat(filepath.Join(d.path, e.Name()))
		if err != nil {
			complete = false
			if seen {
				entries = append(entries, old[0])
			}
			continue
		}
		cur := polledEntry{e.Name(), newPolledFile(fi)}
		if !seen || cur.changedFrom(old[0].polledFile) {
			changed = append(changed, cur)
		}
		active = active || (!cur.dir && within(cur.mtime, now, polledActiveWindow))
		entries = append(entries, cur)
	}

	d.entries = entries
	d.ino = fileIno(info)
	d.mtime = info.ModTime()
	d.listedAt = now
	d.setInterval(active)
	age := now.Sub(d.mtime)
	d.settled = complete && (age >= polledSettle || age <= -polledSettle)
	return changed
}

// recheckHot lstats the recently modified files. Subdirectories are skipped:
// replacing one moves this directory's mtime.
func (d *polledDir) recheckHot(now time.Time) []polledEntry {
	var changed []polledEntry
	for i := range d.entries {
		e := &d.entries[i]
		if e.dir || !within(e.mtime, now, polledHotWindow) {
			continue
		}
		d.stats.lstats++
		fi, err := os.Lstat(filepath.Join(d.path, e.name))
		if err != nil {
			continue // a removal moves the directory mtime; the next scan re-lists
		}
		if cur := newPolledFile(fi); cur.changedFrom(e.polledFile) {
			e.polledFile = cur
			changed = append(changed, *e)
		}
	}
	return changed
}

// within reports whether t lies in the window before now. A time in the future
// does not, so a file with a bad clock is not treated as recent forever.
func within(t, now time.Time, window time.Duration) bool {
	age := now.Sub(t)
	return age >= 0 && age < window
}

// setInterval picks the re-list interval and logs when it changes, since it
// decides how late an in-place write can be noticed.
func (d *polledDir) setInterval(active bool) {
	n := len(d.entries)
	interval := polledSlowRelist
	if n <= polledSmallEntries || (n <= polledFastMaxEntries && active) {
		interval = polledFastRelist
	}
	if d.interval != 0 && d.interval != interval {
		slog.Info("mem_watcher: re-list interval changed",
			"path", d.path, "entries", n, "from", d.interval, "to", interval)
	}
	d.interval = interval
}
