package daemon

import (
	"context"
	"time"

	"github.com/hev/kit/internal/cluster"
	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/peers/compat"
)

// Seams for fixture tests.
var (
	localDispatchActivity = dispatch.LocalActivity
	localAgentCounts      = compat.LocalAgentCounts
	localDispatchOwners   = dispatch.LocalOwners
)

// collectActivity builds this node's gossiped summary. Each source that
// cannot answer leaves its fields out rather than reporting 0: Windows and
// tmux-less nodes carry no agent counts.
func collectActivity(now time.Time) cluster.Activity {
	a := cluster.Activity{At: now.UTC()}
	if d, e := localDispatchActivity(); e == nil {
		a.HeadlessRuns, a.Orchestrators = &d.HeadlessRuns, &d.Orchestrators
	}
	if c, e := localAgentCounts(); e == nil {
		a.AgentsWorking, a.AgentsIdle = &c.Working, &c.Idle
	}
	return a
}

// collectOwners builds this node's owner summary. When dispatch state
// cannot be read it reports false and nothing is published: the last
// summary ages into stale rather than claiming nothing is open.
func collectOwners(now time.Time) (cluster.OwnerSummary, bool) {
	counts, e := localDispatchOwners()
	if e != nil {
		return cluster.OwnerSummary{}, false
	}
	in := make([]cluster.OwnerCount, 0, len(counts))
	for _, c := range counts {
		in = append(in, cluster.OwnerCount{Owner: c.Owner, Runs: c.Runs, Orchestrators: c.Orchestrators})
	}
	return cluster.NewOwnerSummary(in, now), true
}

type activitySink interface {
	SetActivity(cluster.Activity) error
}

type ownerSink interface {
	SetOwners(cluster.OwnerSummary) error
}

// publishOwners samples and sends this node's owner summary on the same
// schedule publishActivity keeps.
func publishOwners(ctx context.Context, s ownerSink, every time.Duration, collect func(time.Time) (cluster.OwnerSummary, bool)) {
	publishEvery(ctx, every, func(now time.Time) bool {
		o, ok := collect(now)
		return ok && s.SetOwners(o) == nil
	})
}

// publishActivity samples soon after start (retrying until the cluster is
// up) and then every interval. Failures are silent: the summary is advisory
// and its age already tells readers it stopped refreshing.
func publishActivity(ctx context.Context, s activitySink, every time.Duration, collect func(time.Time) cluster.Activity) {
	publishEvery(ctx, every, func(now time.Time) bool { return s.SetActivity(collect(now)) == nil })
}

func publishEvery(ctx context.Context, every time.Duration, publish func(time.Time) bool) {
	wait := time.Second
	published := false
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if publish(time.Now()) {
			published = true
		}
		wait = every
		if !published {
			wait = min(every, 5*time.Second)
		}
		timer.Reset(wait)
	}
}
