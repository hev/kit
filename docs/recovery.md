# Host-Local Recovery for Interrupted Workers and Orchestrators

`hevd` reconciles interrupted local workers and orchestrators automatically on
startup and on each periodic scan cycle, before draining `.queue` (`SweepQueueBackstop`)
or delivering terminal died-run notices (`SweepDiedRuns`). Operators can also
preview, trigger, hold, or disable recovery per host or per item with
`hev dispatch recover`.

> User-facing documentation at `https://hevkit.com/docs/dispatch` and
> `https://hevkit.com/docs/hosts` lives in `hev/kit-cloud` (`site/`) and should
> mirror the command surface and rollout steps below when this build ships.

## Recovery Semantics

### Positive Evidence Only (Single Lease-Backed Rule, No Blanket Retry)

Automatic recovery acts only on unfinished local work (`run` or `orch`) that carries
a confirmed, complete supervisor lease in `dir/recovery.json`:

1. **Complete supervisor lease (`dir/recovery.json`)**:
   - Every worker supervisor (`Supervise`) and detached orchestrator supervisor
     (`superviseOrchestrator`) writes a complete `active` lease immediately at
     confirmed supervisor startup carrying a non-empty kernel boot session ID
     (`boot_id`), positive process ID (`pid > 0`), platform-valid kernel
     creation token (`created`: canonical positive 64-bit unsigned integer clock
     ticks / FILETIME on Linux and Windows; on macOS, an unambiguously tagged
     microsecond-precision absolute UTC kernel start timestamp
     `utc:YYYY-MM-DDTHH:MM:SS.UUUUUUZ` read directly from `sysctl`
     `kern.proc.pid` `p_starttime`; or on non-Darwin BSD, a tagged whole-second
     absolute UTC timestamp `utc:YYYY-MM-DDTHH:MM:SSZ` queried under sanitized
     `TZ=UTC` and `LC_ALL=C`), non-zero
     `attempt_start`, exact `span_id` (for workers; empty for orchestrators), `round`, and `phase` (`starting`, `running`, `asleep`,
     `waiting`, `idle`, `stalled`). Normal completion, explicit `stop`, `halt`,
     or non-interrupted startup/runtime failure retires `active` before
     `supervisor.json` is unlinked.
   - Partial, incomplete, or truncated leases (missing `pid`, `created`, `boot_id`,
     or `attempt_start`, or carrying `interrupted`/`child_signaled` without a
     recorded shutdown `signal`) fail closed and never authorize a launch, even
     after `launchGrace` expires or across reboots.
   - Pre-launch attempt commits (`commitRecoveryAttemptBeforeLaunch`) record a
     process-less `pending_launch` transition (`RecoveryPendingLaunch`) rather than
     a `pid = 0` placeholder in `active`. Until the newly started supervisor
     confirms its own live kernel `(pid, created)` lease (without
     `supervisor.exited.json`), `pending_launch` cannot authorize a recovery launch;
     if startup fails or a scheduled task (`supervisor-launch.json`) lapses past
     `launchGrace` without confirming an `active` lease, subsequent sweeps skip
     fail-closed (`unconfirmed pending recovery launch` / `launch unconfirmed`).
2. **Orderly OS shutdown vs explicit Kit stops**:
   - Kit stop commands (`hev dispatch stop`, `hev orchestrate stop`, `swarm down`,
     `climb down`) always write `dir/stop` (or terminal `down` state). Explicit
     stops set `result.stopped = true` / `state = "stopped"` and are permanently
     terminal across reboots.
   - An external `SIGTERM` or `SIGHUP` without `dir/stop` or a `halt` steer
     receipt sets `result.interrupted = true` (leaving `result.stopped = false`
     and suppressing premature failure notifications) and marks
     `active.interrupted = true` with the shutdown `signal` on the confirmed
     `active` lease in `recovery.json` (a bare `result.json` without a confirmed
     lease never authorizes automatic recovery). Operator `SIGINT`
     (`interrupt` / Ctrl-C) is preserved as terminal user intent
     (`result.stopped = true` / `state = "stopped"`) and is never replayed.
   - If the OS shutdown race delivers `SIGTERM` or `SIGHUP` to a harness child
     milliseconds before the supervisor receives `SIGTERM`, the supervisor retires
     its confirmed lease into `last_ended` (`child_signaled = true`, shutdown
     `signal`, and `updated_at`) bound to the current kernel `boot_id`. On the
     **same boot**, a signaled child exit is treated as an ordinary failure and is
     never retried; across a **confirmed kernel reboot** (`boot_id` changed), it
     counts as positive OS-shutdown interruption evidence **only** when the
     recorded timestamp falls within the conservative 10-minute shutdown window
     (`sameBootShutdownWindow`) on initial post-reboot evaluation. Once accepted on
     that post-reboot sweep (including while held under a host hold, disabled for
     operator review, or deferred by capacity/backoff), the accepted evidence is
     pinned in `recovery.json` (`accepted_boot_id`) to that exact post-reboot
     `boot_id` and attempt so it does not expire during operator review, while
     clearing immediately on any terminal or explicit action (`stop`, `close`,
     `retire`, `halt`, `rework`, `retry`, `amend`, `apply`, or budget expiry) and
     never carrying over to later unrelated reboots. Older child signal failures
     from earlier on a prior boot remain permanently terminal across later reboots.
3. **Upgrade safety, conservative pre-move handling, and bound evidence**:
   - Live workers and orchestrators running when `hevd` upgrades are enrolled into
     `recovery.json` on the first sweep (`enrolled_legacy = true`) whenever their
     `supervisor.json` carries an authoritative kernel creation identity (Linux
     `/proc/<pid>/stat` clock ticks, Windows `FILETIME`, or a tagged `utc:...`
     macOS/BSD timestamp) — including while a pre-start host rollout hold is active
     — without interrupting or duplicating them. Pre-upgrade macOS/BSD supervisors
     whose `supervisor.json` still carries an unzoned legacy `ps -o lstart=` civil
     timestamp remain protected fail-closed as `ambiguous` while their PID is
     present (no duplicate launch, no orphan kill, no false died alert, and no
     enrollment of an unverified unzoned PID).
   - Pre-upgrade worker supervisors still running the older `run.go` binary set
     `result.stopped = true` with an OS termination signal (`terminated` or `hangup`)
     when the host performs an orderly OS shutdown (`SIGTERM` / `SIGHUP` without
     `dir/stop`). When such a supervisor was positively enrolled while live on the
     prior kernel `boot_id`, has no `dir/stop` or `halt`, matches the enrolled
     attempt/span, and the prior boot did not continue sweeping past the 10-minute
     shutdown window after `result.end`, recovery pins the accepted match to the
     post-reboot `boot_id` and resumes it once across the confirmed reboot.
     Ordinary stopped runs, operator `SIGINT` (`interrupt`), non-enrolled stops,
     same-boot stops, and ambiguous legacy stops without a recorded OS shutdown
     signal fail closed and are never replayed.
   - **Conservative fail-closed rule for unenrolled dead `supervisor.json` files**:
     Because `supervisor.json` stores only `{pid, created}`, an unenrolled dead
     `supervisor.json` alone cannot prove whether it belonged to the current
     `meta.json` / `state.json` attempt or to an older attempt predating a rework,
     re-apply, or upgrade, and recovery never infers historical admission from
     `metadata + mtime`. Unenrolled dead `supervisor.json` directories (`recovery.json`
     absent) are never automatically replayed; sweeps skip them with
     `skipped: unenrolled legacy supervisor without recovery lease`, preserving
     no-retry safety for old pre-move directories. Operators who want to restart an
     unenrolled pre-upgrade dead item can explicitly run `hev dispatch retry` /
     `hev dispatch rework` (for runs) or `hev orchestrate apply` / `wake` (for
     orchestrators).
   - **Invariant evidence binding (`recovery.json` `bound`)**: Before any durable
     deferral — host-wide `held`, per-item `disabled`, `[recovery] enabled = false`
     in `dispatch.toml`, capacity/class/orchestrator-concurrency/checkout/update-switch
     deferral, network-readiness wait, orphan-reap wait, failed-launch backoff, or `exhausted` — recovery
     persists the exact observed attempt, generation (`meta_start`, `attempt_start`),
     `span_id`, `round`, confirmed lease `(lease_boot_id, lease_pid, lease_created)`,
     and dead `supervisor.json` `(pid, created)` state into `recovery.json` (`bound`).
     Subsequent sweeps, multiple reboots, operator `enable` / `enable --reset`, and
     pre-launch rechecks validate that the current metadata, `history.json`,
     archived `result.json.<stamp>`, lease, and `supervisor.json` still match the
     bound interruption evidence. Newer/replaced attempts, round or span changes,
     or changes to `supervisor.json` alone never combine with an older dead PID to
     launch an uncertain replacement. Malformed or truncated `supervisor.json` /
     `supervisor-launch.json` / `supervisor.exited.json` / `harness.json` /
     `admission.json` / `recovery.json` / `result.json` / `result.json.<stamp>` /
     `history.json` / `state.json` files and stale leases from an older attempt or
     round fail closed and are never started.
4. **Kernel process liveness across both process files and leases (never `peers` presence)**:
   - Liveness is determined strictly from kernel-verified `(pid, created)` identity
     across **both** on-disk process records (`supervisor.json`, `admission.json`,
     `harness.json`) **and** persisted lease records (`active`, `last_ended`,
     `bound` in `recovery.json`), even if `supervisor.json` has been removed or
     unlinked, before any side effects (including `recovery.json` clearing,
     `SweepDiedRuns` notification, or orphan reaping) and again under lock at
     launch recheck. Absence from `hev peers` never implies death.
   - When kernel liveness for any process file or lease is live, ambiguous (`EPERM`,
     any unzoned legacy `ps -o lstart=` civil-time token on a still-present
     macOS/BSD PID regardless of apparent offset, POSIX `TZ` seconds, weekday, or
     timezone, a mixed whole-second vs microsecond tagged `utc:...` comparison in
     the same UTC second, Windows `ERROR_ACCESS_DENIED` on a `hev` image, or any
     unexpected kernel / Win32 process-query failure — including Darwin `sysctl`
     `ESRCH` / `ENOENT` / `EIO` / `EPERM`, Linux `/proc/<pid>/stat` read errors,
     or BSD `ps` failures when `kill(pid, 0)` still reports present or `EPERM`;
     only the explicit `errProcessExited` sentinel from a confirmed `ESRCH`
     kernel probe or governed zombie state counts as gone), or malformed
     (including malformed `utc:...` tags,
     noncanonical spacing, mismatched calendar weekday, localized/12-hour/zoned
     untagged strings, or any token outside the host OS's accepted format),
     recovery fails closed and refuses to launch, clear `recovery.json`, or reap
     `harness.json` — and never grants signal authority (`stopHarness` /
     `interruptHarness`) against an ambiguous or unzoned PID. `SweepQueue` and
     `SweepDiedRuns` enforce the same guards: `SweepQueue` unlinks only proven dead
     `harness.json` records (either `ESRCH`/exited PIDs or distinct authoritative
     tagged `utc:...` / numeric tokens), respects recovery holds and
     per-item/policy disablement, never kills unexplained live harnesses on
     recovery-tracked items, and preserves normal legacy orphan cleanup and FIFO
     `.queue` progress.
     Kernel `(pid, created)` verification runs unconditionally even when a lease or
     bound evidence carries a different `boot_id` and `supervisor.json` is absent:
     an exact `(pid, created)` collision with a live or ambiguous process blocks
     launch rather than trusting a contradictory `boot_id`, whereas genuine
     `ESRCH`/exited legacy PIDs and proven PID reuse across distinct authoritative
     creation tokens (including subsecond reuse within the same second on macOS)
     are recognized as dead and allowed to recover once.
   - **Conservative slot occupancy across shared capacity paths**: Independent
     live or potentially-live evidence in any of a worker's `harness.json`
     (including orphaned, held, disabled, unexplained, or ambiguous harnesses),
     `supervisor.json`, `admission.json`, or active `recovery.json` lease
     (including present macOS/BSD PIDs holding an unzoned legacy `ps -o lstart=`
     token, transient kernel process-query failures while `kill(pid, 0)` succeeds
     or returns `EPERM`, and non-settled malformed-identity records carrying a
     valid actually-live PID) reserves exactly one worker slot (counted at most
     once per run, without conflating supervisor liveness with capacity or
     granting signal authority, and keeping orchestrator state directories
     separate from worker slots) across host `cap`, `[classes]` caps,
     managing-orchestrator `concurrent_runs`, normal admission, FIFO `.queue`
     draining, `SweepRecovery` / `--dry-run`, launch rechecks, and host capacity
     reports (`Running`/`Free`, `LiveOrchestrators`, `LocalActivity`). Justified
     orphan cleanup on an eligible owner or legacy `.queue` sweep never
     self-blocks, while reaped/exited PIDs, proven authoritative PID reuse,
     records without a valid live PID, and settled historical terminal records
     release occupancy immediately so dead historical items never wedge capacity.
   - When a leased mid-round supervisor is confirmed dead in **both** kernel lease
     inspection and matching dead `supervisor.json`, and its child `harness.json` is
     still live, live recovery reaps the orphaned harness process tree and waits for
     kernel exit confirmation before launching a replacement supervisor. An
     unexplained live `harness.json` (for example, when `supervisor.json` is absent,
     when a repeater/orchestrator lease was asleep/waiting, or when only `last_ended`
     exists) is never killed and blocks any duplicate launch (`unexplained live ...
     harness; refusing duplicate launch`).

### Waiting for Network

Before launching a recovered worker or orchestrator, each sweep runs one shared,
lazy TCP readiness probe with a maximum two-second timeout (including DNS). It
uses `HEVLAYER_ENDPOINT` (`LAYER_ENDPOINT` fallback), then `[layer].endpoint` in
`HEV_CONFIG` / `~/.hev/config.toml`, or the public hosted Layer gateway on port
443 when no endpoint is configured. HTTP endpoints default to port 80; explicit
ports are respected. The check requires no credentials and sends no API request.

When the probe fails, eligible items persist `status = "deferred"`, reason
`waiting for network`, and their exact `bound` interruption evidence in
`recovery.json`. Accepted shutdown evidence (`accepted_boot_id`) remains pinned.
Offline sweeps launch no supervisor or harness and consume no recovery attempt.
The first subsequent online sweep resumes normal recovery with the existing
budgets, attempt limits, backoff, and launch rechecks. Explicit stop, close,
retire, halt, disable, and hold controls continue to take precedence. A dry-run
checks readiness too, but does not persist the deferral.

### What Is Preserved

- **Workers (one-shot and repeating)**:
  - Preserves run name, `order.md` (without appending synthetic `## Rework` sections),
    `inbox.md`, in-progress `status.md` and `report.md`, `wt/` (including uncommitted
    tracked and untracked edits), `branch`, ownership (`sender`, `requested_by`,
    `reply`, `workspace`), `lineage`, `trace_id`, `asks`, `decisions.json`, and
    `steer/`.
  - Appends the new attempt to `history.json` while archiving only the interrupted
    attempt's `result.json` (and one-shot `log`).
  - **No budget or schedule reset**: `m.Start` is preserved, one-shot `workerRemaining`
    caps remaining runtime against `m.Start + timeout`, repeating workers resume
    their persisted `schedule.json` (`start`, `rounds`, `next_round`, `max_lifetime`,
    even if a prior round timed out before going to sleep), and orchestrator
    `runs_per_day` ledgers (`budget*.json`) are not re-charged. Every `recovery.json`
    read-modify-write and attempt transition is committed under the item directory
    lock before launching a replacement supervisor so durable `attempts` / backoff
    bounds and active leases cannot race. Failed launch attempts also consume a
    durable recovery attempt and enforce exponential `next_attempt_at` backoff up
    to `max_attempts`.
  - **Avoiding duplicate external actions**: Recovered workers (`meta.recovered > 0`)
    receive an explicit prompt notice to inspect `../status.md`, `../inbox.md`,
    `../report.md`, `git status/log`, and any open PR before pushing, opening a PR,
    or repeating side-effecting commands.
- **Orchestrators (`loop`, `once`, `follow-*` / `expedite-*`, `source`, `swarm`, `climb`)**:
  - Resumes from durable `checkpoint.md`, unconsumed `inbox.md`, `source-cursor.json`,
    and original `spec.md` / `order.md` limits, authority, and `manages` scope.
  - **Mid-round vs asleep**: Orchestrators interrupted mid-round (`state == "running"`)
    receive a `wake` marker so the interrupted round resumes immediately from the
    last accepted `checkpoint.md`. Orchestrators interrupted while asleep
    (`waiting`, `idle`, `stalled`) keep `next_wake` untouched without waking early.
  - **Swarm & climb retry coordination**: Individual workers carrying `meta.swarm != ""`
    are marked `delegated` (`retry owned by swarm <name>`) by host worker sweeps;
    recovering `o-<swarm>` restores `SwarmTick` / `ClimbTick` as the sole owner of
    unit retry budgets, backoffs, and `effects: pr` holds.

### What Is Never Revived

Recovery unconditionally skips:

- Intentional stops (`dir/stop`, `result.stopped`, `state == "stopped"`, `swarm down`, `climb down`)
- Closed or superseded runs (`hev dispatch close`, `--supersedes`)
- Completed work (`done`, `complete`, `handed-off`, `until-met.json`, `status.md`
  already ending in `done`, or any final `result.exit_code == 0` / succeeding
  fallback attempt — explicit final success dominates any earlier fallback signal
  or leftover lease evidence)
- Halted runs or orchestrators (`hev steer --level halt`)
- Decision, blocked, paused, or review waits (`needs-review`, `blocked`,
  `needs-decision`, `pause` file / `paused`)
- Expired or exhausted work (one-shot `timeout`, repeating `schedule.end` /
  `until-met.json` / `max_lifetime`, orchestrator `max_lifetime` / `until` deadline,
  or `attempts >= max_attempts`)
- Historical failures (`result.end` non-zero without confirmed interruption) and
  uncertain admissions (`launch-unconfirmed`, `admission_failed`, `.queue` partial
  entries, `uncertain` source receipts, or `scope-owner.json` registrations)

## Configuration (`dispatch.toml`)

Target hosts configure automatic recovery under top-level `[recovery]` in
`~/.config/hev/dispatch.toml`:

```toml
[recovery]
enabled = true        # default: true
max_attempts = 3      # durable automatic recoveries per run/orchestrator (default: 3; 0 disables)
backoff = "30s"       # exponential backoff after attempt 1: 30s, 1m, 2m, ... (default: "30s")
max_backoff = "10m"   # ceiling on exponential backoff (default: "10m")
```

All recovery reasons, hold notes, and audit events persisted in `recovery.json`,
`.recovery-hold.json`, and `.recovery-status.json` are bounded (`<= 32` events per
item, `<= 256` report items) and scrubbed of credentials, tokens, and local
filesystem paths.

## Operator Controls

`hev dispatch recover` is an owner-only action (refused for invited member grants).
Pass `--host HOST` to operate on a remote dispatch host, or omit `--host` on the
target machine itself:

```sh
# Preview what recovery would do without killing orphans or launching supervisors
hev dispatch recover --dry-run [--host HOST] [--json]

# Run a reconciliation sweep immediately
hev dispatch recover [--host HOST] [--json]

# Inspect policy, kernel boot ID, active hold, and last sweep report
hev dispatch recover status [--host HOST] [--json]

# Hold or release host-wide automatic recovery during maintenance or rollout
hev dispatch recover hold --for 2h --reason "host maintenance" [--host HOST]
hev dispatch recover release [--host HOST]

# Disable or re-enable automatic recovery for one worker or orchestrator
hev dispatch recover disable my-run --reason "investigating crash" [--host HOST]
hev dispatch recover disable o-follow-pr42 [--host HOST]
hev dispatch recover enable my-run [--host HOST]

# Reset accumulated automatic recovery attempts (proactively while live before a
# planned host move, or post-exhaustion after hitting max_attempts)
hev dispatch recover enable my-run --reset [--host HOST]
hev dispatch recover enable o-follow-pr42 --reset [--host HOST]
```

### Multi-Move Durability, Exhaustion, and Explicit Reset (`--reset`)

- Across sequential host power losses or moves, each confirmed interruption
  consumes one automatic recovery attempt up to `max_attempts` (default `3`),
  preserving run/orchestrator identity, worktree (`wt/`), checkpoints, schedule,
  and original `max_lifetime` / `timeout` bounds with zero duplicate launches on
  repeated sweeps. Exponential backoff after a prior recovery is anchored to
  `last_recovered_at` (or failed-launch `next_attempt_at`), so rapid crash-loops
  back off while distinct host moves spaced past the backoff window recover
  immediately on `hevd` startup.
- When an interrupted worker or orchestrator reaches `attempts >= max_attempts`,
  it transitions to `status = "exhausted"` while **preserving** its bound
  interruption evidence (`active`, `last_ended`, and `bound`) across subsequent
  sweeps without launching.
- Operators can explicitly reset the automatic attempt counter with
  `hev dispatch recover enable NAME --reset` (or `o-NAME --reset`):
  - **Proactively while live** (for example, before a 4th planned physical host
    move): resets `attempts` to `0` while keeping the live supervisor's `active`
    lease intact.
  - **Post-exhaustion while interrupted**: resets `attempts` to `0` while keeping
    `last_interruption_key` and validated current interruption evidence so the
    next reconciliation sweep (`hev dispatch recover` or `hevd`'s periodic scan)
    recovers genuine current unfinished work once, while still refusing terminal
    items (`stop`, closed, completed, expired, halted, paused) or items whose
    attempt, round, span, or `supervisor.json` changed after the bound interruption.

Recovery summaries also appear automatically in `hev dispatch ls`,
`hev dispatch show [--brief]`, `hev orchestrate show [--brief]`, and `hev s`
whenever a run or orchestrator has recovery activity, deferrals, holds, or
exhaustion.

## Safe Rollout and Activation

1. **Place a pre-start hold (or disable in `dispatch.toml`) before starting `hevd`**:
   - Because `hevd` runs a reconciliation sweep immediately on startup, a hold
     issued after `hevd` starts can arrive after the startup sweep has already
     acted.
   - After deploying the new `hev` binary on a host and **before** starting or
     restarting `hevd`, either place a temporary host hold with
     `hev dispatch recover hold --for 1h --reason "rollout check"` (so `hevd`'s
     startup sweep — or an explicit `hev dispatch recover` while held — enrolls
     live supervisors into `recovery.json`, pins eligible cross-boot shutdown
     evidence to the current boot and attempt, skips unenrolled historical dead
     `supervisor.json` directories fail-closed, and holds enrolled interrupted work
     without launching replacements) or set `[recovery] enabled = false` in
     `~/.config/hev/dispatch.toml`.
2. **Verify candidate set**:
   - Inspect `hev dispatch recover --dry-run`: active live runs/orchestrators
     appear only as `enrolled` (or silent `active`), dormant/terminal/historical
     failure items are `skipped`, and only genuinely interrupted items appear as
     `held` (while a host hold is active) or `recovered` (`would recover ...` when
     unheld).
   - Disable any individual item you do not want resumed with
     `hev dispatch recover disable NAME` (or `o-NAME`).
3. **Activate**:
   - Release the pre-start hold with `hev dispatch recover release` (or set
     `[recovery] enabled = true` in `dispatch.toml`). Held enrolled-legacy,
     active-lease, and pinned cross-boot candidates retain their bound interruption
     evidence for the duration of the hold on that boot (provided their own
     run/orchestrator budget has not expired and no terminal action intervened)
     and recover once on the next sweep (`hev dispatch recover` or `hevd`'s
     periodic scan).

## Limitations

- **Fresh harness session on worker resume**: Because a hard power loss or reboot
  terminates the underlying CLI harness process, recovered workers launch a fresh
  harness invocation in the preserved worktree (`wt/`) rather than resuming an
  in-memory PTY stream. Uncommitted files, commits, `order.md`, `inbox.md`,
  `status.md`, and `report.md` on disk are preserved.
- **Sandbox VM workers (`driver = "sandbox"`)**: Sandbox workers export commits
  back to the host only when a sandbox bundle returns; uncommitted in-VM state
  lost to host power loss restarts from the admitted worktree `HEAD` on the
  run's branch.
- **macOS/BSD legacy unzoned `supervisor.json` records and daemon co-upgrade**:
  Pre-upgrade macOS/BSD builds recorded unzoned local civil `ps -o lstart=` strings
  in `supervisor.json` and `harness.json`, whereas upgraded builds write tagged
  absolute UTC identities (`utc:YYYY-MM-DDTHH:MM:SS.UUUUUUZ` via `sysctl`
  `kern.proc.pid` on macOS, `utc:YYYY-MM-DDTHH:MM:SSZ` on other BSDs). Always
  upgrade and restart `hev` and `hevd` together (`hev update` restarts `hevd`
  automatically) so an un-restarted pre-upgrade `hevd` does not compare new
  `utc:...` records against raw `ps` output. Any pre-upgrade macOS/BSD worker or
  orchestrator still running from before the upgrade remains protected fail-closed
  (`ambiguous`) while its PID is present — never duplicated, reaped, or falsely
  reported as died — and gains automatic recovery enrollment once started or
  restarted under the upgraded binary.
