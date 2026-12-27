package stageimport

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/myrgic/cogos/internal/engine"
)

// RoomCheck is G2's per-room row.
type RoomCheck struct {
	Room          string `json:"room"`
	Kernel        string `json:"kernel"`
	Lines         int    `json:"lines"`
	KernelLines   int    `json:"kernel_lines"`
	MaxRev        int64  `json:"max_rev"` // D2
	KernelMaxRev  int64  `json:"kernel_max_rev"`
	DigestDiffs   int    `json:"digest_diffs"` // lines whose normalized digest differs, in order
	Board         int    `json:"board"`
	KernelBoard   int    `json:"kernel_board"`
	BoardDiffs    int    `json:"board_diffs"` // items whose encoded fields differ
	Archived      bool   `json:"archived"`
	KernelArchive bool   `json:"kernel_archived"`
	Files         int    `json:"files"`
	FilesResolved int    `json:"files_resolved"` // blob present AND content hashes to the record
	LegacyExact   bool   `json:"legacy_exact"`   // every legacy field byte-exact (work_queue among them)
}

func (c RoomCheck) ok() bool {
	return c.Kernel != "" && c.Lines == c.KernelLines && c.MaxRev == c.KernelMaxRev && c.DigestDiffs == 0 &&
		c.Board == c.KernelBoard && c.BoardDiffs == 0 && c.Archived == c.KernelArchive &&
		c.Files == c.FilesResolved && c.LegacyExact
}

// G2 is the verification result (§5.6 "G2, import verification"), for the
// checks a rehearsal store can answer. The vault read-back and the keyscan
// are separate tools (they read secrets) and are not run here.
type G2 struct {
	Rooms          []RoomCheck `json:"rooms"`
	RoomsFailed    []string    `json:"rooms_failed"`
	RoomsMissing   []string    `json:"rooms_missing"`
	ClosedListOK   bool        `json:"closed_list_ok"`
	JournalFresh   bool        `json:"journal_manifest_matches"`
	BlobsMissing   int         `json:"blobs_missing"`
	LinksExpected  int         `json:"links_expected"`
	LinksResolved  int         `json:"links_resolved"`
	GuestResolved  []string    `json:"guest_resolved"` // surfaces
	BindingsValid  int         `json:"bindings_valid"`
	BindingsLive   int         `json:"bindings_live"` // the table's row count
	BindingsLapsed int         `json:"bindings_lapsed"`
	// D10: rows tagged with this attempt (LiveByAttempt) must equal the
	// bindings imported, and no live row of another attempt or untagged row
	// may remain (StaleUnits(attempt) == 0).
	BindingsTagged int            `json:"bindings_tagged"`
	BindingsStale  int            `json:"bindings_stale_units"`
	WorkQueueItems int            `json:"work_queue_tasks"` // tasks held inert in the legacy bag
	WorkQueueOnBrd int            `json:"work_queue_on_board"`
	Manifest       []ManifestDiff `json:"manifest_diffs,omitempty"`
	// LinkEvents are the identity-share-links ledger events since the
	// attempt began (§5.6 G2 last bullet, T-g): zero revoked and zero
	// supersedes always; in production, issued only on the guest surface.
	LinkEvents      LinkEvents `json:"link_events"`
	GuestOnlyIssued bool       `json:"guest_only_issued_required"`
}

// OK is every check passing.
func (g *G2) OK() bool {
	return len(g.RoomsFailed) == 0 && len(g.RoomsMissing) == 0 && g.ClosedListOK && g.JournalFresh &&
		g.BlobsMissing == 0 && g.LinksResolved == g.LinksExpected && g.WorkQueueOnBrd == 0 &&
		g.BindingsStale == 0 && g.BindingsTagged == g.BindingsValid &&
		g.LinkEvents.Revoked == 0 && g.LinkEvents.Superseded == 0 &&
		(!g.GuestOnlyIssued || len(g.LinkEvents.IssuedNonGuest) == 0)
}

// Verify runs G2 against what im imported.
func (im *Importer) Verify() (*G2, error) {
	g := &G2{ClosedListOK: im.Report.ClosedList.OK()}
	if m, _, err := ManifestOf(im.Src.Dir); err == nil {
		g.JournalFresh = m == im.J.Header.Manifest
	}
	for _, r := range im.Src.Rooms {
		if !im.wanted(r.ID) {
			continue
		}
		kid := im.Report.RoomMap[r.ID]
		if kid == "" {
			g.RoomsMissing = append(g.RoomsMissing, r.ID)
			continue
		}
		c, err := im.checkRoom(r, kid)
		if err != nil {
			return nil, err
		}
		g.Rooms = append(g.Rooms, c)
		if !c.ok() {
			g.RoomsFailed = append(g.RoomsFailed, r.ID)
		}
		var wq []json.RawMessage
		if json.Unmarshal(r.Raw["work_queue"], &wq) == nil {
			g.WorkQueueItems += len(wq)
			ids := map[string]bool{}
			for _, t := range wq {
				var x struct{ ID string }
				if json.Unmarshal(t, &x) == nil && x.ID != "" {
					ids[x.ID] = true
				}
			}
			if b, ok := im.K.Rooms.Board(kid); ok {
				for _, it := range b.Items {
					if f, ok := it.Fields[stageIDField]; ok && len(f.Values) > 0 {
						if s, _ := f.Values[0].Value.(string); ids[s] {
							g.WorkQueueOnBrd++
						}
					}
				}
			}
		}
	}
	for _, h := range im.fileSum {
		if !im.K.Blobs.Exists(h) {
			g.BlobsMissing++
		}
	}
	exp, err := im.ExpectedLinks()
	if err != nil {
		return nil, err
	}
	g.LinksExpected = len(exp)
	for _, in := range exp {
		if l, ok := im.K.Links.ResolveHash(in.IntegrityHash); ok && l.Surface == in.Surface && l.Kind == in.Kind {
			g.LinksResolved++
		}
	}
	guests, err := im.GuestLinks()
	if err != nil {
		return nil, err
	}
	for _, in := range guests {
		if l, ok := im.K.Links.ResolveHash(in.IntegrityHash); ok && l.Kind == engine.ShareLinkKindConnector {
			g.GuestResolved = append(g.GuestResolved, l.Surface)
		}
	}
	sort.Strings(g.GuestResolved)
	g.BindingsValid = im.Report.Counts["bindings"]["imported"]
	g.BindingsLapsed = im.Report.Counts["bindings"]["refused:expired"]
	g.BindingsLive = im.K.Bindings.Len()
	g.BindingsTagged = im.K.Bindings.LiveByAttempt()[im.J.Header.Attempt]
	g.BindingsStale = im.K.Bindings.StaleUnits(im.J.Header.Attempt)
	if g.LinkEvents, err = linkEventsSince(im.K.Root, im.J.Header.LinksSeq); err != nil {
		return nil, err
	}
	g.GuestOnlyIssued = im.Opt.Production
	return g, nil
}

func (im *Importer) checkRoom(r *Room, kid string) (RoomCheck, error) {
	c := RoomCheck{Room: r.ID, Kernel: kid, Lines: len(r.History), MaxRev: MaxRev(r.History), Board: len(r.Board), Archived: r.Archived}
	lines := im.K.Rooms.LineBodies(kid)
	c.KernelLines = len(lines)
	c.KernelMaxRev = -1
	for i, l := range lines {
		rev := int64(-1)
		switch v := l.Body["rev"].(type) {
		case float64:
			rev = int64(v)
		case json.Number:
			rev, _ = v.Int64()
		}
		if rev > c.KernelMaxRev {
			c.KernelMaxRev = rev
		}
		if i >= len(r.History) {
			c.DigestDiffs++
			continue
		}
		want, err := lineBody(r.History[i])
		if err != nil {
			return c, err
		}
		a, err1 := NormalizedDigest(l.Body)
		b, err2 := NormalizedDigest(want)
		if err1 != nil || err2 != nil || a != b {
			c.DigestDiffs++
		}
	}
	if len(lines) < len(r.History) {
		c.DigestDiffs += len(r.History) - len(lines)
	}
	byStage := map[string]map[string]any{}
	if b, ok := im.K.Rooms.Board(kid); ok {
		for _, it := range b.Items {
			if it.Archived {
				continue
			}
			f, ok := it.Fields[stageIDField]
			if !ok || len(f.Values) == 0 {
				continue
			}
			sid, _ := f.Values[0].Value.(string)
			vals := map[string]any{}
			for k, fv := range it.Fields {
				if len(fv.Values) > 0 {
					vals[k] = fv.Values[0].Value
				}
			}
			byStage[sid] = vals
		}
	}
	c.KernelBoard = len(byStage)
	for _, it := range r.Board {
		sid, _ := it["id"].(string)
		got, ok := byStage[sid]
		if !ok {
			c.BoardDiffs++
			continue
		}
		want, err := EncodeBoardItem(it)
		if err != nil {
			return c, err
		}
		want[stageIDField] = sid
		if len(want) != len(got) {
			c.BoardDiffs++
			continue
		}
		for k, v := range want {
			if got[k] != v {
				c.BoardDiffs++
				break
			}
		}
	}
	arch, err := im.K.Meta.IsArchived(kid)
	if err != nil {
		return c, err
	}
	c.KernelArchive = arch
	want, err := im.RoomFiles(r)
	if err != nil {
		return c, nil // counted as unresolved: c.Files stays > FilesResolved
	}
	c.Files = len(want)
	have, err := im.K.Meta.Files(kid)
	if err != nil {
		return c, err
	}
	byID := map[string]engine.RoomFile{}
	for _, f := range have {
		byID[f.ID] = f
	}
	for _, f := range want {
		got, ok := byID[f.ID]
		if !ok || got.BlobHash != f.BlobHash {
			continue
		}
		// The link resolves: the blob opens and its bytes hash to the record.
		if fh, err := im.K.Blobs.Open(got.BlobHash); err == nil {
			h, herr := hashReader(fh)
			fh.Close()
			if herr == nil && h == got.BlobHash {
				c.FilesResolved++
			}
		}
	}
	c.LegacyExact = true
	for _, f := range r.Fields {
		if nativeFields[f] {
			continue
		}
		// D9: a compare inside room_meta.go; the stored bytes never come back.
		eq, err := im.K.Meta.LegacyEqual(kid, f, r.Raw[f])
		if err != nil || !eq {
			c.LegacyExact = false
			break
		}
	}
	return c, nil
}

// ManifestDiff is one room whose copy counts differ from the dry-run
// MANIFEST.json (taken while Python ran, so a busy room can move).
type ManifestDiff struct {
	Room     string `json:"room"`
	Field    string `json:"field"`
	Manifest int    `json:"manifest"`
	Copy     int    `json:"copy"`
}

// CompareManifest checks the copy's per-room counts against MANIFEST.json's.
func CompareManifest(src *Source, manifestPath string) ([]ManifestDiff, int, error) {
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, 0, err
	}
	var m struct {
		Rooms struct {
			Rooms map[string]map[string]any `json:"rooms"`
		} `json:"rooms"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, 0, err
	}
	var out []ManifestDiff
	seen := 0
	for _, r := range src.Rooms {
		mr, ok := m.Rooms.Rooms[r.ID]
		if !ok {
			out = append(out, ManifestDiff{Room: r.ID, Field: "present", Manifest: 0, Copy: 1})
			continue
		}
		seen++
		for f, n := range map[string]int{"history": len(r.History), "board": len(r.Board), "files": len(r.Files), "artifacts": len(r.Arts)} {
			if v, ok := mr[f].(float64); ok && int(v) != n {
				out = append(out, ManifestDiff{Room: r.ID, Field: f, Manifest: int(v), Copy: n})
			}
		}
	}
	if len(m.Rooms.Rooms) != seen {
		out = append(out, ManifestDiff{Room: "*", Field: "rooms", Manifest: len(m.Rooms.Rooms), Copy: seen})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Room+out[i].Field < out[j].Room+out[j].Field })
	return out, len(m.Rooms.Rooms), nil
}

// ---------------------------------------------------------------- rollback (§5.7)

// RollbackEntry is one kernel line the restarted Python cannot show.
type RollbackEntry struct {
	Room   string `json:"room"`
	Kernel string `json:"kernel"`
	Entry  string `json:"entry"`
	LineID string `json:"line_id"`
	Kind   string `json:"kind"` // "python-cannot-show" | "python-shows-other-version"
}

// RollbackReport lists, for the rooms of roomMap, every kernel line that the
// Python restarted on python (its STATE) cannot show: an id Python never
// had, or one whose content Python holds differently.
func RollbackReport(k *Kernel, roomMap map[string]string, python *Source) ([]RollbackEntry, error) {
	byRoom := map[string]map[string]string{}
	for _, r := range python.Rooms {
		m := map[string]string{}
		for _, h := range r.History {
			b, err := lineBody(h)
			if err != nil {
				return nil, err
			}
			d, err := NormalizedDigest(b)
			if err != nil {
				return nil, err
			}
			m[LineID(h)] = d
		}
		byRoom[r.ID] = m
	}
	var out []RollbackEntry
	for _, rid := range sortedKeys(roomMap) {
		kid := roomMap[rid]
		py := byRoom[rid]
		for _, l := range k.Rooms.LineBodies(kid) {
			id, _ := l.Body["id"].(string)
			d, err := NormalizedDigest(l.Body)
			if err != nil {
				return nil, err
			}
			pd, ok := py[id]
			switch {
			case !ok:
				out = append(out, RollbackEntry{Room: rid, Kernel: kid, Entry: l.ID, LineID: id, Kind: "python-cannot-show"})
			case pd != d:
				out = append(out, RollbackEntry{Room: rid, Kernel: kid, Entry: l.ID, LineID: id, Kind: "python-shows-other-version"})
			}
		}
	}
	return out, nil
}

// LedgerLineCount counts room-ledger entries whose line body carries id.
func (k *Kernel) LedgerLineCount(lineID string) (int, error) {
	f, err := os.Open(filepath.Join(k.Root, ".cog", "ledger", engine.RoomsLedgerBucket, "events.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	n := 0
	for sc.Scan() {
		var env struct {
			HashedPayload struct {
				Data struct {
					Kind  string `json:"kind"`
					Entry struct {
						Body map[string]any `json:"body"`
					} `json:"entry"`
				} `json:"data"`
			} `json:"hashed_payload"`
		}
		if json.Unmarshal(sc.Bytes(), &env) != nil {
			continue
		}
		if env.HashedPayload.Data.Kind == "line" && env.HashedPayload.Data.Entry.Body["id"] == lineID {
			n++
		}
	}
	return n, sc.Err()
}

// ---------------------------------------------------------------- global stores across attempts (§5.6)

// GlobalUnit is one unit an attempt wrote into a store keyed outside the
// attempt (share links, bindings), read back from that attempt's journal.
type GlobalUnit struct {
	Attempt string `json:"attempt"`
	Phase   string `json:"phase"`
	Key     string `json:"key"`
	Hash    string `json:"hash"`
	Live    bool   `json:"live"`
}

// StaleGlobalUnits reads the journals of earlier attempts and reports every
// share link they imported by hash that still resolves in k (part 3 of
// §5.6's fix: a new attempt refuses to start while this is not empty).
// Bindings are not judged here: since #789 the binding store answers that
// itself (StaleUnits, which sees retire events and untagged rows), and
// NewImporter checks it on every attempt, with or without prior journals.
func StaleGlobalUnits(k *Kernel, journals []string, now time.Time) ([]GlobalUnit, error) {
	_ = now // links have no TTL; kept for the signature's callers
	var out []GlobalUnit
	for _, p := range journals {
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		var attempt string
		for sc.Scan() {
			var u struct {
				JournalUnit
				Attempt string `json:"attempt"`
			}
			if json.Unmarshal(sc.Bytes(), &u) != nil {
				continue
			}
			if u.JournalUnit.Kind == "attempt" {
				attempt = u.Attempt
				continue
			}
			gu := GlobalUnit{Attempt: attempt, Phase: u.Phase, Key: u.Key, Hash: u.Hash}
			switch {
			case u.Phase == "links" && u.Outcome == "imported-by-hash":
				_, gu.Live = k.Links.ResolveHash(u.Hash)
			default:
				continue
			}
			if gu.Live {
				out = append(out, gu)
			}
		}
		f.Close()
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Rollback is §5.7's rollback of one attempt's global-store units: every
// connector binding the attempt wrote is retired (RetireAttempt, one ledger
// event; the attempt can never import again), and every share link it
// imported by hash is revoked. It returns how many of each. Untagged
// binding rows are NOT touched: they were never this attempt's, they still
// count as stale, and only RetireUntagged clears them.
//
// D11: with a Stage room map attached (Kernel.AttachServer), the attempt's
// map is retired FIRST, through the server's instance, so the Stage is empty
// before anything else of the attempt goes; an attempt that never wrote its
// map is retired too, which fences a late Write. If another attempt's map is
// current the retire is refused (ErrStageRoomMapNotCurrent) and Rollback
// returns before any binding or link is touched.
func Rollback(k *Kernel, journal, attempt string) (bindings, links int, err error) {
	if k.RoomMap != nil {
		if err := k.RoomMap.Retire(attempt); err != nil {
			return 0, 0, fmt.Errorf("stageimport: retire room map of attempt %s: %w", attempt, err)
		}
	}
	if bindings, err = k.Bindings.RetireAttempt(attempt); err != nil {
		return 0, 0, fmt.Errorf("stageimport: retire bindings of attempt %s: %w", attempt, err)
	}
	// Links tagged with the attempt first (§5.6 part 2), then any the
	// journal names that predate the tag.
	if links, err = k.Links.RetireAttempt(attempt); err != nil {
		return bindings, links, fmt.Errorf("stageimport: retire links of attempt %s: %w", attempt, err)
	}
	n, err := RetireLinks(k, journal)
	return bindings, links + n, err
}

// RetireLinks revokes the share links the attempt's journal records as
// imported by hash (the guest connector link) that are still tagged with
// THIS attempt. A link on the same hash that a later attempt imported (after
// this one was rolled back) is that attempt's, and is left alone (#804).
// Rollback calls it after ShareLinkStore.RetireAttempt.
func RetireLinks(k *Kernel, journal string) (int, error) {
	attempt, ok := peekJournalAttempt(journal)
	if !ok {
		return 0, fmt.Errorf("stageimport: journal %s has no attempt header", journal)
	}
	f, err := os.Open(journal)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	n := 0
	for sc.Scan() {
		var u JournalUnit
		if json.Unmarshal(sc.Bytes(), &u) != nil || u.Phase != "links" || u.Outcome != "imported-by-hash" {
			continue
		}
		if l, ok := k.Links.ResolveHash(u.Hash); ok && l.Attempt == attempt {
			if _, err := k.Links.Revoke(l.LinkID); err != nil {
				return n, fmt.Errorf("retire %s: %w", u.Key, err)
			}
			n++
		}
	}
	return n, sc.Err()
}

func hashReader(r io.Reader) (string, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return "", err
	}
	return sha256hex(b), nil
}
