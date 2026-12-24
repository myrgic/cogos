// serve_share_links_native_revoke.go — the store side of the kernel-native
// key revoke (revoke_keys, mcp_stage_keys.go).
//
// Once group:stage-keys names the kernel, POST /v1/stage/keys/{id}/revoke
// answers 409 kernel_owns_keys to every caller (stageKeysFenceOpen), and the
// kernel is the only writer of the key store. This file is the read half of
// that writer: PlanRevoke turns an explicit list of link ids and fingerprints
// into the exact set of links a revoke would end, and reports everything it
// could not match. The write half is Revoke itself, called once per planned
// link, so the ledger is written before memory exactly as it is for every
// other revoke.
//
// Fingerprints. A link's IntegrityHash is sha256Hex(raw value), and a
// fingerprint is the first 12 hex digits of sha256(raw value), so a
// fingerprint is a prefix of the stored hash. It is matched against the store
// without the raw value ever being needed or seen. 12 hex digits are 48 bits:
// a prefix shared by two links is possible in principle, and such a
// fingerprint is reported as ambiguous and revokes nothing.
//
// There is no "revoke all". Every link the plan names was named by the caller,
// by its id or by its fingerprint, and the optional filters (holder, status)
// only narrow that list. Nothing here returns, logs or accepts a raw value:
// link ids and fingerprints only.
package engine

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ShareLinkFingerprintLen is the length of a key fingerprint in hex digits.
const ShareLinkFingerprintLen = 12

// maxShareLinkRevokeRefs bounds one revoke's ids and fingerprints together.
const maxShareLinkRevokeRefs = 500

// Status filter values. "" matches either.
const (
	ShareLinkStatusLive    = "live"
	ShareLinkStatusExpired = "expired"
)

var (
	shareLinkFingerprintRe = regexp.MustCompile(`^[0-9a-f]{12}$`)
	shareLinkIDRe          = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
)

// ShareLinkFingerprint is the fingerprint of a stored link: the first 12 hex
// digits of its integrity hash.
func ShareLinkFingerprint(l *ShareLink) string {
	if l == nil || len(l.IntegrityHash) < ShareLinkFingerprintLen {
		return ""
	}
	return l.IntegrityHash[:ShareLinkFingerprintLen]
}

// ShareLinkRevokeSelection is what a caller asks to revoke. LinkIDs and
// Fingerprints name the links; Holder (the issued-to actor) and Status only
// narrow them.
type ShareLinkRevokeSelection struct {
	LinkIDs      []string
	Fingerprints []string
	Holder       string
	Status       string
}

// Validate checks the selection's shape. Fingerprints must already be
// lowercase.
func (sel ShareLinkRevokeSelection) Validate() error {
	n := len(sel.LinkIDs) + len(sel.Fingerprints)
	if n == 0 {
		return fmt.Errorf("name at least one link id or fingerprint; there is no revoke-all")
	}
	if n > maxShareLinkRevokeRefs {
		return fmt.Errorf("at most %d link ids and fingerprints together", maxShareLinkRevokeRefs)
	}
	for _, id := range sel.LinkIDs {
		if !shareLinkIDRe.MatchString(id) {
			return fmt.Errorf("link id %q must match %s", clipRunes(id, 80), shareLinkIDRe)
		}
	}
	for _, fp := range sel.Fingerprints {
		if !shareLinkFingerprintRe.MatchString(fp) {
			return fmt.Errorf("fingerprint %q must be %d lowercase hex digits", clipRunes(fp, 80), ShareLinkFingerprintLen)
		}
	}
	if sel.Holder != "" && !validActorID(sel.Holder) {
		return fmt.Errorf("holder must match %s", actorIDPattern)
	}
	switch sel.Status {
	case "", ShareLinkStatusLive, ShareLinkStatusExpired:
	default:
		return fmt.Errorf("status must be %q or %q", ShareLinkStatusLive, ShareLinkStatusExpired)
	}
	return nil
}

// ShareLinkRevokeTarget is one link a revoke would end. No hash, no value.
type ShareLinkRevokeTarget struct {
	LinkID      string
	Fingerprint string
	Holder      string
	Kind        string
	Surface     string
	Status      string
}

// ShareLinkRevokeExcluded is a named link the filters left out.
type ShareLinkRevokeExcluded struct {
	Ref    string // the id or fingerprint as the caller gave it
	LinkID string
	Reason string // "holder" or "status"
}

// ShareLinkRevokeAmbiguous is a fingerprint that matches more than one link.
type ShareLinkRevokeAmbiguous struct {
	Fingerprint string
	LinkIDs     []string
}

// ShareLinkRevokePlan is PlanRevoke's answer. Targets are in the order the
// caller named them (ids first, then fingerprints), each link once.
type ShareLinkRevokePlan struct {
	Targets        []ShareLinkRevokeTarget
	AlreadyRevoked []string // ids and fingerprints that name only revoked links
	Unknown        []string // ids and fingerprints that name no link the store knows
	Excluded       []ShareLinkRevokeExcluded
	Ambiguous      []ShareLinkRevokeAmbiguous
}

// ByHolder counts the targets per holder.
func (p ShareLinkRevokePlan) ByHolder() map[string]int {
	out := map[string]int{}
	for _, t := range p.Targets {
		out[t.Holder]++
	}
	return out
}

// ByFingerprint counts the targets per fingerprint.
func (p ShareLinkRevokePlan) ByFingerprint() map[string]int {
	out := map[string]int{}
	for _, t := range p.Targets {
		out[t.Fingerprint]++
	}
	return out
}

// PlanRevoke matches sel against the store and writes nothing. An id or a
// fingerprint that names a link the store no longer holds but once revoked
// is reported as already revoked; one it never held (or that was superseded,
// not revoked) as unknown.
func (st *ShareLinkStore) PlanRevoke(sel ShareLinkRevokeSelection) (ShareLinkRevokePlan, error) {
	var plan ShareLinkRevokePlan
	if err := sel.Validate(); err != nil {
		return plan, err
	}
	now := time.Now().UTC()

	st.mu.RLock()
	defer st.mu.RUnlock()

	seenRef := map[string]bool{}
	seenLink := map[string]bool{}
	consider := func(ref string, l *ShareLink) {
		status := ShareLinkStatusLive
		if l.expired(now) {
			status = ShareLinkStatusExpired
		}
		switch {
		case sel.Holder != "" && l.Actor != sel.Holder:
			plan.Excluded = append(plan.Excluded, ShareLinkRevokeExcluded{Ref: ref, LinkID: l.LinkID, Reason: "holder"})
			return
		case sel.Status != "" && status != sel.Status:
			plan.Excluded = append(plan.Excluded, ShareLinkRevokeExcluded{Ref: ref, LinkID: l.LinkID, Reason: "status"})
			return
		}
		if seenLink[l.LinkID] {
			return
		}
		seenLink[l.LinkID] = true
		plan.Targets = append(plan.Targets, ShareLinkRevokeTarget{
			LinkID: l.LinkID, Fingerprint: ShareLinkFingerprint(l), Holder: l.Actor,
			Kind: l.Kind, Surface: l.Surface, Status: status,
		})
	}

	for _, id := range sel.LinkIDs {
		if seenRef["id:"+id] {
			continue
		}
		seenRef["id:"+id] = true
		if l, ok := st.byID[id]; ok {
			consider(id, l)
			continue
		}
		if st.revokedIDs[id] {
			plan.AlreadyRevoked = append(plan.AlreadyRevoked, id)
		} else {
			plan.Unknown = append(plan.Unknown, id)
		}
	}

	if len(sel.Fingerprints) > 0 {
		// One pass over the store per call, not per fingerprint.
		byFP := map[string][]*ShareLink{}
		for _, l := range st.byID {
			fp := ShareLinkFingerprint(l)
			byFP[fp] = append(byFP[fp], l)
		}
		var revokedFP map[string]bool
		for _, fp := range sel.Fingerprints {
			if seenRef["fp:"+fp] {
				continue
			}
			seenRef["fp:"+fp] = true
			matches := byFP[fp]
			switch {
			case len(matches) == 1:
				consider(fp, matches[0])
			case len(matches) > 1:
				ids := make([]string, 0, len(matches))
				for _, l := range matches {
					ids = append(ids, l.LinkID)
				}
				sort.Strings(ids)
				plan.Ambiguous = append(plan.Ambiguous, ShareLinkRevokeAmbiguous{Fingerprint: fp, LinkIDs: ids})
			default:
				if revokedFP == nil {
					revokedFP = map[string]bool{}
					for h := range st.revoked {
						if len(h) >= ShareLinkFingerprintLen {
							revokedFP[h[:ShareLinkFingerprintLen]] = true
						}
					}
				}
				if revokedFP[fp] {
					plan.AlreadyRevoked = append(plan.AlreadyRevoked, fp)
				} else {
					plan.Unknown = append(plan.Unknown, fp)
				}
			}
		}
	}
	return plan, nil
}

// normalizeShareLinkFingerprint lowercases and trims a caller's fingerprint.
func normalizeShareLinkFingerprint(fp string) string {
	return strings.ToLower(strings.TrimSpace(fp))
}
