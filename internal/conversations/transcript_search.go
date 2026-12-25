// transcript_search.go — provider-level turn search for the cogdoc-fused
// memory search (myrgic/cogos#650).
//
// The caller wants the newest few matches, and an agent is waiting for them.
// Every session is a file on disk, so a search that read them all took half a
// minute on a full observatory and longer on a cold one, past the time an MCP
// client waits. So SearchTurns reads the most recently active session first,
// stops when no older session can hold a newer match, skips a file that does
// not have the words in it without parsing it, and gives up when ctx ends,
// saying how far back it got.
package conversations

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sort"
	"strings"
	"time"
)

// ErrIndexNotInitialised is returned by SearchTurns before the observatory
// index is loaded. Callers must report this as "unavailable", never as an
// empty result.
var ErrIndexNotInitialised = errors.New("conversations index not initialised")

// TurnSearch is what SearchTurns found and how much it looked at.
type TurnSearch struct {
	Hits []SearchHit // newest first
	// Partial: ctx ended before every session that could matter was read.
	Partial bool
	// Since is set with Partial: every turn after it was searched. Zero when
	// that is not known.
	Since time.Time
}

// SearchTurns returns turns matching query, newest first, capped at limit
// (limit <= 0 means no cap). An empty or all-whitespace query matches nothing.
// A search cut short by ctx is not an error: it returns what it has, Partial.
func (p *Provider) SearchTurns(ctx context.Context, query string, limit int) (TurnSearch, error) {
	p.mu.Lock()
	idx := p.index
	p.mu.Unlock()

	if idx == nil {
		return TurnSearch{}, ErrIndexNotInitialised
	}
	if strings.TrimSpace(query) == "" {
		return TurnSearch{}, nil
	}
	return idx.searchNewest(ctx, query, limit), nil
}

func (idx *Index) searchNewest(ctx context.Context, query string, limit int) TurnSearch {
	type session struct {
		id   string
		last time.Time
	}
	idx.mu.RLock()
	sessions := make([]session, 0, len(idx.sessions))
	for id, meta := range idx.sessions {
		sessions = append(sessions, session{id, meta.LastTurnAt})
	}
	idx.mu.RUnlock()
	// A session with no known end could hold the newest turn, so it goes first.
	sort.Slice(sessions, func(i, j int) bool {
		a, b := sessions[i], sessions[j]
		if a.last.IsZero() != b.last.IsZero() {
			return a.last.IsZero()
		}
		if !a.last.Equal(b.last) {
			return a.last.After(b.last)
		}
		return a.id < b.id
	})

	terms := parseSearchQuery(query)
	var out TurnSearch
	for _, s := range sessions {
		full := limit > 0 && len(out.Hits) == limit
		if full && !s.last.IsZero() && s.last.Before(out.Hits[limit-1].Timestamp) {
			break // sessions only get older from here
		}
		if ctx.Err() != nil {
			out.Partial, out.Since = true, s.last
			break
		}
		if !idx.sessionMayContain(s.id, terms) {
			continue
		}
		hits := idx.Search(query, time.Time{}, time.Time{}, s.id, "", 0)
		if len(hits) == 0 {
			continue
		}
		out.Hits = append(out.Hits, hits...)
		sort.SliceStable(out.Hits, func(i, j int) bool {
			a, b := out.Hits[i], out.Hits[j]
			if !a.Timestamp.Equal(b.Timestamp) {
				return a.Timestamp.After(b.Timestamp)
			}
			if a.SessionID != b.SessionID {
				return a.SessionID < b.SessionID
			}
			return a.TurnIndex < b.TurnIndex
		})
		if limit > 0 && len(out.Hits) > limit {
			out.Hits = out.Hits[:limit]
		}
	}
	return out
}

// sessionMayContain is a pre-filter: false proves that no turn of the session
// has every term, from the raw turns file, which costs far less than decoding
// it. A term that JSON may write differently from the turn's text is not
// looked for, and a session that is cached or cannot be read passes.
func (idx *Index) sessionMayContain(sessionID string, terms []string) bool {
	if _, ok := idx.cache.get(sessionID); ok {
		return true
	}
	raw, err := os.ReadFile(idx.turnsPath(sessionID))
	if err != nil {
		return true
	}
	raw = bytes.ToLower(raw)
	for _, term := range terms {
		if jsonWritesAsIs(term) && !bytes.Contains(raw, []byte(strings.ToLower(term))) {
			return false
		}
	}
	return true
}

// jsonWritesAsIs reports whether encoding/json writes s inside a string with
// no escape: printable ASCII other than the characters it escapes.
func jsonWritesAsIs(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool {
		return r < 0x20 || r > 0x7e || strings.ContainsRune(`"\<>&`, r)
	})
}
