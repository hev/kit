// Package usage samples subscription quotas. Cached reads never start a process
// or make a network request; diagnostic strings never include upstream output.
package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const TTL = 5 * time.Minute
const maxBytes = 1 << 20
const maxBuckets = 128

type Bucket struct {
	ID        string  `json:"id"`
	Group     string  `json:"group"`
	Name      string  `json:"name"`
	Window    string  `json:"window"`
	Remaining float64 `json:"remaining_pct"`
	Used      float64 `json:"used_pct"`
	ResetAt   string  `json:"reset_at,omitempty"`
	Low       bool    `json:"low"`
	// Active distinguishes agy's epoch placeholder from an unbounded active quota.
	Active bool `json:"active"`
}
type Harness struct {
	Harness   string    `json:"harness"`
	Buckets   []Bucket  `json:"buckets"`
	Status    string    `json:"status"`
	Error     string    `json:"error,omitempty"`
	SampledAt time.Time `json:"sampled_at"`
	Stale     bool      `json:"stale"`
}
type Snapshot struct {
	Workspace string    `json:"workspace"`
	Threshold float64   `json:"threshold_pct"`
	LowQuota  bool      `json:"low_quota"`
	Warnings  []string  `json:"warnings"`
	Harnesses []Harness `json:"harnesses"`
}
type Options struct {
	Workspace, Home, AgyHome, CodexHome, ClaudeHome string
	Threshold                                       float64
	Refresh                                         bool
	// Timeout may shorten the hard ten-second adapter deadline.
	Timeout time.Duration
}

var secretLabel = regexp.MustCompile(`(?i)(?:sk-|hk_|hev_|hvl_|ghp_|github_pat_|xox[baprs]-|AIza)[a-z0-9_-]+|[a-zA-Z0-9_]{32,}`)
var safeLabel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9 ._()-]{0,79}$`)

func label(s string) string {
	if s == "" {
		return ""
	}
	if secretLabel.MatchString(s) || !safeLabel.MatchString(s) || strings.Contains(strings.ToLower(s), "bearer") || strings.HasPrefix(s, "sk-") {
		return "redacted"
	}
	return s
}
func percent(v float64) float64 { return math.Max(0, math.Min(100, v)) }
func failed(name, status, msg string, now time.Time) Harness {
	return Harness{Harness: name, Status: status, Error: msg, SampledAt: now, Buckets: []Bucket{}}
}
func cachePath(home, name string) string {
	if !regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`).MatchString(name) {
		name = "invalid"
	}
	return filepath.Join(home, ".hev", "state", "usage-"+name+".json")
}
func readBounded(path string) ([]byte, error) {
	// Refuse special files before open: opening a FIFO could block a HUD read.
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("local data unavailable")
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, errors.New("local data unavailable")
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() || st.Size() > maxBytes {
		return nil, errors.New("local data exceeds limits")
	}
	b, e := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if e != nil || len(b) > maxBytes {
		return nil, errors.New("local data unreadable")
	}
	return b, nil
}
func normalize(s *Snapshot, threshold float64, now time.Time) {
	s.Threshold = threshold
	s.LowQuota = false
	s.Warnings = []string{}
	s.Workspace = label(s.Workspace)
	for i := range s.Harnesses {
		h := &s.Harnesses[i]
		h.Stale = h.SampledAt.IsZero() || now.Sub(h.SampledAt) > TTL || h.SampledAt.After(now.Add(time.Minute))
		switch h.Status {
		case "ok", "unavailable", "rate_limited", "error":
		default:
			h.Status = "error"
		}
		// Only fixed diagnostics cross the cache boundary, even for a tampered cache.
		if h.Error != "" {
			h.Error = "quota sample unavailable"
		}
		if h.Harness != "agy" && h.Harness != "codex" && h.Harness != "claude" {
			h.Harness = "redacted"
			h.Status = "unavailable"
		}
		for j := range h.Buckets {
			b := &h.Buckets[j]
			b.ID = label(b.ID)
			b.Group = label(b.Group)
			b.Name = label(b.Name)
			b.Window = label(b.Window)
			b.Remaining = percent(b.Remaining)
			b.Used = 100 - b.Remaining
			if b.ResetAt != "" {
				t, e := time.Parse(time.RFC3339, b.ResetAt)
				if e != nil || t.Unix() <= 0 {
					b.ResetAt = ""
					b.Active = false
				} else if !t.After(now) {
					if h.Harness == "codex" {
						b.Remaining = 100
						b.Used = 0
					}
					b.Active = h.Harness == "codex"
				}
			}
			b.Low = h.Status == "ok" && b.Active && b.Remaining <= threshold
			if b.Low {
				s.LowQuota = true
				s.Warnings = append(s.Warnings, fmt.Sprintf("%s %s %.0f%%", h.Harness, b.Window, b.Remaining))
			}
		}
	}
}

// ReadCached is strictly local and bounded, including on stale snapshots.
func ReadCached(home, workspace string, threshold float64, now time.Time) (Snapshot, error) {
	s := Snapshot{Workspace: workspace, Threshold: threshold, Warnings: []string{}, Harnesses: []Harness{}}
	raw, e := readBounded(cachePath(home, workspace))
	if e != nil {
		return s, e
	}
	if json.Unmarshal(raw, &s) != nil || s.Workspace != workspace || len(s.Harnesses) > 3 {
		return Snapshot{}, errors.New("invalid quota cache")
	}
	for _, h := range s.Harnesses {
		if len(h.Buckets) > maxBuckets {
			return Snapshot{}, errors.New("invalid quota cache")
		}
	}
	normalize(&s, threshold, now)
	return s, nil
}
func writeCache(home string, s Snapshot) error {
	raw, e := json.Marshal(s)
	if e != nil || len(raw) > maxBytes {
		return errors.New("quota cache exceeds limits")
	}
	path := cachePath(home, s.Workspace)
	if os.MkdirAll(filepath.Dir(path), 0700) != nil {
		return errors.New("quota cache unavailable")
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".usage-*")
	if e != nil {
		return errors.New("quota cache unavailable")
	}
	defer os.Remove(f.Name())
	e = f.Chmod(0600)
	if e == nil {
		_, e = f.Write(raw)
	}
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e == nil {
		e = os.Rename(f.Name(), path)
	}
	if e != nil {
		return errors.New("quota cache write failed")
	}
	return nil
}
func Sample(ctx context.Context, o Options) (Snapshot, error) {
	now := time.Now().UTC()
	old, _ := ReadCached(o.Home, o.Workspace, o.Threshold, now)
	s := Snapshot{Workspace: o.Workspace, Harnesses: []Harness{}}
	for _, name := range []string{"agy", "codex", "claude"} {
		var h Harness
		cached := false
		if !o.Refresh && name != "codex" {
			for _, prev := range old.Harnesses {
				if prev.Harness == name && !prev.Stale {
					h = prev
					cached = true
					break
				}
			}
		}
		if !cached {
			d := o.Timeout
			if d <= 0 || d > 10*time.Second {
				d = 10 * time.Second
			}
			c, cancel := context.WithTimeout(ctx, d)
			switch name {
			case "agy":
				h = sampleAgy(c, o, now)
			case "codex":
				h = sampleCodex(c, o, now)
			case "claude":
				h = sampleClaude(c, o, now)
			}
			cancel()
		}
		s.Harnesses = append(s.Harnesses, h)
	}
	normalize(&s, o.Threshold, now)
	return s, writeCache(o.Home, s)
}

// Check fails closed on missing, stale, inactive or unavailable matching quotas.
func Check(s Snapshot, selector string, minimum float64) int {
	parts := strings.SplitN(selector, "/", 2)
	found := false
	unknown := false
	low := false
	for _, h := range s.Harnesses {
		if selector != "" && h.Harness != parts[0] {
			continue
		}
		if h.Status != "ok" || h.Stale {
			unknown = true
			continue
		}
		matched := false
		for _, b := range h.Buckets {
			if len(parts) == 2 && b.ID != parts[1] && b.Window != parts[1] {
				continue
			}
			matched = true
			found = true
			if !b.Active {
				unknown = true
				continue
			}
			if b.Remaining <= minimum {
				low = true
			}
		}
		if !matched {
			unknown = true
		}
	}
	if low {
		return 1
	}
	if !found || unknown {
		return 2
	}
	return 0
}
