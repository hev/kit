package daemon

import (
	"context"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hev/kit/internal/cluster"
	"github.com/hev/kit/internal/cron"
	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hygiene"
	"github.com/hev/kit/internal/kitcapture"
	"github.com/hev/kit/internal/metrics"
	"github.com/hev/kit/internal/secrets"
	"github.com/hev/kit/internal/version"
)

type daemonMetrics struct {
	started          time.Time
	errors           atomic.Uint64
	mu               sync.Mutex
	recoveryObserved bool
	recoveries       uint64
	backlog          *int
	drainer          *kitcapture.Drainer
	dispatch         dispatch.MetricsSnapshot
	free             *uint64
}

func (m *daemonMetrics) snapshot() metrics.HostSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := metrics.HostSnapshot{Started: m.started, Errors: m.errors.Load(), Dispatch: m.dispatch, FreeBytes: m.free, Backlog: m.backlog}
	if m.recoveryObserved {
		n := m.recoveries
		s.Recoveries = &n
	}
	if m.drainer != nil {
		n := m.drainer.FailedDrains()
		s.UploadFailures = &n
	}
	return s
}

// Sample local files independently of HTTP traffic and capture scheduling.
func (m *daemonMetrics) sample(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		read, cancel := context.WithTimeout(ctx, 3*time.Second)
		d := dispatch.LocalMetrics(read)
		cancel()
		var free *uint64
		if home, err := os.UserHomeDir(); err == nil {
			if n, err := hygiene.DiskFreeBytes(home); err == nil {
				free = &n
			}
		}
		m.mu.Lock()
		m.dispatch, m.free = d, free
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *daemonMetrics) startMetrics(
	ctx context.Context,
	cfg *metrics.Config,
	cache *secrets.Cache,
	clusterSvc *cluster.Service,
	membership cron.Membership,
	cronRunner cron.Runner,
	jobs []cron.Job,
	logger *slog.Logger,
) func() {
	if cfg == nil || !cfg.Enabled || (cfg.PrometheusAddr == "" && cfg.DogStatsD == "") {
		return func() {}
	}
	src := metrics.Sources{
		Host:           m.snapshot,
		Self:           membership.Self,
		LocalVersion:   version.Version,
		ClusterEnabled: membership.Enabled,
		Orchestrators:  dispatch.ListOrchestrators,
	}
	if clusterSvc != nil {
		src.Members = func(context.Context) []cluster.Member { return clusterSvc.Members() }
		src.PlacementMembers = func(context.Context) []cluster.Member { return clusterSvc.CronMembers() }
	}
	if cache != nil {
		src.SecretsStatus = cache.Metrics
	}
	src.CronFailing = func(ctx context.Context) (int, error) {
		failing := 0
		for _, j := range jobs {
			d, err := cronRunner.Inspect(ctx, j, false)
			if err != nil {
				continue
			}
			enabled := j.Enabled == nil || *j.Enabled
			if d.Status == "failing" || (d.Status == "running" && enabled && !d.State.Paused && d.Reason == "" && d.State.ConsecutiveFailures > 0) {
				failing++
			}
		}
		return failing, nil
	}
	exp, err := metrics.Start(ctx, *cfg, src, logger)
	if err != nil {
		logger.Warn("metrics exporter disabled; capture continues", "err", err)
		return func() {}
	}
	sampleCtx, cancel := context.WithCancel(ctx)
	go m.sample(sampleCtx)
	return func() { cancel(); exp.Stop() }
}
