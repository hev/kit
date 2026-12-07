package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hev/kit/internal/secrets"
)

type KeyLoader func(context.Context, string) ([]byte, time.Time, error)

// CacheKeyLoader shares hevd's existing cache; no IPC recursion or direct fallback.
func CacheKeyLoader(cache *secrets.Cache) KeyLoader {
	return func(ctx context.Context, ref string) ([]byte, time.Time, error) {
		var raw string
		if envName, ok := strings.CutPrefix(ref, "env://"); ok {
			if strings.TrimSpace(envName) == "" {
				return nil, time.Time{}, errors.New("cluster key reference unavailable")
			}
			raw = strings.TrimSpace(os.Getenv(envName))
			if raw == "" {
				return nil, time.Time{}, errors.New("cluster key read failed")
			}
		} else {
			uri, e := secrets.ExpandRef(ref)
			if e != nil {
				return nil, time.Time{}, errors.New("cluster key reference unavailable")
			}
			values, e := cache.ResolveAs(ctx, "hevd cluster", []secrets.Ref{{Name: "HEV_CLUSTER_KEY", URI: uri, TTL: 24 * time.Hour}})
			if e != nil {
				reset := secrets.CooldownReset(e)
				for _, p := range cache.LocalStatus().Providers {
					if p.Reset.After(reset) {
						reset = p.Reset
					}
				}
				return nil, reset, errors.New("cluster key read failed")
			}
			raw = values["HEV_CLUSTER_KEY"]
		}
		b, e := base64.StdEncoding.DecodeString(raw)
		if e != nil || len(b) != 32 {
			return nil, time.Time{}, errors.New("cluster key must be base64 encoding of 32 bytes")
		}
		return b, time.Time{}, nil
	}
}

type Status struct {
	// Self is this node's member name, as it appears in hev cluster ls.
	Self          string                                  `json:"self"`
	Workspace     string                                  `json:"workspace,omitempty"`
	Network       string                                  `json:"network,omitempty"`
	Scope         string                                  `json:"scope,omitempty"`
	CountersReady bool                                    `json:"counters_ready"`
	Rolling       map[string]map[string]map[string]uint64 `json:"rolling"`
	Enabled       bool                                    `json:"enabled"`
	Running       bool                                    `json:"running"`
	Bound         string                                  `json:"bound"`
	KeyLoaded     bool                                    `json:"key_loaded"`
	Error         string                                  `json:"error,omitempty"`
	KeyRetry      time.Time                               `json:"key_retry"`
	SeedRetry     time.Time                               `json:"seed_retry"`
	SeedState     string                                  `json:"seed_state"`
	Counts        map[string]int                          `json:"members"`
	Counters      json.RawMessage                         `json:"counters"`
}
type Service struct {
	mu        sync.Mutex
	cfg       *Config
	node      *Node
	facts     Facts
	loader    KeyLoader
	logger    *slog.Logger
	next      time.Time
	error     string
	keyLoaded bool
	stop      context.CancelFunc
	done      chan struct{}
}

// NewService starts no network or local socket when cfg is nil. Key failures
// are isolated in its worker and cannot stop capture, dispatch or secrets IPC.
func NewService(ctx context.Context, cfg *Config, loader KeyLoader, facts Facts, logger *slog.Logger) *Service {
	ctx, cancel := context.WithCancel(ctx)
	s := &Service{cfg: cfg, loader: loader, facts: facts, logger: logger, stop: cancel, done: make(chan struct{})}
	if cfg == nil {
		close(s.done)
		return s
	}
	go func() {
		defer close(s.done)
		for {
			next := s.attempt(ctx, time.Now())
			if next.IsZero() {
				return
			}
			timer := time.NewTimer(max(time.Millisecond, time.Until(next)))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}()
	return s
}

// attempt is clock-injectable for cooldown tests. Errors are labels only.
func (s *Service) attempt(ctx context.Context, now time.Time) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil || s.node != nil {
		return time.Time{}
	}
	if now.Before(s.next) {
		return s.next
	}
	s.error = "cluster key loading"
	keyRef := s.cfg.KeyRef
	if strings.TrimSpace(keyRef) == "" {
		keyRef = s.cfg.KeyOpRef
	}
	s.mu.Unlock()
	loadCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	key, reset, e := s.loader(loadCtx, keyRef)
	cancel()
	s.mu.Lock()
	if ctx.Err() != nil {
		return time.Time{}
	}
	if e == nil {
		s.keyLoaded = true
		s.node, e = Start(*s.cfg, key, s.facts, s.logger)
	}
	if e != nil {
		s.error = "cluster unavailable: key or transport startup failed"
		s.next = now.Add(time.Minute)
		if reset.After(s.next) {
			s.next = reset
		}
		if s.logger != nil {
			s.logger.Warn(s.error)
		}
		return s.next
	}
	s.error = ""
	s.next = time.Time{}
	return time.Time{}
}
func (s *Service) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{Self: s.selfName(), Enabled: s.cfg != nil, KeyLoaded: s.keyLoaded, KeyRetry: s.next, Error: s.error, Counts: map[string]int{}, Counters: json.RawMessage(`{"v":1,"counts":{},"registers":{}}`)}
	if s.cfg != nil {
		st.Workspace = s.cfg.Workspace
		st.Network = s.cfg.Network
		if s.cfg.Workspace != "" {
			st.Scope = "isolated"
		}
	}
	if n := s.node; n != nil {
		st.Running = true
		n.Counters.mu.Lock()
		st.CountersReady = n.ready
		n.Counters.mu.Unlock()
		st.Bound = n.Address()
		for _, m := range n.Members() {
			st.Counts[m.State]++
		}
		n.mu.Lock()
		st.SeedRetry = n.next
		st.SeedState = n.lastJoin
		if n.paused {
			st.SeedState = "left"
		}
		n.mu.Unlock()
		st.Counters = n.snapshot()
		var facts counterState
		_ = json.Unmarshal(st.Counters, &facts)
		st.Rolling = map[string]map[string]map[string]uint64{}
		for name := range facts.Counts {
			st.Rolling[name] = map[string]map[string]uint64{"hour": n.RollingPerNode(name, time.Hour), "day": n.RollingPerNode(name, 24*time.Hour)}
		}
	}
	return st
}

// selfName is the member name Start uses: the configured name, else the hostname.
func (s *Service) selfName() string {
	if s.node != nil {
		return s.node.cfg.Name
	}
	if s.cfg == nil {
		return ""
	}
	if s.cfg.Name != "" {
		return s.cfg.Name
	}
	host, _ := os.Hostname()
	return host
}

// SetActivity publishes this node's activity summary once the cluster runs.
func (s *Service) SetActivity(a Activity) error {
	s.mu.Lock()
	n := s.node
	s.mu.Unlock()
	if n == nil {
		return errors.New("cluster not running")
	}
	return n.SetActivity(a)
}

// SetOwners publishes this node's owner summary once the cluster runs.
func (s *Service) SetOwners(o OwnerSummary) error {
	s.mu.Lock()
	n := s.node
	s.mu.Unlock()
	if n == nil {
		return errors.New("cluster not running")
	}
	return n.SetOwners(o)
}

func (s *Service) Members() []Member {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.node == nil {
		return []Member{}
	}
	return s.node.Members()
}
func (s *Service) Join(addr string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.node == nil {
		return errors.New("cluster is down; inspect hev cluster status")
	}
	return s.node.Join(addr)
}
func (s *Service) Leave() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.node == nil {
		return errors.New("cluster is down; inspect hev cluster status")
	}
	return s.node.Leave()
}
func (s *Service) Close() {
	s.stop()
	<-s.done
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.node != nil {
		_ = s.node.Close(true)
	}
}

// Counters exposes the in-process seam for future daemon consumers. It never
// exposes key material or grants access through local or network RPC.
func (s *Service) Counters() (*Counters, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.node == nil {
		return nil, errors.New("cluster counters unavailable")
	}
	return s.node.Counters, nil
}

// IsolatedRemoteStatus describes a workspace's dedicated SWIM cluster when
// inspected from a front-of-house host that is not a member of that ring.
func IsolatedRemoteStatus(workspaceName, network string) Status {
	return Status{
		Workspace: workspaceName,
		Network:   network,
		Scope:     "isolated",
		Enabled:   true,
		Running:   false,
		KeyLoaded: false,
		SeedState: "remote workspace cluster",
		Counts:    map[string]int{},
		Rolling:   map[string]map[string]map[string]uint64{},
		Counters:  json.RawMessage(`{"v":1,"counts":{},"registers":{}}`),
	}
}

// FilterStatus scopes a Status snapshot to nodes allowed by a workspace so
// front-of-house queries never leak foreign member names, usage, meters, or
// counters across workspace boundaries.
func FilterStatus(st Status, members []Member, allow func(string) bool, selfAllowed bool) Status {
	allowedMembers := make(map[string]bool, len(members))
	knownMembers := make(map[string]bool, len(members))
	counts := map[string]int{}
	allAllowed := selfAllowed
	for _, m := range members {
		knownMembers[m.Name] = true
		if allow(m.Name) || (m.Self && selfAllowed) {
			allowedMembers[m.Name] = true
			counts[m.State]++
		} else {
			allAllowed = false
		}
	}
	st.Counts = counts
	nodeAllowed := func(node string) bool {
		if allowedMembers[node] {
			return true
		}
		if knownMembers[node] {
			return false
		}
		return allow(node)
	}
	if !selfAllowed && !nodeAllowed(st.Self) {
		st.Self = ""
		st.Bound = ""
		st.SeedState = ""
		st.SeedRetry = time.Time{}
		st.KeyRetry = time.Time{}
		st.Error = ""
	}
	if st.Rolling != nil {
		filteredRolling := map[string]map[string]map[string]uint64{}
		for name, periods := range st.Rolling {
			nextPeriods := map[string]map[string]uint64{}
			nonEmpty := false
			for period, byNode := range periods {
				nextNodes := map[string]uint64{}
				for node, val := range byNode {
					if nodeAllowed(node) {
						nextNodes[node] = val
						nonEmpty = true
					}
				}
				nextPeriods[period] = nextNodes
			}
			if nonEmpty {
				filteredRolling[name] = nextPeriods
			}
		}
		st.Rolling = filteredRolling
	}
	var cs counterState
	if len(st.Counters) > 0 && json.Unmarshal(st.Counters, &cs) == nil {
		filtered := counterState{
			Version:   1,
			Counts:    map[string]map[string]map[string]uint64{},
			Registers: map[string]time.Time{},
			Meters:    map[string]Meter{},
		}
		allowedNodes := map[string]bool{}
		for node := range allowedMembers {
			allowedNodes[node] = true
		}
		for name, windows := range cs.Counts {
			nextWindows := map[string]map[string]uint64{}
			for window, byNode := range windows {
				nextNodes := map[string]uint64{}
				for node, val := range byNode {
					if nodeAllowed(node) {
						nextNodes[node] = val
						allowedNodes[node] = true
					}
				}
				if len(nextNodes) > 0 {
					nextWindows[window] = nextNodes
				}
			}
			if len(nextWindows) > 0 {
				filtered.Counts[name] = nextWindows
			}
		}
		for node, u := range cs.Usage {
			if nodeAllowed(node) {
				if filtered.Usage == nil {
					filtered.Usage = map[string]UsagePolicy{}
				}
				filtered.Usage[node] = u
				allowedNodes[node] = true
			}
		}
		for provider, m := range cs.Meters {
			if nodeAllowed(m.Node) {
				filtered.Meters[provider] = m
				allowedNodes[m.Node] = true
			}
		}
		if allAllowed {
			for k, v := range cs.Registers {
				filtered.Registers[k] = v
			}
			filtered.CronDeadlines = cs.CronDeadlines
		} else {
			hashes := make([]string, 0, len(allowedNodes))
			for node := range allowedNodes {
				hashes = append(hashes, fmt.Sprintf("%x", sha256.Sum256([]byte(node))))
			}
			for k, v := range cs.Registers {
				if !strings.HasPrefix(k, "cool-") {
					continue
				}
				for _, h := range hashes {
					// coolKey formats "cool-<provider>-<sha256>"[:48].
					if idx := strings.LastIndexByte(k, '-'); idx > len("cool-") {
						suffix := k[idx+1:]
						if len(suffix) >= 8 && strings.HasPrefix(h, suffix) {
							filtered.Registers[k] = v
							break
						}
					}
				}
			}
		}
		if raw, err := json.Marshal(filtered); err == nil {
			st.Counters = raw
		}
	} else {
		st.Counters = json.RawMessage(`{"v":1,"counts":{},"registers":{}}`)
	}
	return st
}
