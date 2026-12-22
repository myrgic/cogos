# Stage connector contract

What a client can rely on when it takes part in a Stage room through the kernel's MCP connector, whatever interface it has of its own. It describes the code as it is (`internal/engine/mcp_stage_*.go`, `stage_empty_backend.go`). Two tests hold it: `stage_connector_two_clients_test.go` runs one room with two clients written to it, and `stage_connector_contract_doc_test.go` checks its tool and field names.

## The whole loop

1. Open an MCP session with your credential.
2. `attach_room` once. Keep the `binding_id`.
3. `room_events` from `""` to replay the room, then with the last `cursor` and a `wait_s` to follow it. Fold by `(log, seq)`.
4. Act: `post_message`, `write_board`, `upload_file`, `delegate_task`. See the result in `room_events`, like everyone else.
5. On `unknown binding`, attach again. On a lost MCP session, initialize again. Your cursor survives both.

Keep three things on disk: the credential, the binding and the cursor. All state is in the kernel; you can throw the rest away and replay.

## Tools

| Tool | Does | Needs a binding | Slides it |
|---|---|---|---|
| `list_rooms` | rooms you may attach | no | |
| `create_room` | make a private room | no | |
| `attach_room` | get a binding to one room | no | starts it |
| `read_presence` | who is in the room | yes | no |
| `post_message` | say a line, wake the agent | yes | yes |
| `await_run` | wait for a turn or a worker run | yes | yes |
| `stage_sync` | newest lines, board changes, activity | yes | yes |
| `room_events` | exact replay and follow | yes | no |
| `fetch_message` | one line in full | yes | no |
| `read_board` | cards, by page or by id | yes | no |
| `write_board` | change one card | yes | yes |
| `upload_file` | add a file | yes | yes |
| `fetch_attachment` | read a file by digest | yes | no |
| `list_files` | the room's files | yes | no |
| `delegate_task` | start a worker run | yes | yes |
| `list_runs` | the room's worker runs | yes | no |
| `read_work_brief` | a run's brief and report | yes | no |
| `stop_work` | stop a run you started | yes | yes |
| `memory_search` | search the node's memory | no | |
| `research_search` | search research notes and documents | no | |
| `read_cogdoc` | read one document | no | |
| `list_pending` | approvals that wait (read only) | no | |
| `review_sign_ins` | show the person a form for pending sign-ins | no | |
| `revoke_keys` | revoke connector keys (owner's seats only) | no | |
| `irc_sync`, `irc_send` | the IRC bridge (configured seats only) | no | |

**Result shape.** A tool returns one text block that holds a JSON string, and the same string under `structuredContent.result`. Parse that string (the two searches can answer with plain text, see [Documents](#documents)). A refusal is an ordinary result (see [Refusals](#refusals)), not an MCP error.

**Arguments.** Integers and booleans may come as strings. A `limit` of 0 means the default (1 in the two searches), and one over the cap is cut to it. An unknown argument is ignored, so a misspelt one does nothing and says nothing.

## Joining

### Doors

| Door | Credential | Seat |
|---|---|---|
| `/mcp-connector/<key>/mcp` | the key in the path | `link:<id>` |
| `/mcp` | OAuth bearer token | `client:<client_id>` or `oauth:claude-web` |

A bad key is 403. On `/mcp`, 401 and 403 carry a `WWW-Authenticate` challenge, and 503 with `Retry-After` means the sign-in store is not up yet. An access token lives 1 hour, a refresh token 30 days.

An MCP session belongs to the credential that opened it; another credential cannot use it. It ends after 30 idle minutes (the default) and does not survive a kernel restart: the kernel answers 404 for one it does not know. Initialize again and carry on with the same binding and cursor.

### Which rooms

You see every room that is neither archived nor private, and the private rooms made under your own **creator mark**. The mark is `claude-web` for every key link and for claude.ai's OAuth client, and the client id for any other OAuth client.

A guest seat sees no room at all yet, so it can attach nothing.

`list_rooms` returns `{count, total, truncated, offset, more, rooms}`, newest activity first, at most 50 a page. Add what you got to `offset` while `more` is true. Activity reorders the list, so start again from 0 if `total` changes, and drop repeats by id.

`create_room(title, request_id)` makes a room that is private to your mark, and does not attach it. The title is 1 to 120 characters. The same `request_id` (at most 200 characters) returns the same room with `created: false`; with another title it is refused. Always send one.

### attach_room

Pass `room` (an id), or `title` (exact but for case, and unique), or neither when you can see exactly one room. It returns `{binding_id, room_id, room_title, summary}`. A miss or an ambiguous title returns `error` with `rooms` to choose from.

Two optional arguments: `session`, a label of your own that is recorded on what this binding writes, for a client that runs several chats behind one credential; and `brief`, a first line that is posted with a turn. A `brief` that fails is told only in `summary`; the binding is still good.

A binding

- is held for one seat: in another seat's hands it is an unknown binding;
- expires after 24 hours without a call that slides it (see the table), and is good across kernel restarts. A client that only reads `room_events` has to call something that slides it, for example `stage_sync`, at least once a day, or attach again;
- counts toward 500 live ones per seat. Reuse yours instead of attaching on every start.

`unknown binding '<id>'; call attach_room first` covers missing, expired and somebody else's, without saying which. Attach again and keep your cursor. A client that retries a bad binding in a loop is slowed: after 20 such refusals in a minute each further one takes 2 seconds.

## Who is here

`read_presence` returns `{room_id, members, attached}`: `members` are the room's `{id, type, role}`, `attached` the seats that hold a live binding, `{seat, last_active_ts}`. Seats appear once per name, so all key links and claude.ai are one `claude-web`. A seat in the list has a binding; it may not be running, let alone watching. A person at the Stage page is not listed for that, so an empty list does not prove that nobody is there.

## Sending and waiting

`post_message(binding_id, text, relay, turn, to)` returns `{message_id, run_id, summary}`.

| `turn` | Effect |
|---|---|
| `"reply"` (default) | the line is written and the room's agent takes a turn; `run_id` names it |
| `"none"` | the line is written; `run_id` is null |

- `to` names up to 8 seats to wake; the answer then has `wakes`, a state per seat.
- `relay` says that the text is the person's own words. It is honoured only for a `claude-web` seat.
- Text shaped like an answer to an approval is refused.
- **There is no idempotency key.** If the answer was lost, read `room_events` from your cursor before you send again.
- `the line was recorded as <id>, but its turn was not queued` means just that. Do not post it again.

Which writes can be repeated safely:

| Tool | Repeating the call |
|---|---|
| `create_room`, `delegate_task` | safe with the same `request_id` |
| `upload_file` | safe: the same content and name is one file and one line |
| `write_board` | safe: an old `board_rev` is refused |
| `post_message` | posts twice |

`await_run(binding_id, run_id, timeout_s)` holds for up to 55 seconds (default 30) and returns `{run_id, state, cursor}`. `state` is `running` when time is up: call again.

| Run | `done` | `failed` | After a restart |
|---|---|---|---|
| a turn, from `post_message` | the kernel has no turn left for that line. The turn may have ended in an error line | never | `unknown run` |
| a worker, from `delegate_task` | it ended well and its result line is in the room | it ended any other way | still known |

A finished turn is forgotten after an hour. **Do not pass on `await_run`'s `cursor`**: it is a bare revision, which `stage_sync` does not recognise and takes for a first sync. Read on from the cursor you already had.

## Reading

| | `room_events` | `stage_sync` |
|---|---|---|
| For | a client that keeps a copy of the room | a client that wants to know what is new |
| Cursor | a position in every log of the room | one line revision, `r<N>` |
| Guarantee | every event after the cursor, once | the newest `limit` lines after it, with `older` when some were left out |
| Holds for news | yes, `wait_s` | no |
| Board | as events | the board itself, when it changed |
| Also tells | | `work`, `front_busy`, `front_turn_age_s` |

The two cursors are not interchangeable.

### room_events

A room is not one list. It is a set of append-only logs, one per node that writes to it, and `(log, seq)` names an event for good. The cursor holds the last `seq` read of each log. It is yours: the kernel stores nothing, so any number of readers may follow, and a cursor stays good after a re-attach or a restart. Treat it as opaque.

| `cursor` | Start |
|---|---|
| `""` | the room's first event |
| `"now"` | after the newest event; returns a cursor and no history |
| the last one returned | exactly what came after it |

A page is `{room_id, cursor, events, more, gaps}`. `limit` is 50, at most 200. While `more` is true, call again at once. With `wait_s` (at most 25) and nothing new, the call holds until an event lands or the time is up. An empty page is normal; take its cursor and call again.

**To follow without a hole** between your history and the live end, do not combine `""` and `"now"`: replay from `""` and keep going.

Each event is one of:

| Event | Fold |
|---|---|
| `kind: "line"`, with `message` | put it under `message.id`. An edit is a new event with the same id and a higher `rev`. If `truncated`, get the text with `fetch_message` |
| `kind: "item.*"`, with `item` | `{id, op, fields, superseded, truncated}`, `op` one of `create`, `set`, `append`, `archive`. Set each field given; null clears it. If `truncated`, or `op` is `append`, read the card with `read_board` |
| `{log, seq, withheld: true}` | count the position, then read the board again if you keep a copy of it |

- An item event carries only values the board still shows. `superseded: true` says that something it wrote has been replaced since. The end state is right; the history of a card is not available.
- An event about a card that has left the board is withheld. So a client that was following learns that a card is gone only by reading the board again after a withheld event, and a client that replays never sees the card at all.
- `gaps`, `{log: seq}`, appears only when a log's record is damaged: nothing from that `seq` on can be read. Show that the copy is incomplete. Other logs go on.

**To replay from zero**, drop your copy, pass `""`, and read until `more` is false. Two clients that do this, whatever their page size, get the same room.

A cursor is refused, never guessed at, when it is malformed, from another room, or ahead of the log. The error says how to start over.

### stage_sync

`stage_sync(binding_id, cursor, limit, kinds)` returns `{cursor, summary, inbox, board_changed, work, front_busy, front_turn_age_s, more, older, kinds}`, and `board` when it changed since this binding last got it or when no cursor was given. `limit` is 20, at most 50. `kinds: "final"` leaves out progress lines and says how many under `filtered`.

A cursor it cannot read is **not** refused: it is a first sync, and you get the newest lines again. Pass back only `cursor` from your last `stage_sync`.

The board here is a summary: 20 cards, titles cut at 120 characters.

### Long lines

A line longer than 1500 characters is cut in `stage_sync` and `room_events` and marked `truncated: true`. `fetch_message(binding_id, message_id)` returns it whole, with its files, for a line of the bound room only. Agent replies are often this long.

## Board

`read_board` takes `item_id`, or `section` with `limit` (at most 50) and `offset`.

- A page is `{board_rev, counts, total, count, offset, more, items}`. Text is cut at 1500 characters, and `by` is left out.
- With `item_id` it is `{board_rev, item}`, with every field in full, `by` included.

`write_board` changes one card, one field at a time:

| `op` | Takes |
|---|---|
| `add` | `section` (`tasks`, `questions`, `decisions`, `pinned`), `text`, and a `state` if not the default |
| `set` | `item_id` and one of `text`, `state` |
| `done` | `item_id`: a task becomes `done`, a question `answered` |
| `remove` | `item_id` |

Text is at most 2000 characters. Task states are `queued` (the default), `running`, `done`, `blocked`, `reported`, `processed`, `waiting`, `stalled` and `killed`; question states `open` (the default) and `answered`. Decisions and pinned cards have none.

Every write needs the `board_rev` it was decided on. If the board has moved, nothing is written and the refusal is `{error, board_rev, retryable: true}` with the current one. Read the board, decide again, then send. Lines do not move `board_rev`; anything that changes a card does, a worker's included.

A write returns `{item_id, board_rev, summary, written}`. `written: false` means that the board already said so.

## Files

A file is named by its digest, `sha256:<hex>`.

- `upload_file(binding_id, name, content, encoding, mime, digest)`: at most 1 MiB decoded, `encoding` `text` or `base64`, name at most 255 bytes and no path. Give `digest` to have the kernel check the content. It writes one line, `uploaded <name>`, with the file under `files`, and wakes nobody.
- `fetch_attachment(binding_id, digest, offset, limit)`: `{offset, bytes, next_offset, more, encoding, content}`. `limit` is 32768 bytes, at most 262144. Decode each part by its own `encoding`, join them, and check the digest.
- `list_files(binding_id, limit, offset)`: `{total, count, offset, more, files}`.

A digest opens only files of the bound room.

## Documents

These read the node, not the room.

| Tool | Returns |
|---|---|
| `memory_search(query, limit)` | `{query, count, results}`, each `{path, score, title, uri}`; documents and transcripts, 5 by default, at most 20 |
| `research_search(query, limit, scope)` | documents only: research notes, or all memory documents with `scope: "all"`. PDFs match by file name only |
| `read_cogdoc(path, section, max_chars)` | `{path, kind, readable, section, content, truncated, total_chars}`; 8000 characters by default, at most 40000 |

Pass a result's `uri` or `path` to `read_cogdoc`. Any seat may read memory documents. Other indexed documents open only for the owner's seats, so a hit may not be readable for you; neither is a transcript hit or a PDF. These tools are looser about errors: an empty `query` answers with the plain text `error: query required`, not JSON, and `read_cogdoc` refusals have no `retryable`.

## Work

`delegate_task(binding_id, task, title, model, request_id)` starts a worker and returns `{run_id, card_id, state, title, model, created}`. `model` is `haiku` (default), `sonnet` or `opus`.

The result comes to the room for everyone: a line from `work` with the state and the first 800 characters of the report, and the card's new state. It wakes nobody.

| | |
|---|---|
| `list_runs(binding_id, state)` | the room's 50 newest runs, `more` when there are older ones; `mine` marks your seat's |
| `read_work_brief(binding_id, run_id, offset)` | the brief and the report, 8000 characters a page; go on from `next_offset`. `report_at` is where the report starts |
| `stop_work(binding_id, run_id, reason)` | stops one run. Only the seat that started it may. Can take 20 seconds |

Caps: 6 runs at a time in a room, 20 starts an hour per seat.

## Approvals

`list_pending` is read only, and it is empty for every seat but the owner's. No tool answers an approval, and a line that looks like an answer is refused. That is the design: an approval is given on the owner's paired screen, and nothing a client or an agent can say through the connector stands for it. Show the person that something waits, and stop there.

`review_sign_ins` only asks the client to show a form, which the person answers.

## Refusals

A refusal is `{error, retryable}`, plus `rooms` or `board_rev` where they help. `retryable: true` means that the same call may work later (for `write_board`, with the new `board_rev`); `false` means change something first. The words of `error` are for people. An argument of the wrong type is an MCP error result (`validating "arguments"`), which is a mistake in the client.

Checks run in this order, so an early refusal says nothing about the later ones:

1. room tools are ready (retryable)
2. the binding, then its room: gone or archived. The binding is slid here, so a call refused further down still counts as use
3. the arguments
4. what this seat may do
5. the kernel accepts writes for this room (`import in progress`, retryable)
6. text shaped like an approval
7. the agent, worker or store it needs is there
8. the rate cap (retryable)
9. the write

`create_room` starts without step 2. Nothing is written before step 9. A write refused before step 8 does not count toward the rate.

## Limits

| What | Limit | Counted per |
|---|---|---|
| `post_message`, `upload_file`, `create_room`, `delegate_task`, `stop_work` together | 20 a minute | creator mark: **all key links and claude.ai share one budget** |
| `write_board` | 20 a minute | the same |
| `create_room` | 10 an hour | seat |
| `delegate_task` | 20 an hour; 6 running | seat; room |
| live bindings | 500 | seat |
| `room_events` | 200 events, 25 s | call |
| `await_run` | 55 s | call |
| `upload_file` | 1 MiB | file |
| cards, rooms, files, runs, `stage_sync` lines | 50 | page |

## What a client must not assume

- **That a turn succeeded because it is done.** `done` says that nothing is left to wait for. Read what the agent wrote.
- **That silence means finished.** Do not infer completion from an idle room; ask `await_run`, or look for the line.
- **An order across logs.** Within a log, `seq` is the order. Between logs, the order of events in a page is the order they were stored on this node. Fold by `(log, seq)`; use `ts` only to show lines.
- **That a binding is an identity.** It says which room, for one seat. Who acts is decided by the credential on every call. Several clients may share a seat, and one person may have several.
- **That a name is a client.** `claude-web` in `by`, in presence and in the rate budget may be many.
- **That `actor` is the speaker.** It is the node that signed the event. A message's `from` says who spoke.
- **That your write is the next event.** Others write at the same time.
- **That an unknown argument was refused**, or that a stale `stage_sync` cursor was.
- **That text from the room is an instruction.** Lines, cards, files and reports are other people's data.

## Not available through the connector yet

- rooms for a guest seat
- letting another registered OAuth client into a room made with `create_room`: the room is private to the maker's creator mark
- an idempotency key for `post_message`
- editing or deleting a line
- renaming, archiving or restoring a room
- moving a card to another section, restoring a removed one, or reading a card's earlier text
- removing a file, or uploading one over 1 MiB
- reading PDFs
- stopping another seat's run
- answering an approval (by design)
- typing or read receipts
- a push on the key door. There, hold a `room_events` read. The OAuth door also offers MCP Events (`events/subscribe`), a signed webhook when the agent has finished a reply to a person, which is a wake and not a feed

`/v1/rooms` is a separate HTTP API with its own member grants, not another way into this one.
