package ircrelay

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// LocalJournal is the single-node pilot's attempt store, not a chat archive.
// Dir must be a dedicated private directory on a local filesystem supporting
// exclusive file creation and directory fsync. Construct it only at wiring
// time from trusted configuration. Do not reuse or prune request IDs.
type LocalJournal struct{ Dir string }

func (j LocalJournal) path(e Entry, suffix string) string {
	return j.pathFor(foldTarget(e.Channel), e, suffix)
}

// legacyPath is where an attempt sits if it was journaled before targets
// were folded: under the target exactly as given.
func (j LocalJournal) legacyPath(e Entry, suffix string) string {
	return j.pathFor(e.Channel, e, suffix)
}

func (j LocalJournal) pathFor(target string, e Entry, suffix string) string {
	part, _ := json.Marshal([4]string{target, e.Principal, e.Seat, e.RequestID})
	return filepath.Join(j.Dir, fmt.Sprintf("%x.%s", sha256.Sum256(part), suffix))
}

func (j LocalJournal) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !filepath.IsAbs(j.Dir) {
		return errors.New("IRC journal directory must be absolute")
	}
	fi, err := os.Lstat(j.Dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode().Perm() != 0700 {
		return errors.New("IRC journal requires a private 0700 directory")
	}
	return nil
}

func (j LocalJournal) create(path string, e Entry) error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	// Do not delete a partial claim after a crash or I/O error. Subsequent
	// attempts must fail closed rather than acquire it for sending.
	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	dir, err := os.Open(j.Dir)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func readEntry(path string) (e Entry, err error) {
	f, err := os.Open(path)
	if err != nil {
		return e, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil {
		return e, err
	}
	if len(data) > 8192 {
		return e, errors.New("oversize IRC journal entry")
	}
	if err := json.Unmarshal(data, &e); err != nil {
		return Entry{}, err
	}
	return e, nil
}

func sameAttempt(a, b Entry) bool {
	return foldTarget(a.Channel) == foldTarget(b.Channel) && a.Principal == b.Principal &&
		a.Seat == b.Seat && a.RequestID == b.RequestID
}

// settled reports whether e is a whole receipt: a message ID exactly when the
// send was observed.
func (e Entry) settled() bool {
	return (e.State == Observed) == (e.IRCMessageID != "") &&
		(e.State == Observed || e.State == Uncertain || e.State == Refused)
}

func (j LocalJournal) Claim(ctx context.Context, e Entry) (Entry, bool, error) {
	if err := j.check(ctx); err != nil {
		return Entry{}, false, err
	}
	if e.State != Pending || e.IRCMessageID != "" {
		return Entry{}, false, ErrInvalid
	}
	// An attempt journaled before targets were folded is found under the
	// target as given; a retry of it is not a new attempt.
	if foldTarget(e.Channel) != e.Channel {
		legacy := j.legacyPath(e, "claim")
		if _, err := os.Lstat(legacy); err == nil {
			return j.prior(e, legacy, j.legacyPath(e, "receipt"))
		} else if !errors.Is(err, fs.ErrNotExist) {
			return Entry{}, false, err
		}
	}
	path := j.path(e, "claim")
	err := j.create(path, e)
	if err == nil {
		return e, true, nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return Entry{}, false, err
	}
	return j.prior(e, path, j.path(e, "receipt"))
}

// prior answers a Claim whose claim file already exists: its receipt when the
// attempt settled, else the pending claim. Neither is sent again.
func (j LocalJournal) prior(e Entry, claimPath, receiptPath string) (Entry, bool, error) {
	prior, err := readEntry(claimPath)
	if err != nil {
		return Entry{}, false, fmt.Errorf("IRC claim unreadable; not retried: %w", err)
	}
	if !sameAttempt(prior, e) || prior.State != Pending || prior.IRCMessageID != "" {
		return Entry{}, false, errors.New("invalid IRC claim; not retried")
	}
	if receipt, err := readEntry(receiptPath); err == nil &&
		sameAttempt(receipt, prior) && receipt.Text == prior.Text && receipt.Action == prior.Action && receipt.settled() {
		return receipt, false, nil
	}
	return prior, false, nil
}

func (j LocalJournal) Observe(ctx context.Context, e Entry) error {
	if err := j.check(ctx); err != nil {
		return err
	}
	if !e.settled() {
		return ErrInvalid
	}
	claim, err := readEntry(j.path(e, "claim"))
	if err != nil {
		return err
	}
	if !sameAttempt(claim, e) || claim.Text != e.Text || claim.Action != e.Action || claim.State != Pending {
		return ErrConflict
	}
	return j.create(j.path(e, "receipt"), e)
}
