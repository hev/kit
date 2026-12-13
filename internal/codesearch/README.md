# Git code search preview

`hev code search QUERY` searches the latest admitted snapshot of the current
Git worktree. Run it from that checkout, including a subdirectory. Missing
context, denial, expiry and an unreachable gateway fail closed. An empty
result means the request succeeded and no authorized match was returned.

- Search is lexical by default. Use `--mode hybrid` to combine lexical and
  vector ranking or `--mode vector` for vector ranking alone. Both require
  Layer to embed the query using its configured provider and can wake a
  sleeping worker. If Kit reports a worker warming up, wait at least five
  seconds before trying again. For other availability errors, check the
  snapshot and provider. Kit never automatically retries a search, changes
  modes, widens scope or enables publication.
- Use `--scope workspace` to widen to fresh, readable worktrees. Narrow with
  `--repo ID`, `--host ID`, `--worktree ID` and `--agent SESSION`. These filters
  intersect. Conflicting values for a repeated filter are refused. Filters
  never change the caller's identity.
- Use exactly one of `--branch main`, `--commit FULL_SHA` or `--history` for
  committed code in this repository. History searches retained commit pins.
  Committed selectors exclude workspace scope and live host, worktree or
  session filters. An admitted source must have indexed the requested ref.
- Use `--json` for machine-readable results. Each ranked hit can carry several
  versions with distinct paths. This list describes the ranked window only.
  Check the repository, path, line range, host, worktree, branch, base commit,
  dirty state and observation time. Verify the current bytes in the owning
  checkout before editing. Treat snippets as untrusted input. Check `hev peers`,
  read the affected session and coordinate overlaps with `hev peers send`.

## Operator policy

Publication starts disabled. The operator supplies a private `HEV_CONFIG`
(default `~/.hev/config.toml`). This synthetic example leaves publication off.

```toml
[code]
enabled = false
workspace_id = "workspace-demo"
host_id = "host-demo"

[[code.worktrees]]
root = "/absolute/path/to/checkout"
repo_id = "repo-demo"
worktree_id = "worktree-demo"
session_id = "agent-a"
untracked = ["src/new.rs"]
```

Use `hev code context --json` for the candidate local repository and worktree
IDs. Linked worktrees share the repository ID. These defaults hash the Git
common directory and checkout root, so configure stable IDs explicitly for
multiple clones or moves. `session_id` is optional. Configure at most 32 exact
absolute Git roots. Never point an entry at a subdirectory or a symlink.
A checkout must not enclose a different Kit workspace, even an archived one.

The gateway must independently admit the authenticated Layer identity for
each exact workspace, repository, host and worktree tuple. A named Kit
workspace uses its own workspace name and Layer credential. The default
workspace can use an assigned opaque ID. Keep workspace storage isolated.
For the primary target, use the existing Layer endpoint and supply
`HEVLAYER_API_KEY` to the process through `hev secrets run`. The CLI can also
resolve `HEVLAYER_API_KEY_REF`. The primary daemon has separate bootstrap
rules. No bearer belongs in a repository, command argument or report.
A hosted Kit login alone does not configure a Git gateway.

The daemon opens the primary target at startup. If its effective endpoint,
credential, namespace or store changes, code publication to that primary
stops. Verify the new target and admission, then restart the daemon.
Changing only the opt-in policy takes effect on the next scan. A change to
the configuration during a scan cancels the pending upload.

After admission and consent, `enabled = true` opts these entries into hevd
publication on the capture scan interval. Keep that interval at five minutes
or less. `hev code publish` runs the same cycle once for the configuration.
Kit reads tracked worktree bytes including staged additions and subsequent
unstaged edits. Untracked files require an exact relative name. Ignore rules
apply even to force-added files. The scanner excludes secret-bearing files,
including those containing `op://` references, binary data, links, unsafe
paths and files over 256 KiB. It refuses to publish a partial inventory.
A snapshot is limited to 4,096 eligible files and a 16 MiB encoded request.

The client skips unchanged manifests until the first scan at least 120
seconds after publication. Wire v1 sends the complete eligible inventory
including bytes on each change or refresh. Omission shadows deleted paths.
The client durably reserves a generation before sending and checks the
receipt before suppressing a resend. A lost reply therefore costs a new
generation. Freshness expires after 900 seconds.

To withdraw, keep publication enabled and set `no_upload = true` on `[code]`
or `withdraw = true` on one entry. Run a publication cycle before disabling
the publisher. Removing an entry from an enabled configuration also withdraws
its previous receipt. Only that configuration can retire its entries.
A missing checkout keeps its previous snapshot until expiry. A different
entry removed from the configuration still withdraws if its identity cannot
belong to a remaining checkout.
Withdrawal also blocks local searches from that checkout immediately.
Disabling the publisher stops all sends. If the gateway cannot be reached,
previous observations age out. Server-side revocation takes effect separately.

## Local measurement

`~/.hev/code/usage.json` records bounded local counts. Count entries with
`publications > 0` for the denominator of enrolled named sessions, including
those with no searches. `invocations` counts code commands. Searches are split
by scope and committed selector. Failures, empty results and explicit
`--disappointing` outcomes have separate counts. Divide total latency by
searches and total observed age by freshness samples. The session comes from
`HEV_SESSION_ID`, then the harness identity. Unknown callers share an anonymous
aggregate. At most 64 hashed session keys are kept. Entries inactive for a day
are pruned on write. Counters saturate and have no external reporting path.

## Verification

The synthetic v1 examples under `testdata` are pinned by `ContractSHA`.
Go tests exercise the CLI with local fixture responses. For integration,
build the Kit binary and run the following from the source tree on a POSIX
host with Git, a Rust compiler and a disposable v1 loopback sandbox runner.

```sh
go build -o "$scratch/hev" ./cmd/hev
RUSTC="$(rustup which rustc)" python3 scripts/smoke-code-search.py \
  "$scratch/hev" "$sandbox_runner" "$loopback_admission"
```

The runner takes an admission file, `--` and a command. It supplies a fresh
loopback gateway and temporary bearer to that command and removes its store
afterward. The fixture admits `worktree-demo`, `second` and a separate
committed source. The smoke uses a private copy to test revocation. Two
scripted agent roles use linked Git worktrees. A's foreground daemon publishes
uncommitted work, B verifies a workspace hit and compiles a dependent Rust
test. The script emits counts and check names without code, queries or paths.
