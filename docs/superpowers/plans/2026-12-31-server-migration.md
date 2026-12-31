# Server Migration Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Move a server from one node to another in the background, then ask whether to keep or delete the original.

**Architecture:** Nodes get a `Transfer` interface (manager, agent API, remote client). A new package `internal/migrate` runs a persisted state machine in the dashboard and relays the data. The web layer adds the start dialog, progress and the keep/delete dialog.

**Tech Stack:** Go standard library, docker CLI and Engine API, htmx, `html/template`.

**Spec:** `docs/superpowers/specs/2026-12-31-server-migration-design.md`

## Global Constraints
- No new Go dependencies. `CGO_ENABLED=0` must keep building.
- API major stays 1; all additions are additive. New agent routes live under `/v1/transfer/`.
- Everything is streamed; the agent runs with 96 MB of memory.
- Comments, commits and docs in English. UI strings: German source text as key, English in `internal/i18n/en.json`.
- Confirmations use `cubeConfirm` or the modal, never `window.confirm`. CSP allows no inline scripts.
- Commits are signed (`git commit -S`) and end with the `Co-Authored-By` line. Do not push, merge or tag.
- Do not touch `cubeherd-data/`, the `cubeherd` binary or existing containers.
- Every task ends with `gofmt -l internal cmd` empty, `go vet ./...` and `go test ./...` passing.

## Review Focus
- File names with spaces, newlines, leading dashes, non-ASCII, symlinks and empty folders in `/data`: copied exactly (Task 2).
- A folder `servers/<id>` without a definition on the target: refused and left untouched, also by abort (Task 2).
- The target disappears between commit and finish: the job waits and completes later, the source stays locked (Task 4).
- An unscoped or repeated delete request: can never remove the new copy (Task 5).
- A user who only had rights on this server: can still answer the dialog after the grants moved (Task 5).

---

### Task 1: The move lock

**Files:** Modify `internal/server/model.go`, `internal/server/status.go`, `internal/manager/*.go`, `internal/agent/agent.go`, `internal/remote/client.go`, `internal/i18n/en.json`. Test: `internal/manager/movelock_test.go`.

**Produces:**
```go
// package server
type Move struct {
    ID string `json:"id"`; Phase string `json:"phase"` // MoveMoving | MoveMoved
    To string `json:"to"`; ToName string `json:"toName"`; WasRunning bool `json:"wasRunning,omitempty"`
}
const MoveMoving, MoveMoved = "moving", "moved"
// Server gets: Move *Move `json:"move,omitempty"`
// StatusMoving "moving" (label "Zieht um", CSS "starting", Busy) and StatusMoved "moved" (label "Umgezogen", CSS "stopped", not Up)
// package manager
var ErrMoving error // wire code "moving"
func (m *Manager) checkMove(id string) error // reads the STORED definition, never the caller's copy
```

- [ ] Write `TestMoveLockRefuses`: a table over Start, Restart, Stop, Apply (save-only and restart), ApplyUpdate, Uninstall, BackupNow, Restore, UploadBackup, DeleteBackup, DeleteBackupEverywhere, WriteFile, Remove, StageWorld, ImportWorld, UploadAddon, DeleteUpload. Each returns `errors.Is(err, ErrMoving)` for both phases, and the stored definition is byte-identical afterwards. Apply is called with a definition whose `Move` is nil.
- [ ] Write `TestMoveLockKeepsSchedulerAndQuotaQuiet` (the scheduler starts no operation and does not spin on a locked server) and `TestMoveLockShowsInView`.
- [ ] Run them, expect failure; implement; run again, expect PASS. VerifyBackup may stay allowed only if it writes nothing outside the health/meta index; otherwise refuse it.
- [ ] Commit "Add a lock for servers that move to another node".

### Task 2: Transfer operations in the manager

**Files:** Create `internal/manager/transfer.go`, `internal/manager/transfer_test.go`, `internal/manager/transfer_docker_test.go`. Modify `internal/api/api.go`, `internal/node/node.go`.

**Consumes:** Task 1.
**Produces:**
```go
// package api
// Info gets: Transfer bool
type TransferSource struct { Bytes int64; Running bool; ExternalData string } // folder or volume that deleting leaves in place
type TransferCheck struct { Server *server.Server; Bytes int64; BindIPs []string } // Server carries the wanted port and bind address
type TransferReport struct { Errors, Warnings []string } // in the node's language
const PartData, PartBackups = "data", "backups"
// package node; Node embeds Transfer
type Transfer interface {
    TransferSource(ctx context.Context, id string) (api.TransferSource, error)
    TransferCheck(ctx context.Context, c api.TransferCheck) (api.TransferReport, error)
    TransferPrepare(ctx context.Context, s *server.Server, move string) error          // target: stage and pull the image
    TransferLock(ctx context.Context, id string, mv server.Move) (*server.Server, error) // source: lock, then stop; idempotent per move id
    TransferUnlock(ctx context.Context, id, move string, start bool) error             // source; idempotent
    TransferMoved(ctx context.Context, id, move string) error                          // source: phase moved
    TransferExport(ctx context.Context, id, move, part string, w io.Writer) error
    TransferImport(ctx context.Context, id, move, part string, r io.Reader) error
    TransferDigest(ctx context.Context, id, move, part string) (string, error)         // target: hex SHA-256 of the stream read back from disk
    TransferCommit(ctx context.Context, s *server.Server, move string) error           // target: checks the port again, writes the definition
    TransferStart(ctx context.Context, id, move string) (ran bool, err error)          // ran: the container has run at least once
    TransferFinish(ctx context.Context, id, move string) error                         // target: drop the marker
    TransferAbort(ctx context.Context, id, move string) error                          // target; nothing staged = nil
    TransferDelete(ctx context.Context, id, move string) error                         // source: remove the moved copy
}
```

Decisions:
- Marker file: `servers/<id>/.cubeherd-move`, containing the move id. Stage with `os.Mkdir`. A repeated prepare with the same marker is fine.
- `TransferLock` records `WasRunning` together with the lock, inside an operation (`run`), so a running backup makes it fail with `ErrBusy`. It flushes over RCON (errors ignored), stops with 5 minutes' grace and fails unless inspect shows the container not running. If it fails after locking, the lock stays and the caller unlocks.
- Data part: helper containers through `runHelper` (`mc-<id>.export`, `.import`, `.digest`), only the data folder mounted, network off. Export and digest use one shared argument list: GNU format, `--sort=name`, `--numeric-owner`, excludes `./.paused` and `./.cubeherd-restore-*`. Import extracts with `-p --numeric-owner --same-owner`. Any non-zero exit is an error that includes tar's stderr.
- Backups part: Go `archive/tar` in process, sorted, second-resolution times; only names matching `backupName` under `backups/` plus `backup-meta.json` and `backup-health.json`. Import rejects every other name and non-regular files, and creates files exclusively after removing leftovers of the same staging.
- `TransferSource` measures synchronously; an unreadable tree or volume is an error.
- `TransferAbort` and `TransferDelete` remove helpers and the container first, then the folder, with the existing fallback for files of the container user (extract it from `Uninstall` and share it). `TransferDelete` requires phase `moved` and the same move id. It never calls S3.
- All methods validate the id (`/`, `\`, `.` and empty are refused) and the move id (`^[a-f0-9]{16}$`).

- [ ] Write unit tests without Docker: `TestStagingNeverTouchesForeignFolder` (folder with and without definition: prepare fails, abort with any move id leaves it byte-identical), `TestStagedServerIsInvisible` (not in `Store.List`), `TestBackupsPartRoundTrip` (names, contents and mtimes equal, digest equals the hash of the exported stream), `TestBackupsImportRejectsOtherNames` (`../x`, `cubeherd.json`, `compose.yml`, `backups/x.sh`, a symlink), `TestTransferDeleteNeedsMatchingMove`, `TestTransferCheckReports` (every error of the spec; Docker errors are returned as `err`), `TestCommitStripsHostFields`.
- [ ] Write Docker tests that skip when Docker or the image is missing, following `internal/docker/client_integration_test.go`. They use unique ids starting with `movetest-` and clean up. `TestDataPartRoundTrip` covers the Review Focus names, modes, owner 1000 and symlinks for a folder and for a volume source; digest equal; changing one byte on the target changes the digest. `TestExportFailsWhenTarFails`. The container only runs `sleep` or tar, never a Minecraft server.
- [ ] Run, expect failure; implement; run, expect PASS. Commit "Copy a server between nodes: transfer operations".

### Task 3: Agent routes and remote client

**Files:** Create `internal/agent/transfer.go`, `internal/remote/transfer.go`. Modify `internal/agent/agent.go` (Backend, `Info.Transfer=true`), `internal/remote/client.go`, test fakes. Test: `internal/agent/transfer_test.go`.

**Consumes:** `node.Transfer`. **Produces:** `remote.Client` implements it.

- [ ] Write tests against the TLS agent: every method reaches the backend with its arguments; an export that fails halfway makes the client return an error, never a short success; an import whose sender fails is not reported as success; the errors `busy`, `moving`, `notfound` keep `errors.Is`; an agent without the routes yields `ErrUnsupported`; a 64 MiB transfer does not grow the heap by more than 16 MiB.
- [ ] Implement. Streams and long calls (lock, prepare, digest, start, abort, delete) use `raw` or an explicit context, never the 5 s default. Export aborts the connection on failure like the existing downloads.
- [ ] Run, expect PASS. Commit "Offer the transfer operations over the agent API".

### Task 4: The background job

**Files:** Create `internal/migrate/job.go` (type and JSON store), `internal/migrate/runner.go`, `internal/migrate/runner_test.go`. Modify `internal/access/store.go`, `internal/access/access_test.go`, `cmd/cubeherd/main.go`.

**Produces:**
```go
package migrate
type State string // prepare lock copy verify commit start finish done rollback failed cancelled
type Job struct {
    ID, Server, Name, From, FromName, To, ToName string
    Port int; BindIP string
    State State; Decision string // "" | "keep" | "deleted" | "released"
    WasRunning bool; ExternalData string
    Total, Copied int64; Error, Waiting string // Waiting: why it is retrying
    ActorID int64; Actor string; Created, Finished time.Time
}
func (j Job) Active() bool
type Options struct { Path string; Node func(id string) (node.Node, bool); MoveGrants func(from, to, server string) error; Audit func(j Job, action, outcome string); Backoff func(n int) time.Duration }
func New(o Options) (*Runner, error)              // loads the file; an unreadable file is an error
func (r *Runner) Resume()                         // continue or roll back after a restart
func (r *Runner) Start(j Job) (Job, error)        // one active job per server and node
func (r *Runner) Cancel(id string) error          // refused from commit on
func (r *Runner) Jobs() []Job                     // copies, newest first
func (r *Runner) Get(id string) (Job, bool)
func (r *Runner) Keep(id string) error
func (r *Runner) Delete(ctx context.Context, id string) error   // done, undecided or kept; the target must report the server
func (r *Runner) Release(ctx context.Context, id string, force bool) error // force counts only when the target is unreachable
func (r *Runner) NodeBusy(node string) bool
func (r *Runner) Close()                          // stops goroutines, keeps states for Resume
// package access
func (s *Store) MoveServerGrants(from, to, server string) error // one transaction; removes stale grants on (to, server) first
```

- [ ] Write tests with an in-memory fake node that records calls and can fail any step: success for a running, a stopped and a suspended server (the last two are not started); failure in each step up to verify ends in `failed` with the source unlocked and restarted only if it ran; digest mismatch; start failing with `ran=false` rolls back, with `ran=true` finishes with `Error` set as a warning; restart (new Runner on the same file) in every state; target unreachable in commit, start, finish and rollback, then back; cancel in each state; Delete refused for active, failed, already deleted or when the target lacks the server or is unreachable; Release rules; file mode 0600. Assert in every scenario that source and target are never both startable.
- [ ] Write `TestMoveServerGrants` (user and group grants, expiry kept, other servers and node-wide grants untouched, stale target grants gone).
- [ ] Implement; progress is persisted at most every 2 s; finished and decided jobs older than 30 days are dropped on load. Run with `-race`, expect PASS. Commit "Run server moves as a persisted background job".

### Task 5: Web interface and documentation

**Files:** Create `internal/web/migrate.go`, `internal/web/migrate_test.go`, `internal/web/templates/migrate.html` (or partials). Modify `web.go`, `nodes.go`, `layout.html`, `partials.html`, `server.html`, `overview.html`, `app.js`, `app.css`, `en.json`, `main.go`, `README.md`, `ARCHITECTURE.md`, `docs/hosting.md` if it lists rights.

Routes:
| Route | Rule |
|---|---|
| `GET /servers/{id}/move`, `POST /servers/{id}/move/check`, `POST /servers/{id}/move` (audit `server.move`) | `onServer(ServerDelete)`; handler checks `ServerCreate` on the target |
| `GET /migrations` (partial: banners and dialog data) | `open()`, filtered by `server.view` on either node |
| `POST /migrations/{job}/cancel`, `/keep`, `/delete`, `/release` | `open()`; handler requires `server.delete` on either node, else 404; audited by the handler |

- [ ] Write tests: route table tests stay green; targets without create right or without `Info.Transfer` are not offered and are refused on POST; moving to the same node is refused; `delete` calls `TransferDelete` on the source node only, also when the default node is the target; a second delete is refused; `delete` and `release` need `confirm` equal to the server id; a user without rights gets 404; a user with only a server grant can decide after the move; a node with an active move cannot be removed; the layout polls only when a visible job is active or undecided.
- [ ] Implement. "Verschieben" button in the server header, hidden with fewer than two nodes. The start dialog states the downtime, the new address and that external DNS is not changed. Starting redirects to the server page. Progress shows step, bytes and percent, plus "Du kannst die Seite schließen."
- [ ] Dialog in `app.js`: when the poll returns a done, undecided job and neither `#modal` nor a confirm is open, show it. Escape or close stores the job id in `sessionStorage` and leaves the banner. Buttons "Behalten" and "Endgültig löschen"; delete asks a second time.
- [ ] Locked source pages show the notice of the spec instead of the action buttons.
- [ ] Document in README (feature, requirements: both sides up to date, downtime) and ARCHITECTURE (section "Moving a server", package list, `migrations.json`).
- [ ] Run everything, expect PASS. Commit "Move servers between nodes from the dashboard".

### Task 6: End-to-end test on two hosts

Real Docker hosts in Lima (own containers, ports and data folders, existing servers stay untouched). Report each scenario with evidence and fix nothing silently.

- [ ] Stopped server; volume-backed imported server; modpack-sized folder of 2 GiB; running server (needs the user's EULA consent).
- [ ] No browser connected during a whole move. Dashboard killed during copy and during start. Target agent killed during copy. Target disk too small. Port taken. Agent of the released version.
- [ ] Browser: start dialog, progress, keep/delete dialog on another page, Escape, delete; check on both hosts that only the old copy is gone.
- [ ] Agent and dashboard memory during a 2 GiB copy stays below 96 MB.
