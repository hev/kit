# Pruning captured harness traces

Trace pruning is disabled by default. Preview a one-off cleanup with:

```sh
hev hygiene run --prune-traces --prune-traces-after 14d --dry-run
```

Remove `--dry-run` to perform the cleanup. To include it in default or periodic
user hygiene passes, set these fields in `~/.hev/config.toml`:

```toml
[hygiene]
prune_traces = true
prune_traces_after = "336h"
```

Periodic passes also require `enabled = true`. Ages accept Go durations or whole
days (`7d`, `14d`, `30d`) and must be at least 24 hours. An age override alone
does not enable pruning. `--system` remains the separate Docker/system pass.

Cleanup covers `.jsonl` files under `~/.claude/projects`, `~/.codex/sessions`,
`~/.pi/agent/sessions`, and `~/.dot/traces`. A file must be strictly older than
the cutoff and match its recorded size and nanosecond mtime in
`~/.hev/index-state.json`. Missing, unreadable, corrupt or stale ingestion state
keeps the trace. Bare paths and archive hash prefixes are supported. The state
file is never updated by cleanup. Custom harness roots are outside this cleanup's
scope. Codex SQLite files and files outside its sessions directory are excluded.

Under `~/.gemini/antigravity-cli`, cleanup removes a `brain/<id>` conversation
only if every file is old and its primary transcript in
`.system_generated/logs/` is confirmed ingested. The primary is
`transcript_full.jsonl` when present, otherwise `transcript.jsonl`. A companion
`transcript.jsonl` needs age and safety checks but no separate ingestion entry.
Missing or stale proof for the primary keeps the conversation, even if the
companion has proof. Both the usual dash fingerprint and Antigravity's native
colon fingerprint (with optional metadata suffix) are recognized. Its matching `conversations/<id>.pb` must also be old
if present. Old `.system_generated/tasks/task-*.log` and `log/cli-*.log` files
are disposable without ingestion proof, including when their conversation is kept.

Symlinks are refused. Empty directories left after cleanup are removed without
removing harness roots. Reports include file counts, bytes, reasons for kept files
and at most 20 home-relative path samples. `hev hygiene status` shows the config
and last cleanup statistics; `--json` exposes the same information. Dry-run counts
planned removals and bytes without modifying files or writing hygiene state.
