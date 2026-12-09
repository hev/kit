package usage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type cappedBuffer struct{ bytes.Buffer }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > maxBytes {
		return 0, errors.New("output limit")
	}
	return b.Buffer.Write(p)
}
func sampleAgy(ctx context.Context, o Options, now time.Time) Harness {
	cmd := exec.CommandContext(ctx, "agy", "usage", "--json")
	cmd.WaitDelay = time.Second
	cmd.Env = os.Environ()
	if o.AgyHome != "" {
		env := []string{}
		for _, v := range cmd.Env {
			k, _, _ := strings.Cut(v, "=")
			switch strings.ToUpper(k) {
			case "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "HEV_AGY_DATA_DIR", "GEMINI_CLI_HOME", "GEMINI_API_KEY", "GOOGLE_API_KEY":
				// Profile sampling must not inherit another workspace's auth.
			default:
				env = append(env, v)
			}
		}
		cmd.Env = append(env, "HOME="+o.AgyHome, "USERPROFILE="+o.AgyHome, "APPDATA="+filepath.Join(o.AgyHome, "AppData", "Roaming"), "LOCALAPPDATA="+filepath.Join(o.AgyHome, "AppData", "Local"), "XDG_CONFIG_HOME="+filepath.Join(o.AgyHome, ".config"), "XDG_DATA_HOME="+filepath.Join(o.AgyHome, ".local", "share"), "XDG_CACHE_HOME="+filepath.Join(o.AgyHome, ".cache"), "HEV_AGY_DATA_DIR="+filepath.Join(o.AgyHome, ".gemini", "antigravity-cli"))
	}
	var out cappedBuffer
	cmd.Stdout = &out
	if cmd.Run() != nil {
		return failed("agy", "error", "quota command failed", now)
	}
	return parseAgy(out.Bytes(), now)
}
func parseAgy(raw []byte, now time.Time) Harness {
	var v struct {
		Command struct {
			Data struct {
				Groups []struct {
					ID, Name string
					Buckets  []struct {
						ID, Name, Window string
						Remaining        *float64 `json:"remaining_fraction"`
						Reset            string   `json:"reset_time"`
					}
				}
			}
		}
	}
	if json.Unmarshal(raw, &v) != nil || len(v.Command.Data.Groups) == 0 {
		return failed("agy", "error", "invalid quota response", now)
	}
	h := failed("agy", "ok", "", now)
	for _, g := range v.Command.Data.Groups {
		group := g.ID
		if group == "" {
			group = g.Name
		}
		for _, b := range g.Buckets {
			if b.Remaining == nil || *b.Remaining < 0 || *b.Remaining > 1 || len(h.Buckets) >= maxBuckets {
				return failed("agy", "error", "invalid quota response", now)
			}
			t, e := time.Parse(time.RFC3339, b.Reset)
			if b.Reset != "" && e != nil {
				return failed("agy", "error", "invalid quota response", now)
			}
			reset := ""
			active := b.Reset == ""
			if e == nil && t.Unix() > 0 {
				reset = t.UTC().Format(time.RFC3339)
				active = t.After(now)
			}
			h.Buckets = append(h.Buckets, Bucket{ID: b.ID, Group: group, Name: b.Name, Window: b.Window, Remaining: *b.Remaining * 100, ResetAt: reset, Active: active})
		}
	}
	if len(h.Buckets) == 0 {
		return failed("agy", "unavailable", "no quota buckets", now)
	}
	return h
}
