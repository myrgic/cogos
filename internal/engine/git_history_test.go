package engine

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

const historyWindow = 3650 // days; covers every commit these tests make

func gitCLI(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@cogos.test",
		"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@cogos.test")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commitDoc writes a memory document and commits it.
func commitDoc(t testing.TB, root, name, body string) {
	t.Helper()
	p := filepath.Join(root, ".cog", "mem", name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCLI(t, root, "add", "-A")
	gitCLI(t, root, "commit", "-q", "-m", name)
}

// historyRepo has commits commits, each rewriting one of three documents.
func historyRepo(t testing.TB, commits int) string {
	t.Helper()
	root := t.TempDir()
	gitCLI(t, root, "init", "-q", "-b", "main")
	for i := range commits {
		commitDoc(t, root, fmt.Sprintf("d%d.cog.md", i%3), fmt.Sprint("version ", i))
	}
	return root
}

func docScope(root string) map[string]string {
	scope := map[string]string{}
	for i := range 3 {
		rel := fmt.Sprintf(".cog/mem/d%d.cog.md", i)
		scope[rel] = filepath.Join(root, filepath.FromSlash(rel))
	}
	return scope
}

func walkHistory(t testing.TB, root string, seen *changedPathsCache) map[string]*fileAccum {
	t.Helper()
	repo, closeRepo, err := openRepoForWalk(root)
	if err != nil {
		t.Fatal(err)
	}
	defer closeRepo()
	stats, err := batchCollectStats(repo, docScope(root), historyWindow, seen)
	if err != nil {
		t.Fatal(err)
	}
	return stats
}

func deleteObject(t *testing.T, root, hash string) {
	t.Helper()
	if err := os.Remove(filepath.Join(root, ".git", "objects", hash[:2], hash[2:])); err != nil {
		t.Fatal(err)
	}
}

// Before the cache, every walk diffed every commit in the window.
func TestHistoryWalk_DiffsOnlyNewCommits(t *testing.T) {
	const commits = 40
	root := historyRepo(t, commits)
	seen := &changedPathsCache{}

	for _, step := range []struct {
		name      string
		newCommit bool
		wantDiffs int
	}{
		{"first walk", false, commits},
		{"nothing new", false, 0},
		{"one new commit", true, 1},
	} {
		if step.newCommit {
			commitDoc(t, root, "d1.cog.md", "newest")
		}
		before := seen.diffs
		got := walkHistory(t, root, seen)
		if diffs := seen.diffs - before; diffs != step.wantDiffs {
			t.Errorf("%s: %d diffs, want %d", step.name, diffs, step.wantDiffs)
		}
		if want := walkHistory(t, root, nil); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: cached walk = %+v, uncached = %+v", step.name, got, want)
		}
	}
}

func TestHistoryWalk_FieldKeepsDiffsBetweenUpdates(t *testing.T) {
	const commits = 10
	root := historyRepo(t, commits)
	f := NewAttentionalField(makeConfig(t, root))
	if err := f.Update(); err != nil {
		t.Fatal(err)
	}
	if got := f.changedPaths.diffs; got != commits {
		t.Fatalf("full scan computed %d diffs, want %d", got, commits)
	}
	commitDoc(t, root, "d0.cog.md", "newest")
	if err := f.Update(); err != nil {
		t.Fatal(err)
	}
	if got := f.changedPaths.diffs; got != commits+1 {
		t.Fatalf("%d diffs after a one-commit delta, want %d", got, commits+1)
	}
}

// Deltas over different files share one cache, so it must hold every path a
// commit changed and not only those the walk that diffed it was asked about.
func TestHistoryWalk_DeltasOverDifferentFiles(t *testing.T) {
	root := historyRepo(t, 9)
	cfg := makeConfig(t, root)
	f := NewAttentionalField(cfg)
	for _, name := range []string{"", "d0.cog.md", "d1.cog.md", "d2.cog.md"} {
		if name != "" {
			commitDoc(t, root, name, "newest "+name)
		}
		f.changedPaths = &changedPathsCache{} // only this update's walk fills it
		if err := f.Update(); err != nil {
			t.Fatal(err)
		}
		// A delta may only have walked for one file. Its cache must still serve
		// a walk over all of them.
		if got, want := walkHistory(t, root, f.changedPaths), walkHistory(t, root, nil); !reflect.DeepEqual(got, want) {
			t.Fatalf("after %q: cached walk = %+v, uncached = %+v", name, got, want)
		}
	}
}

func TestHistoryWalk_ForgetsUnreachableCommits(t *testing.T) {
	root := historyRepo(t, 6)
	seen := &changedPathsCache{}
	walkHistory(t, root, seen)
	gitCLI(t, root, "reset", "-q", "--hard", "HEAD~4")
	walkHistory(t, root, seen)
	if got := len(seen.paths); got != 2 {
		t.Fatalf("cache holds %d commits, want the 2 still reachable", got)
	}
}

// A diff computed with an object missing is wrong, and may be right next time.
func TestHistoryWalk_DoesNotRememberIncompleteDiffs(t *testing.T) {
	for _, missing := range []string{"HEAD~1^{tree}", "HEAD~1:.cog", "HEAD~1:.cog/mem"} {
		t.Run(missing, func(t *testing.T) {
			root := historyRepo(t, 3)
			head := plumbing.NewHash(gitCLI(t, root, "rev-parse", "HEAD"))
			parent := plumbing.NewHash(gitCLI(t, root, "rev-parse", "HEAD~1"))
			rootCommit := plumbing.NewHash(gitCLI(t, root, "rev-parse", "HEAD~2"))
			deleteObject(t, root, gitCLI(t, root, "rev-parse", missing))

			seen := &changedPathsCache{}
			walkHistory(t, root, seen)
			if _, ok := seen.paths[rootCommit]; !ok {
				t.Error("root commit was not remembered")
			}
			if _, ok := seen.paths[parent]; ok {
				t.Error("remembered a commit whose own tree is unreadable")
			}
			if _, ok := seen.paths[head]; ok {
				t.Error("remembered a commit whose parent tree is unreadable")
			}
		})
	}
}

// git gc can replace a pack during a walk. The open pack still serves commits
// and small trees, but go-git reopens it by path for a tree over 16 KiB, and
// object.DiffTree hides the failure.
func TestCollectStats_PackReplacedDuringWalk(t *testing.T) {
	root := t.TempDir()
	gitCLI(t, root, "init", "-q", "-b", "main")
	mem := filepath.Join(root, ".cog", "mem")
	if err := os.MkdirAll(mem, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 600 {
		if err := os.WriteFile(filepath.Join(mem, fmt.Sprintf("note-%04d.cog.md", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 6 {
		commitDoc(t, root, fmt.Sprintf("d%d.cog.md", i%3), fmt.Sprint("version ", i))
	}
	gitCLI(t, root, "repack", "-adq")
	intact := &changedPathsCache{}
	want := walkHistory(t, root, intact)

	opened := 0
	open := func() (*git.Repository, func(), error) {
		repo, closeRepo, err := openRepoForWalk(root)
		if opened++; err != nil || opened > 1 {
			return repo, closeRepo, err
		}
		if _, err := repo.CommitObject(plumbing.NewHash(gitCLI(t, root, "rev-parse", "HEAD"))); err != nil {
			t.Fatal(err) // opens the pack
		}
		// One more object gives the new pack another name.
		gitCLI(t, root, "tag", "-a", "-m", "extra", "extra")
		gitCLI(t, root, "repack", "-adq")
		return repo, closeRepo, nil
	}
	seen := &changedPathsCache{}
	got, err := collectStats(open, docScope(root), historyWindow, seen)
	if err != nil {
		t.Fatal(err)
	}
	if opened != 2 {
		t.Fatalf("opened the repository %d times, want 2: the first walk noticed no failed read", opened)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("stats = %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(seen.paths, intact.paths) {
		t.Errorf("remembered paths differ from those of an undisturbed walk")
	}
}

// A delta that misses a change would leave the file's score stale for good.
func TestDeltaUpdate_FailsOnUnreadableObjects(t *testing.T) {
	for _, missing := range []string{"HEAD:.cog/mem", "HEAD~3:.cog/mem"} {
		t.Run(missing, func(t *testing.T) {
			root := historyRepo(t, 5)
			f := NewAttentionalField(makeConfig(t, root))
			head := gitCLI(t, root, "rev-parse", "HEAD")
			parent := gitCLI(t, root, "rev-parse", "HEAD~1")
			deleteObject(t, root, gitCLI(t, root, "rev-parse", missing))
			if n, err := f.deltaUpdate(parent, head); err == nil {
				t.Fatalf("deltaUpdate = %d, nil; want an error", n)
			}
			if f.lastHEAD != "" {
				t.Fatalf("lastHEAD advanced to %q", f.lastHEAD)
			}
			// The full scan still scores what it can.
			if err := f.Update(); err != nil {
				t.Fatal(err)
			}
			if f.lastHEAD != head || len(f.base) != 3 {
				t.Fatalf("after a full scan lastHEAD = %q with %d scores, want %q with 3", f.lastHEAD, len(f.base), head)
			}
		})
	}
}

// Churn asks for a submodule's commit as a blob, which no healthy parent
// repository has. That must not look like damage and cost extra walks.
func TestCollectStats_SubmoduleWithChurn(t *testing.T) {
	t.Setenv("COG_SALIENCE_CHURN", "1")
	root := historyRepo(t, 3)
	gitCLI(t, root, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",sub")
	gitCLI(t, root, "commit", "-q", "-m", "add submodule")
	parent := gitCLI(t, root, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(root, ".cog", "mem", "d0.cog.md"), []byte("newest"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCLI(t, root, "commit", "-q", "-m", "edit", "--", ".cog")

	opened := 0
	open := func() (*git.Repository, func(), error) {
		opened++
		return openRepoForWalk(root)
	}
	if _, err := collectStats(open, docScope(root), historyWindow, nil); err != nil {
		t.Fatal(err)
	}
	if opened != 1 {
		t.Errorf("opened the repository %d times, want 1", opened)
	}
	f := NewAttentionalField(makeConfig(t, root))
	if n, err := f.deltaUpdate(parent, gitCLI(t, root, "rev-parse", "HEAD")); err != nil || n != 1 {
		t.Errorf("deltaUpdate = %d, %v; want 1 file", n, err)
	}
}

// Shows why walkStorage exists. If this fails, go-git reports the error itself
// and walkStorage can go.
func TestCommitChangedFiles_MissesUnreadableSubdirectory(t *testing.T) {
	root := historyRepo(t, 2)
	deleteObject(t, root, gitCLI(t, root, "rev-parse", "HEAD:.cog"))
	repo, err := git.PlainOpen(root)
	if err != nil {
		t.Fatal(err)
	}
	c, err := repo.CommitObject(plumbing.NewHash(gitCLI(t, root, "rev-parse", "HEAD")))
	if err != nil {
		t.Fatal(err)
	}
	if paths, ok := commitChangedFiles(c); !ok {
		t.Fatalf("commitChangedFiles = %v, false; want the failure to go unreported", paths)
	}
}

func TestHistoryWalk_ConcurrentWalksShareCache(t *testing.T) {
	root := historyRepo(t, 12)
	want := walkHistory(t, root, nil)
	seen := &changedPathsCache{}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 3 {
				repo, closeRepo, err := openRepoForWalk(root)
				if err != nil {
					t.Error(err)
					return
				}
				got, err := batchCollectStats(repo, docScope(root), historyWindow, seen)
				closeRepo()
				if err != nil || !reflect.DeepEqual(got, want) {
					t.Errorf("walk = %+v, %v; want %+v", got, err, want)
				}
			}
		})
	}
	wg.Wait()
}

// openPacks lists the pack files under root this process holds open.
func openPacks(t *testing.T, root string) []string {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	var packs []string
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", fd.Name()))
		if err == nil && strings.HasPrefix(target, root) && strings.HasSuffix(target, ".pack") {
			packs = append(packs, target)
		}
	}
	return packs
}

func TestOpenRepoForWalk_KeepsPacksOpenUntilClosed(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads /proc/self/fd")
	}
	root := historyRepo(t, 5)
	gitCLI(t, root, "repack", "-adq")

	plain, err := git.PlainOpen(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := batchCollectStats(plain, docScope(root), historyWindow, nil); err != nil {
		t.Fatal(err)
	}
	if got := openPacks(t, root); len(got) != 0 {
		t.Fatalf("PlainOpen kept %v open; openRepoForWalk may no longer be needed", got)
	}

	repo, closeRepo, err := openRepoForWalk(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := batchCollectStats(repo, docScope(root), historyWindow, nil); err != nil {
		t.Fatal(err)
	}
	if got := openPacks(t, root); len(got) != 1 {
		t.Fatalf("open packs during the walk = %v, want exactly one", got)
	}
	closeRepo()
	if got := openPacks(t, root); len(got) != 0 {
		t.Fatalf("packs still open after close: %v", got)
	}
}

func TestOpenRepoForWalk_LinkedWorktree(t *testing.T) {
	root := historyRepo(t, 4)
	linked := filepath.Join(t.TempDir(), "linked")
	gitCLI(t, root, "worktree", "add", "-q", "-b", "side", linked)
	commitDoc(t, linked, "d0.cog.md", "only on the side branch")
	gitCLI(t, root, "repack", "-adq")

	seen := &changedPathsCache{}
	got := walkHistory(t, linked, seen)
	if len(seen.paths) != 5 {
		t.Fatalf("walked %d commits from the linked worktree, want 5", len(seen.paths))
	}
	if n := got[".cog/mem/d0.cog.md"].commitCount; n != 3 {
		t.Fatalf("d0 has %d commits, want 3 (2 shared, 1 on the side branch)", n)
	}

	scores, err := RankFilesBySalience(linked, filepath.Join(linked, ".cog", "mem"), 0, historyWindow, DefaultSalienceConfig())
	if err != nil {
		t.Fatal(err)
	}
	if len(scores) != 3 || slices.ContainsFunc(scores, func(s FileScore) bool { return s.Score <= 0 }) {
		t.Fatalf("scores from the linked worktree = %+v, want three above zero", scores)
	}

	f := NewAttentionalField(makeConfig(t, linked))
	for range 2 {
		if err := f.Update(); err != nil {
			t.Fatal(err)
		}
	}
	if head := gitCLI(t, linked, "rev-parse", "HEAD"); f.lastHEAD != head {
		t.Fatalf("lastHEAD = %q, want %q", f.lastHEAD, head)
	}
	if f.changedPaths.diffs != 5 {
		t.Fatalf("%d diffs over two updates, want 5", f.changedPaths.diffs)
	}
}

// BenchmarkHistoryWalk compares a walk that diffs every commit through a plain
// repository handle, as before, with the two steps that make it cheaper.
func BenchmarkHistoryWalk(b *testing.B) {
	root := historyRepo(b, 300)
	gitCLI(b, root, "repack", "-adq")
	b.Run("plain", func(b *testing.B) {
		for b.Loop() {
			repo, err := git.PlainOpen(root)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := batchCollectStats(repo, docScope(root), historyWindow, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("packs held open", func(b *testing.B) {
		for b.Loop() {
			walkHistory(b, root, nil)
		}
	})
	b.Run("packs held open, commits seen", func(b *testing.B) {
		seen := &changedPathsCache{}
		walkHistory(b, root, seen)
		for b.Loop() {
			walkHistory(b, root, seen)
		}
	})
}
