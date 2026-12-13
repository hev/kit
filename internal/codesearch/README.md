# Code search preview

This client consumes synthetic wire v1 fixtures pinned by `ContractSHA`.
The fixture tests use an HTTP test server and are not Layer integration.

Agents: search from the worktree you are editing. The default scope includes
its staged and unstaged files only. Widen deliberately with `--scope workspace`.
A hit is a derived observation: inspect its repo, relative path, version,
worktree/host, dirty state and observed time; locate the corresponding checkout
and verify the current file and relevant tests before editing. Never apply a
remote line number blindly. Run `hev peers`, read peers working on the same
repo, and use `hev peers send` to coordinate overlaps. Search never authorizes
an edit or resolves conflicts. Missing context, offline state and denial fail
closed; do not silently substitute another repo or committed version.

Publication is disabled by default. An operator explicitly configures `[code]`
in `HEV_CONFIG` (otherwise `~/.hev/config.toml`), with `enabled`, `workspace_id`,
`host_id` and at most 32 `[[code.worktrees]]` entries. Each entry names `root`,
optional admitted `repo_id`/`worktree_id`, and optional `untracked` relative file
names. `hev code context --json` computes candidate opaque local IDs. They
must be admitted by the service for the bearer; they grant no authority.
The existing Layer endpoint/key configuration is used. Credentials belong in
`hev secrets`, never in orders, output or source files.

hevd publishes on its capture scan interval (use at most five minutes).
`hev code publish` runs the same publisher once. Complete eligible manifests
shadow edits and deletions. Files are tracked unless expressly eligible as
untracked; ignored, secret-bearing, binary, oversized, unsafe-link and escaping
files are excluded. A scan or transport failure does not promote a generation.
Snapshots expire after 900 seconds; unchanged data is refreshed on the first
scan at least 120 seconds after publication. Set `no_upload=true` or the entry's
`withdraw=true`, leave `enabled=true`, and publish the withdrawal before removing
an entry or disabling publication. Revocation is enforced independently by
Layer. No live service is enabled by installing this client.

`hev code search QUERY` accepts `--scope worktree|workspace`, `--repo ID`,
`--branch NAME`, `--commit FULL_SHA`, `--worktree ID`, `--host ID`, `--agent SESSION`,
`--history`, `--json`, `--disappointing`. Filters intersect. Branch/commit select
committed versions of the current repo and cannot combine with workspace scope
or live host/worktree/session filters. History explicitly selects retained
committed refs of the current repo and cannot combine with branch/commit or
workspace scope. Human output prints authorized provenance; JSON preserves it.

Local usage counters have a denominator of code-tool invocations, searches,
workspace scope, failures, empty and explicitly disappointing outcomes, cumulative
latency and observed freshness. They contain no queries, code, local paths or raw
session IDs. At most 64 hashed sessions are retained for one day, counters
saturate, and there is no new external reporting. `HEV_SESSION_ID` associates
calls; absent that value they share an anonymous local aggregate.
