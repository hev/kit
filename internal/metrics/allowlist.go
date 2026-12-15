package metrics

import (
	"errors"
	"math"
)

// Allowlisted metric names (DogStatsD dotted form).
const (
	MetricClusterMemberAlive   = "hev.cluster.member_alive"
	MetricClusterVersionSkew   = "hev.cluster.version_skew"
	MetricClusterHeadlessRuns  = "hev.cluster.headless_runs"
	MetricClusterOrchestrators = "hev.cluster.orchestrators"
	MetricClusterAgentsWorking = "hev.cluster.agents_working"
	MetricClusterAgentsIdle    = "hev.cluster.agents_idle"

	MetricSecretsOPUsedHourly = "hev.secrets.op_used_hourly"
	MetricSecretsOPHourlyPct  = "hev.secrets.op_hourly_pct"
	MetricSecretsOPUsedDaily  = "hev.secrets.op_used_daily"
	MetricSecretsOPDailyPct   = "hev.secrets.op_daily_pct"

	MetricOrchestratorByState                   = "hev.orchestrator.by_state"
	MetricCronFailing                           = "hev.cron.failing"
	MetricDaemonStartTimeSeconds                = "hev.daemon.start_time_seconds"
	MetricDaemonUptimeSeconds                   = "hev.daemon.uptime_seconds"
	MetricDaemonErrors                          = "hev.daemon.errors"
	MetricSecretsOPBatches                      = "hev.secrets.op_batches"
	MetricSecretsOPCacheHits                    = "hev.secrets.op_cache_hits"
	MetricSecretsOPThrottles                    = "hev.secrets.op_throttles"
	MetricSecretsOPCooldownSeconds              = "hev.secrets.op_cooldown_seconds"
	MetricSecretsOPAccountUsed                  = "hev.secrets.op_account_used"
	MetricSecretsOPAccountLimit                 = "hev.secrets.op_account_limit"
	MetricSecretsOPAccountRemaining             = "hev.secrets.op_account_remaining"
	MetricSecretsOPAccountUsedPct               = "hev.secrets.op_account_used_pct"
	MetricSecretsOPAccountResetTimestampSeconds = "hev.secrets.op_account_reset_timestamp_seconds"
	MetricSecretsOPAccountSampleAgeSeconds      = "hev.secrets.op_account_sample_age_seconds"
	MetricDispatchQueued                        = "hev.dispatch.queued"
	MetricDispatchRunning                       = "hev.dispatch.running"
	MetricDispatchCapacity                      = "hev.dispatch.capacity"
	MetricDispatchFailed                        = "hev.dispatch.failed"
	MetricDispatchRecoveries                    = "hev.dispatch.recoveries"
	MetricStorageFreeBytes                      = "hev.storage.free_bytes"
	MetricTraceBacklog                          = "hev.trace.backlog"
	MetricTraceUploadFailures                   = "hev.trace.upload_failures"
)

// OrchestratorStates is the fixed, ordered allowlist of values for the "state"
// tag on hev.orchestrator.by_state.
var OrchestratorStates = []string{"running", "waiting", "failed", "stalled", "broken"}

var allowedOrchestratorStates = map[string]bool{
	"running": true,
	"waiting": true,
	"failed":  true,
	"stalled": true,
	"broken":  true,
}

// MetricDef describes one allowlisted gauge.
type MetricDef struct {
	DogStatsD  string
	Prometheus string
	Help       string
	Tags       []string
}

// AllowlistOrder defines the canonical emission order of all allowlisted metrics.
var AllowlistOrder = []MetricDef{
	{
		DogStatsD:  MetricClusterMemberAlive,
		Prometheus: "hev_cluster_member_alive",
		Help:       "Whether a SWIM cluster member is alive (1) or not alive (0).",
		Tags:       []string{"member", "source"},
	},
	{
		DogStatsD:  MetricClusterVersionSkew,
		Prometheus: "hev_cluster_version_skew",
		Help:       "Whether a SWIM cluster member version differs from the cluster reference version (1) or matches (0).",
		Tags:       []string{"member", "source"},
	},
	{
		DogStatsD:  MetricClusterHeadlessRuns,
		Prometheus: "hev_cluster_headless_runs",
		Help:       "Active headless dispatch runs reported by a SWIM cluster member.",
		Tags:       []string{"member", "source"},
	},
	{
		DogStatsD:  MetricClusterOrchestrators,
		Prometheus: "hev_cluster_orchestrators",
		Help:       "Live orchestrator supervisors reported by a SWIM cluster member.",
		Tags:       []string{"member", "source"},
	},
	{
		DogStatsD:  MetricClusterAgentsWorking,
		Prometheus: "hev_cluster_agents_working",
		Help:       "Working agent panes reported by a SWIM cluster member.",
		Tags:       []string{"member", "source"},
	},
	{
		DogStatsD:  MetricClusterAgentsIdle,
		Prometheus: "hev_cluster_agents_idle",
		Help:       "Idle agent panes reported by a SWIM cluster member.",
		Tags:       []string{"member", "source"},
	},
	{
		DogStatsD:  MetricSecretsOPUsedHourly,
		Prometheus: "hev_secrets_op_used_hourly",
		Help:       "Local host secrets budget requests used in the rolling hour.",
		Tags:       []string{"member"},
	},
	{
		DogStatsD:  MetricSecretsOPHourlyPct,
		Prometheus: "hev_secrets_op_hourly_pct",
		Help:       "Percentage of the local host hourly secrets budget used.",
		Tags:       []string{"member"},
	},
	{
		DogStatsD:  MetricSecretsOPUsedDaily,
		Prometheus: "hev_secrets_op_used_daily",
		Help:       "Local host secrets budget requests used in the rolling 24-hour window.",
		Tags:       []string{"member"},
	},
	{
		DogStatsD:  MetricSecretsOPDailyPct,
		Prometheus: "hev_secrets_op_daily_pct",
		Help:       "Percentage of the local host daily secrets budget used.",
		Tags:       []string{"member"},
	},
	{
		DogStatsD:  MetricOrchestratorByState,
		Prometheus: "hev_orchestrator_by_state",
		Help:       "Count of local orchestrators by allowlisted state.",
		Tags:       []string{"member", "state"},
	},
	{
		DogStatsD:  MetricCronFailing,
		Prometheus: "hev_cron_failing",
		Help:       "Count of enabled, unpaused, locally eligible cron jobs with consecutive failures.",
		Tags:       []string{"member"},
	},
	{DogStatsD: MetricDaemonStartTimeSeconds, Prometheus: "hev_daemon_start_time_seconds", Help: "Unix time when hevd started.", Tags: []string{"member"}},
	{DogStatsD: MetricDaemonUptimeSeconds, Prometheus: "hev_daemon_uptime_seconds", Help: "Elapsed seconds since hevd started.", Tags: []string{"member"}},
	{DogStatsD: MetricDaemonErrors, Prometheus: "hev_daemon_errors", Help: "Primary capture cycles with errors since hevd started.", Tags: []string{"member"}},
	{DogStatsD: MetricSecretsOPBatches, Prometheus: "hev_secrets_op_batches", Help: "Provider read batches since hevd started, excluding meter checks.", Tags: []string{"member"}},
	{DogStatsD: MetricSecretsOPCacheHits, Prometheus: "hev_secrets_op_cache_hits", Help: "Local OP cache hits since hevd started.", Tags: []string{"member"}},
	{DogStatsD: MetricSecretsOPThrottles, Prometheus: "hev_secrets_op_throttles", Help: "OP rate limit responses since hevd started.", Tags: []string{"member"}},
	{DogStatsD: MetricSecretsOPCooldownSeconds, Prometheus: "hev_secrets_op_cooldown_seconds", Help: "Remaining observed OP cooldown in seconds.", Tags: []string{"member"}},
	{DogStatsD: MetricSecretsOPAccountUsed, Prometheus: "hev_secrets_op_account_used", Help: "Account requests used at the designated meter sample.", Tags: []string{"member"}},
	{DogStatsD: MetricSecretsOPAccountLimit, Prometheus: "hev_secrets_op_account_limit", Help: "Account request limit at the designated meter sample.", Tags: []string{"member"}},
	{DogStatsD: MetricSecretsOPAccountRemaining, Prometheus: "hev_secrets_op_account_remaining", Help: "Account requests remaining at the designated meter sample.", Tags: []string{"member"}},
	{DogStatsD: MetricSecretsOPAccountUsedPct, Prometheus: "hev_secrets_op_account_used_pct", Help: "Account limit percentage used at the designated meter sample.", Tags: []string{"member"}},
	{DogStatsD: MetricSecretsOPAccountResetTimestampSeconds, Prometheus: "hev_secrets_op_account_reset_timestamp_seconds", Help: "Account reset Unix time reported by the designated meter.", Tags: []string{"member"}},
	{DogStatsD: MetricSecretsOPAccountSampleAgeSeconds, Prometheus: "hev_secrets_op_account_sample_age_seconds", Help: "Seconds since the designated account observation.", Tags: []string{"member"}},
	{DogStatsD: MetricDispatchQueued, Prometheus: "hev_dispatch_queued", Help: "Local dispatch queue entries.", Tags: []string{"member"}},
	{DogStatsD: MetricDispatchRunning, Prometheus: "hev_dispatch_running", Help: "Live local dispatch supervisors.", Tags: []string{"member"}},
	{DogStatsD: MetricDispatchCapacity, Prometheus: "hev_dispatch_capacity", Help: "Configured local dispatch concurrency limit.", Tags: []string{"member"}},
	{DogStatsD: MetricDispatchFailed, Prometheus: "hev_dispatch_failed", Help: "Retained local runs with a nonzero latest exit code.", Tags: []string{"member"}},
	{DogStatsD: MetricDispatchRecoveries, Prometheus: "hev_dispatch_recoveries", Help: "Successful backstop recoveries since hevd started.", Tags: []string{"member"}},
	{DogStatsD: MetricStorageFreeBytes, Prometheus: "hev_storage_free_bytes", Help: "Bytes available on the home filesystem.", Tags: []string{"member"}},
	{DogStatsD: MetricTraceBacklog, Prometheus: "hev_trace_backlog", Help: "Hosted outbox batches pending at the last primary scan.", Tags: []string{"member"}},
	{DogStatsD: MetricTraceUploadFailures, Prometheus: "hev_trace_upload_failures", Help: "Failed hosted outbox drains since hevd started.", Tags: []string{"member"}},
}

var allowlistByName = func() map[string]MetricDef {
	m := make(map[string]MetricDef, len(AllowlistOrder))
	for _, def := range AllowlistOrder {
		m[def.DogStatsD] = def
	}
	return m
}()

// Tag is a validated key/value label pair.
type Tag struct {
	Key   string
	Value string
}

// Sample is a single gauge observation prior to allowlist verification.
type Sample struct {
	Name  string
	Tags  map[string]string
	Value float64
}

// ValidateSample enforces the strict metric name, tag key, tag value, and
// finite numeric allowlist. Any non-allowlisted input is refused.
func ValidateSample(s Sample) (MetricDef, []Tag, error) {
	def, ok := allowlistByName[s.Name]
	if !ok {
		return MetricDef{}, nil, errors.New("metric name is not allowlisted")
	}
	if math.IsNaN(s.Value) || math.IsInf(s.Value, 0) {
		return MetricDef{}, nil, errors.New("metric value must be finite")
	}
	if len(s.Tags) != len(def.Tags) {
		return MetricDef{}, nil, errors.New("metric tag set does not match allowlist")
	}
	tags := make([]Tag, 0, len(def.Tags))
	for _, key := range def.Tags {
		val, present := s.Tags[key]
		if !present {
			return MetricDef{}, nil, errors.New("missing allowlisted metric tag")
		}
		if !validTagValue(key, val) {
			return MetricDef{}, nil, errors.New("metric tag value is not allowlisted")
		}
		tags = append(tags, Tag{Key: key, Value: val})
	}
	return def, tags, nil
}

func validTagValue(key, val string) bool {
	switch key {
	case "member":
		return ValidMemberName(val)
	case "source":
		return val == "swim"
	case "state":
		return allowedOrchestratorStates[val]
	default:
		return false
	}
}
