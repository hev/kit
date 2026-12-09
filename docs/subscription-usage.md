# Subscription quotas

`hev usage` reports agy, Codex and Claude subscription quotas for the selected
workspace (`--workspace NAME`, `HEV_WORKSPACE`, or normal workspace resolution).
Workspace subscription profile directories are honored, including private
profiles for workspaces with their own login.

- `hev usage --json` emits `workspace`, `threshold_pct`, `low_quota`, `warnings`
  and `harnesses`. Percentages measure remaining and used quota, not spend.
- `hev usage --threshold 15` changes the warning boundary. Equality is low.
- `hev usage --refresh` bypasses the five-minute agy/Claude cache and explicitly
  permits a Claude OAuth usage request. Each adapter has a ten-second deadline.
- `hev usage check codex/primary --min-remaining 20` exits 0 strictly above the
  minimum, 1 at/below it, and 2 for unknown, stale or unavailable data. Omit the
  selector to check every harness; unknown data fails closed. A known low bucket
  takes precedence over unknown buckets. Bucket IDs or window names are accepted.

Codex reads the latest local rollout's most recent rate-limit event, with no
network requests. The search is limited to 100,000 directory entries and the
last 4 MiB of the latest rollout; individual records are limited to 1 MiB.
Expired Codex windows count as replenished. agy's epoch reset placeholders are
inactive and never warn. `active` distinguishes those placeholders in JSON.

Claude reads `<claude_config_dir>/usage.json` when available (the OAuth usage
response format, with `five_hour`/`seven_day*` objects containing `utilization`
and `resets_at`). Refresh reads `.credentials.json` in that directory, using
`claudeAiOauth.accessToken` and `expiresAt` in milliseconds. Missing/expired
file credentials report unavailable; keychain-only credentials are not read.
A 429 reports `rate_limited` without retrying or affecting the other harnesses.
No raw upstream errors, credentials, or profile paths are emitted.

The latest normalized snapshot is atomically written with mode 0600 to
`~/.hev/state/usage-<workspace>.json`. Cache size is limited to 1 MiB and 128
buckets per harness. There is no historical accumulation. Samples older than
five minutes are marked stale; Codex's sample age comes from the rollout mtime.
Run `hev usage` periodically to update the cache; HUD polling itself does not
sample subscriptions or call OAuth. `--refresh` is an explicit operator action.

`hev s --brief` prints `LowQuota: ...` only when cached data contains low quotas.
hevd's same-user local cluster IPC returns the cached `usage` snapshot alongside
`action: "status"`, or alone for `action: "usage"`. An optional `workspace`
field selects the cache (default `hev`). Missing/invalid caches omit the field.
Consumers can inspect `stale` on each harness. These hooks perform bounded local
reads only; they neither spawn commands nor contact upstream services.
