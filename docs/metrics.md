# Private hevd metrics

The exporter is off by default. This example exposes Prometheus text at
`http://127.0.0.1:9464/metrics` for a local Datadog Agent.

```toml
[metrics]
enabled = true
prometheus_addr = "127.0.0.1:9464"
placement = ["node-a", "node-b"]
```

Use the same placement list of actual SWIM names across members. One alive
witness publishes the six cluster gauges per visible member (up to 64).
An empty list lets every exporter publish the cluster view. During a partition
different views can elect different witnesses. Check for duplicate witnesses
before aggregating. Local gauges, including the five orchestrator states and
failing cron count, stay on each member regardless of placement.

The endpoint has no authentication. Bind a literal loopback address or a
private Tailscale CGNAT address with appropriate network restrictions. Scrape
each exporter once. The existing DogStatsD output also carries these gauges.
Avoid ingesting both routes for the same series. Use the Datadog process
integration for hevd CPU and RSS. Example OpenMetrics instance for a local Agent
with an explicit selection of all 33 gauges follows.

```yaml
instances:
  - openmetrics_endpoint: http://127.0.0.1:9464/metrics
    namespace: hev
    metrics:
      - hev_cluster_member_alive: cluster_member_alive
      - hev_cluster_version_skew: cluster_version_skew
      - hev_cluster_headless_runs: cluster_headless_runs
      - hev_cluster_orchestrators: cluster_orchestrators
      - hev_cluster_agents_working: cluster_agents_working
      - hev_cluster_agents_idle: cluster_agents_idle
      - hev_secrets_op_used_hourly: secrets_op_used_hourly
      - hev_secrets_op_hourly_pct: secrets_op_hourly_pct
      - hev_secrets_op_used_daily: secrets_op_used_daily
      - hev_secrets_op_daily_pct: secrets_op_daily_pct
      - hev_orchestrator_by_state: orchestrator_by_state
      - hev_cron_failing: cron_failing
      - hev_daemon_start_time_seconds: daemon_start_time_seconds
      - hev_daemon_uptime_seconds: daemon_uptime_seconds
      - hev_daemon_errors: daemon_errors
      - hev_secrets_op_batches: secrets_op_batches
      - hev_secrets_op_cache_hits: secrets_op_cache_hits
      - hev_secrets_op_throttles: secrets_op_throttles
      - hev_secrets_op_cooldown_seconds: secrets_op_cooldown_seconds
      - hev_secrets_op_account_used: secrets_op_account_used
      - hev_secrets_op_account_limit: secrets_op_account_limit
      - hev_secrets_op_account_remaining: secrets_op_account_remaining
      - hev_secrets_op_account_used_pct: secrets_op_account_used_pct
      - hev_secrets_op_account_reset_timestamp_seconds: secrets_op_account_reset_timestamp_seconds
      - hev_secrets_op_account_sample_age_seconds: secrets_op_account_sample_age_seconds
      - hev_dispatch_queued: dispatch_queued
      - hev_dispatch_running: dispatch_running
      - hev_dispatch_capacity: dispatch_capacity
      - hev_dispatch_failed: dispatch_failed
      - hev_dispatch_recoveries: dispatch_recoveries
      - hev_storage_free_bytes: storage_free_bytes
      - hev_trace_backlog: trace_backlog
      - hev_trace_upload_failures: trace_upload_failures
```

## Reading the gauges

All names below have the `hev_` prefix on the wire. Every new series has only
the `member` label. A missing observation is unknown. Alert separately on
scrape loss, unavailable data and thresholds.

* `daemon_start_time_seconds` is Unix time at Run entry. A change resets
  `daemon_uptime_seconds` and process totals. `daemon_errors` counts primary
  capture cycles reporting errors, including target setup failures. Check for
  increases and repeated restarts. Other log errors are outside this count.
* `secrets_op_batches` counts hevd OP inject batches reaching the provider,
  including rejected requests. It excludes offline attempts, meter checks,
  other providers, direct clients and other processes. `secrets_op_cache_hits`
  counts individual cache hits. `secrets_op_throttles` counts OP rate-limit
  responses including quota checks. All three reset at daemon restart.
  `secrets_op_cooldown_seconds` is time left on the cache's observed cooldown.
  Watch for positive cooldown or increasing throttles. The existing rolling
  hourly and daily gauges describe the local host budget ledger across
  providers and processes. This ledger survives restart.
* `dispatch_queued` counts local queue files. `dispatch_running` counts live
  local supervisors. `dispatch_capacity` is the receiver cap. Reservations,
  class limits and sender ceilings can reduce available slots. Investigate
  sustained queues even below capacity. `dispatch_failed` counts retained
  local runs whose latest result has nonzero exit status and no live
  supervisor. Rework and pruning can lower it. Imported and forwarded runs
  are excluded. `dispatch_recoveries` sums successful recoveries reported by
  enabled, non-preview backstop sweeps since startup. It appears after a
  successful sweep. Manual recoveries are outside this count.
* `storage_free_bytes` measures the home filesystem. Compare with the local
  free-space floor. Dispatch inventory and disk are sampled every 30 seconds
  off the scrape path. Inventory allows 8,192 entries per directory, 1 MiB
  per metadata or result record and a three-second context for scanning.
  Incomplete counts are omitted.
* Hosted primary capture exposes `trace_backlog` as pending outbox batches
  at the last scan, excluding deferred sessions, separate image sync and
  unbound batches. `trace_upload_failures` counts failed drain attempts since
  startup, including billing and team errors, excluding lock contention and
  shutdown. Watch for growing queues together with new failures. Direct
  Layer capture has no equivalent hosted outbox.

## Shared quota and attribution

Exactly one host should already have `meter_host` enabled in its secrets
policy. This designation is independent of cluster witness election. Only
that host exports its cached OP account read/write row. No scrape refreshes
the meter or checks credentials. Existing meter scheduling and its provider
cost are unchanged. Account-matched samples survive restart after normal
secrets cache loading. Older cache files without designation provenance
require a subsequent successful scheduled or operator check. With multiple
designated hosts, treat duplicate readings as a configuration error.

`secrets_op_account_used`, `limit`, `remaining` and `used_pct` share the
`secrets_op_account_` prefix. A missing used or remaining count can be derived
from the other and the limit. Ambiguous or inconsistent rows are omitted.
`reset_timestamp_seconds` is an absolute Unix timestamp when supplied.
At reset, on invalid reset text or after 24 hours only `sample_age_seconds`
remains for an otherwise valid row. Without a reset timestamp, avoid
window-based comparisons. Alert on absent or old samples relative to the
configured interval (normally two hours) before relying on utilization.
Use high utilization or low remaining allowance to warn before exhaustion.

To compare usage, subtract sample age from scrape time to approximate the
provider observation time. Choose two fresh, distinct observations from the
same meter with the same known reset and limit and nondecreasing usage.
Compare the account increase with the sum of each member's batch increase
between those observation times only when all relevant members have continuous
coverage, unchanged start times and aligned samples. Skip gaps, restarts,
resets and uncertain boundaries. Scrape resolution and clock skew limit
precision. An unexplained difference can include other account users,
direct requests and meter checks. It cannot identify a caller. The exporter
does not synthesize a divergence series.

Run `go test -v -run '^TestHostMetricsDryRun$' ./internal/metrics` for a
synthetic scrape with all new gauges and no provider or cluster connection.
