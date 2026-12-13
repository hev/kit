package codesearch

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/hev/kit/internal/platformops"
)

// Counters are local, bounded session aggregates. They contain no query,
// content, path, raw session ID, or reporting destination. Sessions with a
// publication provide a denominator independent of search adoption.
type Counters struct {
	Publications     uint64 `json:"publications"`
	Invocations      uint64 `json:"invocations"`
	Searches         uint64 `json:"searches"`
	Worktree         uint64 `json:"worktree"`
	Branch           uint64 `json:"branch"`
	Commit           uint64 `json:"commit"`
	History          uint64 `json:"history"`
	FreshnessSamples uint64 `json:"freshness_samples"`
	Workspace        uint64 `json:"workspace"`
	Failures         uint64 `json:"failures"`
	Empty            uint64 `json:"empty"`
	Disappointing    uint64 `json:"disappointing"`
	LatencyMS        uint64 `json:"latency_ms"`
	FreshnessSeconds uint64 `json:"freshness_seconds"`
	Updated          int64  `json:"updated"`
}

func boundedAdd(a, b uint64) uint64 {
	const cap = uint64(1<<53 - 1)
	if a > cap || b > cap-a {
		return cap
	}
	return a + b
}

func Record(dir, session string, delta Counters) {
	if platformops.MkdirAll(dir, 0700) != nil {
		return
	}
	unlock, e := platformops.LockPath(filepath.Join(dir, "usage.lock"), true)
	if e != nil {
		return
	}
	defer unlock()
	path := filepath.Join(dir, "usage.json")
	rows := map[string]Counters{}
	if b, e := readBounded(path, 64<<10); e == nil {
		if json.Unmarshal(b, &rows) != nil || rows == nil {
			return
		}
	} else if !os.IsNotExist(e) {
		return
	}
	now := time.Now().Unix()
	for id, row := range rows {
		if len(id) != 64 || !objectID(id) || now-row.Updated > 86400 || row.Updated > now {
			delete(rows, id)
		}
	}
	if len(rows) > 64 {
		return
	}
	id := digest([]byte(session))
	if _, ok := rows[id]; !ok && len(rows) >= 64 {
		var oldest string
		var at int64 = 1<<63 - 1
		for k, v := range rows {
			if v.Updated < at {
				oldest = k
				at = v.Updated
			}
		}
		delete(rows, oldest)
	}
	row := rows[id]
	row.Publications = boundedAdd(row.Publications, delta.Publications)
	row.Invocations = boundedAdd(row.Invocations, delta.Invocations)
	row.Searches = boundedAdd(row.Searches, delta.Searches)
	row.Worktree = boundedAdd(row.Worktree, delta.Worktree)
	row.Branch = boundedAdd(row.Branch, delta.Branch)
	row.Commit = boundedAdd(row.Commit, delta.Commit)
	row.History = boundedAdd(row.History, delta.History)
	row.FreshnessSamples = boundedAdd(row.FreshnessSamples, delta.FreshnessSamples)
	row.Workspace = boundedAdd(row.Workspace, delta.Workspace)
	row.Failures = boundedAdd(row.Failures, delta.Failures)
	row.Empty = boundedAdd(row.Empty, delta.Empty)
	row.Disappointing = boundedAdd(row.Disappointing, delta.Disappointing)
	row.LatencyMS = boundedAdd(row.LatencyMS, delta.LatencyMS)
	row.FreshnessSeconds = boundedAdd(row.FreshnessSeconds, delta.FreshnessSeconds)
	row.Updated = now
	rows[id] = row
	b, _ := json.Marshal(rows)
	_ = platformops.WriteFileAtomic(path, b, 0600)
}
