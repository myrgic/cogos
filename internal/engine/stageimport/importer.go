package stageimport

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/myrgic/cogos/internal/approval"
	"github.com/myrgic/cogos/internal/engine"
	"github.com/myrgic/cogos/internal/providers/room"
)

// Options tune one import run.
type Options struct {
	// BatchLines is the AppendLines batch size (0 = 2000).
	BatchLines int
	// TimeShift is added to every binding's last use (D8). A rehearsal
	// passes now - SnapshotAt so a binding valid at the stop is valid now and
	// one expired at the stop is expired now; a real cutover passes 0.
	TimeShift time.Duration
	// Rooms limits the import to these Python room ids (nil = all).
	Rooms map[string]bool
	// PriorJournals are the journals of earlier attempts on this kernel. A
	// new attempt refuses to start while any global-store unit they wrote is
	// still live (§5.6 part 3, stale_global_units). A resume of the same
	// attempt does not check its own journal.
	PriorJournals []string
	// Now is the clock for that check (nil = time.Now).
	Now func() time.Time
	// Production is the live kernel's import (NewProductionKernel): every
	// non-guest share link is VERIFY only (a missing one refuses the import
	// instead of being imported by hash), every key field of the source and
	// its side stores must be a vault reference, and G2 requires that the
	// import issued links on the guest surface only (T-g).
	Production bool
}

// PhaseTiming is the wall time of one phase. The four the amendment names
// (room history, bindings, room metadata, files/attachments) are reported
// separately, never summed into one figure.
type PhaseTiming struct {
	Phase string        `json:"phase"`
	Wall  time.Duration `json:"wall_ns"`
	Units int           `json:"units"`
}

// Report is one run's outcome.
type Report struct {
	Attempt    string                    `json:"attempt"`
	Manifest   string                    `json:"manifest"`
	ClosedList ClosedListResult          `json:"closed_list"`
	Timings    []PhaseTiming             `json:"timings"`
	RoomMap    map[string]string         `json:"room_map"` // python id -> kernel room id (this attempt)
	Counts     map[string]map[string]int `json:"counts"`   // phase -> outcome -> n
	Refused    []string                  `json:"refused,omitempty"`
}

func (r *Report) count(phase, outcome string) {
	if r.Counts[phase] == nil {
		r.Counts[phase] = map[string]int{}
	}
	r.Counts[phase][outcome]++
}

// Importer runs one attempt of src into k, journalled at journalPath.
type Importer struct {
	K       *Kernel
	Src     *Source
	J       *Journal
	Opt     Options
	Report  *Report
	fileSum map[string]string // STATE-relative path -> sha256, from the manifest pass
	// linkPlan is the share-link phase, decided before the first write
	// (planLinks); phaseLinks only carries it out.
	linkPlan []linkAction
}

// NewImporter checks the closed list (and refuses on any miss), then opens
// or resumes the journal for src's manifest.
func NewImporter(k *Kernel, src *Source, journalPath, attempt string, opt Options) (*Importer, error) {
	cl := CheckClosedList(src.Entries, src.Excluded)
	if !cl.OK() {
		return nil, fmt.Errorf("%w: unnamed %v, absent %v", ErrClosedList, cl.Unnamed, cl.AbsentNeeded)
	}
	// D10: attempt B refuses before any write while the binding table holds
	// a live row of any other attempt, or an untagged row (StaleUnits). A
	// resume of the same attempt passes: its own rows are not stale. The
	// attempt id is fixed here, before the journal is created, so the check
	// runs against the id the rows would carry.
	if attempt == "" {
		if h, ok := peekJournalAttempt(journalPath); ok {
			attempt = h
		} else {
			attempt = NewAttemptID()
		}
	}
	if !validAttemptID(attempt) {
		return nil, fmt.Errorf("stageimport: attempt id %.70q must be 8 to 64 lowercase hex characters (the binding store's format)", attempt)
	}
	plan, err := preflight(k, src, attempt, opt)
	if err != nil {
		return nil, err
	}
	seq, err := linkLedgerLines(k.Root)
	if err != nil {
		return nil, err
	}
	j, err := openJournal(journalPath, src.Manifest, attempt, seq)
	if err != nil {
		return nil, err
	}
	if opt.BatchLines <= 0 {
		opt.BatchLines = 2000
	}
	return &Importer{K: k, Src: src, J: j, Opt: opt, linkPlan: plan, Report: &Report{
		Attempt: j.Header.Attempt, Manifest: src.Manifest, ClosedList: cl,
		RoomMap: map[string]string{}, Counts: map[string]map[string]int{},
	}}, nil
}

// Preflight runs every refusal NewImporter decides before its first write,
// and writes nothing: a dry run's check. attempt "" judges a new attempt
// (any other attempt's live unit is stale). The journal's own refusal
// (journal_stale) is OpenAttemptForVerify's.
func Preflight(k *Kernel, src *Source, attempt string, opt Options) error {
	cl := CheckClosedList(src.Entries, src.Excluded)
	if !cl.OK() {
		return fmt.Errorf("%w: unnamed %v, absent %v", ErrClosedList, cl.Unnamed, cl.AbsentNeeded)
	}
	_, err := preflight(k, src, attempt, opt)
	return err
}

func preflight(k *Kernel, src *Source, attempt string, opt Options) ([]linkAction, error) {
	if n := k.Bindings.StaleUnits(attempt); n > 0 {
		return nil, fmt.Errorf("%w: %d live connector binding(s) from another attempt or untagged (by attempt %v); "+
			"roll back with RetireAttempt, or RetireUntagged for untagged rows, first",
			ErrStaleGlobalUnits, n, k.Bindings.LiveByAttempt())
	}
	if err := staleRoomMap(k, attempt); err != nil {
		return nil, err
	}
	if len(opt.PriorJournals) > 0 {
		now := time.Now().UTC()
		if opt.Now != nil {
			now = opt.Now()
		}
		stale, err := StaleGlobalUnits(k, opt.PriorJournals, now)
		if err != nil {
			return nil, err
		}
		if len(stale) > 0 {
			return nil, fmt.Errorf("%w: %d live unit(s), first %s %s from attempt %s",
				ErrStaleGlobalUnits, len(stale), stale[0].Phase, clip(stale[0].Key, 24), stale[0].Attempt)
		}
	}
	// Every other refusal is decided here too, before the journal (the first
	// write) is created: raw keys, binding rows, and the share-link plan.
	pre := &Importer{K: k, Src: src, Opt: opt, J: &Journal{Header: JournalHeader{Attempt: attempt}}}
	if opt.Production {
		if err := CheckVaultRefs(src); err != nil {
			return nil, err
		}
		if err := CheckSideStores(src); err != nil {
			return nil, err
		}
	}
	if _, err := pre.BindingImports(); err != nil {
		return nil, err
	}
	return pre.planLinks()
}

// Alias is the attempt-scoped kernel alias of a Python room (§5.6).
func (im *Importer) Alias(rid string) string { return im.J.Header.Attempt + "/" + rid }

func (im *Importer) timed(phase string, fn func() (int, error)) error {
	t0 := time.Now()
	n, err := fn()
	im.Report.Timings = append(im.Report.Timings, PhaseTiming{Phase: phase, Wall: time.Since(t0), Units: n})
	return err
}

// Run imports every phase in order: rooms (board + history), room metadata
// (needs the blobs, so files go first), bindings, share links, side stores.
func (im *Importer) Run() (*Report, error) {
	defer im.J.Close()
	if err := im.timed("files", im.phaseFiles); err != nil {
		return im.Report, err
	}
	if err := im.timed("room-history", im.phaseRooms); err != nil {
		return im.Report, err
	}
	if err := im.timed("room-metadata", im.phaseMeta); err != nil {
		return im.Report, err
	}
	if err := im.timed("bindings", im.phaseBindings); err != nil {
		return im.Report, err
	}
	if err := im.timed("share-links", im.phaseLinks); err != nil {
		return im.Report, err
	}
	if err := im.timed("side-stores", im.phaseSide); err != nil {
		return im.Report, err
	}
	return im.Report, nil
}

func (im *Importer) wanted(rid string) bool { return im.Opt.Rooms == nil || im.Opt.Rooms[rid] }

// ---------------------------------------------------------------- rooms

// lineBody is a history line as a kernel line body: the Python line itself,
// numbers respelled to their canonical (JCS) form so admission accepts them
// (Python writes 12.0, JCS 12). Nothing else changes; the original id, rev,
// ts, kind and by stay in the body (D5).
func lineBody(h map[string]any) (map[string]any, error) {
	v, err := canonNumbers(h)
	if err != nil {
		return nil, err
	}
	return v.(map[string]any), nil
}

func canonNumbers(v any) (any, error) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return nil, err
		}
		if f > room.MaxSafeInt || f < -room.MaxSafeInt {
			return nil, fmt.Errorf("number %s is beyond 2^53", x)
		}
		s, err := room.FormatNumber(f)
		if err != nil {
			return nil, err
		}
		return json.Number(s), nil
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			c, err := canonNumbers(e)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			out[k] = c
		}
		return out, nil
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			c, err := canonNumbers(e)
			if err != nil {
				return nil, err
			}
			out[i] = c
		}
		return out, nil
	}
	return v, nil
}

// NormalizedDigest is the JCS form of a value: the "normalized digest" G2
// compares a stored line body with its source line by (raw bytes would
// differ in number spelling and key order only).
func NormalizedDigest(v any) (string, error) {
	c, err := room.Canonicalize(v)
	if err != nil {
		return "", err
	}
	return sha256hex(c), nil
}

// entryQuota is D1: the smallest quota (64 KiB steps, never below the
// default) that admits the room's largest line or board item with headroom
// for the signed envelope.
func entryQuota(r *Room) (int64, error) {
	var max int
	for _, h := range r.History {
		b, err := room.Canonicalize(h)
		if err != nil {
			return 0, err
		}
		if len(b) > max {
			max = len(b)
		}
	}
	need := int64(max) + 16<<10
	if need <= room.DefaultEntryBodyBytes {
		return 0, nil
	}
	return (need + 64<<10 - 1) / (64 << 10) * (64 << 10), nil
}

func (im *Importer) phaseRooms() (int, error) {
	n := 0
	for _, r := range im.Src.Rooms {
		if !im.wanted(r.ID) {
			continue
		}
		if err := im.importRoom(r); err != nil {
			// One room's refusal stops that room, not the import (§5.6); G2
			// fails until it is fixed.
			im.Report.Refused = append(im.Report.Refused, fmt.Sprintf("room %s: %v", r.ID, err))
			im.Report.count("rooms", "refused")
			// Ref names the kernel room when it was created before the refusal,
			// so a rollback report can list its lines (JournalRoomMap).
			_ = im.J.Record(JournalUnit{Phase: "rooms", Key: r.ID, Hash: r.RawHash, Outcome: "refused:" + clip(err.Error(), 200),
				Ref: im.Report.RoomMap[r.ID]})
			continue
		}
		n++
	}
	return n, nil
}

func (im *Importer) importRoom(r *Room) error {
	q, err := entryQuota(r)
	if err != nil {
		return err
	}
	owner := r.Owner
	if owner == "" {
		owner = "chaz"
	}
	kid, created, err := im.K.Rooms.CreateImportRoom(im.Alias(r.ID), r.Title, owner, q, im.K.Caller)
	if err != nil {
		return fmt.Errorf("create: %w", err)
	}
	im.Report.RoomMap[r.ID] = kid
	if created {
		im.Report.count("rooms", "created")
	}
	if im.J.RoomDone(r.ID) && im.J.Done("rooms", r.ID, r.RawHash) {
		im.Report.count("rooms", "skipped")
		return nil
	}
	// What this attempt already stored in the room (a resume): board items by
	// stage_id, lines by their Python id with the normalized digest.
	haveItems := map[string]bool{}
	if b, ok := im.K.Rooms.Board(kid); ok {
		for _, it := range b.Items {
			if f, ok := it.Fields[stageIDField]; ok && len(f.Values) > 0 {
				if s, ok := f.Values[0].Value.(string); ok {
					haveItems[s] = true
				}
			}
		}
	}
	haveLines := map[string]string{}
	for _, l := range im.K.Rooms.LineBodies(kid) {
		if id, _ := l.Body["id"].(string); id != "" {
			d, _ := NormalizedDigest(l.Body)
			haveLines[id] = d
		}
	}
	// Board first, while the room is small: each ApplyOp is one fold.
	for _, it := range r.Board {
		sid, _ := it["id"].(string)
		if sid == "" || haveItems[sid] {
			im.Report.count("board", "skipped")
			continue
		}
		fields, err := EncodeBoardItem(it)
		if err != nil {
			return fmt.Errorf("board %s: %w", sid, err)
		}
		fields[stageIDField] = sid
		if _, _, err := im.K.Rooms.ApplyOp(kid, "create", "", fields, im.K.Caller); err != nil {
			return fmt.Errorf("board %s: %w", sid, err)
		}
		im.Report.count("board", "imported")
	}
	// History, in Python's order, batched: one fold per batch.
	var batch []map[string]any
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if _, err := im.K.Rooms.AppendLines(kid, batch, im.K.Caller); err != nil {
			var be *engine.RoomBatchError
			if errors.As(err, &be) {
				id, _ := batch[be.Index]["id"].(string)
				return fmt.Errorf("line %s (batch index %d): %w", id, be.Index, be.Err)
			}
			return err
		}
		for range batch {
			im.Report.count("lines", "imported")
		}
		batch = batch[:0]
		return nil
	}
	for _, h := range r.History {
		body, err := lineBody(h)
		if err != nil {
			return fmt.Errorf("line %s: %w", LineID(h), err)
		}
		if _, ok := body["text"].(string); !ok {
			return fmt.Errorf("line %s has no string text", LineID(h))
		}
		id := LineID(h)
		if d, ok := haveLines[id]; ok && id != "" {
			want, _ := NormalizedDigest(body)
			if d != want {
				// The same (room, id) with different content in one attempt
				// cannot happen against an unchanged manifest; refuse loudly.
				return fmt.Errorf("line %s already stored with different content", id)
			}
			im.Report.count("lines", "skipped")
			continue
		}
		batch = append(batch, body)
		if len(batch) >= im.Opt.BatchLines {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if err := flush(); err != nil {
		return err
	}
	if err := im.J.Record(JournalUnit{Phase: "rooms", Key: r.ID, Hash: r.RawHash, Outcome: "imported", Ref: kid}); err != nil {
		return err
	}
	return im.J.Record(JournalUnit{Kind: "room-done", Phase: "rooms", Key: r.ID, Ref: kid})
}

// ---------------------------------------------------------------- files

// blobDirs are the IMPORT directories whose files stream into the blob store.
var blobDirs = []string{"uploads", "artifacts", "canvases", "decks", "layouts", "surface",
	"briefs", "job-results", "said", "shots", "oracles-versions"}

func (im *Importer) phaseFiles() (int, error) {
	sums, err := fileSums(im.Src.Dir, blobDirs)
	if err != nil {
		return 0, err
	}
	im.fileSum = sums
	paths := make([]string, 0, len(sums))
	for p := range sums {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		want := sums[p]
		if im.J.Done("files", p, want) && im.K.Blobs.Exists(want) {
			im.Report.count("files", "skipped")
			continue
		}
		f, err := os.Open(filepath.Join(im.Src.Dir, filepath.FromSlash(p)))
		if err != nil {
			return 0, err
		}
		// Verified against the hash the manifest pass took: a file that
		// changed between the manifest and here is refused, not stored.
		_, _, err = im.K.Blobs.StoreReaderVerified(f, want, engine.ContentTypeFromExt(p), "stage:"+p)
		f.Close()
		if err != nil {
			return 0, fmt.Errorf("blob %s: %w", p, err)
		}
		if err := im.J.Record(JournalUnit{Phase: "files", Key: p, Hash: want, Outcome: "imported", Ref: want}); err != nil {
			return 0, err
		}
		im.Report.count("files", "imported")
	}
	return len(paths), nil
}

func fileSums(dir string, sub []string) (map[string]string, error) {
	out := map[string]string{}
	for _, s := range sub {
		root := filepath.Join(dir, s)
		if _, err := os.Stat(root); os.IsNotExist(err) {
			continue
		}
		err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			h, err := sha256File(p)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(dir, p)
			out[filepath.ToSlash(rel)] = h
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ---------------------------------------------------------------- room metadata

// RoomFiles is the files/artifacts index of one Python room: uploads by the
// D4 remap, artifacts by their directory under artifacts/<rid>/<id>/.
func (im *Importer) RoomFiles(r *Room) ([]engine.RoomFile, error) {
	var out []engine.RoomFile
	ids := make([]string, 0, len(r.Files))
	for id := range r.Files {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		rec := r.Files[id]
		p, _ := rec["path"].(string)
		rel, ok := UploadRel(p)
		if !ok {
			return nil, fmt.Errorf("file %s: path %q has no /uploads/ part", id, p)
		}
		h := im.fileSum["uploads/"+rel]
		if h == "" {
			return nil, fmt.Errorf("file %s: uploads/%s is not in the copy", id, rel)
		}
		name, _ := rec["name"].(string)
		mime, _ := rec["mime"].(string)
		size, _ := rec["size"].(json.Number).Int64()
		meta, err := json.Marshal(rec)
		if err != nil {
			return nil, err
		}
		out = append(out, engine.RoomFile{ID: "file:" + id, BlobHash: h, Name: nonEmpty(name, id), Kind: "upload",
			ContentType: clip(mime, 255), Size: size, Meta: meta})
		// The view and model renditions are files too; their records point at
		// them by path, so they are indexed under the same id.
		for _, k := range []string{"view_path", "model_path"} {
			vp, _ := rec[k].(string)
			if vp == "" || vp == p {
				continue
			}
			vrel, ok := UploadRel(vp)
			if !ok {
				continue
			}
			vh := im.fileSum["uploads/"+vrel]
			if vh == "" {
				return nil, fmt.Errorf("file %s: %s uploads/%s is not in the copy", id, k, vrel)
			}
			out = append(out, engine.RoomFile{ID: "file:" + id + "/" + strings.TrimSuffix(k, "_path"), BlobHash: vh,
				Name: filepath.Base(vrel), Kind: "rendition"})
		}
	}
	aids := make([]string, 0, len(r.Arts))
	for id := range r.Arts {
		aids = append(aids, id)
	}
	sort.Strings(aids)
	for _, id := range aids {
		prefix := "artifacts/" + r.ID + "/" + id + "/"
		meta, err := json.Marshal(r.Arts[id])
		if err != nil {
			return nil, err
		}
		var rels []string
		for p := range im.fileSum {
			if strings.HasPrefix(p, prefix) {
				rels = append(rels, strings.TrimPrefix(p, prefix))
			}
		}
		if len(rels) == 0 {
			return nil, fmt.Errorf("artifact %s: %s holds no file", id, prefix)
		}
		sort.Strings(rels)
		for i, rel := range rels {
			f := engine.RoomFile{ID: "artifact:" + id + "/" + rel, BlobHash: im.fileSum[prefix+rel], Name: rel, Kind: "artifact",
				ContentType: engine.ContentTypeFromExt(rel)}
			if i == 0 {
				f.Meta = meta
			}
			out = append(out, f)
		}
	}
	return out, nil
}

func (im *Importer) phaseMeta() (int, error) {
	n := 0
	for _, r := range im.Src.Rooms {
		kid := im.Report.RoomMap[r.ID]
		if !im.wanted(r.ID) || kid == "" {
			continue
		}
		bag := map[string][]byte{"stage_id": mustJSON(r.ID)}
		for _, f := range r.Fields {
			if !nativeFields[f] {
				bag[f] = append([]byte(nil), r.Raw[f]...)
			}
		}
		files, err := im.RoomFiles(r)
		if err != nil {
			im.Report.Refused = append(im.Report.Refused, fmt.Sprintf("meta %s: %v", r.ID, err))
			im.Report.count("meta", "refused")
			continue
		}
		hash := r.RawHash
		if im.J.Done("meta", r.ID, hash) {
			im.Report.count("meta", "skipped")
			continue
		}
		if err := im.K.Meta.ImportStageRoom(kid, r.Archived, bag, files, "stage-importer", "stage-export/v1 attempt "+im.J.Header.Attempt); err != nil {
			im.Report.Refused = append(im.Report.Refused, fmt.Sprintf("meta %s: %v", r.ID, err))
			im.Report.count("meta", "refused")
			continue
		}
		if err := im.J.Record(JournalUnit{Phase: "meta", Key: r.ID, Hash: hash, Outcome: "imported", Ref: kid}); err != nil {
			return n, err
		}
		im.Report.count("meta", "imported")
		n++
	}
	return n, nil
}

// ---------------------------------------------------------------- bindings

// pyBinding is one connector-bindings.json row.
type pyBinding struct {
	RoomID    string      `json:"room_id"`
	TS        json.Number `json:"ts"`
	Client    *string     `json:"client"`
	Session   *string     `json:"session"`
	BoardHash *string     `json:"board_hash"`
	Guest     string      `json:"guest,omitempty"` // mcp_connector.py's guest pid, when guest-bound
}

// BindingImports turns the export's bindings into kernel imports. Each key is
// the vaulted reference VAULTREF[stage/cw-binding/<room>/<n>]; its HMAC is the
// references file's hmac-sha256 for that name.
func (im *Importer) BindingImports() (map[string]engine.ConnectorBindingImport, error) {
	raw, err := os.ReadFile(filepath.Join(im.Src.Dir, "connector-bindings.json"))
	if err != nil {
		return nil, err
	}
	var rows map[string]pyBinding
	if err := decodeNumber(raw, &rows); err != nil {
		return nil, err
	}
	out := map[string]engine.ConnectorBindingImport{}
	for ref, b := range rows {
		name, ok := vaultName(ref)
		if !ok {
			return nil, fmt.Errorf("%w: a binding key is not a vault reference: the export must not carry a raw CW- id", ErrRawKey)
		}
		h := im.Src.Refs[name]
		if !strings.HasPrefix(h, "hmac-sha256:") {
			return nil, fmt.Errorf("binding %s: no hmac-sha256 reference", name)
		}
		ts, err := b.TS.Float64()
		if err != nil {
			return nil, fmt.Errorf("binding %s: ts: %w", name, err)
		}
		last := time.Unix(0, int64(ts*1e9)).UTC().Add(im.Opt.TimeShift)
		// D10: every row carries this attempt's id, so a rollback can retire
		// exactly the rows this attempt wrote (RetireAttempt).
		out[name] = engine.ConnectorBindingImport{IDHash: strings.TrimPrefix(h, "hmac-sha256:"), Room: b.RoomID,
			Client: deref(b.Client), Session: deref(b.Session), BoardHash: deref(b.BoardHash), LastUsedAt: last,
			Guest: b.Guest, Attempt: im.J.Header.Attempt}
	}
	return out, nil
}

func (im *Importer) phaseBindings() (int, error) {
	rows, err := im.BindingImports()
	if err != nil {
		return 0, err
	}
	names := make([]string, 0, len(rows))
	for n := range rows {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		in := rows[name]
		if !im.wanted(in.Room) {
			continue
		}
		_, err := im.K.Bindings.Import(in)
		outcome := "imported"
		switch {
		case errors.Is(err, engine.ErrConnectorBindingExpired):
			outcome = "refused:expired"
		case err != nil:
			return 0, fmt.Errorf("binding %s: %w", name, err)
		}
		im.Report.count("bindings", outcome)
		if err := im.J.Record(JournalUnit{Phase: "bindings", Key: in.IDHash, Hash: in.IDHash, Outcome: outcome, Ref: name}); err != nil {
			return 0, err
		}
	}
	return len(names), nil
}

// ---------------------------------------------------------------- share links

// ExpectedLinks is keys_sync.snapshot() rebuilt from the export: every key
// the Python Stage honours, by surface, hashes only. Archived rooms are not
// in Python's live room map, so their keys are not honoured and not listed.
func (im *Importer) ExpectedLinks() (map[string]engine.ShareLinkImport, error) {
	people := map[string]string{"chaz": "owner"}
	var pp struct {
		People []struct{ ID, Role string } `json:"people"`
	}
	if raw, err := os.ReadFile(filepath.Join(im.Src.Dir, "people.json")); err == nil {
		if err := json.Unmarshal(raw, &pp); err != nil {
			return nil, err
		}
		for _, p := range pp.People {
			if p.ID != "chaz" && p.Role != "owner" {
				people[p.ID] = p.Role
			}
		}
	}
	ref := func(name string) string {
		h := im.Src.Refs[name]
		if strings.HasPrefix(h, "sha256:") {
			return strings.TrimPrefix(h, "sha256:")
		}
		return ""
	}
	out := map[string]engine.ShareLinkImport{}
	put := func(in engine.ShareLinkImport) {
		if in.IntegrityHash != "" {
			out[in.Surface] = in
		}
	}
	for _, r := range im.Src.Rooms {
		if r.Archived {
			continue
		}
		var members []string
		_ = json.Unmarshal(r.Raw["members"], &members)
		isMember := map[string]bool{}
		for _, m := range members {
			isMember[m] = true
		}
		scope := []string{"stage:room:" + r.ID}
		if role, ok := people[r.Owner]; ok && isMember[r.Owner] {
			conf := ""
			if role == "owner" {
				conf = "pre-B0"
			}
			put(engine.ShareLinkImport{Kind: engine.ShareLinkKindShare, Surface: "stage/room/" + r.ID + "/owner", Actor: r.Owner,
				Role: role, Room: r.ID, Scope: scope, IntegrityHash: ref("stage/room-key/" + r.ID), Confessed: conf})
		}
		var mk map[string]string
		_ = json.Unmarshal(r.Raw["member_keys"], &mk)
		for pid := range mk {
			if role, ok := people[pid]; ok && isMember[pid] {
				put(engine.ShareLinkImport{Kind: engine.ShareLinkKindShare, Surface: "stage/room/" + r.ID + "/member/" + pid,
					Actor: pid, Role: role, Room: r.ID, Scope: scope, IntegrityHash: ref("stage/member-key/" + r.ID + "/" + pid)})
			}
		}
	}
	for pid, role := range people {
		conf := ""
		if role == "owner" {
			conf = "pre-B0"
		}
		put(engine.ShareLinkImport{Kind: engine.ShareLinkKindShare, Surface: "stage/home/" + pid, Actor: pid, Role: role,
			Scope: []string{"stage:home"}, IntegrityHash: ref("stage/home-key/" + pid), Confessed: conf})
	}
	var dev struct {
		Trusted map[string]struct{ ID string } `json:"trusted"`
	}
	if raw, err := os.ReadFile(filepath.Join(im.Src.Dir, "devices.json")); err == nil {
		if err := json.Unmarshal(raw, &dev); err != nil {
			return nil, err
		}
	}
	for h, d := range dev.Trusted {
		put(engine.ShareLinkImport{Kind: engine.ShareLinkKindDevice, Surface: "stage/device/" + d.ID, Actor: "chaz", Role: "owner",
			Scope: []string{"stage:device", "stage:packs", "stage:screens"}, IntegrityHash: h, Confessed: "pre-B0"})
	}
	return out, nil
}

// GuestLinks is the BY-HASH import of guest-connectors.json: one connector
// link per guest, the allowlist and rate carried as side data.
func (im *Importer) GuestLinks() (map[string]engine.ShareLinkImport, error) {
	raw, err := os.ReadFile(filepath.Join(im.Src.Dir, "guest-connectors.json"))
	if err != nil {
		return nil, err
	}
	var g map[string]struct {
		KeyHash string `json:"key_hash"`
	}
	if err := json.Unmarshal(raw, &g); err != nil {
		return nil, err
	}
	out := map[string]engine.ShareLinkImport{}
	for pid, rec := range g {
		out["stage/guest/"+pid] = engine.ShareLinkImport{Kind: engine.ShareLinkKindConnector, Surface: "stage/guest/" + pid,
			Actor: pid, Role: "guest", Scope: []string{"stage:connector"}, IntegrityHash: rec.KeyHash}
	}
	return out, nil
}

// phaseLinks carries out the plan planLinks made before the first write. A
// link that moved since (a verified one gone, or the surface of one to import
// taken) stops the phase: nothing is superseded or revived here.
func (im *Importer) phaseLinks() (int, error) {
	n := 0
	for _, a := range im.linkPlan {
		n++
		in := a.in
		if a.act == linkVerified {
			if l, ok := im.K.Links.ResolveHash(in.IntegrityHash); !ok || l.Surface != in.Surface || l.Kind != in.Kind {
				return n, fmt.Errorf("%w: %s no longer resolves as verified before the import", ErrLinkConflict, in.Surface)
			}
			im.Report.count("links", "verified")
			continue
		}
		if cur, ok := im.K.Links.LiveOnSurface(in.Surface); ok && cur.IntegrityHash != in.IntegrityHash {
			return n, fmt.Errorf("%w: %s became live under another key during the import; not superseded", ErrLinkConflict, in.Surface)
		}
		// By hash only, never minted (§5.4). The guest link, the one link a
		// production import writes, is tagged with the attempt so a rollback
		// retires it (§5.6 parts 1 and 2). A rehearsal's stand-ins for the
		// mirrored keys (verify-missing) are not the attempt's: the mirror
		// governs those (§5.6 "Coverage"), so a rollback leaves them.
		if !a.verify {
			in.Attempt = im.J.Header.Attempt
		}
		if _, err := im.K.Links.Import(in, ""); err != nil {
			return n, fmt.Errorf("link %s: %w", in.Surface, err)
		}
		outcome := "imported-by-hash"
		if a.verify {
			outcome = "verify-missing-imported"
		}
		im.Report.count("links", outcome)
		if err := im.J.Record(JournalUnit{Phase: "links", Key: in.Surface, Hash: in.IntegrityHash, Outcome: outcome}); err != nil {
			return n, err
		}
	}
	return n, nil
}

// ---------------------------------------------------------------- side stores

// sideFiles are the IMPORT side stores that have no native kernel store yet:
// each is stored byte-exact as a blob and named in a side index, with the
// import-time transforms recorded beside it (held holds -> expired, pending
// enroll tokens -> expired).
var sideFiles = []string{"approval_holds.json", "approvals.jsonl", "mcp_events.json", "connector-enroll.json",
	"devices.json", "people.json", "secret-reveals.json", "kernel-session-classes.json", "front-door",
	"front-door-published.json", "url", "oracles-pins.json", "guest-connectors.json"}

// SideIndex is the side-store index blob.
type SideIndex struct {
	Attempt    string            `json:"attempt"`
	Files      map[string]string `json:"files"`      // file -> blob sha256 (byte-exact)
	HoldsDead  []string          `json:"holds_dead"` // held at the stop -> imported as expired (§5.6)
	EnrollDead []string          `json:"enroll_dead"`
}

func (im *Importer) phaseSide() (int, error) {
	idx := SideIndex{Attempt: im.J.Header.Attempt, Files: map[string]string{}}
	var typedHolds []approval.ImportedHold
	for _, name := range sideFiles {
		raw, err := os.ReadFile(filepath.Join(im.Src.Dir, name))
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return 0, err
		}
		if name == "connector-enroll.json" {
			// Records only, never byte-exact (§5.6): the token key goes, an
			// 8-hex id of its hash stays, with state, ts and principal.
			if raw, err = EnrollRecords(raw); err != nil {
				return 0, fmt.Errorf("connector-enroll.json: %w", err)
			}
		}
		h, err := im.K.Blobs.Store(raw, engine.ContentTypeFromExt(name), "stage-side:"+name)
		if err != nil {
			return 0, err
		}
		idx.Files[name] = h
		im.Report.count("side", "stored")
	}
	if raw, err := os.ReadFile(filepath.Join(im.Src.Dir, "approval_holds.json")); err == nil {
		// approval.ImportPythonHolds is the one definition of how a Python hold
		// lands (§5.6): a hold that was waiting at the stop (held,
		// awaiting_confirm) or approved and never consumed died with Python's
		// process and is imported expired, with approval.CutoverLine; classes
		// are kept as data. The blob above stays byte-exact.
		// The typed list is also left at approval.ImportedHoldsPath, which the
		// kernel loads into its approval broker at boot, so an answer naming
		// an imported hold is refused with its line, not as unknown. It is
		// written last (below), after every phase that can refuse and after
		// the side index is recorded, so a failed import leaves no file.
		if hs, err := approval.ImportPythonHolds(raw); err == nil {
			for _, h := range hs {
				if h.DiedAtCutover {
					idx.HoldsDead = append(idx.HoldsDead, string(h.ID))
				}
			}
			typedHolds = hs
		}
	}
	if raw, err := os.ReadFile(filepath.Join(im.Src.Dir, "connector-enroll.json")); err == nil {
		var es map[string]struct{ State string }
		if json.Unmarshal(raw, &es) == nil {
			for id, e := range es {
				if e.State == "pending" {
					idx.EnrollDead = append(idx.EnrollDead, enrollID8(id))
				}
			}
		}
	}
	sort.Strings(idx.HoldsDead)
	sort.Strings(idx.EnrollDead)
	b, err := json.Marshal(idx)
	if err != nil {
		return 0, err
	}
	h, err := im.K.Blobs.Store(b, "application/json", "stage-side-index:"+im.J.Header.Attempt)
	if err != nil {
		return 0, err
	}
	if err := im.J.Record(JournalUnit{Phase: "side", Key: "index", Hash: h, Outcome: "imported", Ref: h}); err != nil {
		return 0, err
	}
	if typedHolds != nil {
		if err := approval.WriteImportedHolds(im.K.Root, typedHolds); err != nil {
			return 0, fmt.Errorf("stageimport: imported approval holds: %w", err)
		}
		im.Report.count("side", "approval_holds_typed")
	}
	return len(idx.Files), nil
}

// ---------------------------------------------------------------- helpers

func vaultName(ref string) (string, bool) {
	if !strings.HasPrefix(ref, "VAULTREF[") || !strings.HasSuffix(ref, "]") {
		return "", false
	}
	return ref[len("VAULTREF[") : len(ref)-1], true
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func nonEmpty(s, alt string) string {
	if s != "" {
		return s
	}
	return alt
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
