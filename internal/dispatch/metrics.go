package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// MetricsSnapshot contains only local counts. Nil means the observation failed.
type MetricsSnapshot struct {
	Queued, Running, Capacity, Failed *int
}

// LocalMetrics avoids inventory RPCs, reconciliation and queue request bodies.
func LocalMetrics(ctx context.Context) MetricsSnapshot {
	var s MetricsSnapshot
	if cfg, err := targetPolicy(); err == nil && cfg.Cap > 0 {
		s.Capacity = &cfg.Cap
	}
	if entries, err := metricEntries(filepath.Join(Root(), ".queue")); err == nil {
		n := 0
		for _, e := range entries {
			if e.Type().IsRegular() && filepath.Ext(e.Name()) == ".json" && ValidName(strings.TrimSuffix(e.Name(), ".json")) {
				n++
			}
		}
		s.Queued = &n
	}
	entries, err := metricEntries(Root())
	if err != nil {
		return s
	}
	running, failed := 0, 0
	for _, e := range entries {
		if ctx.Err() != nil {
			return s
		}
		if !e.IsDir() || !ValidName(e.Name()) || orchestratorStateDir(e.Name()) {
			continue
		}
		dir := filepath.Join(Root(), e.Name())
		var meta struct {
			Name     string
			Forward  *Host
			Imported bool
		}
		if err := metricRecord(filepath.Join(dir, "meta.json"), &meta); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil || meta.Name != e.Name() {
			return s
		}
		if meta.Forward != nil || meta.Imported {
			continue
		}
		supervisor := filepath.Join(dir, "supervisor.json")
		if info, err := os.Lstat(supervisor); err == nil {
			if !info.Mode().IsRegular() || info.Size() > 4096 {
				return s
			}
			if processRecordLiveContext(ctx, supervisor) {
				running++
				continue
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return s
		}
		var result struct {
			ExitCode *int `json:"exit_code"`
		}
		if err := metricRecord(filepath.Join(dir, "result.json"), &result); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil || result.ExitCode == nil {
			failed = -1
		} else if *result.ExitCode != 0 && failed >= 0 {
			failed++
		}
	}
	if ctx.Err() == nil {
		s.Running = &running
		if failed >= 0 {
			s.Failed = &failed
		}
	}
	return s
}

func metricEntries(path string) ([]os.DirEntry, error) {
	d, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer d.Close()
	const limit = 8192
	entries, err := d.ReadDir(limit + 1)
	if len(entries) > limit {
		return nil, errors.New("dispatch inventory too large")
	}
	if err == io.EOF {
		err = nil
	}
	return entries, err
}

func metricRecord(path string, dst any) error {
	const limit = 1 << 20
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return errors.New("invalid dispatch record")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return errors.New("unreadable dispatch record")
	}
	return json.Unmarshal(data, dst)
}
