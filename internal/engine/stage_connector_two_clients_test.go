// stage_connector_two_clients_test.go — one room, end to end, by two
// independent MCP clients and nothing but the Stage connector
// (docs/stage-connector-contract.md is the contract they are written to).
//
// The kernel is a real one (NewServer and Serve on an on-disk workspace, the
// fake ACP agent as its Hermes). Client A comes in by the key door,
// /mcp-connector/<key>/mcp; client B by the OAuth door, /mcp, with a token it
// signed in for as a registered client of another name, so that every line and
// card shows which of the two it is from. Each keeps only what a client can:
// its credential, its binding, its room_events cursor and what it folded from
// the events.
//
// The source of truth is the `rooms` ledger bucket, read here from its file
// and not through the kernel. Nothing sleeps: a client waits in a held
// room_events read or in await_run.
package engine

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/room"
)

const twoClientsKey = "tctctctctctctctctctctctctctctctc"

// twoClientsMemberKey is the member key of client A's actor on the shared
// room: what puts that room in the home key's scope (stage_key_scope.go).
const twoClientsMemberKey = "tcmtcmtcmtcmtcmtcmtcmtcmtcmtcmtc"

// Who a line is from, as signature shows it. Written out here, not taken from
// the kernel's tables: these are what the contract promises.
const (
	fromA      = "claude-web"
	fromB      = "connector (cog-duet)"
	fromAgent  = "cog"
	fromWorker = "work (cog-duet)" // of a worker that client B started
)

// followWaitS is how long a client waits for the next event before it gives up
// on what it is waiting for. What it waits for takes milliseconds.
const followWaitS = 10.0

// twoClientsRoom is the room that install makes and both clients work in.
const twoClientsRoom = "aaaa01"

// twoClientsKernel is one kernel process's worth of server on a workspace.
type twoClientsKernel struct {
	*oauthDoorEnv
	served chan error
}

// bootTwoClientsKernel starts a kernel on root. Everything it knows it reads
// from root, from the node's key and from its config, as after a restart.
func bootTwoClientsKernel(t *testing.T, root string, first bool) *twoClientsKernel {
	t.Helper()
	resetLedgerCacheForTest() // a new process has no cache
	cfg := oauthDoorConfig(t, root)
	device := sha256Hex(doorDeviceCook)
	s := NewServer(cfg, makeNucleus("Test", "two-clients"), NewProcess(cfg, makeNucleus("Test", "two-clients")))
	s.connectorBindings = openServerConnectorBindings(root, []byte("two-clients-binding-hmac-key-0123456789"))
	s.managedSessions = fakeHermesDriver(t, nil)
	k := &twoClientsKernel{oauthDoorEnv: &oauthDoorEnv{t: t, s: s, hosts: map[string]*fakeCIMDHost{}}, served: make(chan error, 1)}
	if first {
		k.install(root, device)
	}
	screen, ok := s.shareLinks.ResolveHash(device)
	if !ok {
		t.Fatal("the paired screen is not in the share-link store")
	}
	s.cfg.ApprovalRootDevices = []string{screen.LinkID}
	st := s.asState()
	st.pollWait = testPollWaitFast
	st.notify = nil
	k.wireHosts(st.cimd) // none: client B's document is the kernel's own

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { k.served <- s.Serve(ln) }()
	t.Cleanup(k.stop)
	// The listener is bound, so this request waits in its queue until Serve
	// accepts, which it does after the Stage listener is up.
	resp, err := http.Get("http://" + ln.Addr().String() + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if k.addr = s.stageUIListenerAddr("stage-next"); k.addr == "" {
		t.Fatal("the Stage listener did not start")
	}
	return k
}

// install is the owner's one-time set-up: the kernel owns the Stage's writes,
// a room that every seat may see is on the map, one screen is paired and one
// connector key is minted.
func (k *twoClientsKernel) install(root, device string) {
	k.t.Helper()
	if _, err := k.s.stageOwnership.Set(StageWritesSubject, StageOwnerKernel, 0, "test", "set-up"); err != nil {
		k.t.Fatal(err)
	}
	shared, _, err := k.s.roomBoard.CreateRoom(twoClientsRoom, "Shared room", RoomCaller{Actor: oauthActor})
	if err != nil {
		k.t.Fatal(err)
	}
	if err := k.s.StageRoomMap().WriteWithAccess(testAttemptA, map[string]string{twoClientsRoom: shared}, map[string]StageRoomAccess{twoClientsRoom: {}}, "test"); err != nil {
		k.t.Fatal(err)
	}
	for _, in := range []ShareLinkImport{
		{Kind: ShareLinkKindDevice, Surface: "stage/device/door1", Actor: oauthActor, Role: "owner", Scope: []string{"stage:device"}, IntegrityHash: device},
		{Kind: ShareLinkKindShare, Surface: "stage/home/claude-web", Actor: "claude-web", Role: "guest", Scope: []string{"stage:home"}, IntegrityHash: sha256Hex(twoClientsKey)},
		{Kind: ShareLinkKindShare, Surface: "stage/room/" + twoClientsRoom + "/member/claude-web", Actor: "claude-web", Role: "guest",
			Room: twoClientsRoom, Scope: []string{"stage:room:" + twoClientsRoom}, IntegrityHash: sha256Hex(twoClientsMemberKey)},
	} {
		if _, err := k.s.shareLinks.Import(in, ""); err != nil {
			k.t.Fatal(err)
		}
	}
}

// stop ends the kernel (idempotent); it returns once Serve has.
func (k *twoClientsKernel) stop() {
	if k.served == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := k.s.Shutdown(ctx); err != nil {
		k.t.Errorf("shutdown: %v", err)
	}
	if err := <-k.served; !errors.Is(err, http.ErrServerClosed) {
		k.t.Errorf("serve ended with %v", err)
	}
	k.served = nil
}

// roomClient is one client: what it was given (door, credential) and what it
// keeps. Its methods return errors, so they may run off the test goroutine.
type roomClient struct {
	name, path, bearer string
	ctx                context.Context
	sess               *mcp.ClientSession
	binding, cursor    string
	view               *roomView
	seen               *answerFields // what the tools answered with, both clients'
}

// answerFields is the fields each tool has answered with, by path: "more",
// "events.item.op". An element of a list has the path of the list.
type answerFields struct {
	mu   sync.Mutex
	tool map[string]map[string]bool
}

func (f *answerFields) add(tool string, answer map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.tool[tool] == nil {
		f.tool[tool] = map[string]bool{}
	}
	var walk func(prefix string, v any)
	walk = func(prefix string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for name, val := range v {
				f.tool[tool][prefix+name] = true
				walk(prefix+name+".", val)
			}
		case []any:
			for _, e := range v {
				walk(prefix, e)
			}
		}
	}
	walk("", answer)
}

// connect opens a fresh MCP session with the client's own credential.
func (c *roomClient) connect(t *testing.T, k *twoClientsKernel) {
	t.Helper()
	sess, err := mcp.NewClient(&mcp.Implementation{Name: c.name, Version: "1"}, nil).Connect(c.ctx,
		&mcp.StreamableClientTransport{Endpoint: "http://" + k.addr + c.path, HTTPClient: k.client(c.bearer)}, nil)
	if err != nil {
		t.Fatalf("%s: connect: %v", c.name, err)
	}
	c.sess = sess
	t.Cleanup(func() { _ = sess.Close() })
}

// try calls a tool and decodes its one JSON answer, a refusal included.
func (c *roomClient) try(tool string, args map[string]any) (map[string]any, error) {
	args = maps.Clone(args)
	if c.binding != "" {
		args["binding_id"] = c.binding
	}
	res, err := c.sess.CallTool(c.ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return nil, fmt.Errorf("%s: %s: %w", c.name, tool, err)
	}
	var out map[string]any
	if text := probeResultText(res); res.IsError || json.Unmarshal([]byte(text), &out) != nil {
		return nil, fmt.Errorf("%s: %s = %s", c.name, tool, text)
	}
	c.seen.add(tool, out)
	return out, nil
}

// call is try with a refusal as an error.
func (c *roomClient) call(tool string, args map[string]any) (map[string]any, error) {
	out, err := c.try(tool, args)
	if err == nil && out["error"] != nil {
		err = fmt.Errorf("%s: %s refused: %v", c.name, tool, out)
	}
	return out, err
}

func (c *roomClient) must(t *testing.T, tool string, args map[string]any) map[string]any {
	t.Helper()
	out, err := c.call(tool, args)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// page reads one page of events after the cursor into the view.
func (c *roomClient) page(limit int, waitS float64) (events int, more bool, err error) {
	out, err := c.call("room_events", map[string]any{"cursor": c.cursor, "limit": limit, "wait_s": waitS})
	if err != nil {
		return 0, false, err
	}
	if out["gaps"] != nil {
		return 0, false, fmt.Errorf("%s: the log has gaps: %v", c.name, out["gaps"])
	}
	page, stale := out["events"].([]any), false
	for _, e := range page {
		short, err := c.view.apply(e.(map[string]any), c.fullText)
		if err != nil {
			return 0, false, fmt.Errorf("%s: %w", c.name, err)
		}
		stale = stale || short
	}
	c.cursor = out["cursor"].(string)
	if stale {
		if err := c.readBoard(); err != nil {
			return 0, false, err
		}
	}
	return len(page), out["more"].(bool), nil
}

// fullText reads a line whose text the event cut short.
func (c *roomClient) fullText(id string) (string, error) {
	// In parts, as the contract has it: on from next_offset, and again from the
	// start when the line was edited between two of them.
	var text strings.Builder
	var rev any
	for offset := any(0); offset != nil; {
		out, err := c.call("fetch_message", map[string]any{"message_id": id, "offset": offset, "limit": 1000})
		if err != nil {
			return "", err
		}
		if rev != nil && out["rev"] != rev {
			text.Reset()
			rev, offset = nil, 0
			continue
		}
		rev, offset = out["rev"], out["next_offset"]
		text.WriteString(out["text"].(string))
	}
	return text.String(), nil
}

// readBoard replaces the view's cards with the board: what a client does when
// an event is withheld, since it may be about a card the client still shows.
// A page of the board has a card's main fields, a read by id has them all.
func (c *roomClient) readBoard() error {
	cards := map[string]map[string]any{}
	for more, offset := true, 0; more; {
		out, err := c.call("read_board", map[string]any{"offset": offset, "limit": 2})
		if err != nil {
			return err
		}
		items := out["items"].([]any)
		for _, it := range items {
			id := it.(map[string]any)["id"].(string)
			one, err := c.call("read_board", map[string]any{"item_id": id})
			if err != nil {
				return err
			}
			card := one["item"].(map[string]any)
			delete(card, "id")
			for _, name := range []string{"section", "state", "text", "author"} {
				if onPage := it.(map[string]any)[name]; onPage != card[name] {
					return fmt.Errorf("%s: card %s has %s %v on its page of read_board, and %v by id", c.name, id, name, onPage, card[name])
				}
			}
			cards[id] = card
		}
		more, offset = out["more"].(bool), offset+len(items)
	}
	c.view.Cards = cards
	return nil
}

// board is the whole board as the client reads it now, its view left alone.
func (c *roomClient) board(t *testing.T) map[string]map[string]any {
	t.Helper()
	fresh := *c
	fresh.view = newRoomView()
	if err := fresh.readBoard(); err != nil {
		t.Fatal(err)
	}
	return fresh.view.Cards
}

// heldPage is one page read with the longest wait there is. sent is called
// once the request is on the wire.
func (c *roomClient) heldPage(limit int, sent func()) error {
	traced := *c
	traced.ctx = httptrace.WithClientTrace(c.ctx, &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { sent() }})
	_, _, err := traced.page(limit, stageEventsWaitMaxS)
	c.cursor = traced.cursor
	return err
}

// follow holds reads open until the view lacks nothing. Once the room has been
// silent for a whole wait, it gives up and says what is missing.
func (c *roomClient) follow(limit int, lacks func(*roomView) []string) error {
	for {
		missing := lacks(c.view)
		if len(missing) == 0 {
			return nil
		}
		events, _, err := c.page(limit, followWaitS)
		if err != nil {
			return err
		}
		if events == 0 {
			return fmt.Errorf("%s: nothing new for %vs, and it has no %q; it has%s",
				c.name, followWaitS, missing, listed(c.view.transcript()))
		}
	}
}

// catchUp reads until nothing is left, without waiting.
func (c *roomClient) catchUp(t *testing.T, limit int) {
	t.Helper()
	for more := true; more; {
		var err error
		if _, more, err = c.page(limit, 0); err != nil {
			t.Fatal(err)
		}
	}
}

// sync reads the room with stage_sync from cursor to the end, a page of limit
// at a time, into a view of its own: its lines only.
func (c *roomClient) sync(t *testing.T, cursor any, limit int) *roomView {
	t.Helper()
	v := newRoomView()
	for more := true; more; {
		out := c.must(t, "stage_sync", map[string]any{"cursor": cursor, "limit": limit})
		for _, m := range out["inbox"].([]any) {
			if err := v.line(m.(map[string]any), c.fullText); err != nil {
				t.Fatal(err)
			}
		}
		cursor, more = out["cursor"], out["more"].(bool)
	}
	return v
}

// post posts text and returns the message id and the run id ("" for none).
func (c *roomClient) post(text, turn string) (mid, run string, err error) {
	out, err := c.call("post_message", map[string]any{"text": text, "turn": turn})
	if err != nil {
		return "", "", err
	}
	mid, _ = out["message_id"].(string)
	run, _ = out["run_id"].(string)
	return mid, run, nil
}

func (c *roomClient) awaitDone(t *testing.T, run string) {
	t.Helper()
	if out := c.must(t, "await_run", map[string]any{"run_id": run, "timeout_s": 30}); out["state"] != "done" {
		t.Fatalf("%s: run %s = %v; the room has%s", c.name, run, out, listed(c.sync(t, "", 50).transcript()))
	}
}

// writeBoard is a compare-and-set write from the board revision rev: refused
// as stale, it tries again on the revision the refusal names.
func (c *roomClient) writeBoard(rev any, args map[string]any) (id string, retries int, err error) {
	args = maps.Clone(args)
	for ; ; retries++ {
		args["board_rev"] = rev
		out, err := c.try("write_board", args)
		if err != nil {
			return "", retries, err
		}
		if out["error"] == nil {
			return out["item_id"].(string), retries, nil
		}
		if out["retryable"] != true || out["board_rev"] == nil {
			return "", retries, fmt.Errorf("%s: write_board refused: %v", c.name, out)
		}
		rev = out["board_rev"]
	}
}

// roomView is a room folded from events: what a client's screen would show.
type roomView struct {
	Order    []string // message ids, by first appearance
	Messages map[string]map[string]any
	Cards    map[string]map[string]any
	Files    map[string]map[string]any // by digest
	At       []string                  // every position taken, in order

	// shown is what each event about a card showed of it: the names of its
	// fields, and "superseded" if it said so. It is not the room's state: it
	// depends on when the event was read.
	shown map[string][]string
}

func newRoomView() *roomView {
	return &roomView{Messages: map[string]map[string]any{}, Cards: map[string]map[string]any{}, Files: map[string]map[string]any{},
		shown: map[string][]string{}}
}

func roomPosition(log string, seq uint64) string { return fmt.Sprintf("%s/%d", log, seq) }

// apply folds one event of a room_events page. stale means that the board has
// to be read: the event is withheld, or shows less than the card has.
func (v *roomView) apply(e map[string]any, fullText func(id string) (string, error)) (stale bool, err error) {
	at := roomPosition(e["log"].(string), uint64(e["seq"].(float64)))
	if slices.Contains(v.At, at) {
		return false, fmt.Errorf("event %s came twice", at)
	}
	v.At = append(v.At, at)
	if e["withheld"] == true {
		return true, nil
	}
	if msg, ok := e["message"].(map[string]any); ok {
		return false, v.line(msg, fullText)
	}
	item := e["item"].(map[string]any)
	id, fields := item["id"].(string), item["fields"].(map[string]any)
	if item["op"] == "create" {
		v.Cards[id] = map[string]any{}
	}
	for name, val := range fields {
		if err := v.field(id, name, val); err != nil {
			return false, fmt.Errorf("event %s: %w", at, err)
		}
	}
	v.shown[at] = slices.Sorted(maps.Keys(fields))
	if item["superseded"] == true {
		v.shown[at] = append(v.shown[at], "superseded")
	}
	return item["op"] == "append" || item["truncated"] == true, nil
}

// line takes one line as room_events and stage_sync show it.
func (v *roomView) line(msg map[string]any, fullText func(id string) (string, error)) (err error) {
	id, text := msg["id"].(string), msg["text"].(string)
	if msg["truncated"] == true {
		if text, err = fullText(id); err != nil {
			return err
		}
	}
	v.message(id, text, msg["from"], msg["origin"], msg["ts"], msg["rev"], msg["files"])
	return nil
}

func (v *roomView) message(id, text string, from, origin, ts, rev, files any) {
	if _, known := v.Messages[id]; !known {
		v.Order = append(v.Order, id)
	}
	v.Messages[id] = map[string]any{"text": text, "from": from, "origin": origin, "ts": ts, "rev": rev}
	list, _ := files.([]any)
	for _, f := range list {
		f := f.(map[string]any)
		v.Files[f["digest"].(string)] = map[string]any{"name": f["name"], "mime": f["mime"], "size": f["size"]}
	}
}

// transcript is the lines in order, each as "<signature>: <text>".
func (v *roomView) transcript() []string {
	out := make([]string, len(v.Order))
	for i, id := range v.Order {
		out[i] = signature(v.Messages[id]) + ": " + v.Messages[id]["text"].(string)
	}
	return out
}

// listed is lines for a failure message, one to a row and none of them long.
func listed(lines []string) string {
	var b strings.Builder
	for _, line := range lines {
		fmt.Fprintf(&b, "\n  %.150q", line)
	}
	return b.String()
}

// signature is who a line is from, by the contract: `from`, and the seat that
// `origin` names where there is one.
func signature(m map[string]any) string {
	from := fmt.Sprint(m["from"])
	if origin, _ := m["origin"].(map[string]any); origin["actor"] != nil {
		from += fmt.Sprintf(" (%v)", origin["actor"])
	}
	return from
}

// field sets one field of a card; nil clears it.
func (v *roomView) field(id, name string, val any) error {
	card := v.Cards[id]
	if card == nil {
		return fmt.Errorf("field %s of card %q, which the view does not have", name, id)
	}
	if val == nil {
		delete(card, name)
	} else {
		card[name] = val
	}
	return nil
}

// lacksLines is a follow condition: those of want, transcript lines, that the
// view does not have.
func lacksLines(want ...string) func(*roomView) []string {
	return func(v *roomView) (missing []string) {
		have := v.transcript()
		for _, line := range want {
			if !slices.Contains(have, line) {
				missing = append(missing, line)
			}
		}
		return missing
	}
}

// has reports whether every message id is in the view.
func (v *roomView) has(ids ...string) bool {
	return !slices.ContainsFunc(ids, func(id string) bool { return v.Messages[id] == nil })
}

// ledgerRoomView folds roomID from the rooms bucket's file, with none of the
// kernel's own reading or folding: one node wrote it, so the file's order is
// the log's and the last write of a field is its value.
func ledgerRoomView(t *testing.T, root, roomID string) *roomView {
	t.Helper()
	f, err := os.Open(filepath.Join(root, ".cog", "ledger", RoomsLedgerBucket, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	v, kernelRoom := newRoomView(), ""
	public := map[string]string{} // a card's id in the log: its id on the board
	type write struct{ at, card, name string }
	var writes []write // of a card's fields, in order
	field := func(at, card, name string, val any) {
		switch name {
		case "stage_author":
			name = "author"
		case "by", "origin", "stamp": // stored as JSON text
			var obj map[string]any
			if err := json.Unmarshal([]byte(val.(string)), &obj); err != nil {
				t.Fatal(err)
			}
			val = obj
		}
		if err := v.field(public[card], name, val); err != nil {
			t.Fatalf("the ledger sets a %v", err)
		}
		writes = append(writes, write{at, public[card], name})
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, ledgerLineMaxBytes)
	for sc.Scan() {
		var env struct {
			Payload struct {
				Data struct {
					Room, Alias string
					Entry       struct {
						Log, Kind string
						Seq       uint64
						Body      map[string]any
					}
				}
			} `json:"hashed_payload"`
		}
		if err := json.Unmarshal(sc.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		d := env.Payload.Data
		if d.Alias == roomID {
			kernelRoom = d.Room
		}
		if kernelRoom == "" || d.Room != kernelRoom {
			continue
		}
		e, body := d.Entry, d.Entry.Body
		at := roomPosition(e.Log, e.Seq)
		v.At = append(v.At, at)
		switch room.Kind(e.Kind) {
		case room.KindLine:
			id, ok := body["mid"].(string) // posted by a person or a seat
			if !ok {
				id = body["id"].(string) // written by the agent
			}
			from := body["kind"] // the agent's and the worker's lines have one
			if from == nil {
				from = body["by"]
			}
			var origin any // as the tools show it: without the client's id
			if o, ok := body["origin"].(map[string]any); ok {
				o = maps.Clone(o)
				delete(o, "client_id")
				if stamp, _ := body["stamp"].(map[string]any); stamp["callsign"] != nil {
					o["callsign"] = stamp["callsign"]
				}
				origin = o
			}
			v.message(id, body["text"].(string), from, origin, body["ts"], body["rev"], body["files"])
		case room.KindItemCreate:
			card := body["id"].(string)
			var ok bool
			if public[card], ok = body["stage_id"].(string); !ok {
				public[card] = card
			}
			v.Cards[public[card]] = map[string]any{}
			for name, val := range body {
				if name != "id" && name != "stage_id" {
					field(at, card, name, val)
				}
			}
		case room.KindItemSet:
			field(at, body["item"].(string), body["field"].(string), body["value"])
		case room.KindItemArchive:
			delete(v.Cards, public[body["item"].(string)])
		case room.KindGenesis:
		default:
			t.Fatalf("the ledger holds a %s entry this test does not fold", e.Kind)
		}
	}
	if err := sc.Err(); err != nil || kernelRoom == "" {
		t.Fatalf("room %s in the rooms ledger: found=%v err=%v", roomID, kernelRoom != "", err)
	}
	// What a replay from "" shows of the cards still on the board: each value
	// where it was last written, and a flag where one was replaced later.
	last, replaced := map[[2]string]string{}, map[string]bool{}
	for _, w := range writes {
		last[[2]string{w.card, w.name}] = w.at
	}
	for _, w := range writes {
		if v.Cards[w.card] == nil {
			continue
		}
		if last[[2]string{w.card, w.name}] == w.at {
			v.shown[w.at] = append(v.shown[w.at], w.name)
		} else {
			replaced[w.at] = true
		}
	}
	for _, names := range v.shown {
		slices.Sort(names)
	}
	for at := range replaced {
		v.shown[at] = append(v.shown[at], "superseded")
	}
	return v
}

// sameView compares two folded views part by part.
func sameView(t *testing.T, what string, got, want *roomView) {
	t.Helper()
	g, w := reflect.ValueOf(*got), reflect.ValueOf(*want)
	for i := range g.NumField() {
		if !g.Type().Field(i).IsExported() {
			continue
		}
		a, _ := json.Marshal(g.Field(i).Interface())
		b, _ := json.Marshal(w.Field(i).Interface())
		if string(a) != string(b) {
			t.Errorf("%s: %s differ:\n got %s\nwant %s", what, g.Type().Field(i).Name, a, b)
		}
	}
}

func TestStageConnector_TwoClientsOneRoom(t *testing.T) {
	t.Cleanup(resetLedgerCacheForTest)
	certDir := newRoomStoreFixture(t).certDir
	prev := nodeIDCertDir
	nodeIDCertDir = func() string { return certDir }
	t.Cleanup(func() { nodeIDCertDir = prev })
	root := makeWorkspace(t)
	k := bootTwoClientsKernel(t, root, true)

	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	seen := &answerFields{tool: map[string]map[string]bool{}}
	a := &roomClient{name: "client A", path: "/mcp-connector/" + twoClientsKey + "/mcp", ctx: ctx, view: newRoomView(), seen: seen}
	b := &roomClient{name: "client B", path: "/mcp", ctx: ctx, view: newRoomView(), seen: seen,
		bearer: k.signIn(stageOAuthDuetClient, doorClaudeCB, testVerifier).AccessToken}
	a.connect(t, k)
	b.connect(t, k)

	// A room that B creates is B's alone: A, on its share key, neither sees
	// it nor gets in, and may not create one (stage_key_scope.go).
	const roomID = twoClientsRoom
	if out, err := a.try("create_room", map[string]any{"title": "A's own room"}); err == nil || !strings.Contains(err.Error(), "not available on a share-key connector") {
		t.Fatalf("A created a room on its share key: %v, %v", out, err)
	}
	private := b.must(t, "create_room", map[string]any{"title": "B's own room"})["room_id"].(string)
	for c, want := range map[*roomClient][]string{a: {roomID}, b: {roomID, private}} {
		var got []string
		for _, r := range c.must(t, "list_rooms", map[string]any{})["rooms"].([]any) {
			got = append(got, r.(map[string]any)["id"].(string))
		}
		if slices.Sort(got); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
			t.Fatalf("%s sees the rooms %v, want %v", c.name, got, want)
		}
	}
	if out, err := a.try("attach_room", map[string]any{"room": private}); err != nil || out["error"] == nil || out["binding_id"] != nil {
		t.Fatalf("A attached to B's private room: %v, %v", out, err)
	}

	// Both attach to the shared room; the bindings are two seats'.
	// The node calls B's session by a name; A's door is a key, which has none.
	writeCallsigns(t, root, callsignBlock("Laptop", "cog-duet", "laptop"))
	for _, c := range []*roomClient{a, b} {
		c.binding = c.must(t, "attach_room", map[string]any{"room": roomID, "session": "laptop"})["binding_id"].(string)
		c.catchUp(t, 50)
	}
	var attached []string
	for _, s := range b.must(t, "read_presence", map[string]any{})["attached"].([]any) {
		attached = append(attached, s.(map[string]any)["seat"].(string))
	}
	if !slices.Equal(attached, []string{"claude-web", "cog-duet"}) {
		t.Errorf("the attached seats are %v", attached)
	}
	stolen := *b
	stolen.binding = a.binding
	if out, err := stolen.try("stage_sync", map[string]any{}); err != nil || !strings.Contains(fmt.Sprint(out["error"]), "unknown binding") {
		t.Fatalf("A's binding in B's hands = %v, %v", out, err)
	}

	// said is every line the room should hold, in order and each once, as
	// transcript shows it. says requires that of any view of the room. An answer
	// is the agent's echo of a prompt that is not this test's to spell out: it
	// stands as the question it holds.
	var said []string
	answerTo := func(question string) string { return fromAgent + ": an answer to: " + question }
	answers := func(line, question string) bool {
		return strings.HasPrefix(line, fromAgent+": ") && strings.Contains(line, question)
	}
	says := func(who string, v *roomView, want []string) {
		t.Helper()
		got := v.transcript()
		for i, line := range got {
			if i >= len(want) {
				break
			}
			if question, ok := strings.CutPrefix(want[i], answerTo("")); ok && answers(line, question) {
				got[i] = want[i]
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s has the lines%s\nwant%s", who, listed(got), listed(want))
		}
	}

	// A's share key may not start a turn: a reply is refused, and nothing is
	// written.
	if out, err := a.try("post_message", map[string]any{"text": "wake up", "turn": "reply"}); err != nil || !strings.Contains(fmt.Sprint(out["error"]), "share-key connector") {
		t.Fatalf("A's reply turn on its share key = %v, %v", out, err)
	}

	// B posts and the agent answers. A is in a held read from before the
	// post, and it is the post that ends it, not the end of the hold.
	const question = "how many of us are here?"
	const hold = time.Duration(stageEventsWaitMaxS * float64(time.Second))
	holding, held := make(chan struct{}), make(chan error, 1)
	var woken time.Time
	go func() {
		err := a.heldPage(50, sync.OnceFunc(func() { close(holding) }))
		if woken = time.Now(); err == nil {
			err = a.follow(50, func(v *roomView) []string {
				missing := lacksLines(fromB + ": " + question)(v)
				if !slices.ContainsFunc(v.transcript(), func(line string) bool { return answers(line, question) }) {
					missing = append(missing, answerTo(question))
				}
				return missing
			})
		}
		held <- err
	}()
	select {
	case <-holding:
	case err := <-held:
		t.Fatalf("A's read ended before anything was posted: %v", err)
	}
	posting := time.Now()
	asked, run, err := b.post(question, "reply")
	if err != nil || run == "" {
		t.Fatalf("post = %q %q %v", asked, run, err)
	}
	b.awaitDone(t, run)
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	if took := woken.Sub(posting); took > hold/2 {
		t.Fatalf("A's held read ended %v after the post, so the post did not wake it (it holds for %v)", took, hold)
	}
	said = append(said, fromB+": "+question, answerTo(question))
	for _, c := range []*roomClient{a, b} {
		c.catchUp(t, 50) // done means that the answer is in the room
		says(c.name, c.view, said)
		if !c.view.has(asked) {
			t.Errorf("%s has no line %s, which is B's post", c.name, asked)
		}
	}
	if t.Failed() {
		t.FailNow()
	}

	// Both write the board from the same revision: one is refused as stale
	// and gets through on the revision the refusal names.
	type wrote struct {
		id      string
		retries int
		err     error
	}
	boardRev := func(c *roomClient) any {
		t.Helper()
		return c.must(t, "read_board", map[string]any{})["board_rev"]
	}
	cards, firstRev, refused := map[string]string{}, boardRev(a), 0
	results := map[*roomClient]chan wrote{a: make(chan wrote, 1), b: make(chan wrote, 1)}
	for c, ch := range results {
		go func() {
			id, retries, err := c.writeBoard(firstRev, map[string]any{"op": "add", "section": "tasks", "text": "card of " + c.name})
			ch <- wrote{id, retries, err}
		}()
	}
	for c, ch := range results {
		w := <-ch
		if w.err != nil {
			t.Fatal(w.err)
		}
		cards[c.name] = w.id
		refused += w.retries
	}
	if refused != 1 {
		t.Errorf("two writes from one board_rev had %d refusals, want 1", refused)
	}
	// boardShows requires each card, by whoever added it, to have these values
	// (nil: to be gone) in what each client followed, in what it reads with
	// read_board, by page and by id, and in the ledger.
	boardShows := func(when string, want map[string]map[string]any) {
		t.Helper()
		places := map[string]map[string]map[string]any{"the ledger": ledgerRoomView(t, root, roomID).Cards}
		for _, c := range []*roomClient{a, b} {
			places[c.name+"'s view"], places[c.name+"'s read_board"] = c.view.Cards, c.board(t)
		}
		for owner, fields := range want {
			id := cards[owner]
			for place, shown := range places {
				if card, ok := shown[id]; ok != (fields != nil) {
					t.Errorf("%s: %s has the card of %s: %v, want %v", when, place, owner, ok, fields != nil)
				} else {
					for name, val := range fields {
						if !reflect.DeepEqual(card[name], val) {
							t.Errorf("%s: in %s the card of %s has %s %v, want %v", when, place, owner, name, card[name], val)
						}
					}
				}
			}
			if out, err := b.try("read_board", map[string]any{"item_id": id}); err != nil || (out["error"] == nil) != (fields != nil) {
				t.Errorf("%s: read_board of the card of %s = %v, %v", when, owner, out, err)
			}
		}
	}
	// Each changes the other's card.
	for _, change := range []struct {
		c    *roomClient
		args map[string]any
	}{
		{a, map[string]any{"op": "set", "item_id": cards[b.name], "state": "running"}},
		{b, map[string]any{"op": "set", "item_id": cards[a.name], "text": "reworded by client B"}},
		{b, map[string]any{"op": "done", "item_id": cards[b.name]}},
	} {
		if _, retries, err := change.c.writeBoard(boardRev(change.c), change.args); err != nil || retries != 0 {
			t.Fatalf("write_board %v: %d refusals, %v", change.args, retries, err)
		}
	}
	for _, c := range []*roomClient{a, b} {
		c.catchUp(t, 50)
	}
	// A card keeps the name of whoever added it, whoever changes it. For B's
	// that is its door, and the seat is in the card's origin.
	byA, byB := map[string]any{"role": "claude-web", "session": "laptop"}, map[string]any{"role": "connector", "session": "laptop"}
	// A's names the share-link door, the link's actor and the link's own id.
	linkA, ok := k.s.shareLinks.Resolve(twoClientsKey)
	if !ok {
		t.Fatal("client A's key is not in the share-link store")
	}
	originA := map[string]any{"kind": "share-link", "label": "claude-web", "link": linkA.LinkID}
	originB := map[string]any{"kind": "oauth-client", "client_id": stageOAuthDuetClient, "label": doorHost, "actor": "cog-duet", "principal": oauthActor}
	// The cards were added while B's session was called Laptop.
	stampA := map[string]any{"door": "share-link", "actor": "claude-web", "link": linkA.LinkID, "session": "laptop"}
	signInB, ok := k.s.oauth.Resolve(b.bearer)
	if !ok {
		t.Fatal("client B's token is not in the sign-in store")
	}
	stampB := map[string]any{"door": "oauth", "principal": oauthActor, "seat": "cog-duet", "sign_in": stageSignIn(signInB.Grant.GrantID), "session": "laptop", "callsign": "Laptop",
		"callsign_from": map[string]any{"list": stageCallsignsPath, "sha256": sha256Hex(callsignBlock("Laptop", "cog-duet", "laptop"))}}
	edited := map[string]map[string]any{
		a.name: {"section": "tasks", "text": "reworded by client B", "state": "queued", "author": "claude-web", "by": byA, "origin": originA, "stamp": stampA},
		b.name: {"section": "tasks", "text": "card of client B", "state": "done", "author": "connector", "by": byB, "origin": originB, "stamp": stampB},
	}
	boardShows("after the edits", edited)

	// A write decided on a board that has moved on writes nothing, and says
	// where the board is now.
	now := boardRev(a)
	out, err := a.try("write_board", map[string]any{"op": "set", "item_id": cards[a.name], "text": "decided on an old board", "board_rev": firstRev})
	if err != nil || out["error"] == nil || out["retryable"] != true || out["board_rev"] != now || now == firstRev {
		t.Errorf("a write on board_rev %v with the board at %v = %v, %v", firstRev, now, out, err)
	}
	if rev := boardRev(b); rev != now {
		t.Errorf("the refused write moved the board from %v to %v", now, rev)
	}
	boardShows("after the refused write", edited)

	// A file goes by digest: A uploads, B hears of it, lists it and fetches it.
	content := make([]byte, 70_000)
	for i := range content {
		content[i] = byte(i * i >> 3)
	}
	sum := sha256.Sum256(content)
	up := a.must(t, "upload_file", map[string]any{"name": "shared.bin", "content": base64.StdEncoding.EncodeToString(content), "encoding": "base64"})
	digest := up["digest"].(string)
	if !strings.HasSuffix(digest, hex.EncodeToString(sum[:])) {
		t.Fatalf("upload digest = %s", digest)
	}
	said = append(said, fromA+": uploaded shared.bin")
	if err := b.follow(50, lacksLines(said[len(said)-1])); err != nil {
		t.Fatal(err)
	}
	if f := b.view.Files[digest]; f["name"] != "shared.bin" || f["size"] != float64(len(content)) {
		t.Fatalf("B was told of the file as %v", b.view.Files)
	}
	if out := b.must(t, "list_files", map[string]any{}); len(out["files"].([]any)) != 1 || out["files"].([]any)[0].(map[string]any)["digest"] != digest {
		t.Errorf("B lists the files %v, want one, %s", out["files"], digest)
	}
	var fetched []byte
	for more := true; more; {
		part := b.must(t, "fetch_attachment", map[string]any{"digest": digest, "offset": len(fetched)})
		raw, err := base64.StdEncoding.DecodeString(part["content"].(string))
		if err != nil || part["encoding"] != "base64" {
			t.Fatalf("fetched part: encoding %v, %v", part["encoding"], err)
		}
		fetched, more = append(fetched, raw...), part["more"].(bool)
	}
	if sha256.Sum256(fetched) != sum {
		t.Fatalf("B fetched %d bytes that are not A's file", len(fetched))
	}

	// B delegates; the report reaches A as a line, and the card is closed.
	task := b.must(t, "delegate_task", map[string]any{"task": "count the lines", "title": "count lines"})
	taskRun := task["run_id"].(string)
	b.awaitDone(t, taskRun)
	cards["the worker"] = task["card_id"].(string)
	edited["the worker"] = map[string]any{"section": "tasks", "text": "count lines", "state": "done", "author": "connector", "by": byB, "origin": originB, "stamp": stampB}
	b.catchUp(t, 50)
	a.catchUp(t, 50)
	lines := a.view.transcript()
	report := lines[len(lines)-1]
	if !strings.HasPrefix(report, fromWorker+": Worker report: run "+taskRun+" (count lines) done.\n") || !strings.Contains(report, "count the lines") {
		t.Fatalf("after the run was done, A's last line is %q", report)
	}
	said = append(said, report)
	boardShows("after the worker's run", edited)
	for c, mine := range map[*roomClient]bool{a: false, b: true} {
		runs := c.must(t, "list_runs", map[string]any{})["runs"].([]any)
		if len(runs) != 1 || runs[0].(map[string]any)["run_id"] != taskRun || runs[0].(map[string]any)["mine"] != mine {
			t.Errorf("%s lists the runs %v, want %s with mine %v", c.name, runs, taskRun, mine)
		}
	}
	if brief := a.must(t, "read_work_brief", map[string]any{"run_id": taskRun}); !strings.HasPrefix(brief["content"].(string), "count the lines\n") || brief["report_at"] == nil {
		t.Errorf("A reads the run's brief as %v", brief)
	}
	if out, err := a.try("stop_work", map[string]any{"run_id": taskRun}); err == nil || !strings.Contains(err.Error(), "not available on a share-key connector") {
		t.Errorf("A stopped B's run: %v, %v", out, err)
	}
	if out, err := a.try("delegate_task", map[string]any{"task": "count the lines again"}); err == nil || !strings.Contains(err.Error(), "not available on a share-key connector") {
		t.Errorf("A started a worker on its share key: %v, %v", out, err)
	}

	// Both post at once, while both follow in small pages.
	const each = 5
	errs := make(chan error, 4)
	var atOnce []string
	for c, from := range map[*roomClient]string{a: fromA, b: fromB} {
		var texts []string
		for i := range each {
			texts = append(texts, fmt.Sprintf("%s says %d", c.name, i))
			atOnce = append(atOnce, from+": "+texts[i])
		}
		go func() {
			for _, text := range texts {
				if _, _, err := c.post(text, "none"); err != nil {
					errs <- err
					return
				}
			}
			errs <- nil
		}()
	}
	for _, c := range []*roomClient{a, b} {
		go func() { errs <- c.follow(2, lacksLines(atOnce...)) }()
	}
	for range 4 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	// The two seats' lines may be mixed, but each seat's stand in its order.
	mixed := a.view.transcript()[len(said):]
	var bySeat []string
	for _, from := range []string{fromA, fromB} {
		for _, line := range mixed {
			if strings.HasPrefix(line, from+": ") {
				bySeat = append(bySeat, line)
			}
		}
	}
	slices.Sort(atOnce) // A's before B's, each in the order it was posted
	if len(mixed) != len(atOnce) || !slices.Equal(bySeat, atOnce) {
		t.Fatalf("the lines posted at once stand as%s", listed(mixed))
	}
	said = append(said, mixed...)

	replay := func(when string) {
		t.Helper()
		ledger := ledgerRoomView(t, root, roomID)
		for c, limit := range map[*roomClient]int{a: 3, b: 200} {
			fresh := *c
			fresh.cursor, fresh.view = "", newRoomView()
			fresh.catchUp(t, limit)
			sameView(t, when+", "+c.name+" replayed against the ledger", fresh.view, ledger)
			sameView(t, when+", "+c.name+" as it followed against its replay", c.view, fresh.view)
			if !reflect.DeepEqual(fresh.view.shown, ledger.shown) {
				t.Errorf("%s, %s was shown, of the cards:\n got %v\nwant %v", when, c.name, fresh.view.shown, ledger.shown)
			}
			synced := c.sync(t, "", 50)
			if !slices.Equal(synced.Order, ledger.Order) || !reflect.DeepEqual(synced.Messages, ledger.Messages) {
				t.Errorf("%s, %s: a first stage_sync gave the lines\n got %v %v\nwant %v %v", when, c.name, synced.Order, synced.Messages, ledger.Order, ledger.Messages)
			}
			says(when+", "+c.name, c.view, said)
			says(when+", "+c.name+", by stage_sync,", synced, said)
		}
		says(when+", the ledger", ledger, said)
	}
	for _, c := range []*roomClient{a, b} {
		c.catchUp(t, 50)
	}
	replay("before the restart")

	// Both stop reading. The room goes on: B adds two lines and a card and
	// takes one off the board, the kernel restarts, and B asks the agent.
	type place struct {
		at     []string
		cursor string
		sync   any
	}
	left := map[*roomClient]place{}
	for _, c := range []*roomClient{a, b} {
		left[c] = place{slices.Clone(c.view.At), c.cursor, c.must(t, "stage_sync", map[string]any{})["cursor"]}
	}
	var missed []string
	say := func(text, turn string) (run string) {
		t.Helper()
		mid, run, err := b.post(text, turn)
		if err != nil {
			t.Fatal(err)
		}
		missed, said = append(missed, mid), append(said, fromB+": "+text)
		return run
	}
	say("said before the restart", "none")
	for _, args := range []map[string]any{
		{"op": "add", "section": "questions", "text": "who restarts the kernel?"},
		{"op": "remove", "item_id": cards[a.name]},
	} {
		if _, _, err := b.writeBoard(boardRev(b), args); err != nil {
			t.Fatal(err)
		}
	}
	// A long line: the tools cut it, and a client reads the rest.
	say("last words"+strings.Repeat(", and more", stageInboxTextCap/10), "none")

	for _, c := range []*roomClient{a, b} {
		if err := c.sess.Close(); err != nil {
			t.Fatalf("%s: close: %v", c.name, err)
		}
	}
	k.stop()
	writeCallsigns(t, root, callsignBlock("Workbench", "cog-duet", "laptop")) // from B's next line on
	k = bootTwoClientsKernel(t, root, false)
	for _, c := range []*roomClient{a, b} {
		c.connect(t, k) // the same credential, binding and cursor as before
	}
	b.awaitDone(t, say("are you back?", "reply"))
	said = append(said, answerTo("are you back?"))

	ledger := ledgerRoomView(t, root, roomID)
	for c, limit := range map[*roomClient]int{a: 2, b: 50} {
		if !slices.Equal(c.view.At, left[c].at) || c.cursor != left[c].cursor {
			t.Fatalf("%s read on while it was away", c.name)
		}
		// By room_events: every entry since the cursor, once (apply refuses a
		// repeat), in the log's order.
		c.catchUp(t, limit)
		if want := append(slices.Clone(left[c].at), ledger.At[len(left[c].at):]...); !slices.Equal(c.view.At, want) {
			t.Errorf("%s resumed to %v, want %v", c.name, c.view.At, want)
		}
		if !c.view.has(missed...) {
			t.Errorf("%s has not all of %v", c.name, missed)
		}
		// By stage_sync's own cursor: the lines among them, oldest first, a
		// page at a time while there are more.
		got := c.sync(t, left[c].sync, 2).Order
		if want := ledger.Order[slices.Index(ledger.Order, missed[0]):]; !slices.Equal(got, want) {
			t.Errorf("%s: stage_sync from the old cursor = %v, want %v", c.name, got, want)
		}
	}
	edited[a.name] = nil
	boardShows("after the restart", edited)
	replay("after the restart")

	// B's lines have the callsign of the time each was written, in A's view as
	// in the log, and A's have none.
	names := map[string][]any{}
	for _, id := range ledger.Order {
		line := a.view.Messages[id]
		o, _ := line["origin"].(map[string]any)
		if who, _ := line["from"].(string); (who == "connector" || who == "claude-web") && !slices.Contains(names[who], o["callsign"]) {
			names[who] = append(names[who], o["callsign"])
		}
	}
	if want := map[string][]any{"connector": {"Laptop", "Workbench"}, "claude-web": {nil}}; !reflect.DeepEqual(names, want) {
		t.Errorf("the callsigns on the lines are %v, want %v", names, want)
	}

	// Every field that the contract has a client loop on was in an answer.
	b.must(t, "stage_sync", map[string]any{"kinds": "final"}) // no other call here has asked for `filtered`
	for tool, fields := range contractLoopFields {
		for _, f := range fields {
			if !seen.tool[tool][f] {
				t.Errorf("no answer of %s in this run had `%s`; it had %v", tool, f, slices.Sorted(maps.Keys(seen.tool[tool])))
			}
		}
	}
}
