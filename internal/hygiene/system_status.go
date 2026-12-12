package hygiene

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/hev/kit/internal/platformops"
)

const (
	DefaultSystemStatusPath = "/var/lib/hev/hygiene-system-status.json"
	maxSystemSnapshot       = 2 << 20
)

type systemSnapshot struct {
	Timestamp     time.Time     `json:"timestamp"`
	FreeBytes     uint64        `json:"free_bytes"`
	UnderPressure bool          `json:"under_pressure"`
	Docker        *DockerReport `json:"docker"`
}

func (r Runner) systemStatusPath() string {
	if r.SystemStatusPath != "" {
		return r.SystemStatusPath
	}
	return DefaultSystemStatusPath
}

func (r Runner) writeSystemSnapshot(snapshot systemSnapshot) bool {
	data, err := json.Marshal(snapshot)
	if err != nil || len(data) > maxSystemSnapshot {
		return false
	}
	path := r.systemStatusPath()
	dir := filepath.Dir(path)
	if path == DefaultSystemStatusPath {
		// The helper has umask 077. Make a newly created state directory
		// traversable for unprivileged readers without changing an existing one.
		if err := os.Mkdir(dir, 0o755); err == nil {
			if os.Chmod(dir, 0o755) != nil {
				return false
			}
		} else if !os.IsExist(err) {
			return false
		}
	} else if os.MkdirAll(dir, 0o755) != nil {
		return false
	}
	return platformops.WriteFileAtomic(path, data, 0o644) == nil
}

func (r Runner) readSystemSnapshot() *systemSnapshot {
	path := r.systemStatusPath()
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxSystemSnapshot {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxSystemSnapshot+1))
	if err != nil || len(data) > maxSystemSnapshot {
		return nil
	}
	var snapshot systemSnapshot
	if json.Unmarshal(data, &snapshot) != nil || snapshot.Docker == nil || snapshot.Timestamp.IsZero() {
		return nil
	}
	return &snapshot
}

func (s *systemSnapshot) fresh(now time.Time, cfg Config) bool {
	return s != nil && !s.Timestamp.After(now) && now.Sub(s.Timestamp) <= cfg.EveryDuration()
}

func (s *systemSnapshot) apply(out *StatusReport, delegated bool) {
	docker := *s.Docker
	docker.Delegated = delegated
	out.Docker = &docker
	out.Cached = true
	out.CachedAt = &s.Timestamp
	out.SystemFreeBytes = &s.FreeBytes
	if out.System {
		out.CurrentFreeBytes = s.FreeBytes
		out.UnderPressure = s.UnderPressure
	}
}

func (d *DockerReport) usageUnavailable() bool {
	return d == nil || (len(d.Usage) == 0 && (d.Error != "" || d.SkippedReason != "")) || d.Error == errDockerDFTimeout.Error()
}
