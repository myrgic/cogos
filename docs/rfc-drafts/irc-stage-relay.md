# Private Myrgic IRC on native Stage

Status: pilot design; this patch implements and tests the send boundary and its
single-node attempt journal. It does not mount routes, start a daemon, or
register UI resources.

## Current substrate

Cog node is the Linux CogOS instance on Eclipse. Stage Python is retired
and must not be restarted, proxied, or treated as a deployment dependency.
The source baseline is CogOS main at 722046e35. The native Go Stage tool
registry is internal/engine/mcp_stage_tools.go; the named Stage MCP catalog
and isolated MCP sessions are in mcp_tool_sets.go. The native shell's routes
are built in the kernel. Some old source comments still describe Python
migration phases; they do not describe the deployed target. Port UI
components or their design as assets, not the Python service.

Slack/mail are the kernel relay precedent. Inference is a precedent for
routing to a kernel-owned endpoint, not for chat identity or delivery.

## Vertical slice

1. Ergo in a private, rootless Cog node service, one explicitly configured
   channel (#myrgic), a non-admin relay account, loopback only. Do not add
   public DNS, firewall exceptions, or a raw IRC tunnel. Certificate and
   account credentials stay on the kernel side and never enter MCP results.
2. Add an opt-in IRC provider to the kernel. One shared implementation
   behind the internal HTTP routes and scoped MCP tools; put authorization
   and delivery rules in the shared layer. Do not mount raw IRC under public
   stages, or accept arbitrary channel, server, or command input.
3. Expose irc_sync(channel, cursor) and irc_send(channel, request_id, text)
   through the native Stage tool registry. Derive identity from verified
   kernel auth, not tool arguments. Check channel read/write grants on each
   call; a room binding and an offered tool are not IRC authorization.
   Treat a denied channel like an unknown one. Reads are bounded and return
   a cursor, stable message IDs, timestamps, attribution and an explicit
   gap flag. Make MCP app resources visible only in the intended tool set.
4. Use myrgic/stage-web at c40cb503 as the browser-adapter baseline. Its
   package.json pins Vroku’s myrgic/web-ui at c40b650. The adapter consumes
   native kernel MCP; it is not a Python service or an embedded MCP App.
   Verify the deployed adapter revision separately. Reuse its interaction
   model and shared components. Add an IRC tab and composer, not
   automatic mirroring of Stage room history. The embedded app calls tools
   through the host, not a direct network or IRC socket. Start with bounded
   cursor refresh while the tab is visible. If the host can support push,
   let that wake a refresh, not mutate the UI without rechecking access.

## Send and observation

Create a stable request ID at submit. Store the attempt before transmission.
A relay author's nick is the relay's; show the authenticated seat explicitly
as attribution and keep IRC authorship and CogOS actor identity separate.
Never parse untrusted IRC content as instructions.

Mark observed only on a correlated server echo with an IRC message ID. In
the absence of that capability or if the echo cannot be matched, leave the
outcome unknown; do not treat socket write completion as delivery. No blind
retry, even after restart. The pilot filesystem journal is a private local
guard, not a transcript. A real deployment needs an explicit retention
policy, shared event ledger receipts, and a checkpoint/gap model for inbound
history. Never require a replay to resolve a lost ack.

## Gates before enabling

- Test against a fake IRC endpoint, then against a clean isolated Ergo
  instance. Confirm negotiated echo-message and message IDs; do not invent
  a correlation identifier or assume local TCP proves a server echo.
- Both directions: native IRC line in Stage; one Stage message on the wire
  and one corresponding IRC echo. Reopen, reconnect and recover the cursor
  with no duplicates. Deliberately drop the echo and watch the send stay
  unresolved across a fresh relay process.
- Verify allowed room/seat, read-only seat, revoked grant, unknown channel,
  stale cursor and no raw command path. Check the denial through the actual
  native connector; the pilot unit tests do not establish deployment ACLs.
- Verify Vroku’s components in the actual Stage MCP host. No operator tools,
  stream credentials, or direct outbound network access in the app.
- Enable only the private pilot after review. Keep existing Stage routes,
  ingress, grants and service lifecycle unchanged until that rollout.
