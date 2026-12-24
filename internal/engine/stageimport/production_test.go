package stageimport

import (
	"errors"
	"strings"
	"testing"

	"github.com/myrgic/cogos/internal/engine"
)

// The dry-run kernel built on a NewServer Server is read-only through the
// Server's own metadata store: its Meta refuses ImportStageRoom with
// ErrStageImportMetaReadOnly, and opening it leaves the shared store's blob
// check as it was (an import through the writable view of a file whose blob
// is absent still goes through, as before the dry run).
func TestNewProductionKernelReadOnly_ServerMetaReadOnly(t *testing.T) {
	k := newKernel(t)
	srv := newStageServer(t, k)
	if engine.ServerStageImportMeta(srv, false) == nil {
		t.Fatal("the Server holds no room metadata store")
	}
	ro, err := NewProductionKernelReadOnly(srv, k.Bindings)
	if err != nil {
		t.Fatalf("NewProductionKernelReadOnly: %v", err)
	}
	room := strings.Repeat("ab", 32)
	absent := engine.RoomFile{BlobHash: strings.Repeat("0", 64), Name: "absent.txt", Kind: "upload"}
	if err := ro.Meta.ImportStageRoom(room, false, nil, []engine.RoomFile{absent}, "t", "t"); !errors.Is(err, engine.ErrStageImportMetaReadOnly) {
		t.Fatalf("read-only kernel's Meta.ImportStageRoom = %v, want ErrStageImportMetaReadOnly", err)
	}
	if err := engine.ServerStageImportMeta(srv, false).ImportStageRoom(room, false, nil, []engine.RoomFile{absent}, "t", "t"); err != nil {
		t.Errorf("the dry-run kernel changed the shared store's blob check: an import through the writable view = %v", err)
	}
}
