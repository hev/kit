package daemon

import (
	"context"
	"log/slog"
	"os"
	"time"

	"github.com/hev/kit/internal/cluster"
	"github.com/hev/kit/internal/cron"
	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/secrets"
)

// StartCluster starts the optional membership sidecar using the daemon cache.
func StartCluster(ctx context.Context, cache *secrets.Cache, logger *slog.Logger) func() {
	_, _, stop := startCluster(ctx, cache, logger)
	return stop
}

func startCluster(ctx context.Context, cache *secrets.Cache, logger *slog.Logger) (*cluster.Service, cron.Membership, func()) {
	host, _ := os.Hostname()
	m := cron.Membership{Self: host}
	cfg, e := cluster.LoadConfig("")
	if e != nil {
		logger.Warn("cluster disabled; daemon continues", "err", e)
		m.Enabled = true // Fail closed for jobs with placement on invalid cluster config.
		return nil, m, func() {}
	}
	if cfg == nil {
		return nil, m, func() {}
	}
	enabled, cap := false, 0
	if _, e := os.Stat(dispatch.ConfigPath("")); e == nil {
		if d, e := dispatch.Load(""); e == nil {
			enabled = true
			cap = d.Cap
			if h, ok := d.Hosts[host]; ok && h.Cap > 0 {
				cap = h.Cap
			}
		}
	}
	s := cluster.NewService(ctx, cfg, cluster.CacheKeyLoader(cache), cluster.LocalFacts(cfg.Name, enabled, cap), logger)
	name := cfg.Name
	if name == "" {
		name = host
	}
	m.Self, m.Enabled = name, true
	m.Members = func(context.Context) []cluster.Member { return s.CronMembers() }
	m.Reserve = func(_ context.Context, key string, until time.Time) (bool, error) {
		return s.ReserveCronCooldown(key, until)
	}
	cache.AttachCluster(&usageBridge{service: s, node: name})
	publishCtx, cancelPublish := context.WithCancel(ctx)
	publishDone := make(chan struct{})
	go func() {
		defer close(publishDone)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-publishCtx.Done():
				return
			case <-ticker.C:
				cache.PublishCluster()
			}
		}
	}()
	activityDone := make(chan struct{})
	go func() {
		defer close(activityDone)
		publishActivity(publishCtx, s, cluster.ActivityRefresh, collectActivity)
	}()
	ownersDone := make(chan struct{})
	go func() {
		defer close(ownersDone)
		publishOwners(publishCtx, s, cluster.ActivityRefresh, collectOwners)
	}()
	stop, e := cluster.Serve(ctx, s)
	if e != nil {
		logger.Warn("cluster local endpoint unavailable; daemon continues")
		cancelPublish()
		<-publishDone
		<-activityDone
		<-ownersDone
		s.Close()
		m.Members, m.Reserve = nil, nil
		return nil, m, func() {}
	}
	return s, m, func() {
		cancelPublish()
		<-publishDone
		<-activityDone
		<-ownersDone
		stop()
		s.Close()
	}
}
