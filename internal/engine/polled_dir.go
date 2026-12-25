// polled_dir.go — change detection for directories too large for fsnotify.
//
// Re-reading and lstat'ing every entry on every tick costs O(corpus) syscalls
// even when nothing changed. polledDir finds the same changes from three
// cheaper signals:
//
//  1. The directory's own mtime, read every tick. Creating, deleting or
//     renaming an entry moves it, including the rename-over of an atomic save.
//     When it moves, the directory is re-listed and every relevant entry is
//     lstat'd.
//  2. Files modified within polledHotWindow, lstat'd every tick. An in-place
//     write does not move the directory mtime, and these are the likely ones.
//  3. A rotating sweep over the remaining files, which bounds how late an
//     in-place write to a long-idle file is noticed: one sweep interval plus
//     one tick.
//
// Signal 1 relies on the filesystem updating directory mtimes, which APFS,
// ext4, xfs, btrfs and NTFS do.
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

	// polledFastSweep and polledSlowSweep are the periods over which every
	// file in a directory is re-checked for in-place writes.
	polledFastSweep = time.Minute
	polledSlowSweep = 10 * time.Minute

	// Directories with at most polledSmallEntries relevant entries always
	// sweep fast. Up to polledFastMaxEntries they sweep fast while something
	// in them changed within polledActiveWindow. Larger ones sweep slowly:
	// there the lstat cost outweighs earlier notice of an in-place write.
	polledSmallEntries   = 1024
	polledFastMaxEntries = 24000
	polledActiveWindow   = 7 * 24 * time.Hour
)

// polledFile is the fingerprint used to diff a polled directory.
type polledFile struct {
	mtime time.Time
	size  int64
	// ino catches a replacement that kept size and mtime (cp -p, rsync -t).
	// Zero where the platform does not expose it.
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

	entries []polledEntry // subdirectories and *.cog.md files, sorted by name
	newest  time.Time     // latest mtime seen on the directory or a file in it

	cursor   int       // next entry for the sweep
	lastScan time.Time // when the sweep last advanced
	sweep    time.Duration

	stats polledStats
}

// polledStats counts the filesystem work done over the life of a polledDir.
type polledStats struct {
	listings int // full directory reads
	lstats   int // per-entry lstat calls
}

// newPolledDir seeds a polledDir with the directory's current contents.
func newPolledDir(path string, now time.Time) *polledDir {
	d := &polledDir{path: path, lastScan: now}
	if info, err := os.Stat(path); err == nil {
		d.relist(info, now)
	}
	d.chooseSweep(now)
	return d
}

// scan returns the entries that are new or changed since the last scan, and
// false once the directory no longer exists.
func (d *polledDir) scan(now time.Time) ([]polledEntry, bool) {
	info, err := os.Stat(d.path)
	if err != nil {
		return nil, false
	}

	var changed []polledEntry
	if !d.settled || fileIno(info) != d.ino || !info.ModTime().Equal(d.mtime) {
		changed = d.relist(info, now)
	} else {
		changed = d.recheck(now)
	}
	d.lastScan = now
	d.chooseSweep(now)
	return changed, true
}

// relist re-reads the directory and lstats every relevant entry. info is the
// directory's own FileInfo, taken before the read.
func (d *polledDir) relist(info os.FileInfo, now time.Time) []polledEntry {
	d.settled = false
	d.stats.listings++
	listing, err := os.ReadDir(d.path)
	if err != nil {
		return nil // keep the previous state and retry on the next scan
	}

	var changed []polledEntry
	complete := true
	entries := make([]polledEntry, 0, len(d.entries))
	old := d.entries
	for _, e := range listing {
		if !e.IsDir() && !strings.HasSuffix(e.Name(), ".cog.md") {
			continue
		}
		// Both lists are sorted by name, so they are diffed in one pass.
		for len(old) > 0 && old[0].name < e.Name() {
			old = old[1:]
		}
		seen := len(old) > 0 && old[0].name == e.Name()

		d.stats.lstats++
		fi, err := e.Info()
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
		d.note(cur.polledFile)
		entries = append(entries, cur)
	}

	d.entries = entries
	d.cursor = 0
	d.ino = fileIno(info)
	d.mtime = info.ModTime()
	if d.mtime.After(d.newest) {
		d.newest = d.mtime
	}
	age := now.Sub(d.mtime)
	d.settled = complete && (age >= polledSettle || age <= -polledSettle)
	return changed
}

// recheck lstats the hot files and the next slice of the sweep, each file at
// most once.
func (d *polledDir) recheck(now time.Time) []polledEntry {
	n := len(d.entries)
	budget := n
	if elapsed := now.Sub(d.lastScan); elapsed < d.sweep {
		budget = int((int64(n)*int64(max(elapsed, 0)) + int64(d.sweep) - 1) / int64(d.sweep))
	}
	start := d.cursor

	var changed []polledEntry
	for i := range d.entries {
		e := &d.entries[i]
		if e.dir {
			continue // replacing a subdirectory moves this directory's mtime
		}
		age := now.Sub(e.mtime)
		hot := age >= 0 && age < polledHotWindow
		if inSweep := (i-start+n)%n < budget; !hot && !inSweep {
			continue
		}
		d.stats.lstats++
		fi, err := os.Lstat(filepath.Join(d.path, e.name))
		if err != nil {
			continue // a removal moves the directory mtime; the next scan re-lists
		}
		if cur := newPolledFile(fi); cur.changedFrom(e.polledFile) {
			e.polledFile = cur
			d.note(cur)
			changed = append(changed, *e)
		}
	}
	if n > 0 {
		d.cursor = (start + budget) % n
	}
	return changed
}

func (d *polledDir) note(f polledFile) {
	if !f.dir && f.mtime.After(d.newest) {
		d.newest = f.mtime
	}
}

// chooseSweep picks the sweep period and logs when it changes, since it decides
// how late an in-place write can be noticed.
func (d *polledDir) chooseSweep(now time.Time) {
	n := len(d.entries)
	sweep := polledSlowSweep
	if n <= polledSmallEntries || (n <= polledFastMaxEntries && now.Sub(d.newest) < polledActiveWindow) {
		sweep = polledFastSweep
	}
	if d.sweep != 0 && d.sweep != sweep {
		slog.Info("mem_watcher: in-place edit check interval changed",
			"path", d.path, "entries", n, "from", d.sweep, "to", sweep)
	}
	d.sweep = sweep
}
