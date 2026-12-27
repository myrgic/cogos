package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

type fdTestIndexer struct {
	mu    sync.Mutex
	paths []string
}

func (r *fdTestIndexer) IndexFile(path string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.paths = append(r.paths, path)
	return nil
}

func (r *fdTestIndexer) saw(path string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range r.paths {
		if p == path {
			return true
		}
	}
	return false
}

func openFDCount(t *testing.T) int {
	t.Helper()
	// Readdirnames, not ReadDir: ReadDir lstats each entry, which fails on
	// macOS for the descriptor of the directory handle itself.
	f, err := os.Open("/dev/fd")
	if err != nil {
		t.Skipf("/dev/fd unavailable: %v", err)
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		t.Skipf("/dev/fd unreadable: %v", err)
	}
	return len(names)
}

func TestMemWatcher_BulkDirsDoNotHoldFDs(t *testing.T) {
	mem := t.TempDir()
	var bulk []string
	for _, d := range []string{"observations", "sessions", "episodic/big"} {
		dir := filepath.Join(mem, d)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		bulk = append(bulk, dir)
		for i := 0; i < 1700; i++ {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%d.cog.md", i)), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	small := filepath.Join(mem, "semantic")
	if err := os.MkdirAll(small, 0o755); err != nil {
		t.Fatal(err)
	}

	idx := &fdTestIndexer{}
	w := NewMemWatcher(mem, idx)
	w.pollInterval = 100 * time.Millisecond

	before := openFDCount(t)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	after := openFDCount(t)
	t.Logf("fds before=%d after=%d", before, after)

	if delta := after - before; delta > 32 {
		t.Fatalf("fd count rose by %d (before=%d after=%d); bulk dirs must not be watched", delta, before, after)
	}

	// A file created in a skipped dir is noticed by the poll.
	created := filepath.Join(bulk[0], "fresh.cog.md")
	if err := os.WriteFile(created, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !idx.saw(created) {
		if time.Now().After(deadline) {
			t.Fatal("file created in skipped dir was never indexed via poll")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// A file in a small, fsnotify-watched dir is still picked up.
	hot := filepath.Join(small, "hot.cog.md")
	if err := os.WriteFile(hot, []byte("hot"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for !idx.saw(hot) {
		if time.Now().After(deadline) {
			t.Fatal("file in small watched dir was never indexed")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestMemWatcher_GrowingDirIsDemotedToPolling(t *testing.T) {
	mem := t.TempDir()
	grow := filepath.Join(mem, "growing")
	if err := os.MkdirAll(grow, 0o755); err != nil {
		t.Fatal(err)
	}
	idx := &fdTestIndexer{}
	w := NewMemWatcher(mem, idx)
	w.pollInterval = 100 * time.Millisecond

	// Unit step: drive demoteOversized synchronously against a real watcher.
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer fsw.Close()
	if err := fsw.Add(mem); err != nil {
		t.Fatal(err)
	}
	w.watchDir(fsw, grow)
	watched := func() bool {
		for _, p := range fsw.WatchList() {
			if p == grow {
				return true
			}
		}
		return false
	}
	if !watched() {
		t.Fatal("small dir should start fsnotify-watched")
	}
	for i := 0; i <= memWatcherDirEntryCap; i++ {
		if err := os.WriteFile(filepath.Join(grow, fmt.Sprintf("f%d.cog.md", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	w.demoteOversized(fsw)
	if watched() {
		t.Fatal("dir past the cap is still fsnotify-watched")
	}
	if _, ok := w.polled[grow]; !ok {
		t.Fatal("dir past the cap was not registered for polling")
	}
	if len(w.polled[grow].entries) != memWatcherDirEntryCap+1 {
		t.Fatalf("polled seed has %d entries, want %d", len(w.polled[grow].entries), memWatcherDirEntryCap+1)
	}
	if !watchedRoot(fsw, mem) {
		t.Fatal("root watch must survive demotion")
	}

	// End-to-end step: a live watcher demotes on its tick and the poll then
	// indexes new files.
	live := filepath.Join(mem, "live")
	if err := os.MkdirAll(live, 0o755); err != nil {
		t.Fatal(err)
	}
	w2 := NewMemWatcher(mem, idx)
	w2.pollInterval = 100 * time.Millisecond
	if err := w2.Start(); err != nil {
		t.Fatal(err)
	}
	defer w2.Stop()
	for i := 0; i <= memWatcherDirEntryCap; i++ {
		if err := os.WriteFile(filepath.Join(live, fmt.Sprintf("g%d.txt", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(400 * time.Millisecond) // let at least one tick demote it
	fresh := filepath.Join(live, "fresh.cog.md")
	if err := os.WriteFile(fresh, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for !idx.saw(fresh) {
		if time.Now().After(deadline) {
			t.Fatal("file in demoted dir was never indexed")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Edits in place and new subdirectories of a polled directory reach the indexer
// and watchDir.
func TestMemWatcher_PollRoutesChanges(t *testing.T) {
	mem := t.TempDir()
	big := filepath.Join(mem, "big")
	if err := os.MkdirAll(big, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	for i := 0; i <= memWatcherDirEntryCap; i++ {
		p := filepath.Join(big, fmt.Sprintf("f%d.cog.md", i))
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(big, old, old); err != nil {
		t.Fatal(err)
	}
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer fsw.Close()
	idx := &fdTestIndexer{}
	w := NewMemWatcher(mem, idx)
	w.watchDir(fsw, big)
	d := w.polled[big]
	if d == nil {
		t.Fatal("dir past the cap was not registered for polling")
	}
	debounce := map[string]*time.Timer{}
	var mu sync.Mutex

	edited := filepath.Join(big, "f7.cog.md")
	if err := os.WriteFile(edited, []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	d.listedAt = time.Now().Add(-d.interval) // the next poll is due a re-list
	w.pollOversized(fsw, debounce, &mu)
	deadline := time.Now().Add(5 * time.Second)
	for !idx.saw(edited) {
		if time.Now().After(deadline) {
			t.Fatal("in-place edit in a polled dir was never indexed")
		}
		time.Sleep(20 * time.Millisecond)
	}

	sub := filepath.Join(big, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	w.pollOversized(fsw, debounce, &mu)
	if !watchedRoot(fsw, sub) {
		t.Fatal("new subdirectory of a polled dir is not watched")
	}
}

// Files that arrive together with a new directory, as a git checkout or a moved
// folder brings them, reach the indexer, and later files in it do too.
func TestMemWatcher_NewDirArrivesWithFiles(t *testing.T) {
	mem, outside := t.TempDir(), t.TempDir()
	write := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	files := []string{"new/a.cog.md", "new/deep/er/b.cog.md"}
	for i := 0; i <= memWatcherDirEntryCap; i++ { // one directory past the cap
		files = append(files, fmt.Sprintf("new/big/f%d.cog.md", i))
	}
	for _, f := range files {
		write(filepath.Join(outside, f))
	}
	skipped := []string{"new/other.txt", "new/.state/s.cog.md"}
	for _, f := range skipped {
		write(filepath.Join(outside, f))
	}

	idx := &fdTestIndexer{}
	w := NewMemWatcher(mem, idx)
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	waitFor := func(f string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !idx.saw(filepath.Join(mem, f)) {
			if time.Now().After(deadline) {
				t.Fatalf("%s was never indexed", f)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	if err := os.Rename(filepath.Join(outside, "new"), filepath.Join(mem, "new")); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		waitFor(f)
	}
	write(filepath.Join(mem, "new/deep/er/later.cog.md"))
	waitFor("new/deep/er/later.cog.md")
	for _, f := range skipped {
		if idx.saw(filepath.Join(mem, f)) {
			t.Errorf("%s was indexed", f)
		}
	}
}

func watchedRoot(fsw *fsnotify.Watcher, root string) bool {
	for _, p := range fsw.WatchList() {
		if p == root {
			return true
		}
	}
	return false
}

func TestProjectionWatcher_GrowingNodesDirSwitchesToPolling(t *testing.T) {
	nodes := t.TempDir()
	var mu sync.Mutex
	triggers := 0
	w := NewProjectionWatcher(nodes, func(ctx context.Context) error {
		mu.Lock()
		triggers++
		mu.Unlock()
		return nil
	}, 100*time.Millisecond)
	w.recheckInterval = 100 * time.Millisecond
	if err := w.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	w.mu.Lock()
	if w.watcher == nil {
		w.mu.Unlock()
		t.Skip("fsnotify unavailable; nothing to switch from")
	}
	w.mu.Unlock()

	for i := 0; i <= memWatcherDirEntryCap; i++ {
		if err := os.WriteFile(filepath.Join(nodes, fmt.Sprintf("n%d.md", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		w.mu.Lock()
		switched := w.watcher == nil
		w.mu.Unlock()
		if switched {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("watcher never switched to polling after nodes dir crossed the cap")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Polling must still fire the trigger for a later change.
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	before := triggers
	mu.Unlock()
	time.Sleep(1100 * time.Millisecond) // mtime granularity
	if err := os.WriteFile(filepath.Join(nodes, "late.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		mu.Lock()
		n := triggers
		mu.Unlock()
		if n > before {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("polling never triggered after the switch")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Stop racing a cap-recheck tick must not panic, must not double-close the
// fsnotify watcher, and must never hand over to polling after Stop returned.
func TestProjectionWatcher_StopRacesCrossingTick(t *testing.T) {
	for i := 0; i < 20; i++ {
		nodes := t.TempDir()
		var stopped atomic.Bool
		var lateSwitch atomic.Bool
		w := NewProjectionWatcher(nodes, func(ctx context.Context) error { return nil }, 50*time.Millisecond)
		w.recheckInterval = time.Millisecond
		w.onSwitchToPolling = func() {
			if stopped.Load() {
				lateSwitch.Store(true)
			}
		}
		if err := w.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		w.mu.Lock()
		hasWatcher := w.watcher != nil
		w.mu.Unlock()
		if !hasWatcher {
			w.Stop()
			t.Skip("fsnotify unavailable; nothing to race")
		}
		for j := 0; j <= memWatcherDirEntryCap; j++ {
			if err := os.WriteFile(filepath.Join(nodes, fmt.Sprintf("n%d.md", j)), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(time.Duration(i%5) * time.Millisecond)
		w.Stop()
		stopped.Store(true)
		time.Sleep(10 * time.Millisecond)
		if lateSwitch.Load() {
			t.Fatalf("iteration %d: switched to polling after Stop returned", i)
		}
	}
}
