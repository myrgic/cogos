// git_history.go — repository access and memoization for salience history walks.
package engine

import (
	"fmt"
	"log/slog"
	"sync"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// openRepoForWalk opens the repository at root for reading many objects in a
// row. git.PlainOpen reopens the pack file for every object read; this keeps
// each pack open until the returned close function is called. Linked worktrees
// are resolved to the main repository's objects.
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
		slog.Warn("salience: cannot keep git packs open, history walks will be slower",
			"storer", fmt.Sprintf("%T", repo.Storer))
		return repo, func() {}, nil
	}
	storage := filesystem.NewStorageWithOptions(resolved.Filesystem(), cache.NewObjectLRUDefault(),
		filesystem.Options{KeepDescriptors: true})
	repo, err = git.Open(storage, nil)
	if err != nil {
		storage.Close()
		return nil, nil, err
	}
	return repo, func() { storage.Close() }, nil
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
