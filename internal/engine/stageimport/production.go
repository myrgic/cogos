package stageimport

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/myrgic/cogos/internal/engine"
)

// The production entry point (§13): the same importer, run in-process on the
// live Server's own stores. NewProductionKernel builds a Kernel from the
// Server instead of opening scratch stores under a temp root, so the import
// signs with the node's own device key (the room board the Server loaded, never
// a freshly minted one), appends to the live ledger through the stores that
// already own its buckets, and publishes the room map through the Server's
// one StageRoomMap. The only route that calls it is the operator route in
// internal/engine/stageimportop; nothing here listens or dials.

var (
	// ErrRawKey: a key field of the source is not a vault reference. The
	// import reads a VAULTREF-redacted STATE copy only (§5.4, §5.8).
	ErrRawKey = errors.New("stageimport: raw_key")
	// ErrNoBindingStore: the Server has no connector binding table (no
	// binding-HMAC key loaded), so bindings have nowhere to go.
	ErrNoBindingStore = errors.New("stageimport: no connector binding table on the server")
)

// NewProductionKernel takes s's own stores and bindings, the Server's
// connector binding table (it holds the vaulted binding-HMAC key; this
// package never sees the key). The room metadata store is the Server's own
// (engine.ServerStageImportMeta), so the files index the Stage connector
// reads sees the import at once; it is opened here only on a Server that
// holds none.
func NewProductionKernel(s *engine.Server, bindings *engine.ConnectorBindingStore) (*Kernel, error) {
	return newProductionKernel(s, bindings, false)
}

// NewProductionKernelReadOnly is the kernel a dry run verifies with: the same
// live stores, but opening it writes nothing (the blob store is not
// initialised, the room map is not attached, the room metadata view refuses
// imports, and the shared store's blob check is left as it is). That view is the Server's own store, which NewServer
// already replayed at boot (cutting a torn final line then, if there was
// one), so opening it replays nothing. Only on a Server that holds no store
// is the log replayed here, and then without cutting a torn tail. Only reads
// and G2 run on it.
func NewProductionKernelReadOnly(s *engine.Server, bindings *engine.ConnectorBindingStore) (*Kernel, error) {
	return newProductionKernel(s, bindings, true)
}

func newProductionKernel(s *engine.Server, bindings *engine.ConnectorBindingStore, readOnly bool) (*Kernel, error) {
	if s == nil {
		return nil, errors.New("stageimport: nil server")
	}
	if bindings == nil {
		return nil, ErrNoBindingStore
	}
	root, err := filepath.EvalSymlinks(s.WorkspaceRoot())
	if err != nil {
		return nil, fmt.Errorf("stageimport: server workspace root: %w", err)
	}
	rooms, links := s.RoomBoard(), s.ShareLinks()
	if rooms == nil || links == nil {
		return nil, errors.New("stageimport: the server has no room board or share-link store")
	}
	blobs := s.BlobStore()
	if blobs == nil {
		blobs = engine.NewBlobStore(root)
		if !readOnly {
			if err := blobs.Init(); err != nil {
				return nil, err
			}
		}
	}
	k := &Kernel{Root: root, Rooms: rooms, Blobs: blobs, Links: links, Bindings: bindings, Caller: engine.RoomCaller{Admin: true}}
	switch {
	case engine.ServerStageImportMeta(s, readOnly) != nil:
		k.Meta = engine.ServerStageImportMeta(s, readOnly)
	case readOnly:
		k.Meta, err = engine.OpenStageImportMetaReadOnly(root)
	default:
		k.Meta, err = engine.OpenStageImportMeta(root)
	}
	if err != nil {
		return nil, err
	}
	if readOnly {
		// No RequireBlobs here: the view is the Server's shared store, whose
		// blob check a dry run must not change (it would bind it to this
		// kernel's blob store, uninitialised when the Server holds none). A
		// read-only view imports nothing, so the check has nothing to guard.
		return k, nil
	}
	k.Meta.RequireBlobs(k.Blobs.Exists)
	if err := k.AttachServer(s); err != nil {
		return nil, err
	}
	return k, nil
}

// JournalAttempt is the attempt id in the header of the journal at path, if
// there is one: a resume names the attempt before anything is opened.
func JournalAttempt(path string) (string, bool) { return peekJournalAttempt(path) }

// ValidAttemptID reports whether s is a usable attempt id.
func ValidAttemptID(s string) bool { return validAttemptID(s) }

// CheckVaultRefs refuses (ErrRawKey) a source whose key fields are not vault
// references: a room's key and member keys, a person's home key, a guest
// connector record's key, the STATE key file and every connector binding id.
// Empty values pass (no key). The value itself is never put in the error.
func CheckVaultRefs(src *Source) error {
	isRef := func(s string) bool { _, ok := vaultName(s); return ok }
	bad := func(where string) error { return fmt.Errorf("%w: %s is not a VAULTREF[...]", ErrRawKey, where) }
	str := func(raw json.RawMessage) (string, bool, error) {
		if len(raw) == 0 || string(raw) == "null" {
			return "", false, nil
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", true, err
		}
		return s, s != "", nil
	}
	for _, r := range src.Rooms {
		s, set, err := str(r.Raw["key"])
		if err != nil || (set && !isRef(s)) {
			return bad("room " + r.ID + " key")
		}
		if raw := r.Raw["member_keys"]; len(raw) > 0 && string(raw) != "null" {
			var mk map[string]json.RawMessage
			if err := json.Unmarshal(raw, &mk); err != nil {
				return bad("room " + r.ID + " member_keys")
			}
			for _, pid := range sortedKeys(mk) {
				if s, set, err := str(mk[pid]); err != nil || (set && !isRef(s)) {
					return bad("room " + r.ID + " member key " + clip(pid, 40))
				}
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(src.Dir, "people.json")); err == nil {
		var pp struct {
			People []map[string]json.RawMessage `json:"people"`
		}
		if err := json.Unmarshal(raw, &pp); err != nil {
			return bad("people.json")
		}
		for i, p := range pp.People {
			for _, f := range []string{"home_key", "key"} {
				if s, set, err := str(p[f]); err != nil || (set && !isRef(s)) {
					return bad(fmt.Sprintf("people.json person %d %s", i, f))
				}
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if raw, err := os.ReadFile(filepath.Join(src.Dir, "guest-connectors.json")); err == nil {
		var g map[string]map[string]json.RawMessage
		if err := json.Unmarshal(raw, &g); err != nil {
			return bad("guest-connectors.json")
		}
		for _, pid := range sortedKeys(g) {
			if s, set, err := str(g[pid]["key"]); err != nil || (set && !isRef(s)) {
				return bad("guest connector " + clip(pid, 40) + " key")
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if raw, err := os.ReadFile(filepath.Join(src.Dir, "key")); err == nil {
		if s := strings.TrimSpace(string(raw)); s != "" && !isRef(s) {
			return bad("the STATE key file")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if raw, err := os.ReadFile(filepath.Join(src.Dir, "connector-bindings.json")); err == nil {
		var rows map[string]json.RawMessage
		if err := json.Unmarshal(raw, &rows); err != nil {
			return bad("connector-bindings.json")
		}
		for ref := range rows {
			if !isRef(ref) {
				return bad("a connector binding id")
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return nil
}

// OpenAttemptForVerify rebuilds, read-only, the importer of the attempt whose
// journal is at journalPath, so G2 can be run again without importing: the
// room map and binding outcomes come from the journal, the file hashes from
// the source. Nothing is written and the journal is not opened for append. A
// journal built from another manifest is refused (ErrJournalStale).
func OpenAttemptForVerify(k *Kernel, src *Source, journalPath string, opt Options) (*Importer, error) {
	hdr, units, err := readJournalFile(journalPath)
	if err != nil {
		return nil, err
	}
	j := &Journal{Path: journalPath, Header: hdr, done: map[string]string{}, rooms: map[string]bool{}}
	if j.Header.Manifest != src.Manifest {
		return nil, fmt.Errorf("%w: journal attempt %s was built from manifest %.12s, STATE is now %.12s",
			ErrJournalStale, j.Header.Attempt, j.Header.Manifest, src.Manifest)
	}
	cl := CheckClosedList(src.Entries, src.Excluded)
	im := &Importer{K: k, Src: src, J: j, Opt: opt, Report: &Report{Attempt: j.Header.Attempt, Manifest: src.Manifest, ClosedList: cl,
		RoomMap: map[string]string{}, Counts: map[string]map[string]int{}}}
	bindings := map[string]string{}
	for _, u := range units {
		switch {
		case u.Kind == "unit" && u.Phase == "rooms" && u.Outcome == "imported" && u.Ref != "":
			im.Report.RoomMap[u.Key] = u.Ref
		case u.Kind == "unit" && u.Phase == "bindings":
			bindings[u.Key] = u.Outcome
		}
		if u.Kind == "unit" {
			j.done[u.Phase+"/"+u.Key] = u.Hash
		} else if u.Kind == "room-done" {
			j.rooms[u.Key] = true
		}
	}
	for _, o := range bindings {
		im.Report.count("bindings", o)
	}
	if im.fileSum, err = fileSums(src.Dir, blobDirs); err != nil {
		return nil, err
	}
	return im, nil
}

// readJournalFile reads a journal without opening it for append: the header
// and every unit line (a torn line is skipped, as a resume would redo it).
func readJournalFile(path string) (JournalHeader, []JournalUnit, error) {
	var hdr JournalHeader
	f, err := os.Open(path)
	if err != nil {
		return hdr, nil, err
	}
	defer f.Close()
	var units []JournalUnit
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	first := true
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		if first {
			first = false
			if err := json.Unmarshal(sc.Bytes(), &hdr); err != nil || hdr.Kind != "attempt" || hdr.Attempt == "" {
				return hdr, nil, fmt.Errorf("stageimport: journal %s: bad header", path)
			}
			continue
		}
		var u JournalUnit
		if json.Unmarshal(sc.Bytes(), &u) != nil {
			continue
		}
		units = append(units, u)
	}
	if err := sc.Err(); err != nil {
		return hdr, nil, err
	}
	if first {
		return hdr, nil, fmt.Errorf("stageimport: journal %s is empty", path)
	}
	return hdr, units, nil
}

// JournalRoomMap is the attempt id and the rooms an attempt created (Python
// id -> kernel room), read from its journal on disk. It needs no run record,
// so a rollback works after a kernel restart. A room the importer refused
// part-way is included when the journal names its kernel room.
func JournalRoomMap(path string) (attempt string, rooms map[string]string, err error) {
	hdr, units, err := readJournalFile(path)
	if err != nil {
		return "", nil, err
	}
	rooms = map[string]string{}
	for _, u := range units {
		if u.Kind == "unit" && u.Phase == "rooms" && u.Ref != "" {
			rooms[u.Key] = u.Ref
		}
	}
	return hdr.Attempt, rooms, nil
}
