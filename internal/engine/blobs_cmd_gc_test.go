// blobs_cmd_gc_test.go — `cogos blobs gc` keeps every blob a room's files
// index names, and collects nothing when that index cannot be read.
package engine

import (
	"os"
	"strings"
	"testing"
)

func TestBlobsGC_KeepsRoomFiles(t *testing.T) {
	root := t.TempDir()
	bs := NewBlobStore(root)
	put := func(s string) string {
		h, _, err := bs.StoreReader(strings.NewReader(s), "")
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	st, err := OpenRoomMetaStore(root)
	if err != nil {
		t.Fatal(err)
	}
	shown, hidden, orphan := put("shown"), put("hidden"), put("orphan")
	for _, f := range []RoomFile{
		{ID: "file:a", BlobHash: shown, Name: "a.txt", Kind: "upload"},
		{ID: "file:b", BlobHash: hidden, Name: "b.txt", Kind: "upload", Meta: []byte(`{"private":true}`)},
	} {
		if _, err := st.AddFile("room1", f, "test", "test"); err != nil {
			t.Fatal(err)
		}
	}
	runBlobsCmd([]string{"gc", "--dry-run"}, root)
	if !bs.Exists(orphan) {
		t.Error("a dry run removed a blob")
	}
	runBlobsCmd([]string{"gc"}, root)
	if !bs.Exists(shown) || !bs.Exists(hidden) || bs.Exists(orphan) {
		t.Errorf("after gc: listed file kept %v, hidden file kept %v, orphan kept %v; want true, true, false",
			bs.Exists(shown), bs.Exists(hidden), bs.Exists(orphan))
	}

	// An index that is there and does not replay: nothing goes, not even an orphan.
	orphan = put("orphan")
	log := roomMetaLogPath(root)
	good, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	unreadable := map[string]func() error{
		"a bad line": func() error { return os.WriteFile(log, append([]byte("not json\n"), good...), 0o600) },
		"not a file": func() error { return os.Mkdir(log, 0o700) },
	}
	for why, spoil := range unreadable {
		if err := os.Remove(log); err != nil {
			t.Fatal(err)
		}
		if err := spoil(); err != nil {
			t.Fatal(err)
		}
		for _, dryRun := range []bool{true, false} {
			if err := runBlobsGC(bs, root, dryRun); err == nil || !strings.Contains(err.Error(), "nothing collected") {
				t.Errorf("%s: gc (dry run %v) = %v, want a refusal", why, dryRun, err)
			}
		}
		if !bs.Exists(shown) || !bs.Exists(hidden) || !bs.Exists(orphan) {
			t.Fatalf("%s: gc removed a blob", why)
		}
	}
}
