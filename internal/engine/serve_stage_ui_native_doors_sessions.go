// serve_stage_ui_native_doors_sessions.go — MCP sessions on the native key
// door are bound to the key that created them (review round 1, S3).
//
// Why a binding is needed. The key door hands every admitted request to one
// shared scoped handler, and that handler has one session table. The SDK
// takes the context its tool handlers run with from the request that carried
// the initialize call, not from the request that carries each call
// (TestSDKToolContextValuesComeFrom measures this against go-sdk v1.5.0). So,
// without a binding, a session id minted under key A:
//
//   - is accepted when presented with key B, and its tool calls keep running
//     with A's context (tool set, attribution, key identity);
//   - survives A's revocation or expiry, because nothing looks at the key
//     again after initialize.
//
// What the door does about it. At initialize it records, against the new
// session id, the integrity hash AND the link id of the link that opened it.
// On every later request that carries Mcp-Session-Id it re-resolves the
// presented key (the same Resolve, the same actor and surface rules as the
// first request) and compares that link's hash and link id with the recorded
// ones:
//
//	both equal        served.
//	hash different,   refused with the Stage's own 403 key body (the same
//	or no key         bytes as any refused key), whatever the session id.
//	hash equal, link  refused the same way, and the session ends: the key was
//	id different      revoked and the same token imported again as a new link.
//	                  The hash alone cannot tell that apart from the link the
//	                  session was opened under, and the SDK would go on
//	                  running the session with the old link's context.
//	no record         404 "session not found", the SDK's own answer for an
//	                  unknown id, so a client whose session ended re-initialises
//	                  instead of reading a 403 as a revoked key.
//
// A request whose key is the one the session is bound to but no longer
// resolves (revoked, expired, demoted) is refused and also ends the session
// (the SDK session is closed and the record dropped), so a stale session does
// not wait for its idle timeout.
//
// Because the SDK runs tool handlers with the initialise-time context, the
// link id a backend reads from a tool call's context (stageKeyLinkFromContext)
// is the link the session was opened under. It is the presenting link only
// because of the check above: a request is served only when its resolved link
// id equals the recorded one.
//
// Limitation, stated rather than hidden: nothing runs at the instant of
// revocation, so an SSE stream already open on a session (the GET stream the
// SDK serves for server-initiated messages) stays open until the session's
// next request is refused, the client closes it, or the SDK's idle timeout
// ends the session. The stage tool set sends nothing on that stream but
// tools/list_changed; a tool call's own answer travels on the POST that made
// it, and every new POST is re-checked.
//
// The record is bounded: it is dropped when the SDK session ends (the
// session's Wait returns: DELETE, idle timeout, transport close, or the
// door's own close), and capped twice. A key holds at most
// stageDoorSessionsPerKey live sessions: when it is at its cap, opening
// another evicts that key's own oldest, so one key opening sessions cannot
// push another key's out. The table as a whole holds at most
// stageDoorSessionCap entries, the oldest evicted, as a backstop. An evicted
// session's SDK session is closed with it, so no session is left running
// without a record.
//
// The table is per listener, not per MCP server. A session id minted through
// another listener's door is unknown here and answers 404.
package engine

import (
	"net/http"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stageMCPSessionHeader is the streamable-HTTP session header.
const stageMCPSessionHeader = "Mcp-Session-Id"

// stageDoorSessionCap bounds the sessions one door tracks, over all keys.
const stageDoorSessionCap = 1024

// stageDoorSessionsPerKey bounds the live sessions one link (by integrity
// hash) holds on one door.
const stageDoorSessionsPerKey = 32

type stageSessionVerdict int

const (
	stageSessionUnknown   stageSessionVerdict = iota // no record for the id
	stageSessionBound                                // recorded, and the key's link is the one
	stageSessionMismatch                             // recorded for another key
	stageSessionStaleLink                            // recorded for this key's token under a different link id
)

type stageSessionRec struct {
	hash string // IntegrityHash of the link that initialised the session
	link string // LinkID of that link ("" when bound without one)
	seq  uint64
}

type stageSessionTable struct {
	mu     sync.Mutex
	byID   map[string]stageSessionRec
	seq    uint64
	cap    int // over all keys
	perKey int // per integrity hash
}

func newStageSessionTable(capacity int) *stageSessionTable {
	if capacity <= 0 {
		capacity = stageDoorSessionCap
	}
	return &stageSessionTable{byID: map[string]stageSessionRec{}, cap: capacity, perKey: stageDoorSessionsPerKey}
}

// bind records sid against hash with no link id (see bindLink).
func (t *stageSessionTable) bind(sid, hash string) (evicted string) {
	return t.bindLink(sid, hash, "")
}

// bindLink records sid against the integrity hash and link id of the link that
// opened it, and returns the id it evicted ("" when none). At most one session
// is evicted: when hash already holds perKey sessions, that key's own oldest;
// otherwise, when the table is at its cap, the oldest of all. Rebinding a
// known id evicts nothing.
func (t *stageSessionTable) bindLink(sid, hash, link string) (evicted string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, replace := t.byID[sid]; !replace {
		own, ownOldestID, ownOldest := 0, "", uint64(0)
		for id, r := range t.byID {
			if r.hash == hash {
				own++
				if ownOldestID == "" || r.seq < ownOldest {
					ownOldestID, ownOldest = id, r.seq
				}
			}
		}
		switch {
		case t.perKey > 0 && own >= t.perKey:
			evicted = ownOldestID
		case len(t.byID) >= t.cap:
			var oldest uint64
			for id, r := range t.byID {
				if evicted == "" || r.seq < oldest {
					evicted, oldest = id, r.seq
				}
			}
		}
		if evicted != "" {
			delete(t.byID, evicted)
		}
	}
	t.seq++
	t.byID[sid] = stageSessionRec{hash: hash, link: link, seq: t.seq}
	return evicted
}

// check compares sid's record with a presented key's hash only.
func (t *stageSessionTable) check(sid, hash string) stageSessionVerdict {
	return t.checkLink(sid, hash, "", false)
}

// checkLinkID compares sid's record with a presented key's hash and link id.
func (t *stageSessionTable) checkLinkID(sid, hash, link string) stageSessionVerdict {
	return t.checkLink(sid, hash, link, true)
}

func (t *stageSessionTable) checkLink(sid, hash, link string, withLink bool) stageSessionVerdict {
	t.mu.Lock()
	defer t.mu.Unlock()
	r, ok := t.byID[sid]
	switch {
	case !ok:
		return stageSessionUnknown
	case r.hash != hash:
		return stageSessionMismatch
	case withLink && r.link != link:
		return stageSessionStaleLink
	}
	return stageSessionBound
}

// boundTo reports whether sid is recorded for hash.
func (t *stageSessionTable) boundTo(sid, hash string) bool {
	return t.check(sid, hash) == stageSessionBound
}

func (t *stageSessionTable) drop(sid string) {
	t.mu.Lock()
	delete(t.byID, sid)
	t.mu.Unlock()
}

func (t *stageSessionTable) len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.byID)
}

// writeStageUnknownSession is the doors' one answer for a session id that has
// no record: 404, Go's plain-text "session not found". The key door and the
// OAuth door both answer it, so a client cannot tell the two doors' session
// tables apart by it. (The Python Stage's SDK answered a JSON-RPC error body
// instead; the key door's answer predates the OAuth door and is kept.)
func writeStageUnknownSession(w http.ResponseWriter) {
	http.Error(w, "session not found", http.StatusNotFound)
}

// stageSessionBinder watches the response to a request that carried no
// session id (an initialize) and, when the SDK answers 2xx with a new
// Mcp-Session-Id, records it before the first byte reaches the client, so the
// client cannot use the id ahead of its record. It forwards Flush (the SDK
// streams SSE) and exposes the wrapped writer for http.ResponseController.
type stageSessionBinder struct {
	http.ResponseWriter
	bind func(sid string)
	once sync.Once
}

func (b *stageSessionBinder) note(code int) {
	b.once.Do(func() {
		if code/100 != 2 {
			return
		}
		if sid := b.Header().Get(stageMCPSessionHeader); sid != "" {
			b.bind(sid)
		}
	})
}

func (b *stageSessionBinder) WriteHeader(code int) {
	b.note(code)
	b.ResponseWriter.WriteHeader(code)
}

func (b *stageSessionBinder) Write(p []byte) (int, error) {
	b.note(http.StatusOK)
	return b.ResponseWriter.Write(p)
}

func (b *stageSessionBinder) Flush() {
	b.note(http.StatusOK)
	if f, ok := b.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (b *stageSessionBinder) Unwrap() http.ResponseWriter { return b.ResponseWriter }

// stageSession is the live SDK session sid of either stage server, or nil: the
// doors open sessions on both the stage and the stage-app set.
func stageSession(m *MCPServer, sid string) *mcp.ServerSession {
	for _, set := range []MCPToolSet{MCPToolSetStage, MCPToolSetStageApp} {
		for ss := range m.serverForToolSet(set).Sessions() {
			if ss.ID() == sid {
				return ss
			}
		}
	}
	return nil
}

// closeStageSession ends the SDK session sid on whichever stage server has it
// (a no-op when it is already gone).
func closeStageSession(m *MCPServer, sid string) {
	if m == nil || sid == "" {
		return
	}
	if ss := stageSession(m, sid); ss != nil {
		_ = ss.Close()
	}
}

// watchStageSession drops sid's record when the SDK session ends, whatever
// ended it.
func (d *stageNativeDoors) watchStageSession(m *MCPServer, sid string) {
	if ss := stageSession(m, sid); ss != nil {
		go func() {
			_ = ss.Wait()
			d.sessions.drop(sid)
		}()
	}
}
