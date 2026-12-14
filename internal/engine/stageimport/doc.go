// Package stageimport is the stage-export/v1 importer: it loads a stopped
// (or, in rehearsal, copied) Python Stage STATE directory into the kernel's
// stores, per the stage-into-the-kernel amendment, §5.6 (draft at 289cb15).
//
// Two ways in. Every entry point that writes takes a Kernel whose stores live
// under a workspace root:
//
//   - NewRehearsalKernel opens scratch stores and refuses any root that is
//     not inside the OS temp directory, so a rehearsal cannot reach the live
//     kernel's ledger;
//   - NewProductionKernel (production.go, §13) takes the live Server's own
//     stores, node key and room map. Its only caller is the operator route in
//     internal/engine/stageimportop, which runs inside `cogos serve`, is
//     loopback-only and needs an admin grant. Nothing here is wired to a CLI
//     verb, a boot path or the reconcile registry, and nothing runs an import
//     unless an operator asks for one.
//
// What it writes, and where (the closed list in closedlist.go is the
// authority, and the importer refuses to start on any STATE entry or
// rooms.json field the list does not name):
//
//   - rooms: each Python room becomes a kernel room under the attempt-scoped
//     alias "<attempt>/<rid>" (engine.RoomBoardStore.CreateImportRoom), its
//     board items become item.create entries carrying board_sync.py's exact
//     field encoding, and its history becomes kernel-authored `line` entries
//     whose bodies are the Python lines unchanged (AppendLines, one fold per
//     batch);
//   - files: every upload, artifact and other blob directory streams into
//     the BlobStore by sha256 (StoreReaderVerified);
//   - room metadata: the archived flag, the files/artifacts index and every
//     room field without a native kernel reader yet, byte-exact, in
//     engine.RoomMetaStore (import never un-archives);
//   - bindings: still-valid CW- bindings through
//     engine.ConnectorBindingStore.Import, keyed by the HMAC the export
//     already carries; expired ones are refused by that API, not here;
//   - share links: the guest connector key by hash (the only write), and a
//     VERIFY pass over the 126 mirrored keys (no writes);
//   - side stores: the remaining IMPORT files as blobs with an index.
//
// Design decisions (each one is labelled Dn where the code makes it):
//
//	D1 raised entry quota: a room whose largest history line does not fit the
//	   64 KiB default is created with quota.entryBodyBytes (CreateImportRoom).
//	D2 G2's "last rev" is the MAXIMUM rev per room: 230 lines in the snapshot
//	   carry a rev no higher than the line before them.
//	D3 board items use board_sync.py's encoding exactly (stage_id,
//	   stage_author, JSON text for non-string values), so board.json reads them.
//	D4 file paths are remapped to the copy by the part after "/uploads/":
//	   346 of 517 records hold an absolute Mac path.
//	D5 the original line id stays in the line body ("id"): the ADR-050
//	   pointer (source.original_id) the amendment cites does not resolve.
//	D6 a real unpaired UTF-16 surrogate escape anywhere in rooms.json fails
//	   the load: Go's decoder would turn it into U+FFFD silently, and the room
//	   store's JCS refuses it. The snapshot has none; its one "\ud800" is an
//	   escaped literal in a feed tool output, which is ordinary text.
//	D7 the closed-list check counts excluded.json's entries as expected, so a
//	   copy that omitted them by design is not refused for their absence.
//	D8 the rehearsal shifts every imported binding's last use by
//	   (now - snapshot time) (Options.TimeShift), so "valid at the stop" is
//	   decided as at a real cutover, where the import runs right after the
//	   stop and the shift is 0. The binding table's own clock is not touched:
//	   that would be a kernel change outside this build's approved scope.
//	D9 the importer holds the room metadata store only as
//	   engine.StageImportMeta, which has no method returning legacy bytes.
//	   G2's byte-exact legacy check is LegacyEqual, a compare performed
//	   inside room_meta.go that answers match or not, so #783's static guard
//	   (TestRoomMeta_LegacyBagHasNoReaders_Static) is untouched and still
//	   passes: nothing outside room_meta.go names the concrete store. Imported
//	   tasks stay inert: TestImportedTasksAreNeverDecodedOrRun serves a full
//	   kernel over an imported work_queue and finds no run, no session, no
//	   board entry and no copy.
//	D10 every imported binding row carries the attempt id; Rollback retires
//	   them by attempt (ConnectorBindingStore.RetireAttempt), and a new
//	   attempt refuses while another attempt's rows are live.
//	D11 the Stage room map (#794) is reached only through Server.StageRoomMap,
//	   via Kernel.AttachServer (roommap.go). PublishRoomMap writes the
//	   attempt's map after G2 passes; Rollback retires it first; a new attempt
//	   refuses while another attempt's map is current.
package stageimport
