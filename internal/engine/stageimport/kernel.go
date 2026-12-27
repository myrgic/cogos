package stageimport

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/myrgic/cogos/internal/engine"
	"github.com/myrgic/cogos/pkg/substrate/bep"
)

// Kernel is the set of in-process kernel stores the importer writes, all
// under one workspace root. NewRehearsalKernel opens scratch stores and
// refuses a root outside the OS temp directory; NewProductionKernel
// (production.go) takes the live Server's own stores.
type Kernel struct {
	Root  string
	Rooms *engine.RoomBoardStore
	// Meta is the importer's compare-only view of the room metadata store
	// (D9): it can import and compare legacy bytes, never read them back.
	Meta     engine.StageImportMeta
	Blobs    *engine.BlobStore
	Links    *engine.ShareLinkStore
	Bindings *engine.ConnectorBindingStore
	// Caller is the node's own authority (Admin), as CreateRoom's import
	// path uses it.
	Caller engine.RoomCaller
	// RoomMap is the Stage room map, set only by AttachServer (D11): the
	// server's one instance, never a second one opened here. Nil means no
	// Stage is attached; the import phases never need it.
	RoomMap *engine.StageRoomMap
}

// NewRehearsalKernel opens (or creates) a scratch kernel store set under
// root, which must be a directory strictly inside os.TempDir(). It mints a
// node device key under root/node-key on first use. Opening the same root
// again rebuilds every store from its ledger, which is how a test proves a
// restart folds to the same state.
func NewRehearsalKernel(root string, bindingHMACKey []byte) (*Kernel, error) {
	real, err := rehearsalRoot(root)
	if err != nil {
		return nil, err
	}
	certDir := filepath.Join(real, "node-key")
	if _, err := os.Stat(filepath.Join(certDir, "bep-cert.pem")); os.IsNotExist(err) {
		if err := os.MkdirAll(certDir, 0o700); err != nil {
			return nil, err
		}
		if err := bep.GenerateBEPCert(certDir); err != nil {
			return nil, fmt.Errorf("stageimport: node key: %w", err)
		}
	}
	k := &Kernel{Root: real, Caller: engine.RoomCaller{Admin: true}}
	if k.Rooms, err = engine.RebuildRoomBoardStoreFromLedger(real); err != nil {
		return nil, err
	}
	if err := k.Rooms.ConfigureNodeKey(certDir); err != nil {
		return nil, err
	}
	k.Blobs = engine.NewBlobStore(real)
	if err := k.Blobs.Init(); err != nil {
		return nil, err
	}
	if k.Meta, err = engine.OpenStageImportMeta(real); err != nil {
		return nil, err
	}
	k.Meta.RequireBlobs(k.Blobs.Exists)
	if k.Links, err = engine.RebuildShareLinkStoreFromLedger(real); err != nil {
		return nil, err
	}
	if k.Bindings, err = engine.RebuildConnectorBindingStoreFromLedger(real, bindingHMACKey); err != nil {
		return nil, err
	}
	return k, nil
}

func rehearsalRoot(root string) (string, error) {
	tmp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return "", err
	}
	inside := func(p string) bool { return p != tmp && strings.HasPrefix(p, tmp+string(os.PathSeparator)) }
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	// Judged three times: lexically, then on the deepest part of the path
	// that already exists with its symlinks resolved (BEFORE anything is
	// created, so a link inside the temp directory cannot make MkdirAll build
	// directories elsewhere, and a dangling link is refused, not followed),
	// then on the created root itself.
	rawTmp := filepath.Clean(os.TempDir())
	abs = filepath.Clean(abs)
	if !inside(abs) && !(abs != rawTmp && strings.HasPrefix(abs, rawTmp+string(os.PathSeparator))) {
		return "", fmt.Errorf("%w: %s is not inside %s", ErrNotRehearsal, abs, tmp)
	}
	existing := abs
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		} else if !os.IsNotExist(err) {
			return "", err
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", fmt.Errorf("%w: no part of %s exists", ErrNotRehearsal, abs)
		}
		existing = parent
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		// A dangling symlink: where it would lead cannot be judged.
		return "", fmt.Errorf("%w: %s does not resolve: %v", ErrNotRehearsal, existing, err)
	}
	if resolved != tmp && !inside(resolved) {
		return "", fmt.Errorf("%w: %s resolves to %s, not inside %s", ErrNotRehearsal, existing, resolved, tmp)
	}
	if existing == abs && resolved == tmp {
		return "", fmt.Errorf("%w: %s is the temp directory itself", ErrNotRehearsal, abs)
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	if !inside(real) {
		return "", fmt.Errorf("%w: %s is not inside %s", ErrNotRehearsal, real, tmp)
	}
	return real, nil
}

// LedgerCounts reads every ledger bucket under the kernel root and counts
// events by type: {bucket: {type: n}}. The twice-import and T-g checks
// compare two of these.
func (k *Kernel) LedgerCounts() (map[string]map[string]int, int, error) {
	out := map[string]map[string]int{}
	total := 0
	dirs, err := os.ReadDir(filepath.Join(k.Root, ".cog", "ledger"))
	if err != nil {
		if os.IsNotExist(err) {
			return out, 0, nil
		}
		return nil, 0, err
	}
	for _, d := range dirs {
		f, err := os.Open(filepath.Join(k.Root, ".cog", "ledger", d.Name(), "events.jsonl"))
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 64<<20)
		for sc.Scan() {
			var env struct {
				HashedPayload struct {
					Type string `json:"type"`
				} `json:"hashed_payload"`
			}
			if len(sc.Bytes()) == 0 || json.Unmarshal(sc.Bytes(), &env) != nil {
				continue
			}
			if out[d.Name()] == nil {
				out[d.Name()] = map[string]int{}
			}
			out[d.Name()][env.HashedPayload.Type]++
			total++
		}
		err = sc.Err()
		f.Close()
		if err != nil {
			return nil, 0, err
		}
	}
	return out, total, nil
}
