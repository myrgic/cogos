package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// patternReader yields n bytes of a fixed pattern without holding them in
// memory, so a test can stream more data than it allocates.
type patternReader struct{ n, off int64 }

func (p *patternReader) Read(b []byte) (int, error) {
	if p.off >= p.n {
		return 0, io.EOF
	}
	if rem := p.n - p.off; int64(len(b)) > rem {
		b = b[:rem]
	}
	for i := range b {
		b[i] = byte((p.off + int64(i)) % 251)
	}
	p.off += int64(len(b))
	return len(b), nil
}

func patternHash(t *testing.T, n int64) string {
	t.Helper()
	h := sha256.New()
	if _, err := io.Copy(h, &patternReader{n: n}); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func manifestLines(t *testing.T, bs *BlobStore) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(bs.root, "manifest.jsonl"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

func tmpEntries(t *testing.T, bs *BlobStore) int {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(bs.root, ".tmp"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(ents)
}

// allocDuring reports bytes allocated on the heap while fn runs. Not
// parallel-safe: callers must not use t.Parallel.
func allocDuring(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestStoreReaderRoundTripAndDedupe(t *testing.T) {
	t.Parallel()
	bs := NewBlobStore(t.TempDir())
	if err := bs.Init(); err != nil {
		t.Fatal(err)
	}
	const n = 3<<20 + 17
	want := patternHash(t, n)

	hash, size, err := bs.StoreReader(&patternReader{n: n}, "application/octet-stream", "cog://test/a")
	if err != nil {
		t.Fatal(err)
	}
	if hash != want || size != n {
		t.Fatalf("got hash %s size %d; want %s %d", hash, size, want, n)
	}
	if !bs.Exists(hash) {
		t.Fatal("blob missing after StoreReader")
	}
	f, err := bs.Open(hash)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	_, _ = io.Copy(h, f)
	f.Close()
	if hex.EncodeToString(h.Sum(nil)) != want {
		t.Fatal("stored bytes do not hash to the returned hash")
	}

	// Same content again: no second manifest line, no stray temp file.
	if _, _, err := bs.StoreReader(&patternReader{n: n}, "application/octet-stream"); err != nil {
		t.Fatal(err)
	}
	if got := manifestLines(t, bs); got != 1 {
		t.Fatalf("manifest lines = %d; want 1", got)
	}
	if got := tmpEntries(t, bs); got != 0 {
		t.Fatalf("temp entries left = %d; want 0", got)
	}
	entries, err := bs.List()
	if err != nil || len(entries) != 1 || entries[0].Size != n || entries[0].Refs[0] != "cog://test/a" {
		t.Fatalf("List = %+v, %v", entries, err)
	}
}

func TestStoreReaderVerifiedMismatchStoresNothing(t *testing.T) {
	t.Parallel()
	bs := NewBlobStore(t.TempDir())
	if err := bs.Init(); err != nil {
		t.Fatal(err)
	}
	wrong := strings.Repeat("ab", 32)
	actual, _, err := bs.StoreReaderVerified(strings.NewReader("not the expected bytes"), wrong, "text/plain")
	if !errors.Is(err, ErrBlobHashMismatch) {
		t.Fatalf("err = %v; want ErrBlobHashMismatch", err)
	}
	if bs.Exists(actual) || bs.Exists(wrong) {
		t.Fatal("a mismatched stream must not be stored")
	}
	if manifestLines(t, bs) != 0 || tmpEntries(t, bs) != 0 {
		t.Fatal("mismatch left a manifest line or a temp file")
	}

	// Upper-case expected hash still matches.
	sum := sha256.Sum256([]byte("ok"))
	upper := strings.ToUpper(hex.EncodeToString(sum[:]))
	if _, _, err := bs.StoreReaderVerified(strings.NewReader("ok"), upper, "text/plain"); err != nil {
		t.Fatalf("upper-case expected hash: %v", err)
	}
}

// TestStoreReaderMemoryIsConstant streams 256 MiB and checks the heap
// allocated during the store stays far below the content size.
func TestStoreReaderMemoryIsConstant(t *testing.T) {
	if testing.Short() {
		t.Skip("streams 256 MiB")
	}
	bs := NewBlobStore(t.TempDir())
	if err := bs.Init(); err != nil {
		t.Fatal(err)
	}
	const n = 256 << 20
	var err error
	alloc := allocDuring(func() {
		_, _, err = bs.StoreReader(&patternReader{n: n}, "application/octet-stream")
	})
	if err != nil {
		t.Fatal(err)
	}
	if alloc > 16<<20 {
		t.Fatalf("allocated %d bytes to store %d; want under 16 MiB", alloc, n)
	}
}

// TestStoreFileMemoryIsConstant: StoreFile used to os.ReadFile the whole
// input. It now streams, so a 128 MiB file allocates far less than 128 MiB.
func TestStoreFileMemoryIsConstant(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 128 MiB")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	out, err := os.Create(src)
	if err != nil {
		t.Fatal(err)
	}
	const n = 128 << 20
	if _, err := io.Copy(out, &patternReader{n: n}); err != nil {
		t.Fatal(err)
	}
	out.Close()

	bs := NewBlobStore(dir)
	if err := bs.Init(); err != nil {
		t.Fatal(err)
	}
	var hash string
	alloc := allocDuring(func() {
		hash, err = bs.StoreFile(src, "application/octet-stream")
	})
	if err != nil {
		t.Fatal(err)
	}
	if hash != patternHash(t, n) {
		t.Fatal("StoreFile hash mismatch")
	}
	if alloc > 16<<20 {
		t.Fatalf("allocated %d bytes to store a %d-byte file; want under 16 MiB", alloc, n)
	}
}

// TestStoreReaderConcurrentSameHash: separate BlobStore values on one root
// (as the PUT handler makes them) storing the same new content at once end
// with one blob and one manifest line.
func TestStoreReaderConcurrentSameHash(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := NewBlobStore(root).Init(); err != nil {
		t.Fatal(err)
	}
	const n = 1 << 20
	want := patternHash(t, n)
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() {
			h, _, err := NewBlobStore(root).StoreReader(&patternReader{n: n}, "application/octet-stream")
			if err == nil && h != want {
				err = errors.New("wrong hash " + h)
			}
			errs <- err
		}()
	}
	for i := 0; i < 8; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	bs := NewBlobStore(root)
	if got := manifestLines(t, bs); got != 1 {
		t.Fatalf("manifest lines = %d; want 1", got)
	}
	if got := tmpEntries(t, bs); got != 0 {
		t.Fatalf("temp entries left = %d; want 0", got)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("client hung up") }

func TestStoreReaderSourceErrorIsTagged(t *testing.T) {
	t.Parallel()
	bs := NewBlobStore(t.TempDir())
	if err := bs.Init(); err != nil {
		t.Fatal(err)
	}
	_, _, err := bs.StoreReader(io.MultiReader(strings.NewReader("partial"), failingReader{}), "text/plain")
	if !errors.Is(err, ErrBlobRead) {
		t.Fatalf("err = %v; want ErrBlobRead", err)
	}
	if manifestLines(t, bs) != 0 || tmpEntries(t, bs) != 0 {
		t.Fatal("failed read left a manifest line or a temp file")
	}
}

func TestInitRemovesStaleIngestTemps(t *testing.T) {
	t.Parallel()
	bs := NewBlobStore(t.TempDir())
	tmpDir := filepath.Join(bs.root, ".tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(tmpDir, "ingest-stale")
	fresh := filepath.Join(tmpDir, "ingest-fresh")
	other := filepath.Join(tmpDir, "keep-me")
	for _, p := range []string{stale, fresh, other} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(stale, old, old)
	_ = os.Chtimes(other, old, old)
	if err := bs.Init(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("stale ingest temp was not removed")
	}
	for _, p := range []string{fresh, other} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("%s should remain: %v", p, err)
		}
	}
}
