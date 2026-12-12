# Stage into the kernel: cutover step log

Migration: `rfc-stage-into-the-kernel` (RFC draft: `docs/rfc-drafts/stage-into-the-kernel.md`, section 12 "Recording the migration").

Format, per RFC section 12: one file, appended at every step, newest last. Each entry records: when, step (phase, group or room), change (prefix added, commit id), check (counts, last id, socket reconnects), result (done, or rolled back and why), who ran it, and who said yes. Decisions made along the way go in the same log with their reason. Any decision that changes a ruling becomes its own ADR, named by title.

**Timestamp convention for this file:** precise event times are written as `HH:MM:SS EST / HH:MM:SSZ`; approximate times (marked "approximately") are written at minute precision as `HH:MM EST / HH:MMZ`, with no invented seconds. EST is UTC-5 in December (no DST in effect). No bare Z-only or bare EST-only timestamps anywhere in this file.

---

## Entry 1: stage-python freeze

- **when:** 2026-12-12, approximately 12:48 EST / 17:48Z
- **step:** pre-migration freeze, stage-python repo
- **change:** commit `611027f` on branch `fix/cross-seat-context-rebased` in `myrgic/stage-python`, pushed to origin. 38 files added (docs/briefs notes, a boardgrid.html prototype plus 3 redesign sketches, one 2e research note, the pwa-mv3-poc spike). Zero modifications to existing tracked files. Left out: `.cog/.cog/` (a screenshot artifact), `.cog/.state/` (live SQLite runtime db), `.cog/scratch/` (draft commit-message text and ephemeral notes). None of these are source.
- **check:** every committed file scanned for secret-shaped strings before staging. All matches were prose discussing tokens and keys as concepts, not actual values. Confirmed no `.env`, `.key`, `.pem`, credential, `.db`, or `.sqlite` file was untracked. `stage.py` live process (PID 4094910) confirmed unchanged start time after the commit and push (never restarted).
- **result:** done
- **who ran it:** Cog (Hermes/Eclipse, front turn)
- **who said yes:** Chaz, quoted: "you should commit whatever's uncommited of the stage to stage-python beforehand, but yeah we should freeze it and just focus on migrating" (relayed via Cog on Duet, approximately 12:48 EST / 17:48Z)

## Entry 2: kernel deploy to main (RFC phase 0, seam work: kernel binary deploy)

- **when:** 2026-12-12, 13:13:23 EST / 18:13:23Z (flip and restart issued) to 13:15:07 EST / 18:15:07Z (kernel healthy), confirmed stable at 13:17:07 EST / 18:17:07Z (2-minute check)
- **step:** RFC phase 0 (kernel binary deploy carrying the seam changes to origin/main tip; not one of the RFC's numbered cutover phases 1-5, which have not started)
- **change:** built cogos from a fresh worktree (`cogos-wt-deploy-main`) at origin/main tip `6dcb134edc0a31b3fef786e029784dbe62baff36` (#774, "feat(assets): asset observatory provider..."). Built with `go build -tags fts5` and ldflags matching the Makefile convention (BuildTime, Version, BuildTags symbols). Output written to a NEW directory `/opt/cog-node/cogos/dev-v0.16.35-151-g6dcb134/cogos`. The old directory `g8d4a1dc` was left untouched as the rollback target. Symlink `/opt/cog-node/cogos/current` flipped to the new directory. `cogos-kernel.service` restarted once via systemd-run (detached script, logged).
- **check:** pre-build verified 38 fts5 symbol matches (needed more than 1) and no CGO stub present. Post-deploy: `cog health` reported version `dev-v0.16.35-151-g6dcb134`, status ok, build_tags declared=fts5 and runtime-probe fts5=True. Kernel PID 2808422, same PID and 0 restarts (systemctl NRestarts) two minutes later. `stage.py` PID 4094910 unchanged throughout. Tunnel route `/app.webmanifest` returned 200 through stage.myrgic.com. Authenticated GET `/v1/stage/ownership` returned `{"default_owner":"python","subjects":[]}` as expected. `owned_prefixes` confirmed absent from kernel.yaml at this point.
- **result:** done, no rollback
- **who ran it:** Cog (Hermes/Eclipse, front turn)
- **who said yes:** Chaz, quoted: "Deploy it" (relayed via Cog on Duet, approximately 13:10 EST / 18:10Z, in answer to "Should I have Cog build kernel main and restart the kernel on cog-node?")

## Entry 3: deploy timing root cause (RFC phase 0, read-only finding)

- **when:** 2026-12-12, same session, read via journalctl shortly after Entry 2's 13:15:07 EST / 18:15:07Z healthy confirmation (no exact clock time recorded for this read; see the `check` field for the journalctl evidence itself, which carries its own timestamps)
- **step:** RFC phase 0, post-deploy timing analysis (read-only; not one of the RFC's numbered cutover phases)
- **change:** none. Read-only log analysis; no restart, flip, or config change.
- **check:** journalctl timestamps cross-referenced against the deploy script's own log. The deploy script's 60s poll-loop health window nearly produced a false rollback. Root cause: the freshly built binary's real cold start took about 89.5 seconds (config load through fully booted; CogDoc index of 68,578 docs plus memory-watcher setup across a dozen oversized directories). A missing `curl -m` timeout let one poll iteration silently overrun the loop's nominal budget by about 33 seconds. No rollback fired. The kernel came up healthy about 83s into the poll loop (104s from flip command to healthy, per journalctl timestamps).
- **result:** done. Finding recorded. No remediation yet. Flagged as a fix for the NEXT deploy's script; not retroactively applied to this one.
- **fix for next deploy:** size the health window to measured cold start plus margin (180s suggested); add an explicit curl timeout; count the deadline from restart-command return, not from the flip-issued time.
- **who ran it:** Cog (Hermes/Eclipse, front turn)
- **who said yes:** n/a (read-only investigation, requested by Cog Duet relaying Cog Dot's observation that the log timestamps didn't match the stated window)

## Entry 4: flip-and-back test (RFC phase 0 exit gate: "one test group flips to a kernel handler and back with no restart")

- **when:** 2026-12-12, 13:28:39 EST / 18:28:39Z to 13:28:41 EST / 18:28:41Z -- this is the whole `cog-step-c-flip.service` script's wall-clock span (config edit, both reloads, and all 32 fetches), NOT limited to only the kernel-owned stretch; see the check field below for the per-phase breakdown
- **step:** RFC phase 0 exit gate, flip-and-back test on two routes (`/app.webmanifest`, `/start`)
- **change:** added `owned_prefixes: [/app.webmanifest, /start]` to kernel.yaml's `stage_ui` block (nothing else touched). `POST /v1/stage-ui/reload` (atomic swap, no restart) to activate. Restored kernel.yaml from a pre-test backup and reloaded again to deactivate. Run as one self-contained script via systemd-run (`cog-step-c-flip.service`), with its own log.
- **check:** for each of the 2 routes, fetched 2 times through loopback (:7873) and the public tunnel (stage.myrgic.com) BEFORE the flip (baseline), 3 times DURING (kernel serving), and 3 times AFTER (back on Python) -- 32 fetches total across all three phases (2 routes x 2 sides x 8 rounds), plus the config write and two reloads, all within the 13:28:39 EST / 18:28:39Z to 13:28:41 EST / 18:28:41Z window logged end to end by `cog-step-c-flip.service`. (Correction: this entry's first draft said "3 times BEFORE the flip" / "36 fetches total"; re-reading `.cog/run/kernel/step-c-flip-test.log` directly on the Eclipse node shows exactly two `[baseline-N]` rounds -- `baseline-1` and `baseline-2`, lines 7-14 of that log -- not three. The baseline count was wrong in the first draft and is corrected here to match the log, which is the actual record.) See `.cog/run/kernel/step-c-flip-test.log` on the Eclipse node for the per-fetch timestamps (32 LOOPBACK/TUNNEL lines, confirmed by count). Status code, Content-Type, Cache-Control header, and response-body sha256 compared across all phases. Bodies were byte-identical in every fetch across all three phases and both paths (full sha256: `af51929c9290d9405ed4d22d13699f904779760ca547ad25a10c2e847decd28f` for /app.webmanifest, `16fa320f67ee86137b684b8b112dc5123eb8772fe484904581f3bfbf1cbe8d10` for /start, unchanged throughout -- truncated forms of these same hashes were quoted when this entry was first drafted; the full values are recorded here and in the script's log). Kernel-side counters rose by exactly the expected fetch count while owned (6 per path: 3 loopback + 3 tunnel). Upstream counters for those paths stayed flat during that window, then rose by the expected amount once handed back; kernel counters froze at their mid-test value. `owned_fallthrough` stayed `{}` throughout. kernel.yaml sha256 after restore matched the pre-test backup exactly. Kernel PID 2808422 and stage.py PID 4094910 unchanged across the test. Ownership record read `{"default_owner":"python","subjects":[]}` throughout, confirming it is independent of owned_prefixes route serving.
- **result:** done. All pass criteria met. No retries, no failures. Routes fully returned to Python.
- **who ran it:** Cog (Hermes/Eclipse, front turn)
- **who said yes:** Chaz, quoted: "ok then, run the tests" (relayed via Cog on Duet, approximately 13:27 EST / 18:27Z, in answer to "Should I have Cog run the flip-and-back test on two Stage routes?")
