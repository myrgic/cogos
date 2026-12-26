package kernelrestart

// The review scope is how a connector grant comes to hold review:record, the
// scope record_review needs. The owner gives it to one OAuth grant, named by
// its id, for at most 30 days, with `cogos review-scope` run on the kernel's
// host as the kernel's user, and takes it back the same way. Nothing on the
// network reaches it: the file lies beside the review ledger and the builds.
// A scope past its expiry counts for nothing, taken back or not, and so do the
// review records its grant wrote under it (approvalFor). The grant's own
// scopes, which the authorization server issues, are left as they are.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

const (
	ReviewScope = "review:record"
	// MaxReviewScopeFor is the longest the scope may be given for.
	MaxReviewScopeFor = 30 * 24 * time.Hour

	reviewScopeName      = "review-scope.json"
	maxReviewScopeBytes  = 64 << 10
	maxReviewScopeGrants = 32
)

var oauthGrantIDRe = regexp.MustCompile(`^oag-[0-9a-f]{16}$`)

// ScopeGrant is the scope given to one grant, until ExpiresAt.
type ScopeGrant struct {
	GrantID   string    `json:"grant_id"`
	Scope     string    `json:"scope"`
	GrantedAt time.Time `json:"granted_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type reviewScopeFile struct {
	Grants []ScopeGrant `json:"grants"`
}

// ReviewScopes is the review scope of one installation.
type ReviewScopes struct{ dir string }

// NewReviewScopes is the review scope of the installation at root. It creates
// nothing.
func NewReviewScopes(root string) *ReviewScopes {
	return &ReviewScopes{dir: filepath.Join(root, ".restarts")}
}

func (s *ReviewScopes) path() string { return filepath.Join(s.dir, reviewScopeName) }

// Holds reports whether grantID holds the scope at now. A file that does not
// read back whole is an error, and holds nothing.
func (s *ReviewScopes) Holds(grantID string, now time.Time) (bool, error) {
	gs, err := s.read()
	return err == nil && heldAt(gs, grantID, now, now), err
}

// heldAt reports whether grant held the scope at at and holds that same entry
// still at now. An entry given in the future, or reaching further than
// MaxReviewScopeFor past now, holds nothing.
func heldAt(gs []ScopeGrant, grant string, at, now time.Time) bool {
	for _, g := range gs {
		if g.GrantID == grant && !at.Before(g.GrantedAt) && !now.Before(at) && now.Before(g.ExpiresAt) &&
			!g.ExpiresAt.After(now.Add(MaxReviewScopeFor)) {
			return true
		}
	}
	return false
}

// Give gives grantID the scope from now for d, at most MaxReviewScopeFor. It
// replaces what that grant held, and drops what has lapsed, so a review that
// grant recorded before no longer counts.
func (s *ReviewScopes) Give(grantID string, d time.Duration, now time.Time) (ScopeGrant, error) {
	switch {
	case !oauthGrantIDRe.MatchString(grantID):
		return ScopeGrant{}, errors.New("the grant id must be oag- and 16 hex digits")
	case d <= 0 || d > MaxReviewScopeFor:
		return ScopeGrant{}, fmt.Errorf("the scope is given for more than nothing and at most %d days", int(MaxReviewScopeFor.Hours()/24))
	}
	g := ScopeGrant{GrantID: grantID, Scope: ReviewScope, GrantedAt: now.UTC().Truncate(time.Second)}
	g.ExpiresAt = g.GrantedAt.Add(d)
	_, err := s.change(now, grantID, func(gs []ScopeGrant) ([]ScopeGrant, error) {
		if gs = append(gs, g); len(gs) > maxReviewScopeGrants {
			return nil, fmt.Errorf("at most %d grants hold the scope at once", maxReviewScopeGrants)
		}
		return gs, nil
	})
	return g, err
}

// Take takes the scope back from grantID at once, and reports whether it held
// it (lapsed or not).
func (s *ReviewScopes) Take(grantID string) (bool, error) {
	if !oauthGrantIDRe.MatchString(grantID) {
		return false, errors.New("the grant id must be oag- and 16 hex digits")
	}
	return s.change(time.Time{}, grantID, func(gs []ScopeGrant) ([]ScopeGrant, error) { return gs, nil })
}

// change rewrites the file under the ledger's lock: without grantID's entries,
// without lapsed ones when now is set, then through f. It reports whether
// grantID had an entry.
func (s *ReviewScopes) change(now time.Time, grantID string, f func([]ScopeGrant) ([]ScopeGrant, error)) (held bool, err error) {
	lk, err := lockDir(s.dir, true)
	if err != nil {
		return false, err
	}
	defer lk.Release()
	gs, err := s.read()
	if err != nil {
		return false, err
	}
	kept := []ScopeGrant{}
	for _, g := range gs {
		switch {
		case g.GrantID == grantID:
			held = true
		case now.IsZero() || now.Before(g.ExpiresAt):
			kept = append(kept, g)
		}
	}
	if kept, err = f(kept); err != nil {
		return false, err
	}
	b, err := json.MarshalIndent(reviewScopeFile{Grants: kept}, "", "  ")
	if err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(s.dir, ".review-scope-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	_, err = tmp.Write(append(b, '\n'))
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return false, err
	}
	if err := os.Rename(tmp.Name(), s.path()); err != nil {
		return false, err
	}
	return held, syncDir(s.dir) // so that a revoke lasts a crash
}

func (s *ReviewScopes) read() ([]ScopeGrant, error) {
	f, _, err := openLedger(s.path(), false)
	if err != nil || f == nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxReviewScopeBytes+1))
	if err != nil || len(b) > maxReviewScopeBytes {
		return nil, errors.New("the review scope could not be read, or is larger than its bound")
	}
	var file reviewScopeFile
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil || dec.More() {
		return nil, errors.New("the review scope is damaged")
	}
	if len(file.Grants) > maxReviewScopeGrants {
		return nil, errors.New("the review scope holds too many grants")
	}
	for _, g := range file.Grants {
		if !oauthGrantIDRe.MatchString(g.GrantID) || g.Scope != ReviewScope || !g.ExpiresAt.After(g.GrantedAt) ||
			g.ExpiresAt.Sub(g.GrantedAt) > MaxReviewScopeFor {
			return nil, errors.New("the review scope holds an entry that does not add up")
		}
	}
	return file.Grants, nil
}
