package conversations

// Cached discovery of normalized ingest sources.
//
// LoadConfig runs on every reconcile tick. Before this cache it walked every
// ingest root and lstat'ed every *.jsonl file on every tick: ~57k files on a
// busy workstation, and on a node with an HDD-backed VM disk that walk was 90%
// of the kernel's CPU, with reconcile cycles of ~185 s against a 500 ms budget.
//
// The cache keeps the layout (roots → source dirs → files with size and
// mtime) between ticks and refreshes it from cheap signals:
//
//   - Change signal: a directory's mtime moves when an entry is created,
//     removed or renamed in it. Each tick stats only the ingest roots and the
//     source dirs (tens of stats). A root or dir whose mtime moved is
//     re-listed (ReadDir), and only its NEW entries are stat'ed.
//   - Hot files: appending to a file does not move its directory's mtime, so
//     files modified within ingestHotWindow are re-stat'ed every tick. Live
//     observers append to recent files, so live appends still reach the plan
//     at tick latency.
//   - Long interval: every ingestFullRescanInterval the cache is dropped and
//     a full walk runs. This bounds how long an append to a long-idle (cold)
//     file, or any change a filesystem fails to signal through dir mtime,
//     can go unseen.
//
// A directory whose mtime sits within dirMtimeSettle of the moment it was
// listed is listed again next tick: on a filesystem with coarse mtimes an
// entry created in that same tick can land without moving the mtime.

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	ingestFullRescanInterval = 10 * time.Minute
	ingestHotWindow          = 30 * time.Minute
	dirMtimeSettle           = 2 * time.Second
)

// ingestDiscoveryStats counts filesystem work; tests assert on it.
type ingestDiscoveryStats struct {
	FullWalks int // cache rebuilt from scratch
	DirLists  int // ReadDir calls (roots and source dirs)
	FileStats int // per-file stat calls
}

type cachedIngestFile struct {
	size  int64
	mtime time.Time
}

type cachedIngestDir struct {
	path     string
	source   string
	mtime    time.Time
	listedAt time.Time
	files    map[string]cachedIngestFile // base name → last observed stat
}

type cachedIngestRoot struct {
	exists   bool
	mtime    time.Time
	listedAt time.Time
	dirs     map[string]*cachedIngestDir // source name → dir
}

// ingestDiscovery is the per-Provider discovery cache. The zero value is
// ready to use and does a full walk on its first call.
type ingestDiscovery struct {
	mu sync.Mutex

	// Tunables; zero means the package default. Tests shorten them.
	fullInterval time.Duration
	hotWindow    time.Duration
	now          func() time.Time

	key    string // expanded IngestDirs the cache was built for
	fullAt time.Time
	roots  map[string]*cachedIngestRoot // expanded root path → state
	order  []string                     // expanded roots in config order

	// last is the snapshot from the previous call; dirty says the cache
	// changed since. An idle tick returns last without rebuilding it.
	// Consumers treat the Files/Sizes slices as read-only.
	last  []ingestSourceInfo
	dirty bool

	stats ingestDiscoveryStats
}

func (d *ingestDiscovery) clock() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func (d *ingestDiscovery) interval() time.Duration {
	if d.fullInterval > 0 {
		return d.fullInterval
	}
	return ingestFullRescanInterval
}

func (d *ingestDiscovery) hot() time.Duration {
	if d.hotWindow > 0 {
		return d.hotWindow
	}
	return ingestHotWindow
}

// Stats returns a copy of the work counters.
func (d *ingestDiscovery) Stats() ingestDiscoveryStats {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stats
}

// discover returns the ingest sources for obs, refreshing the cache as
// cheaply as the change signals allow. On any error the cache is dropped so
// the next call starts from a full walk.
func (d *ingestDiscovery) discover(obs ObservatoryConfig) ([]ingestSourceInfo, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	order := make([]string, 0, len(obs.IngestDirs))
	seenRoot := make(map[string]struct{}, len(obs.IngestDirs))
	for _, r := range obs.IngestDirs {
		r = expandHome(r)
		if _, dup := seenRoot[r]; dup {
			continue // a root listed twice is walked once
		}
		seenRoot[r] = struct{}{}
		order = append(order, r)
	}
	key := strings.Join(order, "\x00")
	now := d.clock()

	var err error
	if d.roots == nil || key != d.key || now.Sub(d.fullAt) >= d.interval() {
		err = d.fullWalk(order, key, now)
	} else {
		var needFull bool
		needFull, err = d.refresh(now)
		if err == nil && needFull {
			err = d.fullWalk(order, key, now)
		}
	}
	if err != nil {
		d.roots = nil
		d.last = nil
		return nil, err
	}
	if d.dirty || d.last == nil {
		d.last = d.snapshot()
		d.dirty = false
	}
	out := make([]ingestSourceInfo, len(d.last))
	copy(out, d.last)
	return out, nil
}

func (d *ingestDiscovery) fullWalk(order []string, key string, now time.Time) error {
	d.stats.FullWalks++
	d.dirty = true
	d.key = key
	d.order = order
	d.fullAt = now
	d.roots = make(map[string]*cachedIngestRoot, len(order))
	for _, rootPath := range order {
		root := &cachedIngestRoot{dirs: make(map[string]*cachedIngestDir)}
		d.roots[rootPath] = root
		fi, err := os.Stat(rootPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("stat ingest dir %s: %w", rootPath, err)
		}
		root.exists = true
		root.mtime = fi.ModTime()
		if err := d.listRoot(rootPath, root, now); err != nil {
			return err
		}
	}
	return nil
}

// listRoot re-lists a root: new source dirs are listed in full, vanished ones
// dropped, known ones left to the per-dir refresh.
func (d *ingestDiscovery) listRoot(rootPath string, root *cachedIngestRoot, now time.Time) error {
	d.stats.DirLists++
	d.dirty = true
	entries, err := os.ReadDir(rootPath)
	if err != nil {
		if os.IsNotExist(err) {
			root.exists = false
			root.dirs = make(map[string]*cachedIngestDir)
			return nil
		}
		return fmt.Errorf("read ingest dir %s: %w", rootPath, err)
	}
	root.listedAt = now
	seen := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		seen[name] = struct{}{}
		if _, ok := root.dirs[name]; ok {
			continue
		}
		dir := &cachedIngestDir{
			path:   filepath.Join(rootPath, name),
			source: name,
			files:  make(map[string]cachedIngestFile),
		}
		fi, err := os.Stat(dir.path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("stat ingest source dir %s: %w", dir.path, err)
		}
		dir.mtime = fi.ModTime()
		if err := d.listDir(dir, now); err != nil {
			return err
		}
		root.dirs[name] = dir
	}
	for name := range root.dirs {
		if _, ok := seen[name]; !ok {
			delete(root.dirs, name)
		}
	}
	return nil
}

// listDir re-lists a source dir. New files and hot files are stat'ed; known
// cold files keep their cached stat; vanished files are dropped.
func (d *ingestDiscovery) listDir(dir *cachedIngestDir, now time.Time) error {
	d.stats.DirLists++
	d.dirty = true
	entries, err := os.ReadDir(dir.path)
	if err != nil {
		if os.IsNotExist(err) {
			dir.files = make(map[string]cachedIngestFile)
			return nil
		}
		return fmt.Errorf("read ingest source dir %s: %w", dir.path, err)
	}
	dir.listedAt = now
	next := make(map[string]cachedIngestFile, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		// Re-stat every entry, cached or not. listDir only runs when the
		// dir's mtime moved (or on a full walk), and a moved mtime also
		// covers an atomic replace (write temp, rename over) of a cold file,
		// whose new size and mtime a cached entry would hide until the next
		// full walk. Cost is one stat per file in a changed dir, not per tick.
		//
		// os.Stat, not DirEntry.Info(): Info() is lstat, which reports a
		// symlink's own size. Ingest watermarks record os.Stat sizes, so the
		// two must agree or watermarkDrift reports drift on every tick for a
		// symlinked *.jsonl and forces repeated full re-ingests.
		d.stats.FileStats++
		fi, err := os.Stat(filepath.Join(dir.path, name))
		if err != nil || fi.IsDir() {
			continue
		}
		next[name] = cachedIngestFile{size: fi.Size(), mtime: fi.ModTime()}
	}
	dir.files = next
	return nil
}

func (d *ingestDiscovery) isHot(f cachedIngestFile, now time.Time) bool {
	return now.Sub(f.mtime) < d.hot()
}

// unsettled reports whether a dir listed at listedAt with mtime m could have
// gained an entry without its mtime moving (coarse-mtime filesystems).
func unsettled(m, listedAt time.Time) bool {
	diff := listedAt.Sub(m)
	if diff < 0 {
		diff = -diff
	}
	return diff < dirMtimeSettle
}

// refresh brings the cache up to date from the change signals. It returns
// needFull when the layout changed in a way the incremental path does not
// handle (a root appeared or vanished).
func (d *ingestDiscovery) refresh(now time.Time) (needFull bool, err error) {
	for _, rootPath := range d.order {
		root := d.roots[rootPath]
		fi, statErr := os.Stat(rootPath)
		switch {
		case statErr != nil && os.IsNotExist(statErr):
			if root.exists {
				return true, nil
			}
			continue
		case statErr != nil:
			return false, fmt.Errorf("stat ingest dir %s: %w", rootPath, statErr)
		case !root.exists:
			return true, nil
		}
		prevListed := root.listedAt
		if !fi.ModTime().Equal(root.mtime) || unsettled(root.mtime, prevListed) {
			root.mtime = fi.ModTime()
			if err := d.listRoot(rootPath, root, now); err != nil {
				return false, err
			}
		}
		for name, dir := range root.dirs {
			if dir.listedAt.Equal(now) {
				continue // listed just now by listRoot
			}
			dfi, err := os.Stat(dir.path)
			if err != nil {
				if os.IsNotExist(err) {
					delete(root.dirs, name)
					d.dirty = true
					continue
				}
				return false, fmt.Errorf("stat ingest source dir %s: %w", dir.path, err)
			}
			if !dfi.ModTime().Equal(dir.mtime) || unsettled(dir.mtime, dir.listedAt) {
				dir.mtime = dfi.ModTime()
				if err := d.listDir(dir, now); err != nil {
					return false, err
				}
				continue
			}
			if err := d.refreshHot(dir, now); err != nil {
				return false, err
			}
		}
	}
	return false, nil
}

// refreshHot re-stats the files of an unchanged dir that were modified
// recently. A hot file that vanished triggers a re-list of its dir.
func (d *ingestDiscovery) refreshHot(dir *cachedIngestDir, now time.Time) error {
	for name, f := range dir.files {
		if !d.isHot(f, now) {
			continue
		}
		d.stats.FileStats++
		fi, err := os.Stat(filepath.Join(dir.path, name))
		if err != nil {
			if os.IsNotExist(err) {
				return d.listDir(dir, now)
			}
			continue
		}
		next := cachedIngestFile{size: fi.Size(), mtime: fi.ModTime()}
		if next.size != f.size || !next.mtime.Equal(f.mtime) {
			dir.files[name] = next
			d.dirty = true
		}
	}
	return nil
}

// snapshot builds the ingestSourceInfo list from the cache, merging sources
// that appear under more than one root. Output matches the stateless walk:
// sources sorted by name, files sorted by path, empty sources omitted.
func (d *ingestDiscovery) snapshot() []ingestSourceInfo {
	type fileEntry struct {
		path string
		size int64
	}
	type agg struct {
		info  ingestSourceInfo
		files []fileEntry
	}
	bySource := make(map[string]*agg)
	for _, rootPath := range d.order {
		root := d.roots[rootPath]
		if root == nil {
			continue
		}
		names := make([]string, 0, len(root.dirs))
		for name := range root.dirs {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			dir := root.dirs[name]
			a, ok := bySource[name]
			if !ok {
				a = &agg{info: ingestSourceInfo{Source: name, Dir: dir.path}}
				bySource[name] = a
			}
			for base, f := range dir.files {
				a.files = append(a.files, fileEntry{path: filepath.Join(dir.path, base), size: f.size})
				a.info.TotalSize += f.size
				if f.mtime.After(a.info.LatestMtime) {
					a.info.LatestMtime = f.mtime
				}
			}
		}
	}

	out := make([]ingestSourceInfo, 0, len(bySource))
	for _, a := range bySource {
		if len(a.files) == 0 {
			continue
		}
		sort.Slice(a.files, func(i, j int) bool { return a.files[i].path < a.files[j].path })
		a.info.Files = make([]string, len(a.files))
		a.info.Sizes = make([]int64, len(a.files))
		for i, f := range a.files {
			a.info.Files[i] = f.path
			a.info.Sizes[i] = f.size
		}
		out = append(out, a.info)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Source < out[j].Source })
	return out
}
