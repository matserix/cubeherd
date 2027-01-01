# Moving a server to another node – design

## Intent
Move a Minecraft server (world, configuration, mods, local backups, access rights) from one node to another from the
dashboard, for example to replace a machine or relieve a full one. A move can take long, so it runs in the dashboard
process and does not need an open browser.

**Decided by the user:** the original is stopped and locked after a successful move; a dialog then asks whether to keep
it or delete it permanently; the move runs in the background; nothing is merged or released without approval.

**Goals:** no data loss, never two running copies, the original comes back by itself when a move fails before the switch.
**Non-goals:** live migration without downtime, automatic failover, moving statistics history, changing DNS, moving
between two dashboards, resuming a half-finished copy.

## Approaches
1. **Relay through the dashboard (chosen).** Uses the existing pinned connections; agents need no trust in each other.
   The data crosses the network twice.
2. Agent to agent: faster, but needs reachability and a trust setup between all hosts.
3. Through S3: only for setups with external storage, and backups leave out JARs and modpack mods.

## Behaviour
- **Start.** "Move" on the server page (needs `server.delete` on the source and `server.create` on the target): choose the
  node, port and bind address. The dialog shows blocking problems and warnings from the target.
- **Capability.** `api.Info.Transfer` says that a node can take part. Both nodes need it; an older agent would drop the lock.
- **Checks on the target** (errors block, warnings do not). Errors: a folder `servers/<id>` or a container `mc-<id>` exists;
  port taken; bind address not allowed there; CPU limit above the cores; memory above the host's total; free disk below
  needed bytes (data and backups) × 1.05 + 1 GiB. Warning: memory above what is currently free.
  A failed request is an error, never "free" or 0.
- **Lock.** `server.Server.Move` (id, phase `moving` or `moved`, target node, whether it was running) in the stored
  definition. It is separate from `Suspended`, which travels along unchanged. The manager enforces it: no start, change,
  update, write, backup, restore, upload, backup deletion, schedule or plain uninstall while it is set. Reading stays possible.
- **Copy.** Set the container's restart policy to `no` (an unlock restores it), save the world, stop over RCON and then with
  `docker stop`, confirm the container is down, then stream an uncompressed, sorted GNU tar of
  `/data` from a helper container into one on the target (memory limit of an agent: 96 MB, so everything is streamed).
  Any non-zero tar exit is a failure. Excluded: only `.paused`. Folders `.cubeherd-restore-*` left by a failed
  restore are copied, because they can hold the only copy of mods. Local backups, `backup-meta.json` and
  `backup-health.json` follow with their modification times. `cubeherd.json` and `compose.yml` are never taken from a stream.
- **Verification.** The dashboard hashes the stream it relays (SHA-256). The target then reads its files back from disk
  with the same tar options; both hashes must match. That covers names, types, modes, owners, link targets, times and contents.
- **Staging.** The target folder is created exclusively and holds a marker with the move id, and no `cubeherd.json` until
  the commit. Abort only deletes a folder whose marker matches and whose container has never run.
- **Definition on the target.** Same id and settings, new port and bind address, no `DataDir`, `DataVol` or `Move`; compose
  file from the target's own globals.

## Job
States, persisted before each step in `$CUBEHERD_DATA/migrations.json` (mode 0600):
`prepare → lock → copy → verify → commit → start → finish → done`, and `rollback → failed | cancelled`.

- The source stays locked from `lock` on, so two copies can never run.
- `prepare` stages the target and pulls the image, before any downtime.
- `start` runs only if the server was running and is not suspended. If the container never ran, the move is rolled back;
  once it has run, a move is never rolled back automatically.
- `finish` marks the source `moved`, moves the access grants, removes the target's marker and writes the audit entry.
- A failure or a cancel before `commit`, and a dashboard restart in `prepare` to `verify`, lead to `rollback`: abort the
  target, unlock the source, start it if it was running. From `commit` on, a restart continues forward; every step is idempotent.
- Rollback, commit, start and finish are retried with increasing pauses (5 s to 1 min) while a node is unreachable.
- One active move per server. A node with an active move cannot be removed.
- If the target is unreachable for good, "Use the original again" (typed confirmation, warns about two copies) releases the
  source. When the target is reachable it is refused unless the server is confirmed gone there.

## Afterwards
- The dialog appears on any dashboard page for users with `server.delete` on either node, also on the next visit while
  undecided. It shows the state of the new server and warns if it is not running although it should be.
  **Keep**: the old copy stays locked and the question is settled. **Delete permanently**: a second confirmation, then
  the old copy is removed. Escape decides nothing: a banner stays, and the dialog does not come back in that browser session.
- Deleting always addresses the job (`/migrations/{job}/…`), never a server URL, because an unscoped URL could mean the new
  copy. The source must carry the lock `moved` of exactly this job and the server must exist on the target.
  External backups are never touched. External folders and volumes of imported servers stay, and the dialog says so.
- A kept copy shows a notice with "Delete old copy" and "Use the original again".

## Left to the builder
Exact wording, layout within the existing components, helper names.
