// room_board_batch.go - AppendBatch: many room entries, one fold.
//
// Append folds the whole room once per entry (foldRoom re-evaluates and
// re-verifies every stored entry), so writing n entries one at a time costs
// O(n^2). AppendBatch writes a batch with the SAME result as calling Append
// once per entry, in order, stopping at the first refused entry, but folds
// once per run of entries instead of once per entry.
//
// Why one fold is enough. Append stores entry k when the fold of
// (stored + batch[:k+1]) accepts it. AppendBatch folds stored + run once and
// commits the run only when that fold accepts EVERY entry of the run; if it
// accepts only a prefix run[:k], it re-folds stored + run[:k] alone, and
// repeats until a fold accepts everything it was given. Such a fold is
// equivalent, entry by entry, to Append's folds because for an ordinary entry
// (not genesis, not spec) admission reads only:
//   - the entry's causal past (prev, deps and everything they cite), which
//     eligibleLocked requires to be stored or earlier in the run;
//   - the spec chain, which only genesis and spec entries change, and those
//     always go through Append's own path;
//   - the verdicts of other entries, which a LATER entry can change only by
//     knocking one out: an equivocation twin (rejected itself), a same-id
//     duplicate (never accepted), or an item-id clash (the loser is a create;
//     nothing is admitted BECAUSE a create was rejected).
//
// In a fold where every run entry is accepted, no later run entry is a twin or
// a duplicate, so no earlier verdict was changed in a way that admits
// anything. A fold that accepts only a prefix proves nothing about that
// prefix. A later twin can knock out a stored reply and so admit a floor.claim
// Append would refuse (claim_after_reply; see
// TestAppendBatchLaterEntryCannotRescueEarlier). That is why the prefix is
// re-folded alone rather than committed from the larger fold.
//
// eligibleLocked ends a run at the first entry that:
//   - cites a prev or dep not yet stored or earlier in the run;
//   - is on a log whose certificate is neither held nor delivered by it or an
//     earlier entry;
//   - repeats an id;
//   - is a genesis or spec entry, or does not parse.
//
// The entry a run stops at goes through appendLocked, Append's own single-
// entry path, which gives the exact verdict and the exact error; a new run
// starts after it. The fast path never decides a refusal: only Append's own
// code does.
//
// Partial failure: prefix commit. Entries before the first refused entry are
// stored durably (write-ahead ledger event each, exactly as Append writes
// them). The refused entry and everything after it are not attempted.
// AppendBatch returns the views of the stored entries and a *RoomBatchError
// whose Index names the refused entry and which wraps the error Append would
// have returned for it (errors.Is works on ErrRoomHeld, ErrRoomInvalid, ...).
// A caller resumes with batch[err.Index+1:] or after fixing batch[err.Index].
//
// One observable difference, by design: the store lock is held for the whole
// batch, so a WaitAfter waiter wakes once per committed run and sees all of
// it, never an intermediate entry-by-entry state.
package engine

import (
	"crypto/x509"
	"fmt"

	"github.com/myrgic/cogos/internal/providers/room"
	"github.com/myrgic/cogos/pkg/substrate/bep"
)

// RoomBatchEntry is one entry of an AppendBatch call: the strict JSON of a
// room.Entry and an optional DER certificate, with Append's meaning for each.
type RoomBatchEntry struct {
	Raw     []byte
	CertDER []byte
}

// RoomBatchError reports the entry AppendBatch stopped at. Entries before
// Index are stored; Index and later are not.
type RoomBatchError struct {
	Index int
	Err   error
}

func (e *RoomBatchError) Error() string {
	return fmt.Sprintf("room board: batch entry %d: %v", e.Index, e.Err)
}

func (e *RoomBatchError) Unwrap() error { return e.Err }

// AppendBatch validates and persists a batch of entries for one room, with the
// same result as calling Append for each entry in order and stopping at the
// first error. It returns the views of the entries it stored, in batch order.
// On error the error is a *RoomBatchError (see the file comment for the
// partial-failure contract).
func (st *RoomBoardStore) AppendBatch(roomID string, batch []RoomBatchEntry, caller RoomCaller) ([]RoomEntryView, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.appendBatchLocked(roomID, batch, caller)
}

// appendBatchLocked is AppendBatch under st.mu, shared with AppendLines
// (room_board_import.go), which signs its batch under the same lock.
func (st *RoomBoardStore) appendBatchLocked(roomID string, batch []RoomBatchEntry, caller RoomCaller) ([]RoomEntryView, error) {
	views := make([]RoomEntryView, 0, len(batch))
	for i := 0; i < len(batch); {
		n, err := st.appendRunLocked(roomID, batch[i:], caller, &views)
		i += n
		if err != nil {
			return views, &RoomBatchError{Index: i, Err: err}
		}
		if i >= len(batch) {
			break
		}
		// The run stopped before batch[i]: it is ineligible for the joint
		// fold, or the joint fold did not accept it. Append's own path
		// decides it.
		v, err := st.appendLocked(roomID, batch[i].Raw, batch[i].CertDER, caller, "")
		if err != nil {
			return views, &RoomBatchError{Index: i, Err: err}
		}
		views = append(views, v)
		i++
	}
	return views, nil
}

// batchPending is one parsed, eligible entry of a run.
type batchPending struct {
	e    *room.Entry
	id   string
	cert []byte // the cert Append would carry for it (node cert defaulted)
}

// certLog returns the canonical DeviceID a DER certificate hashes to.
func certLog(der []byte) (string, bool) {
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return "", false
	}
	return bep.FormatDeviceID(bep.DeviceIDFromCert(cert)), true
}

// appendRunLocked takes the longest eligible prefix of batch, folds it with
// the stored entries once, and commits the leading entries that fold accepts.
// It returns how many entries it stored. A non-nil error is a ledger failure
// at batch[n]; entries before it are stored. Caller holds st.mu.
func (st *RoomBoardStore) appendRunLocked(roomID string, batch []RoomBatchEntry, caller RoomCaller, views *[]RoomEntryView) (int, error) {
	rec := st.rooms[roomID]
	if rec == nil {
		return 0, nil // genesis (or ErrRoomNotFound) is Append's to decide
	}
	st.ensureFoldedLocked(rec)
	// The spec in force cannot change inside a run (no spec entries), so
	// membership is decided once; a non-member gets Append's own error.
	if !caller.Admin && !rec.isMember(caller.Actor) {
		return 0, nil
	}

	run := st.eligibleLocked(rec, roomID, batch)
	if len(run) == 0 {
		return 0, nil
	}

	// Fold the stored entries plus run[:k]. Commit only when that fold
	// accepts ALL of run[:k]: in a set where every new entry is accepted no
	// entry is an equivocation twin or a duplicate, so an entry's verdict
	// reads nothing outside its causal past except rules that only refuse
	// more as entries are added (item-id clash). Each entry is then accepted
	// by the fold Append would run for it. A fold that accepts a shorter
	// prefix proves nothing about that prefix (an entry after it may have
	// knocked out a competitor), so it is re-run over the shorter prefix
	// alone until a fold accepts everything it was given.
	var (
		out      *room.Outcome
		board    *room.Board
		hash     string
		accepted = len(run)
	)
	base := len(rec.entries)
	for accepted > 0 {
		certs := st.certListLocked(rec)
		entries := make([]*room.Entry, 0, base+accepted)
		entries = append(entries, rec.entries...)
		for _, p := range run[:accepted] {
			entries = append(entries, p.e)
			if len(p.cert) > 0 && !hasCertDER(certs, p.cert) {
				certs = append(certs, p.cert)
			}
		}
		var err error
		out, board, hash, err = foldRoom(roomID, entries, certs, rec.genesisLog)
		if err != nil {
			return 0, nil // Append's path reports it for the first entry
		}
		k := 0
		for k < accepted && out.Verdicts[base+k].Status == room.StatusAccepted {
			k++
		}
		if k == accepted {
			break
		}
		accepted = k
	}
	if accepted == 0 {
		return 0, nil
	}
	run = run[:accepted]

	// Write-ahead, one ledger event per entry, exactly as Append writes them.
	written := 0
	var ledgerErr error
	for _, p := range run[:accepted] {
		if err := st.appendRoomEntryLocked(roomID, p.e, p.id, p.cert, ""); err != nil {
			ledgerErr = err
			break
		}
		written++
	}
	if written == 0 {
		return 0, ledgerErr
	}

	committed := run[:written]
	newEntries := make([]*room.Entry, 0, len(rec.entries)+len(committed))
	newEntries = append(newEntries, rec.entries...)
	for _, p := range committed {
		newEntries = append(newEntries, p.e)
		if len(p.cert) > 0 && !hasCertDER(rec.certs, p.cert) {
			rec.certs = append(rec.certs, p.cert)
		}
		*views = append(*views, viewOfEntry(p.e, p.id))
	}
	rec.entries = newEntries

	if written == len(run) {
		// The joint fold is exactly the fold of what is now stored.
		rec.board, rec.spec, rec.hash, rec.dirty = board, lastSpec(out), hash, false
	} else {
		// Some of the run was not stored: fold what was.
		o2, b2, h2, ferr := foldRoom(roomID, rec.entries, st.certListLocked(rec), rec.genesisLog)
		if ferr != nil {
			rec.dirty = true
		} else {
			rec.board, rec.spec, rec.hash, rec.dirty = b2, lastSpec(o2), h2, false
		}
	}

	// Held-read signal, once for the whole run (see roomRec.notify).
	oldNotify := rec.notify
	rec.notify = make(chan struct{})
	close(oldNotify)

	// This node's appender, as appendLocked keeps it.
	if st.key != nil && st.key.priv != nil {
		if app := st.appenders[roomID]; app != nil {
			for _, p := range committed {
				_ = app.Observe(p.e)
			}
		} else {
			app = room.NewAppender(roomID, st.key.deviceID, st.key.priv)
			for _, x := range rec.entries {
				_ = app.Observe(x)
			}
			st.appenders[roomID] = app
		}
	}
	return written, ledgerErr
}

// eligibleLocked returns the longest prefix of batch whose entries may be
// judged by one joint fold (see the file comment). It stops at the first
// entry that is not eligible, including one that does not parse. Caller holds
// st.mu.
func (st *RoomBoardStore) eligibleLocked(rec *roomRec, roomID string, batch []RoomBatchEntry) []batchPending {
	known := make(map[string]bool, len(rec.entries)+len(batch))
	for _, e := range rec.entries {
		if id, err := e.ID(); err == nil {
			known[id] = true
		}
	}
	// Logs whose certificate the evaluation will hold. A key delivered later
	// in the batch must not admit an earlier entry Append would hold.
	logs := map[string]bool{}
	held := st.certListLocked(rec)
	for _, c := range held {
		if l, ok := certLog(c); ok {
			logs[l] = true
		}
	}

	var run []batchPending
	for _, b := range batch {
		e, err := room.ParseEntry(b.Raw)
		if err != nil {
			break
		}
		id, err := e.ID()
		if err != nil {
			break
		}
		if e.Kind == room.KindGenesis || e.Kind == room.KindSpec || e.Room != roomID || known[id] {
			break
		}
		if !causesKnown(e, roomID, known) {
			break
		}
		cert := b.CertDER
		if cert == nil && st.key != nil && e.Log == st.key.deviceID {
			cert = st.key.certDER
		}
		if !logs[e.Log] {
			l, ok := "", false
			if len(cert) > 0 {
				l, ok = certLog(cert)
			}
			if !ok || l != e.Log {
				break
			}
		}
		if len(cert) > 0 {
			if l, ok := certLog(cert); ok {
				logs[l] = true
			}
		}
		known[id] = true
		run = append(run, batchPending{e: e, id: id, cert: cert})
	}
	return run
}

// causesKnown reports whether every entry e cites (its prev and its deps) is
// already in known.
func causesKnown(e *room.Entry, roomID string, known map[string]bool) bool {
	if e.Prev == nil {
		return false
	}
	if e.Seq == 1 {
		if *e.Prev != roomID || !known[roomID] {
			return false
		}
	} else if !known[*e.Prev] {
		return false
	}
	for _, d := range e.Deps {
		if !known[d.ID] {
			return false
		}
	}
	return true
}
