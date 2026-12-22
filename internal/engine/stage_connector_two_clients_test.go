// stage_connector_two_clients_test.go — one room, end to end, by two
// independent MCP clients and nothing but the Stage connector
// (docs/stage-connector-contract.md is the contract they are written to).
//
// The kernel is a real one (NewServer and Serve on an on-disk workspace, the
// fake ACP agent as its Hermes). Client A comes in by the key door,
// /mcp-connector/<key>/mcp; client B by the OAuth door, /mcp, with a token it
// signed in for. Each keeps only what a client can: its credential, its
// binding, its room_events cursor and what it folded from the events.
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
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/myrgic/cogos/internal/providers/room"
)

const twoClientsKey = "tctctctctctctctctctctctctctctctc"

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
	k.hosts["claude.ai"] = newFakeCIMDHostNamed(t, "claude.ai", stageOAuthClaudeAIClient, doorClaudeCB)
	k.wireHosts(st.cimd)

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
// a room map exists, one screen is paired and one connector key is minted.
func (k *twoClientsKernel) install(root, device string) {
	k.t.Helper()
	if _, err := k.s.stageOwnership.Set(StageWritesSubject, StageOwnerKernel, 0, "test", "set-up"); err != nil {
		k.t.Fatal(err)
	}
	old, _, err := k.s.roomBoard.CreateRoom("aaaa01", "Older room", RoomCaller{Actor: oauthActor})
	if err != nil {
		k.t.Fatal(err)
	}
	if err := k.s.StageRoomMap().WriteWithAccess(testAttemptA, map[string]string{"aaaa01": old}, map[string]StageRoomAccess{"aaaa01": {}}, "test"); err != nil {
		k.t.Fatal(err)
	}
	for _, in := range []ShareLinkImport{
		{Kind: ShareLinkKindDevice, Surface: "stage/device/door1", Actor: oauthActor, Role: "owner", Scope: []string{"stage:device"}, IntegrityHash: device},
		{Kind: ShareLinkKindShare, Surface: "stage/home/claude-web", Actor: "claude-web", Role: "guest", Scope: []string{"stage:home"}, IntegrityHash: sha256Hex(twoClientsKey)},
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
func (c *roomClient) page(limit int, waitS float64) (more bool, err error) {
	out, err := c.call("room_events", map[string]any{"cursor": c.cursor, "limit": limit, "wait_s": waitS})
	if err != nil {
		return false, err
	}
	if out["gaps"] != nil {
		return false, fmt.Errorf("%s: the log has gaps: %v", c.name, out["gaps"])
	}
	stale := false
	for _, e := range out["events"].([]any) {
		short, err := c.view.apply(e.(map[string]any), c.fullText)
		if err != nil {
			return false, fmt.Errorf("%s: %w", c.name, err)
		}
		stale = stale || short
	}
	c.cursor = out["cursor"].(string)
	if stale {
		if err := c.readBoard(); err != nil {
			return false, err
		}
	}
	return out["more"].(bool), nil
}

// fullText reads a line whose text the event cut short.
func (c *roomClient) fullText(id string) (string, error) {
	out, err := c.call("fetch_message", map[string]any{"message_id": id})
	if err != nil {
		return "", err
	}
	return out["text"].(string), nil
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
			cards[id] = card
		}
		more, offset = out["more"].(bool), offset+len(items)
	}
	c.view.Cards = cards
	return nil
}

// follow holds reads open until the view satisfies done.
func (c *roomClient) follow(limit int, done func(*roomView) bool) error {
	for !done(c.view) {
		if _, err := c.page(limit, stageEventsWaitMaxS); err != nil {
			return err
		}
	}
	return nil
}

// catchUp reads until nothing is left, without waiting.
func (c *roomClient) catchUp(t *testing.T, limit int) {
	t.Helper()
	for more := true; more; {
		var err error
		if more, err = c.page(limit, 0); err != nil {
			t.Fatal(err)
		}
	}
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
	for {
		switch out := c.must(t, "await_run", map[string]any{"run_id": run, "timeout_s": 30}); out["state"] {
		case "done":
			return
		case "running":
		default:
			t.Fatalf("%s: run %s = %v", c.name, run, out)
		}
	}
}

// writeBoard is a compare-and-set write: it reads the board's revision once
// and, refused as stale, tries again on the revision the refusal names.
func (c *roomClient) writeBoard(args map[string]any) (id string, retries int, err error) {
	at, err := c.call("read_board", map[string]any{})
	if err != nil {
		return "", 0, err
	}
	args = maps.Clone(args)
	for rev := at["board_rev"]; ; retries++ {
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
}

func newRoomView() *roomView {
	return &roomView{Messages: map[string]map[string]any{}, Cards: map[string]map[string]any{}, Files: map[string]map[string]any{}}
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
		id, text := msg["id"].(string), msg["text"].(string)
		if msg["truncated"] == true {
			if text, err = fullText(id); err != nil {
				return false, err
			}
		}
		v.message(id, text, msg["ts"], msg["rev"], msg["files"])
		return false, nil
	}
	item := e["item"].(map[string]any)
	id, fields := item["id"].(string), item["fields"].(map[string]any)
	if item["op"] == "create" {
		v.Cards[id] = map[string]any{}
	}
	for name, val := range fields {
		v.field(id, name, val)
	}
	return item["op"] == "append" || item["truncated"] == true, nil
}

func (v *roomView) message(id, text string, ts, rev, files any) {
	if _, known := v.Messages[id]; !known {
		v.Order = append(v.Order, id)
	}
	v.Messages[id] = map[string]any{"text": text, "ts": ts, "rev": rev}
	list, _ := files.([]any)
	for _, f := range list {
		f := f.(map[string]any)
		v.Files[f["digest"].(string)] = map[string]any{"name": f["name"], "mime": f["mime"], "size": f["size"]}
	}
}

func (v *roomView) field(id, name string, val any) {
	if val == nil {
		delete(v.Cards[id], name)
	} else {
		v.Cards[id][name] = val
	}
}

func (v *roomView) find(match func(id string, m map[string]any) bool) string {
	for _, id := range v.Order {
		if match(id, v.Messages[id]) {
			return id
		}
	}
	return ""
}

func (v *roomView) hasText(text string) bool {
	return v.find(func(_ string, m map[string]any) bool { return m["text"] == text }) != ""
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
	field := func(card, name string, val any) {
		switch name {
		case "stage_author":
			name = "author"
		case "by": // stored as JSON text
			var by any
			if err := json.Unmarshal([]byte(val.(string)), &by); err != nil {
				t.Fatal(err)
			}
			val = by
		}
		v.field(public[card], name, val)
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
		v.At = append(v.At, roomPosition(e.Log, e.Seq))
		switch room.Kind(e.Kind) {
		case room.KindLine:
			id, ok := body["mid"].(string) // posted by a person or a seat
			if !ok {
				id = body["id"].(string) // written by the agent
			}
			v.message(id, body["text"].(string), body["ts"], body["rev"], body["files"])
		case room.KindItemCreate:
			card := body["id"].(string)
			var ok bool
			if public[card], ok = body["stage_id"].(string); !ok {
				public[card] = card
			}
			v.Cards[public[card]] = map[string]any{}
			for name, val := range body {
				if name != "id" && name != "stage_id" {
					field(card, name, val)
				}
			}
		case room.KindItemSet:
			field(body["item"].(string), body["field"].(string), body["value"])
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
	return v
}

// sameView compares two folded views part by part.
func sameView(t *testing.T, what string, got, want *roomView) {
	t.Helper()
	g, w := reflect.ValueOf(*got), reflect.ValueOf(*want)
	for i := range g.NumField() {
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
	a := &roomClient{name: "client A", path: "/mcp-connector/" + twoClientsKey + "/mcp", ctx: ctx, view: newRoomView()}
	b := &roomClient{name: "client B", path: "/mcp", ctx: ctx, view: newRoomView(),
		bearer: k.signIn(stageOAuthClaudeAIClient, doorClaudeCB, testVerifier).AccessToken}
	a.connect(t, k)
	b.connect(t, k)

	// A creates the room and both attach; the bindings are two seats'.
	roomID := a.must(t, "create_room", map[string]any{"title": "Two clients"})["room_id"].(string)
	for _, c := range []*roomClient{a, b} {
		c.binding = c.must(t, "attach_room", map[string]any{"room": roomID})["binding_id"].(string)
		c.catchUp(t, 50)
	}
	stolen := *b
	stolen.binding = a.binding
	if out, err := stolen.try("stage_sync", map[string]any{}); err != nil || !strings.Contains(fmt.Sprint(out["error"]), "unknown binding") {
		t.Fatalf("A's binding in B's hands = %v, %v", out, err)
	}

	// A posts and the agent answers. B is in a held read from before the post.
	const question = "how many of us are here?"
	answer := func(v *roomView) string {
		return v.find(func(_ string, m map[string]any) bool {
			return m["text"] != question && strings.Contains(m["text"].(string), question)
		})
	}
	held := make(chan error, 1)
	go func() {
		held <- b.follow(50, func(v *roomView) bool { return v.hasText(question) && answer(v) != "" })
	}()
	asked, run, err := a.post(question, "reply")
	if err != nil || run == "" {
		t.Fatalf("post = %q %q %v", asked, run, err)
	}
	a.awaitDone(t, run)
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	a.catchUp(t, 50) // done means that the answer is in the room
	if !a.view.has(asked) || answer(a.view) == "" || answer(a.view) != answer(b.view) {
		t.Fatalf("after done, A has %v, B has %v", a.view.Messages, b.view.Messages)
	}

	// Both write the board from the same revision: one is refused as stale
	// and gets through on the revision the refusal names.
	type wrote struct {
		id  string
		err error
	}
	cards := map[string]string{}
	results := map[*roomClient]chan wrote{a: make(chan wrote, 1), b: make(chan wrote, 1)}
	for c, ch := range results {
		go func() {
			id, _, err := c.writeBoard(map[string]any{"op": "add", "section": "tasks", "text": "card of " + c.name})
			ch <- wrote{id, err}
		}()
	}
	for c, ch := range results {
		w := <-ch
		if w.err != nil {
			t.Fatal(w.err)
		}
		cards[c.name] = w.id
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
		if _, _, err := change.c.writeBoard(change.args); err != nil {
			t.Fatal(err)
		}
	}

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
	if err := b.follow(50, func(v *roomView) bool { return v.Files[digest] != nil }); err != nil {
		t.Fatal(err)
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
	b.awaitDone(t, task["run_id"].(string))
	report := func(v *roomView) bool {
		return v.find(func(_ string, m map[string]any) bool {
			return strings.HasPrefix(m["text"].(string), "Worker report: run "+task["run_id"].(string))
		}) != ""
	}
	a.catchUp(t, 50)
	if !report(a.view) || a.view.Cards[task["card_id"].(string)]["state"] != "done" {
		t.Fatalf("after the run was done, A has lines %v and cards %v", a.view.Messages, a.view.Cards)
	}

	// Both post at once, while both follow in small pages.
	const each = 5
	errs := make(chan error, 4)
	var want []string
	for _, c := range []*roomClient{a, b} {
		for i := range each {
			want = append(want, fmt.Sprintf("%s says %d", c.name, i))
		}
	}
	for n, c := range []*roomClient{a, b} {
		go func() {
			for _, text := range want[n*each : (n+1)*each] {
				if _, _, err := c.post(text, "none"); err != nil {
					errs <- err
					return
				}
			}
			errs <- nil
		}()
		go func() {
			errs <- c.follow(2, func(v *roomView) bool {
				return !slices.ContainsFunc(want, func(text string) bool { return !v.hasText(text) })
			})
		}()
	}
	for range 4 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	for n, c := range []*roomClient{a, b} {
		var own []string
		for _, id := range a.view.Order {
			if text := a.view.Messages[id]["text"].(string); strings.HasPrefix(text, c.name+" says ") {
				own = append(own, text)
			}
		}
		if !slices.Equal(own, want[n*each:(n+1)*each]) {
			t.Errorf("%s's lines stand as %v", c.name, own)
		}
	}

	replay := func(when string) {
		t.Helper()
		ledger := ledgerRoomView(t, root, roomID)
		for c, limit := range map[*roomClient]int{a: 3, b: 200} {
			fresh := *c
			fresh.cursor, fresh.view = "", newRoomView()
			fresh.catchUp(t, limit)
			sameView(t, when+", "+c.name+" replayed against the ledger", fresh.view, ledger)
			sameView(t, when+", "+c.name+" as it followed against its replay", c.view, fresh.view)
		}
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
		missed = append(missed, mid)
		return run
	}
	say("said before the restart", "none")
	for _, args := range []map[string]any{
		{"op": "add", "section": "questions", "text": "who restarts the kernel?"},
		{"op": "remove", "item_id": cards[a.name]},
	} {
		if _, _, err := b.writeBoard(args); err != nil {
			t.Fatal(err)
		}
	}
	say("last words", "none")

	k.stop()
	k = bootTwoClientsKernel(t, root, false)
	for _, c := range []*roomClient{a, b} {
		c.connect(t, k) // the same credential, binding and cursor as before
	}
	b.awaitDone(t, say("are you back?", "reply"))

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
		// By stage_sync's own cursor: the lines among them.
		var got []string
		for _, m := range c.must(t, "stage_sync", map[string]any{"cursor": left[c].sync, "limit": 50})["inbox"].([]any) {
			got = append(got, m.(map[string]any)["id"].(string))
		}
		if want := ledger.Order[slices.Index(ledger.Order, missed[0]):]; !slices.Equal(got, want) {
			t.Errorf("%s: stage_sync from the old cursor = %v, want %v", c.name, got, want)
		}
	}
	replay("after the restart")
}
