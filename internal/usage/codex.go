package usage

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func sampleCodex(ctx context.Context, o Options, now time.Time) Harness {
	home := o.CodexHome
	if home == "" {
		home = filepath.Join(o.Home, ".codex")
	}
	newest := ""
	var modified time.Time
	count := 0
	err := filepath.WalkDir(filepath.Join(home, "sessions"), func(path string, d fs.DirEntry, e error) error {
		count++
		if e != nil {
			return e
		}
		if count > 100000 {
			return fs.ErrInvalid
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".jsonl") {
			st, e := d.Info()
			if e != nil {
				return e
			}
			if st.ModTime().After(modified) || st.ModTime().Equal(modified) && path > newest {
				newest = path
				modified = st.ModTime()
			}
		}
		return nil
	})
	if err != nil || newest == "" {
		return failed("codex", "unavailable", "session quota unavailable", now)
	}
	info, e := os.Lstat(newest)
	if e != nil || !info.Mode().IsRegular() {
		return failed("codex", "unavailable", "session quota unavailable", now)
	}
	f, e := os.Open(newest)
	if e != nil {
		return failed("codex", "unavailable", "session quota unavailable", now)
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() {
		return failed("codex", "unavailable", "session quota unavailable", now)
	}
	// Search the bounded tail: rate-limit events follow recent turns, while
	// full rollouts can contain hundreds of megabytes of unrelated content.
	const tail = 4 << 20
	if st.Size() > tail {
		if _, e = f.Seek(-tail, io.SeekEnd); e != nil {
			return failed("codex", "error", "session read failed", now)
		}
		r := bufio.NewReader(f)
		_, _ = r.ReadString('\n')
		return parseCodex(ctx, r, now, modified)
	}
	return parseCodex(ctx, f, now, modified)
}
func parseCodex(ctx context.Context, r io.Reader, now, sampled time.Time) Harness {
	scan := bufio.NewScanner(io.LimitReader(r, 4<<20))
	scan.Buffer(make([]byte, 4096), maxBytes)
	var last json.RawMessage
	for scan.Scan() {
		if ctx.Err() != nil {
			return failed("codex", "error", "session read timed out", now)
		}
		var event struct {
			RateLimits json.RawMessage `json:"rate_limits"`
			Payload    struct {
				RateLimits json.RawMessage `json:"rate_limits"`
			} `json:"payload"`
		}
		if json.Unmarshal(scan.Bytes(), &event) != nil {
			continue
		}
		raw := event.Payload.RateLimits
		if len(raw) == 0 {
			raw = event.RateLimits
		}
		if len(raw) > 0 && string(raw) != "null" {
			last = append(last[:0], raw...)
		}
	}
	if scan.Err() != nil {
		return failed("codex", "error", "session record exceeds limits", now)
	}
	var limits map[string]json.RawMessage
	if len(last) == 0 || json.Unmarshal(last, &limits) != nil {
		return failed("codex", "unavailable", "session quota unavailable", now)
	}
	h := failed("codex", "ok", "", sampled)
	for _, id := range []string{"primary", "secondary"} {
		raw := limits[id]
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var v struct {
			Used    *float64 `json:"used_percent"`
			Minutes int      `json:"window_minutes"`
			Reset   int64    `json:"resets_at"`
		}
		if json.Unmarshal(raw, &v) != nil || v.Used == nil || *v.Used < 0 || *v.Used > 100 {
			return failed("codex", "error", "invalid session quota", now)
		}
		window := id
		switch v.Minutes {
		case 300:
			window = "5h"
		case 10080:
			window = "weekly"
		}
		b := Bucket{ID: id, Name: id, Group: "subscription", Window: window, Remaining: 100 - *v.Used, Active: true}
		if v.Reset > 0 {
			b.ResetAt = time.Unix(v.Reset, 0).UTC().Format(time.RFC3339)
			if v.Reset <= now.Unix() {
				b.Remaining = 100
			}
		}
		h.Buckets = append(h.Buckets, b)
	}
	if len(h.Buckets) == 0 {
		return failed("codex", "unavailable", "session quota unavailable", now)
	}
	return h
}
