// git_history.go — repository access and memoization for salience history walks.
package engine

import (
	"fmt"
	"io"
	"log/slog"
	"sync"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// openRepoForWalk opens the repository at root for reading many objects in a
// row. git.PlainOpen reopens the pack file for every object read; this keeps
// each pack open until the returned close function is called, though go-git
// still reopens it by path for objects over 16 KiB. Linked worktrees are
// resolved to the main repository's objects.
//
// The repository has no worktree attached and must stay on one goroutine.
func openRepoForWalk(root string) (*git.Repository, func(), error) {
	repo, err := git.PlainOpenWithOptions(root, &git.PlainOpenOptions{EnableDotGitCommonDir: true})
	if err != nil {
		return nil, nil, err
	}

	// PlainOpen takes no storage options, so rebuild the storage over the
	// filesystem it resolved.
	resolved, ok := repo.Storer.(*filesystem.Storage)
	if !ok {
		return nil, nil, fmt.Errorf("unexpected git storage %T", repo.Storer)
	}
	storage := &walkStorage{Storage: filesystem.NewStorageWithOptions(resolved.Filesystem(),
		cache.NewObjectLRUDefault(), filesystem.Options{KeepDescriptors: true})}
	repo, err = git.Open(storage, nil)
	if err != nil {
		storage.Close()
		return nil, nil, err
	}
	return repo, func() { storage.Close() }, nil
}

// collectStats runs batchCollectStats on a repository from open, normally
// openRepoForWalk. git gc can replace packs during a walk, so when object reads
// fail it walks once more on a repository opened afresh. Objects missing for
// good fail again, and the stats are then a best effort.
func collectStats(open func() (*git.Repository, func(), error), relToAbs map[string]string, daysWindow int, seen *changedPathsCache) (map[string]*fileAccum, error) {
	for attempt := 1; ; attempt++ {
		repo, closeRepo, err := open()
		if err != nil {
			return nil, fmt.Errorf("open repo: %w", err)
		}
		stats, err := batchCollectStats(repo, relToAbs, daysWindow, seen)
		failed := failedReads(repo)
		closeRepo()
		if failed == 0 || attempt == 2 {
			return stats, err
		}
		slog.Warn("salience: object reads failed, walking history again", "failed", failed, "err", err)
	}
}

// walkStorage counts failed reads of commits and trees. object.DiffTree does not report them
// all: a subdirectory it cannot read ends the listing early, without an error.
// Trees are read whole here, because go-git may otherwise return one whose
// content it has yet to read. Blobs do not count: only churn reads them, and it
// asks for submodule commits as if they were blobs, which always fails.
type walkStorage struct {
	*filesystem.Storage
	failed int
}

func (s *walkStorage) EncodedObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	obj, err := s.Storage.EncodedObject(t, h)
	if _, inMemory := obj.(*plumbing.MemoryObject); err == nil && t == plumbing.TreeObject && !inMemory {
		obj, err = readWhole(obj)
	}
	if err != nil {
		if t != plumbing.BlobObject {
			s.failed++
		}
		return nil, err
	}
	return obj, nil
}

func readWhole(obj plumbing.EncodedObject) (plumbing.EncodedObject, error) {
	r, err := obj.Reader()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	whole := &plumbing.MemoryObject{}
	whole.SetType(obj.Type())
	if _, err := io.Copy(whole, r); err != nil {
		return nil, err
	}
	return whole, nil
}

// failedReads returns how many commit and tree reads through repo have failed, or 0 for
// a repository not opened by openRepoForWalk.
func failedReads(repo *git.Repository) int {
	if s, ok := repo.Storer.(*walkStorage); ok {
		return s.failed
	}
	return 0
}

// changedPathsCache remembers which paths each commit changed, so a repeated
// walk diffs only the commits it has not seen. A commit's diff is fixed by its
// hash, so entries never go stale. It is safe for concurrent use, and a nil
// cache remembers nothing.
type changedPathsCache struct {
	mu    sync.Mutex
	paths map[plumbing.Hash][]string // replaced whole by store, never modified
	diffs int                        // tree diffs computed over the cache's life
}

func (c *changedPathsCache) load() map[plumbing.Hash][]string {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.paths
}

// store replaces the contents with the commits visited by one complete walk,
// which drops those that left the window or the branch.
func (c *changedPathsCache) store(paths map[plumbing.Hash][]string, diffs int) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.paths = paths
	c.diffs += diffs
}
