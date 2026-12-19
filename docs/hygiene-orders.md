# Pruning mirrored terminal runs

Once a host's own hevd mirrors its orders to the hosted service, old run
directories under the dispatch root (`~/.hev/orders`, or legacy `~/dispatch`)
can go. Preview with:

```sh
hev dispatch prune --dry-run            # this machine, 14 days
hev dispatch prune --host oven --older-than 30d --dry-run
hev dispatch prune --all-hosts --json
```

Remove `--dry-run` to delete. The host that owns the directories enforces
every rule, whatever the client sends:

- Only `done` (clean exit with an end time) and `closed` runs. Queued,
  running, halting, blocked, needs-review, died, failed, halted,
  launch-unconfirmed and validating runs are kept, as are orchestrator
  (`orch-NAME`) directories, forwarded stubs, symlinks and any run with a
  queue entry, class reservation, admission, harness or supervisor record.
- Age is measured from `result.json`: `closed_at` for closed runs, `end` for
  done runs. Directory mtimes are ignored, because reindex and journal writes
  move them. The retention must be at least 1h; `Nd` means N days.
- The run must be mirrored: `.mirror/state/NAME.json` holds an acknowledged
  fingerprint for the run's current files, the record is neither active nor
  failing, and no `.mirror/dirty/NAME` marker is pending.
  `--force-unmirrored` waives this gate (for hosts without a `[kit]` binding,
  where nothing ever acknowledges a run); it never waives the others.

A pruned directory is first renamed into `.prune/` under the admission lock,
then deleted, so its name disappears at once and an interrupted delete is
finished by the next call. Read-only trees such as Go module caches are made
owner-writable before removal; symlinks are removed, never followed. The
mirror state is kept with a `pruned` time, so hevd's verify pass never
re-queues the run, and the run's row leaves `.mirror/list-cache.json`. A
linked worktree's registration is pruned from its repository. Each call
deletes at most 256 runs in at most 5 minutes; `truncated` in the report means
run it again.

The report gives `pruned`, `skipped_unmirrored`, `skipped_active`,
`skipped_recent`, `failed`, `bytes_freed`, `names` and up to 200 kept runs
with reasons. Pruning is owner authority: teammate grants cannot request it.

## Hygiene

`hev hygiene run` includes the same pass, mirrored runs only, with a 14 day
retention. It honours `--dry-run`, reports the pruned count and bytes, and
`hev hygiene status` shows the last pass. Configure it in
`~/.hev/config.toml`:

```toml
[hygiene]
prune_orders = true          # default
prune_orders_after = "14d"   # at least 24h
```

`hev hygiene run --no-prune-orders` skips it once and
`--prune-orders-after 30d` overrides the retention. Automatic hygiene never
deletes an unmirrored run.
